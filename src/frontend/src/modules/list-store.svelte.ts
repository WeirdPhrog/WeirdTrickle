import { untrack } from "svelte";

import { t } from "../data/locale.svelte";
import { ChangeTracker } from "../utils/change-tracker.svelte";

import { overlay, toast } from "../utils/events";
import { isValidRule } from "../utils/rule-validators";

const SEARCH_DEBOUNCE_MS = 150 as const;

export const clamp = (value: number, min: number, max: number) =>
  Math.max(min, Math.min(max, value));

type ListItem = {
  id: string;
  name: string;
  url?: string;
  rules: { id: string; enable: boolean; type: string; rule: string; name?: string }[];
};

/**
 * Shared state and lifecycle of the groups and subscriptions pages: loading,
 * change tracking, debounced search with forced visibility, progressive
 * rendering, reordering and saving. Subclasses call setupEffects() from their
 * constructor, after their own fields exist.
 */
export abstract class ListStore<T extends ListItem> {
  tracker = $state(new ChangeTracker<T[]>([]));
  data = $derived.by(() => this.tracker.data);
  dataRevision = $state(0);
  valid_rules = $state(true);
  firstInvalidRule = $state(new Map<string, string>());

  open_state = $state<Record<string, boolean>>({});

  searchValue = $state("");
  normalizedSearch = $derived(this.searchValue.trim().toLowerCase());
  searchActive = $derived(Boolean(this.normalizedSearch));

  /**
   * What the search has found: item indices with the indices of their matching
   * rules, or with null for all rules. Without a result everything is visible.
   */
  found = $state.raw<Map<number, number[] | null> | null>(null);
  firstVisibleIndex = $derived(this.found ? (this.found.keys().next().value ?? -1) : 0);
  noVisibleItems = $derived(this.found?.size === 0);

  finishedCount = $state(0);
  fetchError = $state(false);
  dataLoaded = $state(false);
  ready = $derived(this.dataLoaded && !this.fetchError);
  saving = $state(false);
  protected revision?: string;

  protected versioned(path: string) {
    if (!this.revision) return path;
    return (
      path + (path.includes("?") ? "&" : "?") + "revision=" + encodeURIComponent(this.revision)
    );
  }

  isAllRendered = $derived(
    this.dataLoaded &&
      (this.data.length === 0 || this.finishedCount >= this.data.length || this.searchActive),
  );

  isEmptyData = $derived(
    this.dataLoaded && !this.fetchError && !this.searchActive && this.data.length === 0,
  );

  renderLimit = $state(1);
  renderTimeout: number | null = null;

  protected forcedItemIds = new Set<string>();
  protected keptItemIds = new Set<string>();
  protected forcedRuleIdsByItem = new Map<string, Set<string>>();
  #forcedForQuery = "";
  #dispose: (() => void) | null = null;

  abstract canSave: boolean;
  get saveLabel() {
    if (this.saving) return t("saving changes...");
    if (!this.valid_rules) return t("Invalid rules");
    return this.tracker.isDirty ? t("Save Changes") : t("No changes to save");
  }
  /** Plural noun used in load error logs. */
  protected abstract readonly itemsName: string;
  protected abstract fetchItems(): Promise<T[]>;
  protected abstract persist(items: T[]): Promise<T[]>;

  /** Called after each data revision. */
  protected onDataRevision() {}
  /** Called after loading, whether or not it succeeded. */
  protected afterLoad() {}
  /** Clears subclass timers when the store is destroyed. */
  protected disposeTimers() {}

  protected snapshotForSave(): T[] {
    return $state.snapshot(this.data) as T[];
  }

