<script lang="ts">
  import Tooltip from "./Tooltip.svelte";

  import { TriangleAlert } from "./icons";

  let { label, onclick }: { label: string; onclick: () => void } = $props();
</script>

<Tooltip value={label}>
  <button type="button" class="rule-issue" aria-label={label} {onclick}>
    <TriangleAlert size={18} />
  </button>
</Tooltip>

<style>
  .rule-issue {
    display: inline-flex;
    padding: 0.4rem;
    color: var(--red);
    background: transparent;
    border: 0;
    cursor: pointer;
  }
</style>
