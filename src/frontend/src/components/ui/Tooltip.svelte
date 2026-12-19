<script lang="ts">
  import { type Snippet } from "svelte";

  import { hide, show, update } from "../../lib/tooltip/tooltip.svelte";

  let { value, children }: { value: string; children: Snippet } = $props();
  let triggerEl: HTMLElement;

  function tooltipAnchor(node: HTMLElement, _value: string) {
    return { update: (text: string) => update(node, text), destroy: () => hide(node) };
  }
</script>

<!-- svelte-ignore a11y_no_static_element_interactions -->
<div
  data-value={value}
  bind:this={triggerEl}
  use:tooltipAnchor={value}
  style:display="inline-flex"
  onpointerenter={(event) => {
    if (event.pointerType !== "touch") show(triggerEl, value);
  }}
  onpointerleave={() => hide(triggerEl)}
  onfocusin={(event) => {
    if (event.target instanceof HTMLElement && event.target.matches(":focus-visible")) {
      show(triggerEl, value);
    }
  }}
  onfocusout={() => hide(triggerEl)}
>
  {@render children()}
</div>
