import { dnd_state } from "./dnd.svelte";

import { highlightTarget } from "./droppable";

export type DraggableOptions = {
  data: unknown;
  scope: string;
  /** Selector of the grip. Where it is hidden, the whole node starts a drag. */
  handle: string;
  /** Creates the picture under the pointer. It is removed when the drag ends. */
  dragImage: (node: HTMLElement) => HTMLElement;
};

const root = document.documentElement;

function preventSelect(e: Event) {
  e.preventDefault();
}

export function draggable(node: HTMLElement, options: DraggableOptions) {
  node.draggable = true;

  let allowed = false;
  let activeDrag = false;
  let preview: HTMLElement | null = null;
  let pointerUpReset: number | null = null;
  let selectionBlocked = false;

  function isHandleVisible() {
    const el = node.querySelector(options.handle);
    if (!el) return false;
    const s = getComputedStyle(el);
    if (s.display === "none" || s.visibility === "hidden" || s.pointerEvents === "none")
      return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  }

  /** In addition to the styles in app.css. */
  function blockSelection() {
    selectionBlocked = true;
    window.addEventListener("selectstart", preventSelect, true);
  }

  function onPointerDown(e: PointerEvent) {
    if (pointerUpReset != null) {
      detachPointer();
      resetPointer();
    }
    // A mobile rule and its parent group can both have hidden handles.
    const target = e.target instanceof Element ? e.target : null;
    const nested = target?.closest("[draggable]") !== node;
    allowed = !nested && (!isHandleVisible() || Boolean(target?.closest(options.handle)));
    node.draggable = allowed;
    window.addEventListener("pointerup", onPointerUp, true);
    window.addEventListener("pointercancel", onPointerUp, true);

    if (allowed) {
      root.classList.add("dnd-possible");
      blockSelection();
    }
  }

  function detachPointer() {
    window.removeEventListener("pointerup", onPointerUp, true);
    window.removeEventListener("pointercancel", onPointerUp, true);
    if (pointerUpReset != null) window.clearTimeout(pointerUpReset);
    pointerUpReset = null;
  }

  function resetPointer() {
    pointerUpReset = null;
    allowed = false;
    node.draggable = true;
    // Otherwise another element is pressed or dragged.
    if (!selectionBlocked) return;
    selectionBlocked = false;
    root.classList.remove("dnd-possible");
    window.removeEventListener("selectstart", preventSelect, true);
  }

  function onPointerUp() {
    detachPointer();
    // Safari may end the pointer sequence before dragstart.
    if (allowed) pointerUpReset = window.setTimeout(resetPointer, 0);
    else resetPointer();
  }

  function onDragStart(ev: DragEvent) {
    if (ev.target !== node) return;
    if (!allowed && isHandleVisible()) {
      ev.preventDefault();
      return;
    }

    dnd_state.source = options.data;
    dnd_state.source_scope = options.scope;

    activeDrag = true;
    detachPointer();
    // Firefox sends no dragend to an element that the drop has moved.
    window.addEventListener("drop", onDragEnd);

    root.setAttribute("data-dnd-scope", options.scope);
    root.classList.remove("dnd-possible");
    root.classList.add("dnd-dragging");
    node.classList.add("dragging");
    blockSelection();

    if (ev.dataTransfer) {
      ev.dataTransfer.effectAllowed = "move";
      ev.dataTransfer.setData("text/plain", "drag"); // Firefox needs some data.
      preview = options.dragImage(node);
      ev.dataTransfer.setDragImage(preview, 12, 12);
    }
  }

  function onDragEnd() {
    if (!activeDrag) return;
    activeDrag = false;
    window.removeEventListener("drop", onDragEnd);

    dnd_state.source = null;
    dnd_state.source_scope = "";

    node.classList.remove("dragging");
    root.classList.remove("dnd-dragging");
    root.removeAttribute("data-dnd-scope");
    resetPointer();
    highlightTarget(null);
    preview?.remove();
    preview = null;
  }

  node.addEventListener("pointerdown", onPointerDown, true);
  node.addEventListener("dragstart", onDragStart, true);
  node.addEventListener("dragend", onDragEnd);

  return {
    update(new_options: DraggableOptions) {
      options = new_options;
      node.draggable = true;
    },
    destroy() {
      node.removeEventListener("pointerdown", onPointerDown, true);
      node.removeEventListener("dragstart", onDragStart, true);
      node.removeEventListener("dragend", onDragEnd);
      detachPointer();
      if (activeDrag) onDragEnd();
      else resetPointer();
    },
  };
}
