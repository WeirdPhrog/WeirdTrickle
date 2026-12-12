import { expect, test, type Page } from "@playwright/test";

const group = {
  id: "aa000001",
  name: "saved",
  enable: true,
  interface: "wg0",
  color: "#123456",
  rules: [{ id: "11223344", name: "a", rule: "app.example", type: "domain", enable: true }],
};
const sub = {
  rulesRevision: "",
  id: "bb000001",
  name: "original",
  enable: true,
  interface: "wg0",
  interval: 86400,
  lastUpdate: 1720000000,
  url: "https://example.org/list",
  rules: [{ id: "11111111", enable: true, rule: "app.example", type: "domain" }],
};
async function mount(page: Page, fail = false, revision?: string) {
  const puts: any[] = [];
  await page.route("**/api/v1/**", (route) => {
    const req = route.request(),
      url = new URL(req.url()),
      path = url.pathname.slice(7);
    if (req.method() === "PUT") {
      puts.push(req.postDataJSON());
      return route.fulfill({ json: { status: "ok" } });
    }
    if (path === "/groups" && fail) {
      fail = false;
      return route.fulfill({ status: 500, json: { error: "unavailable" } });
    }
    const routes: Record<string, unknown> = {
      "/auth": { enabled: false },
      "/system/routing": { suspended: [] },
      "/system/interfaces": { interfaces: [{ id: "wg0" }] },
      "/groups": { groups: [group], revision },
      "/subscriptions": { subscriptions: [sub], revision },
      "/subscriptions/settings": { fetchInterface: "" },
      "/subscriptions/bb000001/sync": sub,
    };
    return route.fulfill({ json: routes[path] ?? {} });
  });
  await page.goto("/");
  return puts;
}
test("failed groups load must not allow replacing the server list with an append", async ({
  page,
}) => {
  const puts = await mount(page, true);
  await expect(page.getByText("Failed to load groups", { exact: true })).toBeVisible();
  await expect(page.locator(".group-controls-actions input[type=file]")).toHaveCount(0);
  await page.keyboard.press("Control+s");
  expect(puts).toHaveLength(0);
  await page.getByRole("button", { name: "Retry", exact: true }).click();
  await expect(page.locator("input.group-name")).toHaveValue("saved");
});
test("manual sync of unchanged feed must preserve a pending disable", async ({ page }) => {
  await mount(page);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator(".action.collapse button").click();
  const toggle = page.locator(".subscription-rule [role=switch]");
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-checked", "false");
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  await page.locator(".action.sync button").first().click();
  await expect(page.getByText("Save rule changes before syncing")).toBeVisible();
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  expect(await toggle.getAttribute("aria-checked")).toBe("false");
});
test("switching tabs preserves a modified group", async ({ page }) => {
  await mount(page);
  await page.locator("input.group-name").fill("changed");
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await expect(page.locator(".subscription-name")).toBeVisible();
  await page.getByRole("tab", { name: "Groups" }).click();
  await expect(page.locator("input.group-name")).toBeVisible();
  expect(await page.locator("input.group-name").inputValue()).toBe("changed");
});
test("renaming a subscription must not resubmit stale rules", async ({ page }) => {
  const puts = await mount(page);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator(".subscription-name").fill("new");
  await page.locator("#save-subscriptions").click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  expect(puts[0].subscriptions[0].rules).toBeUndefined();
});

