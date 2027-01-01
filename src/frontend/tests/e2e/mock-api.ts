import { expect, type Page } from "@playwright/test";

import type { Group, Interfaces, Rule, Subscription } from "../../src/types";

export const rule = (index: number, fields: Partial<Rule> = {}): Rule => ({
  id: index.toString(16).padStart(8, "0"),
  name: `Rule ${index}`,
  rule: `rule${index}.example.com`,
  type: "domain",
  enable: true,
  ...fields,
});

export const group = (fields: Partial<Group> = {}): Group => ({
  id: "abcdef12",
  name: "Test Group",
  color: "#000000",
  interface: "eth0",
  enable: true,
  rules: [rule(1)],
  ...fields,
});

export const subscription = (fields: Partial<Subscription> = {}): Subscription => ({
  id: "11223344",
  name: "Feed",
  url: `https://feed-${fields.id ?? "11223344"}.example/list`,
  interface: "eth0",
  enable: true,
  interval: 86400,
  lastUpdate: 1700000000,
  rulesRevision: "original",
  rules: [{ id: "11111111", rule: "feed.example", type: "domain", enable: true }],
  ...fields,
});

type ApiData = {
  groups?: Group[];
  subscriptions?: Subscription[];
  interfaces?: Interfaces["interfaces"];
  revision?: string;
};

/**
 * Answers every request of the WebUI, so that no test depends on a backend, and
 * returns the bodies of all PUT requests. Routes that a test adds later win;
 * `route.fallback()` returns to these answers.
 */
export async function mockApi(page: Page, data: ApiData = {}) {
  const { groups = [], subscriptions = [], interfaces = [{ id: "eth0" }], revision } = data;
  const answers: Record<string, unknown> = {
    "/auth": { enabled: false },
    "/groups": { groups, revision },
    "/subscriptions": { subscriptions, revision },
    "/subscriptions/settings": { fetchInterface: "" },
    "/system/interfaces": { interfaces },
    "/system/routing": { suspended: [] },
  };
  const puts: any[] = [];
  await page.route("**/api/v1/**", (route) => {
    const request = route.request();
    const answer = answers[new URL(request.url()).pathname.replace("/api/v1", "")];
    if (answer && request.method() === "PUT") {
      puts.push(request.postDataJSON());
      return route.fulfill({ json: { status: "ok" } });
    }
    return answer
      ? route.fulfill({ json: answer })
      : route.fulfill({ status: 404, json: { error: "not mocked" } });
  });
  return puts;
}

/** Opens the WebUI with the given data and waits for the groups. */
export async function openApp(page: Page, data: ApiData = {}) {
  const puts = await mockApi(page, data);
  await page.goto("/");
  await expect(page.locator(".group-controls")).toBeVisible();
  return puts;
}

export const openSubscriptions = (page: Page) =>
  page.getByRole("tab", { name: "Subscriptions" }).click();
