import { t } from "../data/locale.svelte";

import { toast } from "./events";

// Fallback for plain-HTTP router WebUI origins where navigator.clipboard is unavailable.
function legacyCopy(text: string): boolean {
  const previousFocus =
    document.activeElement instanceof HTMLElement ? document.activeElement : null;
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "");
  textarea.style.cssText = "position:fixed;inset-block-start:0;opacity:0";

  try {
    document.body.append(textarea);
    textarea.select();
    return document.execCommand("copy");
  } finally {
    textarea.remove();
    previousFocus?.focus({ preventScroll: true });
  }
}

export async function copyRulePatternsToClipboard(rules: readonly { rule: string }[]) {
  const patterns = rules.map((rule) => rule.rule.trim()).filter(Boolean);

  if (patterns.length === 0) {
    toast.error(t("Nothing to copy"));
    return;
  }

  const text = patterns.join("\n");
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      toast.success(t("Copied to clipboard"));
      return;
    }
  } catch {
    // A browser may expose the Clipboard API but deny write permission.
  }
  try {
    if (legacyCopy(text)) {
      toast.success(t("Copied to clipboard"));
      return;
    }
  } catch (error) {
    console.error("Failed to copy to clipboard:", error);
  }
  toast.error(t("Failed to copy"));
}
