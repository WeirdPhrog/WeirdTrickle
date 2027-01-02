<script lang="ts">
  import { onDestroy } from "svelte";

  import Button from "../../../components/ui/Button.svelte";
  import GenericDialog from "../../../components/ui/GenericDialog.svelte";
  import Select from "../../../components/ui/Select.svelte";
  import { interfaceOptions, interfaces } from "../../../data/interfaces.svelte";
  import { t } from "../../../data/locale.svelte";
  import IntervalSelect from "../components/IntervalSelect.svelte";
  import { isSubscriptionUrl, type AddSubscriptionPayload } from "../subscriptions.svelte";

  import { Info, Link, LoaderCircle, Network, Refresh, Type } from "../../../components/ui/icons";
  import type { SubscriptionRule } from "../../../types";
  import { fetcher } from "../../../utils/fetcher";

  type Props = {
    open: boolean;
    existingUrls: string[];
    savedUrlInUse: (url: string) => boolean;
    onclose: () => void;
    onadd: (subscription: AddSubscriptionPayload) => void;
  };

  let { open, existingUrls, savedUrlInUse, onclose, onadd }: Props = $props();

  let step = $state(1);
  let typedUrl = $state("");
  let url = $derived(typedUrl.trim());
  let name = $state("");
  let selectedInterface = $state("");
  let selectedInterval = $state(86400);
  let rules = $state<SubscriptionRule[]>([]);
  let isLoading = $state(false);
  let fetchFailed = $state(false);
  let pendingRequest: AbortController | null = null;
  onDestroy(() => pendingRequest?.abort());

  let typeBreakdown = $derived.by(() => {
    const counts: Record<string, number> = {};
    rules.forEach((r) => {
      counts[r.type] = (counts[r.type] || 0) + 1;
    });
    return Object.entries(counts)
      .map(([type, count]) => `${count} ${t(type)}`)
      .join(", ");
  });

  function reset() {
    pendingRequest?.abort();
    pendingRequest = null;
    step = 1;
    typedUrl = "";
    name = "";
    selectedInterval = 86400;
    rules = [];
    isLoading = false;
    fetchFailed = false;
  }

  function handleClose() {
    reset();
    onclose();
  }

  let isDuplicate = $derived(existingUrls.includes(url));
  let pendingRemoval = $derived(open && !!url && !isDuplicate && savedUrlInUse(url));
  let isValidUrl = $derived(isSubscriptionUrl(url) && !isDuplicate && !pendingRemoval);

  let displayedError = $derived(
    isDuplicate
      ? t("Subscription already exists")
      : pendingRemoval
        ? t("Save changes before reusing this URL")
        : t("Failed to fetch rules"),
  );

  // The form calls these two only while its button is enabled, also for the Enter key.
  async function fetchRules() {
    isLoading = true;
    const request = new AbortController();
    pendingRequest = request;
    fetchFailed = false;
    try {
      const res = await fetcher.get<{ rules: SubscriptionRule[] }>(
        `/subscriptions/rules?url=${encodeURIComponent(url)}`,
        request.signal,
      );
      if (pendingRequest !== request) return;
      rules = res.rules;
      step = 2;
      selectedInterface = interfaces.list[0]?.id ?? "";
    } catch (e) {
      if (pendingRequest !== request || request.signal.aborted) return;
      console.error(e);
      fetchFailed = true;
    } finally {
      if (pendingRequest === request) {
        pendingRequest = null;
        isLoading = false;
      }
    }
  }

  function add() {
    onadd({
      url,
      name,
      rules,
      interface: selectedInterface,
      interval: selectedInterval,
    });
    handleClose();
  }
</script>

<GenericDialog
  {open}
  title={step === 1 ? t("Add Subscription") : t("Confirm Subscription")}
  maxWidth={400}
  onclose={handleClose}
  onsubmit={step === 1 ? fetchRules : add}
