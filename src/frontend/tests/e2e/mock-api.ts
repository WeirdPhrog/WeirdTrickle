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
 * returns the bodies of all PUT requests. A request with another method, path
 * or query than listed here fails the test, and so does a PUT without its list.
 * Routes that a test adds later win; `route.fallback()` returns to these answers.
 */
export async function mockApi(page: Page, data: ApiData = {}) {
  const { groups = [], subscriptions = [], interfaces = [{ id: "eth0" }], revision } = data;
  const answers: Record<string, unknown> = {
    "GET /auth": { enabled: false },
    "GET /groups?with_rules=true": { groups, revision },
    "PUT /groups?save=true": { status: "ok" },
    "GET /subscriptions": { subscriptions, revision },
    "PUT /subscriptions": { status: "ok" },
    "GET /subscriptions/settings": { fetchInterface: "" },
    "GET /system/interfaces": { interfaces },
    "GET /system/routing": { suspended: [] },
  };
  const puts: any[] = [];
  await page.route("**/api/v1/**", (route) => {
    const request = route.request();
    const url = new URL(request.url());
    url.searchParams.delete("revision"); // Tests of conflicts check it themselves.
    const call = `${request.method()} ${url.pathname.replace("/api/v1", "")}${url.search}`;
    if (!(call in answers)) throw new Error(`The API mock has no answer for ${call}`);
    if (request.method() === "PUT") {
      const body = request.postDataJSON();
      const list = url.pathname.split("/").at(-1)!;
      if (!Array.isArray(body?.[list])) throw new Error(`${call} needs a list of ${list}`);
      puts.push(body);
    }
    return route.fulfill({ json: answers[call] });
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
