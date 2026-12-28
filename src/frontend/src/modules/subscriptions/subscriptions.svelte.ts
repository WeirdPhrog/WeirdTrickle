import { tick } from "svelte";

import { t } from "../../data/locale.svelte";
import { ListStore, type VisibleItem } from "../list-store.svelte";

import { type Subscription, type SubscriptionRule } from "../../types";
import { randomId } from "../../utils/defaults";
import { overlay, toast } from "../../utils/events";
import { fetcher } from "../../utils/fetcher";

export const SUBSCRIPTIONS_STORE_CONTEXT = Symbol("subscriptions-store");

export function normalizeSubscriptionUrl(value: string) {
  return value.trim();
}

export function validateSubscriptionUrl(value: string) {
  const normalized = normalizeSubscriptionUrl(value);
  if (!normalized) return false;

  try {
    const url = new URL(normalized);
    return (url.protocol === "http:" || url.protocol === "https:") && Boolean(url.hostname);
  } catch {
    return false;
  }
}

export type SubscriptionDragData = {
  group_id: string;
  group_index: number;
  name: string;
  count: number;
};

export type SubscriptionDropSlotData = {
  group_index: number;
  insert: "before" | "after";
};

type AddSubscriptionPayload = {
  url: string;
  name: string;
  rules: SubscriptionRule[];
  interface: string;
  interval: number;
};

export class SubscriptionsStore extends ListStore<Subscription> {
  // Sync replaces the array. Only type and enabled edits mutate its rows in place.
  #invalidByRules = new WeakMap<SubscriptionRule[], string | undefined>();

  protected override findInvalidRule(item: Subscription, force: boolean) {
    const rules = item.rules;
    if (force || !this.#invalidByRules.has(rules)) {
      this.#invalidByRules.set(rules, super.findInvalidRule(item, force));
    }
    return this.#invalidByRules.get(rules);
  }

  ruleChanged(index: number) {
    const item = this.data[index];
    if (item) this.#invalidByRules.delete(item.rules);
    this.markDataRevision();
  }

  subscriptionUrlErrors = $derived.by(() => {
    const errors = new Map<string, string>();
    const idsByUrl = new Map<string, string[]>();

    for (const subscription of this.data) {
      const normalizedUrl = normalizeSubscriptionUrl(subscription.url ?? "");

      if (!validateSubscriptionUrl(normalizedUrl)) {
        errors.set(subscription.id, "Invalid URL");
        continue;
      }

      const ids = idsByUrl.get(normalizedUrl) ?? [];
      ids.push(subscription.id);
      idsByUrl.set(normalizedUrl, ids);
    }

    for (const ids of idsByUrl.values()) {
      if (ids.length <= 1) continue;
      for (const id of ids) {
        errors.set(id, "Subscription already exists");
      }
    }

    return errors;
  });
  valid_subscription_urls = $derived(this.subscriptionUrlErrors.size === 0);
  canSave = $derived(
    this.ready &&
      !this.saving &&
      this.tracker.isDirty &&
      this.valid_rules &&
      this.valid_subscription_urls,
  );

  protected readonly itemsName = "subscriptions";

  override get saveLabel() {
    const error = this.subscriptionUrlErrors.values().next().value;
    return error ? t(error) : super.saveLabel;
  }

  // Add and sync persist immediately, even when a deletion is pending.
  savedUrlInUse(url: string, exceptId?: string) {
    return this.tracker
      .originalItems(this.data)
      .some((saved) => saved.id !== exceptId && normalizeSubscriptionUrl(saved.url) === url);
  }

  constructor() {
    super();
    this.setupEffects();
  }

  protected async fetchItems() {
    const response = await fetcher.get<{ subscriptions: Subscription[]; revision?: string }>(
      "/subscriptions",
    );
    this.revision = response.revision;
    return response.subscriptions;
  }

  protected snapshotForSave() {
    return $state.snapshot(this.data).map((subscription) => ({
      ...subscription,
      url: normalizeSubscriptionUrl(subscription.url),
    }));
  }

  protected async persist(subscriptions: Subscription[]) {
    const savedUrls = new Map(
      this.tracker
        .originalItems(this.data)
        .map((saved) => [saved.id, normalizeSubscriptionUrl(saved.url)]),
    );
    const replaced = new Set(
      subscriptions
        .filter(({ id, url }) => savedUrls.has(id) && savedUrls.get(id) !== url)
        .map(({ id }) => id),
    );
    const payload = subscriptions.map(({ rules, lastUpdate, ...fields }, i) =>
      this.tracker.hasChangesIn(this.data[i].rules) ? { ...fields, rules } : fields,
    );
    const saved = await fetcher.put<{
      revision?: string;
      updated?: Record<number, Subscription>;
    }>(this.versioned("/subscriptions"), { subscriptions: payload });
    this.revision = saved.revision;
    const items = subscriptions.map((sub, i) => saved.updated?.[i] ?? sub);
    for (const [i, item] of items.entries()) {
      if (!replaced.has(item.id)) continue;
      try {
        items[i] = { ...item, ...(await this.requestSync(item.id, item.url)) };
      } catch (error) {
        // The list is saved and fetcher has reported the error. The backend
        // retries the new URL and keeps the previous rules until it answers.
        console.error(error);
        items[i] = { ...item, lastUpdate: 0 };
      }
    }
    return items;
  }

  private async requestSync(id: string, url: string) {
    const { revision, ...updated } = await fetcher.post<{
      rules: SubscriptionRule[];
      revision?: string;
      rulesRevision?: string;
      lastUpdate: number;
      url?: string;
    }>(this.actionURL(`/subscriptions/${id}/sync`), { url });
    this.revision = revision;
    return { ...updated, url: updated.url ?? url };
  }

