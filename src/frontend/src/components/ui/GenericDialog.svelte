<script lang="ts">
  import { Dialog } from "bits-ui";
  import type { Snippet } from "svelte";

  import { t } from "../../data/locale.svelte";

  import { Add } from "./icons";

  type Props = {
    open: boolean;
    title: string;
    maxWidth: number;
    onclose: () => void;
    onsubmit?: () => void;
    children: Snippet;
    actions?: Snippet;
  };

  let { open, title, maxWidth, onclose, onsubmit, children, actions }: Props = $props();

  let modal: HTMLDivElement;
</script>

<Dialog.Root {open} onOpenChange={(value) => !value && onclose()}>
  <Dialog.Overlay />
  <Dialog.Content
    onOpenAutoFocus={(e) => {
      const field =
        modal?.querySelector<HTMLElement>("[autofocus]:enabled") ??
        modal?.querySelector<HTMLElement>(
          "input:enabled:not([type=hidden]), textarea:enabled, select:enabled",
        );
      if (field) {
        e.preventDefault();
        field.focus();
      }
    }}
    style={`--generic-dialog-max-width: ${maxWidth}px`}
  >
    {#snippet child({ props })}
      <div {...props} bind:this={modal}>
        <Dialog.Title>{title}</Dialog.Title>
        <Dialog.Close class="close" aria-label={t("Close")}>
          <Add size={22} style="transform:rotate(45deg)" />
        </Dialog.Close>
        <form
          novalidate
          onsubmit={(event) => {
            event.preventDefault();
            onsubmit?.();
          }}
        >
          <div class="body">
            {@render children()}
          </div>

          <div class="actions">
            {@render actions?.()}
          </div>
        </form>
      </div>
    {/snippet}
  </Dialog.Content>
</Dialog.Root>

<style>
  .actions {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
    margin-top: 0.5rem;
  }

  .body {
    width: 100%;
    margin-top: 1rem;
  }

  :global([data-dialog-overlay]) {
    position: fixed;
    top: 0;
    left: 0;
    width: 100vw;
    height: 100vh;
    display: flex;
    justify-content: center;
    align-items: center;
    background-color: rgba(0, 0, 0, 0.7);
    opacity: 0;
    transition: opacity 120ms ease;
    z-index: 15;
  }

  :global([data-dialog-overlay][data-state="open"]) {
    opacity: 1;
  }

  :global([data-dialog-content]) {
    position: fixed;
    left: 50%;
    top: 50%;
    transform: translate(-50%, -50%) scale(0.985);
    opacity: 0;
    width: 100%;
    max-width: min(var(--generic-dialog-max-width, 300px), calc(100vw - 5rem));
    background-color: var(--bg-dark);
    border-radius: 0.5rem;
    border: 1px solid var(--bg-light-extra);
    padding: 1rem;
    transition:
      opacity 120ms ease,
      transform 120ms ease;
    z-index: 16;
  }

  :global([data-dialog-content][data-state="open"]) {
    opacity: 1;
    transform: translate(-50%, -50%) scale(1);
  }

  :global([data-dialog-content][data-state="closed"]) {
    pointer-events: none;
  }

  :global([data-dialog-title]) {
    font-size: 1.3rem;
    font-weight: 600;
    font-family: var(--font);
    text-align: left;
    border-bottom: 1px solid var(--bg-light-extra);
    padding-bottom: 0.5rem;
    padding-right: 32px;
  }

  :global(button[data-dialog-close].close) {
    position: absolute;
    right: 0.5rem;
    top: 0.5rem;
    color: var(--text-2);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: 0.4rem;
    border-radius: 0.5rem;
    border: 1px solid transparent;
    background-color: transparent;
    cursor: pointer;
  }
  :global(button[data-dialog-close].close:hover) {
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.18);
    background: var(--bg-light-extra);
    opacity: 1;
  }
</style>