test("a rename after adding must preserve the order applied by POST", async ({ page }) => {
  const puts = await mount(page, false, "rev1");
  const saved = [sub.id];
  await page.route("**/subscriptions/rules?url=**", (route) =>
    route.fulfill({ json: { rules: sub.rules } }),
  );
  const revisions: (string | null)[] = [];
  await page.route(/\/api\/v1\/subscriptions(\?.*)?$/, (route) => {
    const req = route.request();
    if (req.method() === "GET") return route.fallback();
    const params = new URL(req.url()).searchParams;
    expect(params.get("scoped")).toBe(req.method() === "POST" ? "true" : null);
    revisions.push(params.get("revision"));
    if (req.method() !== "POST") return route.fallback();
    const subscription = req.postDataJSON();
    saved.push(subscription.id);
    return route.fulfill({ json: { status: "ok", subscription, revision: "rev2" } });
  });
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await expect(page.locator(".subscription-name")).toHaveValue("original");
  await page.locator('[data-value="Add Subscription"] button').click();
  await page.locator("#sub-url").fill("https://new.example/list");
  const dialog = page.locator("[data-dialog-content]");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await dialog.locator("#sub-name").fill("new");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.getByText("Added", { exact: true })).toBeVisible();
  await expect(page.locator(".subscription-name")).toHaveCount(2);
  await page.locator(".subscription-name").first().fill("renamed");
  await page.locator("#save-subscriptions").click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  const order = puts[0].subscriptions.map((item: any) => item.id);
  expect(order).toEqual(saved);
  expect(revisions).toEqual(["rev1", "rev2"]);
});

test("subscription saves use the latest revision and keep the draft on conflict", async ({
  page,
}) => {
  await mount(page, false, "rev1");
  await page.route("**/subscriptions?revision=rev1", (route) =>
    route.fulfill({ json: { status: "ok", revision: "rev2" } }),
  );
  await page.route("**/subscriptions?revision=rev2", (route) =>
    route.fulfill({ status: 409, json: { error: "list changed; reload and retry" } }),
  );
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  const name = page.locator(".subscription-name");
  const save = page.locator("#save-subscriptions");
  await name.fill("first edit");
  await save.click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  await name.fill("draft");
  await save.click();
  await expect(page.getByText("List changed. Reload the page before saving again.")).toBeVisible();
  await expect(name).toHaveValue("draft");
  await expect(save).not.toHaveClass(/inactive/);
});

test("stale group saves keep the draft and show a conflict", async ({ page }) => {
  await mount(page, false, "rev1");
  await page.route("**/groups?save=true&revision=rev1", (route) =>
    route.fulfill({ status: 409, json: { error: "list changed; reload and retry" } }),
  );
  await page.locator("input.group-name").fill("draft");
  await page.locator("#save-changes").click();
  await expect(page.getByText("List changed. Reload the page before saving again.")).toBeVisible();
  await expect(page.locator("input.group-name")).toHaveValue("draft");
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
});

test("Ctrl+S saves only the visible page", async ({ page }) => {
  const puts = await mount(page, false, "rev1");
  await page.locator("input.group-name").fill("unfinished");
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator(".subscription-name").fill("ready");
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  await page.keyboard.press("Control+s");
  await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
  await page.getByRole("tab", { name: "Groups" }).click();
  expect(puts.map((p) => Object.keys(p))).toEqual([["subscriptions"]]);
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
});

test("a metadata save adopts refreshed rules and their server IDs", async ({ page }) => {
  const puts = await mount(page, false, "rev1");
  const fresh = {
    ...sub,
    name: "renamed",
    rulesRevision: "fresh",
    rules: [{ ...sub.rules[0], id: "abcdef12", rule: "fresh.example" }],
  };
  await page.route("**/subscriptions?revision=rev1", (route) =>
    route.fulfill({ json: { status: "ok", revision: "rev2", updated: { 0: fresh } } }),
  );
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator(".subscription-name").fill(fresh.name);
  const save = page.locator("#save-subscriptions");
  await save.click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  await page.locator(".action.collapse button").click();
  await expect(page.locator(".subscription-rule-value")).toHaveText("fresh.example");
  await page.locator(".subscription-rule [role=switch]").click();
  await save.click();
  await expect.poll(() => puts.length).toBe(1);
  expect(puts[0].subscriptions[0]).toMatchObject({
    rulesRevision: "fresh",
    rules: [{ id: "abcdef12", rule: "fresh.example", enable: false }],
  });
});