  protected setupEffects() {
    this.#dispose = $effect.root(() => {
      $effect(() => {
        if (typeof window === "undefined" || !this.tracker.isDirty) return;

        const handleBeforeUnload = (event: BeforeUnloadEvent) => {
          event.preventDefault();
        };

        window.addEventListener("beforeunload", handleBeforeUnload);
        return () => window.removeEventListener("beforeunload", handleBeforeUnload);
      });

      $effect(() => {
        this.tracker;
        this.dataRevision;
        if (typeof window === "undefined") return;
        const timer = setTimeout(() => this.checkRulesValidityState(), 10);
        return () => clearTimeout(timer);
      });

      $effect(() => {
        const query = this.normalizedSearch;
        this.dataRevision;
        this.data.length;

        if (query !== this.#forcedForQuery) {
          this.#forcedForQuery = query;
          this.forcedItemIds.clear();
          this.keptItemIds.clear();
          this.forcedRuleIdsByItem.clear();
        }

        if (!query) {
          this.found = null;
          return;
        }
        const timer = setTimeout(() => this.performSearch(), SEARCH_DEBOUNCE_MS);
        return () => clearTimeout(timer);
      });

      $effect(() => {
        if (this.searchActive) {
          this.renderLimit = this.data.length;
          if (this.renderTimeout) {
            clearTimeout(this.renderTimeout);
            this.renderTimeout = null;
          }
        } else {
          this.scheduleRenderNext();
        }
      });

      $effect(() => {
        this.data.length;
        this.scheduleRenderNext();
      });

      return () => {
        this.disposeTimers();

        if (this.renderTimeout) {
          clearTimeout(this.renderTimeout);
          this.renderTimeout = null;
        }
      };
    });
  }

  destroy() {
    if (this.#dispose) {
      this.#dispose();
      this.#dispose = null;
    }
  }

  mount = async () => {
    this.finishedCount = 0;
    this.dataLoaded = false;
    this.fetchError = false;
    try {
      const items = await this.fetchItems();
      if (!Array.isArray(items)) throw new Error("Invalid list response");
      this.tracker = new ChangeTracker(items);
      this.dataLoaded = true;
      this.dataRevision = 0;
    } catch (error) {
      this.fetchError = true;
      console.error(`Failed to load ${this.itemsName}:`, error);
    } finally {
      this.afterLoad();
    }
  };

  async saveChanges() {
    if (!this.ready || this.saving) return;
    this.checkRulesValidityState(true);
    if (!this.canSave) return;
    this.saving = true;
    overlay.show(t("saving changes..."));
    try {
      const saved = await this.persist(this.snapshotForSave());
      this.tracker.reset(saved);
      this.markDataRevision();
      toast.success(t("Saved"));
    } catch (error) {
      // fetcher reports errors. Leave local changes available on conflict.
      console.error(error);
    } finally {
      this.saving = false;
      overlay.hide();
    }
  }

  protected invalidRule(rule: T["rules"][number]) {
    return rule.enable && !isValidRule(rule);
  }

  protected findInvalidRule(item: T, _force: boolean) {
    return item.rules.find((rule) => this.invalidRule(rule))?.id;
  }

  checkRulesValidityState = (force = false) => {
    const invalid = new Map<string, string>();
    for (const item of this.data) {
      const first = this.findInvalidRule(item, force);
      if (first !== undefined) invalid.set(item.id, first);
    }
    this.firstInvalidRule = invalid;
    this.valid_rules = invalid.size === 0;
  };

  markDataRevision = () => {
    this.dataRevision += 1;
    this.onDataRevision();
  };

  /** Adding, removing or moving something makes the found indices wrong at once. */
  protected markOrderChanged() {
    this.markDataRevision();
    this.performSearch();
  }

  isVisible(index: number) {
    return !this.found || this.found.has(index);
  }

  /**
   * Lower-case texts of all rules, kept until the next edit: reading 100 000
   * rules through the state proxies for each typed letter would freeze a phone.
   */
  #ruleTexts = $derived.by(() => {
    void this.dataRevision;
    const items = this.data;
    return untrack(() =>
      items.map((item) =>
        item.rules.map(({ rule, name }) => `${rule}\n${name ?? ""}`.toLowerCase()),
      ),
    );
  });

  performSearch() {
    const query = this.normalizedSearch;
    if (!query) return;
    const found = new Map<number, number[] | null>();

    for (const [index, item] of this.data.entries()) {
      const title = `${item.name}\n${item.url ?? ""}`.toLowerCase();
      if (this.forcedItemIds.has(item.id) || title.includes(query)) {
        found.set(index, null);
        continue;
      }
      const forcedRuleIds = this.forcedRuleIdsByItem.get(item.id);
      const rules: number[] = [];
      for (const [i, text] of this.#ruleTexts[index].entries()) {
        if (text.includes(query) || forcedRuleIds?.has(item.rules[i].id)) rules.push(i);
      }
      if (rules.length || this.keptItemIds.has(item.id)) found.set(index, rules);
    }
    this.found = found;
  }

  forceVisibleGroup(groupId: string) {
    if (this.searchActive) this.forcedItemIds.add(groupId);
  }

  /**
   * Called when a name or address of the item gets focus. An edit may stop it
   * matching the query, and hiding it would cut the typing short. Rules shown
   * under it stay the same: all of them, or only the matching ones.
   */
  keepVisibleWhileEditing(itemIndex: number) {
    const item = this.data[itemIndex];
    if (!item || !this.searchActive) return;
    if (!this.found || this.found.get(itemIndex) === null) this.forcedItemIds.add(item.id);
    else this.keptItemIds.add(item.id);
  }

  forceVisibleRule(groupId: string, ruleId: string) {
    if (!this.searchActive) return;
    const forced = this.forcedRuleIdsByItem.get(groupId);
    if (forced) forced.add(ruleId);
    else this.forcedRuleIdsByItem.set(groupId, new Set([ruleId]));
  }

  changeIndex(from_index: number, to_index: number, insert: "before" | "after" = "before") {
    if (from_index === to_index && insert !== "after") return;
    if (from_index < 0 || from_index >= this.data.length) return;

    const item = this.data[from_index];
    if (!item) return;

    this.data.splice(from_index, 1);

    let target = insert === "after" ? to_index + 1 : to_index;
    if (from_index < target) target -= 1;

    target = clamp(target, 0, this.data.length);
    this.data.splice(target, 0, item);

    this.markOrderChanged();
  }

  handleItemFinished = () => {
    this.finishedCount += 1;
  };

  scheduleRenderNext() {
    if (typeof window === "undefined") return;
    if (this.renderTimeout) return;
    if (this.renderLimit >= this.data.length) return;

    this.renderTimeout = window.setTimeout(() => {
      this.renderTimeout = null;
      if (this.searchActive) {
        this.renderLimit = this.data.length;
        return;
      }
      this.renderLimit = Math.min(this.renderLimit + 2, this.data.length);
      this.scheduleRenderNext();
    }, 15);
  }
}
