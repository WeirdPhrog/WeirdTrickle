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
    const payload = subscriptions.map(({ rules, lastUpdate, ...fields }, i) =>
      this.tracker.hasChangesIn(this.data[i].rules) ? { ...fields, rules } : fields,
    );
    const saved = await fetcher.put<{
      revision?: string;
      updated?: Record<number, Subscription>;
    }>(this.versioned("/subscriptions"), { subscriptions: payload });
    this.revision = saved.revision;
    return subscriptions.map((sub, i) => saved.updated?.[i] ?? sub);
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

      if (matchedRuleIndices.length > 0) {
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

    this.saving = true;
    overlay.show(t("syncing..."));
    try {
      const updated = await fetcher.post<{
        rules: SubscriptionRule[];
        revision?: string;
        rulesRevision?: string;
        lastUpdate: number;
        url?: string;
      }>(this.actionURL(`/subscriptions/${subscription.id}/sync`), { url: normalizedUrl });
      this.revision = updated.revision;

      this.tracker.acknowledgeUpdate(subscription, {
        url: updated.url ?? normalizedUrl,
        rules: updated.rules,
        rulesRevision: updated.rulesRevision,
        lastUpdate: updated.lastUpdate,
      });

      this.markDataRevision();
      toast.success(t("Synced"));
    } catch (error) {
      console.error(error);
    } finally {
      this.saving = false;
      overlay.hide();
    }
  }

  async deleteSubscription(index: number, confirmed = false) {
    if (!this.ready || this.saving) return;
    if (!confirmed && !confirm(t("Delete this subscription?"))) return;

    const removed = this.data[index];
    if (!removed) return;

    this.saving = true;
    overlay.show(t("deleting subscription..."));
    try {
      const saved = await fetcher.delete<{ revision?: string }>(
        this.actionURL(`/subscriptions/${removed.id}`),
      );
      this.revision = saved.revision;
      this.data.splice(index, 1);
      this.tracker.acknowledgeDelete(this.data, removed.id);
      delete this.open_state[removed.id];
      this.removeForcedGroup(removed.id);
      this.markDataRevision();
      toast.success(t("Deleted"));
    } catch (error) {
      console.error(error);
    } finally {
      this.saving = false;
      overlay.hide();
    }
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
      if (this.searchActive) {
        this.forceVisibleGroup(item.id);
      }
      this.markDataRevision();
      toast.success(t("Added"));
    } catch (error) {
      console.error(error);
    } finally {
      this.saving = false;
      overlay.hide();
    }
  }

  handleSubscriptionSlotDrop = (source: SubscriptionDragData, target: SubscriptionDropSlotData) => {
    const { group_index: from_index } = source;
    const { group_index: to_index, insert } = target;
    this.changeIndex(from_index, to_index, insert);
  };
}
