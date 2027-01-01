export type ToastType = "success" | "error" | "warning";

declare global {
  interface WindowEventMap {
    toast: CustomEvent<{ content: string; type: ToastType }>;
    overlay: CustomEvent<{ content: string; type: "show" | "hide" }>;
  }
}

const showToast = (type: ToastType) => (content: string) =>
  window.dispatchEvent(new CustomEvent("toast", { detail: { content, type } }));

export const toast = {
  success: showToast("success"),
  error: showToast("error"),
  warning: showToast("warning"),
};

export const overlay = {
  show: (content: string) =>
    window.dispatchEvent(new CustomEvent("overlay", { detail: { content, type: "show" } })),
  hide: () => window.dispatchEvent(new CustomEvent("overlay", { detail: { type: "hide" } })),
};