>
  <div class="subscription-dialog-content">
    {#if step === 1}
      <div class="field">
        <label for="sub-url">{t("URL")}</label>
        <div class="subscription-input-wrapper">
          <span class="icon"><Link size={18} /></span>
          <!-- svelte-ignore a11y_autofocus -->
          <input
            id="sub-url"
            type="url"
            inputmode="url"
            autocapitalize="none"
            autocorrect="off"
            spellcheck="false"
            bind:value={typedUrl}
            readonly={isLoading}
            placeholder="https://example.com/list.txt"
            class:invalid={url !== "" && !isValidUrl}
            oninput={() => (fetchFailed = false)}
            autofocus
          />
        </div>
      </div>
    {:else}
      <div class="subscription-preview">
        <div class="rules-count-row">
          <span class="total">{t("Found rules")}: {rules.length}</span>
          {#if typeBreakdown}
            <span class="breakdown">({typeBreakdown})</span>
          {/if}
        </div>

        <div class="field">
          <label for="sub-name">{t("Name")}</label>
          <div class="subscription-input-wrapper">
            <span class="icon"><Type size={18} /></span>
            <!-- svelte-ignore a11y_autofocus -->
            <input
              id="sub-name"
              type="text"
              bind:value={name}
              placeholder={t("Subscription Name")}
              autofocus
            />
          </div>
        </div>

        <div class="field-row">
          <div class="field">
            <label for="sub-interval">{t("Update every")}</label>
            <div class="subscription-input-wrapper">
              <span class="icon"><Refresh size={18} /></span>
              <IntervalSelect
                id="sub-interval"
                bind:interval={selectedInterval}
                class="interval-select"
              />
            </div>
          </div>

          <div class="field">
            <label for="sub-interface">{t("Interface")}</label>
            <div class="subscription-input-wrapper">
              <span class="icon"><Network size={18} /></span>
              <Select
                id="sub-interface"
                options={interfaceOptions(false)}
                bind:selected={selectedInterface}
                class="interface-select"
              />
            </div>
          </div>
        </div>
      </div>
    {/if}
  </div>

  {#snippet actions()}
    <div class="subscription-dialog-actions">
      <div class="helper-text" class:visible={isDuplicate || pendingRemoval || fetchFailed}>
        <Info size={16} /><span> {displayedError}</span>
      </div>
      <div class="button-container">
        {#if step === 1}
          <Button
            class={fetchFailed ? "fail" : ""}
            type="submit"
            disabled={!isValidUrl || isLoading}
            style="width: 100%"
          >
            <div class="button-content">
              {#if isLoading}
                <LoaderCircle class="spin" size={18} />
              {/if}
              <span>{t("Next")}</span>
            </div>
          </Button>
        {:else}
          <Button type="submit" disabled={!rules.length} style="width: 100%">
            {t("Add")}</Button
          >
        {/if}
      </div>
    </div>
  {/snippet}
</GenericDialog>

<style>
  .subscription-dialog-content {
    display: flex;
    flex-direction: column;
    gap: 1.5rem;
    padding: 1rem 0;
  }

  .field {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }

  .field-row {
    display: flex;
    gap: 1rem;
    align-items: flex-start;
  }

  .field-row .field {
    flex: 1 1 0;
  }

  @media (max-width: 700px) {
    .field-row {
      flex-direction: column;
    }
  }

  :global(.interface-select),
  :global(.interval-select) {
    width: 100%;
  }

  :global(.interface-select .selected),
  :global(.interval-select .selected) {
    justify-content: space-between;
    width: 100%;
  }

  label {
    color: var(--text-2);
    font-size: 0.9rem;
  }

  .subscription-input-wrapper {
    position: relative;
    display: flex;
    align-items: center;
  }

  .icon {
    position: absolute;
    left: 0.75rem;
    color: var(--text-2);
    display: flex;
    align-items: center;
    pointer-events: none;
  }

  input,
  :global(.interface-select [data-select-trigger]),
  :global(.interval-select [data-select-trigger]) {
    background-color: var(--bg-dark-extra) !important;
    border: 1px solid var(--bg-light-extra) !important;
    color: var(--text) !important;
    padding: 0.75rem !important;
    padding-left: 2.3rem !important;
    padding-right: 0.5rem !important;
    border-radius: 0.5rem !important;
    font-size: 1rem !important;
    font-family: var(--font) !important;
    outline: none !important;
    transition: border-color 0.2s !important;
    width: 100% !important;
    box-sizing: border-box !important;
  }

  :global(.interface-select [data-select-trigger]),
  :global(.interval-select [data-select-trigger]) {
    display: flex;
    align-items: center;
    justify-content: flex-start;
    height: auto !important;
    min-height: 2.85rem;
  }

  input:focus,
  :global(.interface-select [data-select-trigger]:focus) {
    border-color: var(--accent) !important;
  }

  input.invalid {
    border-color: var(--red) !important;
  }

  /* Hack for autofill color */
  input:-webkit-autofill,
  input:-webkit-autofill:hover,
  input:-webkit-autofill:focus,
  input:-webkit-autofill:active {
    -webkit-box-shadow: 0 0 0 30px var(--bg-dark-extra) inset !important;
    -webkit-text-fill-color: var(--text) !important;
  }

  .subscription-dialog-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    width: 100%;
    margin-top: 1rem;
  }

  .helper-text {
    flex: 1;
    color: var(--red);
    font-size: 0.8rem;
    font-style: italic;
    display: flex;
    align-items: center;
    gap: 0.35rem;
    opacity: 0;
    visibility: hidden;
    transition:
      opacity 0.3s ease-in-out,
      visibility 0.3s;
  }

  .helper-text.visible {
    opacity: 1;
    visibility: visible;
  }

  .button-container {
    width: 33.33%;
  }

  .button-content {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.5rem;
  }

  .subscription-preview {
    display: flex;
    flex-direction: column;
    gap: 1.2rem;
    color: var(--text);
  }

  .rules-count-row {
    display: flex;
    align-items: baseline;
    gap: 0.5rem;
    margin-bottom: -0.2rem;
  }

  .total {
    font-weight: 600;
  }

  .breakdown {
    font-size: 0.8rem;
    color: var(--text-2);
    font-style: italic;
  }

  :global(.spin) {
    animation: spin 1s linear infinite;
  }

  @keyframes spin {
    from {
      transform: rotate(0deg);
    }
    to {
      transform: rotate(360deg);
    }
  }
</style>
