import { untrack } from "svelte";

import { t } from "../data/locale.svelte";
import { ChangeTracker } from "../utils/change-tracker.svelte";

import { overlay, toast } from "../utils/events";
import { isValidRule } from "../utils/rule-validators";

const SEARCH_DEBOUNCE_MS = 150 as const;

export const clamp = (value: number, min: number, max: number) =>
  Math.max(min, Math.min(max, value));

export type DragData = { index: number };
export type DropSlotData = { index: number; insert: "before" | "after" };

export type ListItem = {
  id: string;
  name: string;
  interface: string;
  enable: boolean;
  url?: string;
  rules: { id: string; enable: boolean; type: string; rule: string; name?: string }[];
};

/**
 * Shared state and lifecycle of the groups and subscriptions pages: loading,
 * change tracking, debounced search with forced visibility, progressive
 * rendering, selection, reordering, deletion and saving. Create it while a
 * component initializes: its effects belong to that component.
 */
export abstract class ListStore<T extends ListItem> {
  tracker = $state(new ChangeTracker<T>([]));
  data = $derived.by(() => this.tracker.data);
  firstInvalidRule = $state.raw(new Map<string, string>());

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
  /** The query has changed since the last search, which waits for the end of typing. */
  #searchPending = false;

  selectedIds = $state.raw(new Set<string>());
  selectedItems = $derived(this.data.filter((item) => this.selectedIds.has(item.id)));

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

  /** Items to render. Grows step by step, or a long list would block the page. */
  renderLimit = $state(1);
  isAllRendered = $derived(
    this.dataLoaded && (this.searchActive || this.renderLimit >= this.data.length),
  );

  isEmptyData = $derived(
    this.dataLoaded && !this.fetchError && !this.searchActive && this.data.length === 0,
  );

  protected forcedItemIds = new Set<string>();
  protected keptItemIds = new Set<string>();
  protected forcedRuleIdsByItem = new Map<string, Set<string>>();

  get canSave() {
    return this.ready && !this.saving && this.tracker.isDirty && !this.firstInvalidRule.size;
  }
  get saveLabel() {
    if (this.saving) return t("saving changes...");
    if (this.firstInvalidRule.size) return t("Invalid rules");
    return this.tracker.isDirty ? t("Save Changes") : t("No changes to save");
  }
  /** Plural noun used in load error logs. */
  protected abstract readonly itemsName: string;
  /** Asks to confirm the deletion of a single item. */
  protected abstract readonly deleteQuestion: string;
  protected abstract fetchItems(): Promise<T[]>;
  protected abstract persist(items: T[]): Promise<T[]>;

  protected snapshotForSave(): T[] {
    return $state.snapshot(this.data) as T[];
  }

  constructor() {
    $effect(() => {
      if (!this.tracker.isDirty) return;
      const warn = (event: BeforeUnloadEvent) => event.preventDefault();
      window.addEventListener("beforeunload", warn);
      return () => window.removeEventListener("beforeunload", warn);
    });

    $effect(() => {
      void this.tracker.rulesVersion;
      const timer = setTimeout(() => this.checkRulesValidityState(), 10);
      return () => clearTimeout(timer);
    });

    $effect(() => {
      const query = this.normalizedSearch;
      this.forcedItemIds.clear();
      this.keptItemIds.clear();
      this.forcedRuleIdsByItem.clear();
      this.#searchPending = Boolean(query);
      if (!query) {
        this.found = null;
        return;
      }
      const timer = setTimeout(() => this.#finishSearch(), SEARCH_DEBOUNCE_MS);
      return () => clearTimeout(timer);
    });

    $effect(() => {
      if (!this.dataLoaded) return;
      const limit = this.renderLimit;
      if (this.isAllRendered) {
        this.renderLimit = Infinity; // Later additions appear at once.
        return;
      }
      const timer = setTimeout(() => (this.renderLimit = limit + 2), 15);
      return () => clearTimeout(timer);
    });
  }

  mount = async () => {
    this.dataLoaded = false;
    this.fetchError = false;
    try {
      const items = await this.fetchItems();
      if (!Array.isArray(items)) throw new Error("Invalid list response");
      this.tracker = new ChangeTracker(items);
      this.dataLoaded = true;
    } catch (error) {
      this.fetchError = true;
      console.error(`Failed to load ${this.itemsName}:`, error);
    }
  };

  async saveChanges() {
    if (!this.ready || this.saving) return;
    this.checkRulesValidityState(true);
    if (!this.canSave) return;
    await this.runBlocking("saving changes...", "Saved", async () => {
      const saved = await this.persist(this.snapshotForSave());
      this.tracker = new ChangeTracker(saved);
    });
  }

  /**
   * Blocks the page during a request that changes the list. If it fails, fetcher
   * has reported the error and local changes stay available, also on conflict.
   */
  protected async runBlocking(progress: string, done: string, action: () => Promise<void>) {
    this.saving = true;
    overlay.show(t(progress));
    try {
      await action();
      this.performSearch();
      toast.success(t(done));
      return true;
    } catch (error) {
      console.error(error);
      return false;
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
  };

  isVisible(index: number) {
    return !this.found || this.found.has(index);
  }

  /**
   * Lower-case texts of all rules, kept until one is edited: reading 100 000
   * rules through the state proxies for each typed letter would freeze a phone.
   */
  #ruleTexts = $derived.by(() => {
    void this.tracker.rulesVersion;
    const items = this.data;
    return untrack(() =>
      items.map((item) =>
        item.rules.map(({ rule, name }) => `${rule}\n${name ?? ""}`.toLowerCase()),
      ),
    );
  });

  /** Call it at once after adding, removing or moving something: the indices change. */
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
    this.#searchPending = false;
  }

  #finishSearch() {
    if (this.#searchPending) this.performSearch();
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

  /** The slots on both sides of an item do not move it. */
  canDropItem = (source: DragData, slot: DropSlotData) => {
    const index = slot.index + (slot.insert === "after" ? 1 : 0);
    return source.index !== index && source.index + 1 !== index;
  };

  dropItem = (source: DragData, slot: DropSlotData) =>
    this.changeIndex(source.index, slot.index, slot.insert);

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

    this.performSearch();
  }

  toggleSelection(id: string) {
    const ids = new Set(this.selectedIds);
    if (!ids.delete(id)) ids.add(id);
    this.selectedIds = ids;
  }

  clearSelection() {
    this.selectedIds = new Set();
  }

  /** Selects all items, or those that the current search shows. */
  selectVisible() {
    this.#finishSearch();
    const visible = this.data.filter((_, i) => this.isVisible(i));
    this.selectedIds = new Set(visible.map((item) => item.id));
  }

  updateSelected(update: { interface: string } | { enable: boolean }) {
    for (const item of this.selectedItems) Object.assign(item, update);
  }

  /** Removes all of them in one step: each change of the order searches again. */
  deleteItems(ids: string[]) {
    if (this.saving || !ids.length) return;
    const question =
      ids.length === 1 ? t(this.deleteQuestion) : `${t("Delete selected items?")} (${ids.length})`;
    if (!confirm(`${question}\n${t("Deletions take effect when you save.")}`)) return;

    const remove = new Set(ids);
    for (let i = this.data.length - 1; i >= 0; i--) {
      const { id } = this.data[i];
      if (!remove.has(id)) continue;
      this.data.splice(i, 1);
      delete this.open_state[id];
    }
    this.selectedIds = new Set([...this.selectedIds].filter((id) => !remove.has(id)));
    this.performSearch();
  }
}
