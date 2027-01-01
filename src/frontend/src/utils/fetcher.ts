import { token } from "../data/auth.svelte";
import { t } from "../data/locale.svelte";

import { toast } from "./events";

// Unit tests run without Vite, which defines import.meta.env.
export const API_BASE = import.meta.env?.DEV ? "http://localhost:6969/api/v1" : "/api/v1";

function errorReason(body: string): string | undefined {
  try {
    return JSON.parse(body)?.error;
  } catch {
    return undefined;
  }
}

/** Logs and shows every failure except an aborted request, and then throws it. */
async function request<T>(
  method: string,
  url: string,
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  const headers = new Headers();
  if (token.current) headers.set("Authorization", `Bearer ${token.current}`);
  if (body !== undefined) headers.set("Content-Type", "application/json");

  let reason: string | undefined;
  try {
    const res = await fetch(API_BASE + url, {
      method,
      headers,
      body: JSON.stringify(body),
      signal,
    });
    if (res.status === 401 || res.status === 403) {
      token.reset();
      throw new Error("Unauthorized");
    }
    if (!res.ok) {
      reason = errorReason(await res.text());
      throw new Error(reason ?? `HTTP ${res.status}`);
    }
    return (await res.json()) as T;
  } catch (e) {
    const error = e as Error;
    if (error.name === "AbortError") throw e;
    console.error("Fetch error:", e);

    if (reason === "list changed; reload and retry") {
      toast.error(t("List changed. Reload the page before saving again."));
    } else if (error.message !== "Unauthorized") {
      toast.error(t("Request failed") + (reason ? `: ${reason}` : ""));
    }
    throw e;
  }
}

export const fetcher = {
  get: <T>(url: string, signal?: AbortSignal) => request<T>("GET", url, undefined, signal),
  post: <T>(url: string, body: unknown) => request<T>("POST", url, body),
  put: <T>(url: string, body: unknown) => request<T>("PUT", url, body),
};
