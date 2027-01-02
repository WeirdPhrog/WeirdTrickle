import { dnd_state } from "./dnd.svelte";

export type DroppableOptions<T> = {
  data: T;
  scope: string;
  canDrop?: (source: any, target: T) => boolean;
  onDrop: (source: any, target: T) => void;
};

let highlighted: HTMLElement | null = null;

/** Only one target is highlighted at a time. */
export function highlightTarget(node: HTMLElement | null) {
  if (highlighted && highlighted !== node) {
    highlighted.classList.remove("dragover");
    highlighted.dataset.drop = "";
  }
  highlighted = node;
  node?.classList.add("dragover");
}

export function droppable<T>(node: HTMLElement, options: DroppableOptions<T>) {
  node.dataset.droppable = options.scope;

  let enterCount = 0;

  const active = () => dnd_state.source_scope === options.scope;

  function validate(e: DragEvent) {
    const valid = options.canDrop?.(dnd_state.source, options.data) ?? true;
    if (e.dataTransfer) e.dataTransfer.dropEffect = valid ? "move" : "none";
    highlightTarget(valid ? node : null);
    node.dataset.drop = valid ? "allowed" : "denied";
    return valid;
  }

  function onDragEnter(e: DragEvent) {
    if (!active()) return;
    enterCount++;
    validate(e);
    e.preventDefault(); // Safari needs it here too.
  }

  function onDragOver(e: DragEvent) {
    if (active() && validate(e)) e.preventDefault();
  }

  function onDragLeave() {
    if (!active()) return;
    enterCount = Math.max(0, enterCount - 1);
    if (enterCount === 0 && highlighted === node) highlightTarget(null);
  }

  function onDrop(e: DragEvent) {
    if (!active()) return;
    e.preventDefault();
    enterCount = 0;
    const valid = validate(e);
    highlightTarget(null);
    if (valid) options.onDrop(dnd_state.source, options.data);
  }

  node.addEventListener("dragenter", onDragEnter);
  node.addEventListener("dragover", onDragOver);
  node.addEventListener("dragleave", onDragLeave);
  node.addEventListener("drop", onDrop);

  return {
    update(new_options: DroppableOptions<T>) {
      options = new_options;
      node.dataset.droppable = options.scope;
    },
    destroy() {
      node.removeEventListener("dragenter", onDragEnter);
      node.removeEventListener("dragover", onDragOver);
      node.removeEventListener("dragleave", onDragLeave);
      node.removeEventListener("drop", onDrop);
    },
  };
}
