<script lang="ts" generics="T extends ListItem">
  import type { Snippet } from "svelte";

  import SelectionFrame from "../components/bulk/SelectionFrame.svelte";
  import type { DropSlotData, ListItem, ListStore } from "./list-store.svelte";

  import { droppable } from "../lib/dnd";

  type Props = {
    store: ListStore<T>;
    /** Prefix of the class names and the scope of dragging. */
    kind: "group" | "subscription";
    card: Snippet<[index: number]>;
  };

  let { store, kind, card }: Props = $props();
</script>

{#snippet dropSlot(slot: DropSlotData)}
  <div
    class={["drop-slot", slot.insert]}
    aria-hidden="true"
    use:droppable={{
      data: slot,
      scope: kind,
      canDrop: store.canDropItem,
      onDrop: store.dropItem,
    }}
  ></div>
{/snippet}

<div class="{kind}-list" class:hidden={!store.isAllRendered}>
  {#each store.data.slice(0, store.renderLimit) as item, index (item.id)}
    <div class="{kind}-wrapper wrapper" class:hidden={!store.isVisible(index)}>
      {#if index === store.firstVisibleIndex}
        {@render dropSlot({ index, insert: "before" })}
      {/if}
      <SelectionFrame
        selected={store.selectedIds.has(item.id)}
        name={item.name}
        ontoggle={() => store.toggleSelection(item.id)}
      >
        {@render card(index)}
      </SelectionFrame>
      {@render dropSlot({ index, insert: "after" })}
    </div>
  {/each}
</div>

<style>
  .hidden {
    display: none;
  }

  .wrapper {
    position: relative;
    margin: 1rem 0;
  }

  .drop-slot {
    position: absolute;
    left: 0;
    right: 0;
    height: 1rem;
    pointer-events: none;
    opacity: 0;
  }

  /* Fill the gap, including the space around the rounded card corners. */
  .drop-slot::before {
    content: "";
    position: absolute;
    inset: -0.5rem 0;
    pointer-events: none;
    background: color-mix(in oklab, var(--accent) 35%, transparent);
    mask:
      radial-gradient(circle at 100% 0, transparent 0.5rem, black calc(0.5rem + 0.5px)) top left /
        0.5rem 0.5rem,
      radial-gradient(circle at 0 0, transparent 0.5rem, black calc(0.5rem + 0.5px)) top right /
        0.5rem 0.5rem,
      radial-gradient(circle at 100% 100%, transparent 0.5rem, black calc(0.5rem + 0.5px)) bottom
        left / 0.5rem 0.5rem,
      radial-gradient(circle at 0 100%, transparent 0.5rem, black calc(0.5rem + 0.5px)) bottom
        right / 0.5rem 0.5rem,
      linear-gradient(black, black) center / 100% 1rem;
    mask-repeat: no-repeat;
  }

  .drop-slot.before::before {
    mask:
      radial-gradient(circle at 100% 100%, transparent 0.5rem, black calc(0.5rem + 0.5px)) bottom
        left / 0.5rem 0.5rem no-repeat,
      radial-gradient(circle at 0 100%, transparent 0.5rem, black calc(0.5rem + 0.5px)) bottom
        right / 0.5rem 0.5rem no-repeat,
      linear-gradient(black, black) center / 100% 1rem no-repeat;
  }

  .wrapper:not(:has(~ .wrapper:not(.hidden))) .drop-slot.after::before {
    mask:
      radial-gradient(circle at 100% 0, transparent 0.5rem, black calc(0.5rem + 0.5px)) top left /
        0.5rem 0.5rem no-repeat,
      radial-gradient(circle at 0 0, transparent 0.5rem, black calc(0.5rem + 0.5px)) top right /
        0.5rem 0.5rem no-repeat,
      linear-gradient(black, black) center / 100% 1rem no-repeat;
  }

  .drop-slot.before {
    top: -1rem;
  }

  .drop-slot.after {
    bottom: -1rem;
  }

  :global(html:is([data-dnd-scope="group"], [data-dnd-scope="subscription"])) .drop-slot {
    pointer-events: auto;
  }

  .drop-slot:global(.dragover) {
    opacity: 1;
  }
</style>