  private actionURL(path: string) {
    const url = this.versioned(path);
    return this.revision && this.data.every((sub) => sub.rulesRevision !== undefined)
      ? url + "&scoped=true"
      : url;
  }

  performSearch() {
    const query = this.normalizedSearch;
    this.resetForcedVisibility(query);

    if (!query) {
      this.showAllItems();
      this.searchPending = false;
      return;
    }

    const subscriptions = this.data;
    const nextVisible: VisibleItem[] = [];

    for (let i = 0; i < subscriptions.length; i++) {
      const subscription = subscriptions[i];
      const isForcedSubscription = this.forcedItemIds.has(subscription.id);

      const nameMatches = (subscription.name || "").toLowerCase().includes(query);
      const urlMatches = (subscription.url || "").toLowerCase().includes(query);

      if (isForcedSubscription || nameMatches || urlMatches) {
        nextVisible.push({ group_index: i, ruleIndices: null });
        continue;
      }

      const matchedRuleIndices: number[] = [];
      const forcedRules = this.forcedRuleIdsByItem.get(subscription.id);
      const rules = subscription.rules;

      for (let ruleIndex = 0; ruleIndex < rules.length; ruleIndex++) {
        const rule = rules[ruleIndex];
        const isForcedRule = forcedRules?.has(rule.id);
        const patternMatches = (rule.rule || "").toLowerCase().includes(query);
        if (isForcedRule || patternMatches) {
          matchedRuleIndices.push(ruleIndex);
        }
      }

      if (matchedRuleIndices.length > 0 || this.keptItemIds.has(subscription.id)) {
        nextVisible.push({ group_index: i, ruleIndices: matchedRuleIndices });
      }
    }

    this.visibleItems = nextVisible;
    this.searchPending = false;
  }

  normalizeSubscriptionUrl(index: number) {
    const subscription = this.data[index];
    if (!subscription) return;

    const normalizedUrl = normalizeSubscriptionUrl(subscription.url);
    if (subscription.url === normalizedUrl) return;

    subscription.url = normalizedUrl;
    this.markDataRevision();
  }

  async syncSubscription(index: number) {
    const subscription = this.data[index];
    if (!subscription) return;

    if (!this.ready || this.saving) return;
    if (this.tracker.hasChangesIn(subscription.rules)) {
      toast.warning(t("Save rule changes before syncing"));
      return;
    }
    this.normalizeSubscriptionUrl(index);
    const normalizedUrl = normalizeSubscriptionUrl(subscription.url);
    const urlError = this.subscriptionUrlErrors.get(subscription.id);
    if (urlError) {
      toast.error(t(urlError));
      return;
    }
    if (this.savedUrlInUse(normalizedUrl, subscription.id)) {
      toast.warning(t("Save changes before reusing this URL"));
      return;
    }

    this.saving = true;
    overlay.show(t("syncing..."));
    try {
      const { url, rules, rulesRevision, lastUpdate } = await this.requestSync(
        subscription.id,
        normalizedUrl,
      );
      this.tracker.acknowledgeUpdate(subscription, { url, rules, rulesRevision, lastUpdate });

      this.markDataRevision();
      toast.success(t("Synced"));
    } catch (error) {
      console.error(error);
    } finally {
      this.saving = false;
      overlay.hide();
    }
  }

  deleteSubscriptions(ids: string[]) {
    if (!this.ready || this.saving || !ids.length) return;
    const question =
      ids.length === 1
        ? t("Delete this subscription?")
        : `${t("Delete selected items?")} (${ids.length})`;
    if (!confirm(`${question}\n${t("Deletions take effect when you save.")}`)) return;

    const remove = new Set(ids);
    for (let i = this.data.length - 1; i >= 0; i--) {
      const { id } = this.data[i];
      if (!remove.has(id)) continue;
      this.data.splice(i, 1);
      delete this.open_state[id];
      this.removeForcedGroup(id);
    }
    this.markDataRevision();
  }

  async addSubscription(payload: AddSubscriptionPayload) {
    if (!this.ready || this.saving) return;
    const nextSubscription: Subscription = {
      id: randomId(),
      name: payload.name,
      url: payload.url,
      rules: payload.rules,
      enable: true,
      interface: payload.interface || "",
      lastUpdate: Math.floor(Date.now() / 1000),
      interval: payload.interval,
    };

    this.saving = true;
    overlay.show(t("Adding..."));
    try {
      const saved = await fetcher.post<{ revision?: string; subscription?: Subscription }>(
        this.actionURL("/subscriptions"),
        nextSubscription,
      );
      this.revision = saved.revision;
      const item = saved.subscription ?? nextSubscription;
      this.data.push(item);
      this.tracker.acknowledgeNewItem(this.data, item, "end");
      this.open_state[item.id] = true;
      this.renderLimit = this.data.length;
      if (this.searchActive) {
        this.forceVisibleGroup(item.id);
        this.performSearch();
      }
      this.markDataRevision();
      toast.success(t("Added"));
    } catch (error) {
      console.error(error);
      return;
    } finally {
      this.saving = false;
      overlay.hide();
    }
    await tick();
    const header = document.querySelector<HTMLElement>(
      ".subscription-wrapper:last-child .subscription-header",
    );
    header?.scrollIntoView({
      block: "nearest",
      behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth",
    });
  }

  handleSubscriptionSlotDrop = (source: SubscriptionDragData, target: SubscriptionDropSlotData) => {
    const { group_index: from_index } = source;
    const { group_index: to_index, insert } = target;
    this.changeIndex(from_index, to_index, insert);
  };
}
