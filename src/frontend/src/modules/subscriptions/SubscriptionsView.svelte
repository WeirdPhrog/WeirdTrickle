<script lang="ts">
  import { onMount, setContext } from "svelte";

  import BulkActions from "../../components/bulk/BulkActions.svelte";
  import PageControls from "../../components/layout/PageControls.svelte";
  import Placeholder from "../../components/ui/Placeholder.svelte";
  import { t } from "../../data/locale.svelte";
  import CardList from "../CardList.svelte";
  import SubscriptionFetchSettings from "./components/SubscriptionFetchSettings.svelte";
  import SubscriptionPanel from "./components/SubscriptionPanel.svelte";
  import AddSubscriptionDialog from "./dialogs/AddSubscriptionDialog.svelte";
  import { SUBSCRIPTIONS_STORE_CONTEXT, SubscriptionsStore } from "./subscriptions.svelte";

  import type { SubscriptionRule } from "../../types";

  type AddSubscriptionEvent = {
    url: string;
    name: string;
    rules: SubscriptionRule[];
    interface: string;
    interval: number;
  };

  const store = new SubscriptionsStore();
  setContext(SUBSCRIPTIONS_STORE_CONTEXT, store);

  let addSubscriptionModal = $state(false);

  async function handleAdd(event: CustomEvent<AddSubscriptionEvent>) {
    await store.addSubscription(event.detail);
  }

  onMount(() => {
    void store.mount();
  });
</script>

<div class="subscriptions-page">
  {#if store.ready}
    <PageControls
      actionsClass="subscription-controls-actions"
      controlsClass="subscription-controls"
      addLabel={t("Add Subscription")}
      canSave={store.canSave}
      onAdd={() => (addSubscriptionModal = true)}
      onSave={() => store.saveChanges()}
      saveButtonId="save-subscriptions"
      saveLabel={store.saveLabel}
      bind:searchValue={store.searchValue}
      searchPlaceholder={t("Search subscriptions and rules...")}
    />
  {/if}

  <SubscriptionFetchSettings />

  {#if store.fetchError}
    <Placeholder variant="error" minHeight="auto" subtitle={t("Check connection or try again")}>
      {t("Failed to load subscriptions")}
    </Placeholder>
    <button class="retry-load" onclick={store.mount}>{t("Retry")}</button>
  {:else if !store.isAllRendered}
    <Placeholder variant="loading" minHeight="auto">
      {t("Loading subscriptions...")}
    </Placeholder>
  {:else if store.noVisibleItems}
    <Placeholder variant="empty" minHeight="auto">
      {t("No matches found")}
    </Placeholder>
  {:else if store.isEmptyData}
    <Placeholder
      variant="empty"
      minHeight="auto"
      subtitle={t("Add a new subscription to get started")}
    >
      {t("No subscriptions yet")}
    </Placeholder>
  {/if}

  <CardList {store} kind="subscription">
    {#snippet card(index)}
      <SubscriptionPanel subscription_index={index} />
    {/snippet}
  </CardList>
</div>

<AddSubscriptionDialog
  open={addSubscriptionModal}
  existingUrls={store.data.map((subscription) => subscription.url)}
  savedUrlInUse={(url) => store.savedUrlInUse(url)}
  on:close={() => (addSubscriptionModal = false)}
  on:add={handleAdd}
/>

{#if store.selectedItems.length}
  <BulkActions {store} />
{/if}
