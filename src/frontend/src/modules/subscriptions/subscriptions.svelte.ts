import { tick } from "svelte";

import { t } from "../../data/locale.svelte";
import { ListStore } from "../list-store.svelte";

import { type Subscription, type SubscriptionRule } from "../../types";
import { toast } from "../../utils/events";
import { fetcher } from "../../utils/fetcher";
import { randomId } from "../../utils/ids";

export const SUBSCRIPTIONS_STORE_CONTEXT = Symbol("subscriptions-store");

export function isSubscriptionUrl(value: string) {
  try {
    const url = new URL(value);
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
    const firstIds = new Map<string, string>();
    for (const { id, url } of this.data) {
      const firstId = firstIds.get(url);
      if (!isSubscriptionUrl(url)) {
        errors.set(id, "Invalid URL");
      } else if (firstId === undefined) {
        firstIds.set(url, id);
      } else {
        errors.set(firstId, "Subscription already exists");
        errors.set(id, "Subscription already exists");
      }
    }
    return errors;
  });

  override get canSave() {
    return super.canSave && !this.subscriptionUrlErrors.size;
  }

  protected readonly itemsName = "subscriptions";

  override get saveLabel() {
    const error = this.subscriptionUrlErrors.values().next().value;
    return error ? t(error) : super.saveLabel;
  }

  // Add and sync persist immediately, even when a deletion is pending.
  savedUrlInUse(url: string, exceptId?: string) {
    return this.tracker
      .originalItems(this.data)
      .some((saved) => saved.id !== exceptId && saved.url === url);
  }

  protected async fetchItems() {
    const response = await fetcher.get<{ subscriptions: Subscription[]; revision?: string }>(
      "/subscriptions",
    );
    this.revision = response.revision;
    // An older or hand-edited configuration may have spaces around an address.
    return response.subscriptions.map((item) => ({ ...item, url: item.url.trim() }));
  }

  protected async persist(subscriptions: Subscription[]) {
    const savedUrls = new Map(
      this.tracker.originalItems(this.data).map((saved) => [saved.id, saved.url]),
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
    }>(this.versioned(`/subscriptions/${id}/sync?scoped=true`), { url });
    this.revision = revision;
    return { ...updated, url: updated.url ?? url };
  }

  async syncSubscription(index: number) {
    const subscription = this.data[index];
    if (!subscription || !this.ready || this.saving) return;
    if (this.tracker.hasChangesIn(subscription.rules)) {
      toast.warning(t("Save rule changes before syncing"));
      return;
    }
    const urlError = this.subscriptionUrlErrors.get(subscription.id);
    if (urlError) {
      toast.error(t(urlError));
      return;
    }
    if (this.savedUrlInUse(subscription.url, subscription.id)) {
      toast.warning(t("Save changes before reusing this URL"));
      return;
    }

    await this.runBlocking("syncing...", "Synced", async () => {
      const { url, rules, rulesRevision, lastUpdate } = await this.requestSync(
        subscription.id,
        subscription.url,
      );
      this.tracker.acknowledgeUpdate(subscription, { url, rules, rulesRevision, lastUpdate });
    });
  }

  deleteSubscriptions(ids: string[]) {
    if (!this.ready || this.saving || !ids.length) return;
    const question =
      ids.length === 1
        ? t("Delete this subscription?")
        : `${t("Delete selected items?")} (${ids.length})`;
    if (!confirm(`${question}\n${t("Deletions take effect when you save.")}`)) return;
    this.removeItems(ids);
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

    const added = await this.runBlocking("Adding...", "Added", async () => {
      const saved = await fetcher.post<{ revision?: string; subscription?: Subscription }>(
        this.versioned("/subscriptions?scoped=true"),
        nextSubscription,
      );
      this.revision = saved.revision;
      const item = saved.subscription ?? nextSubscription;
      this.data.push(item);
      this.tracker.acknowledgeNewItem(this.data, item, "end");
      this.open_state[item.id] = true;
      this.forceVisibleGroup(item.id);
    });
    if (!added) return;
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
