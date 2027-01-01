import { expect, test, type Page } from "@playwright/test";

import { group, openApp, openSubscriptions, subscription } from "./mock-api";

const sub = subscription({ id: "bb000001", name: "original", rulesRevision: "" });

const open = (page: Page, revision?: string) =>
  openApp(page, { groups: [group({ name: "saved" })], subscriptions: [sub], revision });

test("renaming a subscription must not resubmit stale rules", async ({ page }) => {
  const puts = await open(page);
  await openSubscriptions(page);
  await page.locator(".subscription-name").fill("new");
  await page.locator("#save-subscriptions").click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  expect(puts[0].subscriptions[0].rules).toBeUndefined();
});

test("a rename after adding must preserve the order applied by POST", async ({ page }) => {
  const puts = await open(page, "rev1");
  const saved = [sub.id];
  await page.route("**/subscriptions/rules?url=https%3A%2F%2Fnew.example%2Flist", (route) =>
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
    expect(subscription.url).toBe("https://new.example/list");
    saved.push(subscription.id);
    return route.fulfill({ json: { status: "ok", subscription, revision: "rev2" } });
  });
  await openSubscriptions(page);
  await expect(page.locator(".subscription-name")).toHaveValue("original");
  await page.locator('[data-value="Add Subscription"] button').click();
  await page.locator("#sub-url").fill(" https://new.example/list ");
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
  await open(page, "rev1");
  await page.route("**/subscriptions?revision=rev1", (route) =>
    route.fulfill({ json: { status: "ok", revision: "rev2" } }),
  );
  await page.route("**/subscriptions?revision=rev2", (route) =>
    route.fulfill({ status: 409, json: { error: "list changed; reload and retry" } }),
  );
  await openSubscriptions(page);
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
  await open(page, "rev1");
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
  const puts = await open(page, "rev1");
  await page.locator("input.group-name").fill("unfinished");
  await openSubscriptions(page);
  await page.locator(".subscription-name").fill("ready");
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  await page.keyboard.press("Control+s");
  await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
  await page.getByRole("tab", { name: "Groups" }).click();
  expect(puts.map((p) => Object.keys(p))).toEqual([["subscriptions"]]);
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
});

test("a metadata save adopts refreshed rules and their server IDs", async ({ page }) => {
  const puts = await open(page, "rev1");
  const fresh = {
    ...sub,
    name: "renamed",
    rulesRevision: "fresh",
    rules: [{ ...sub.rules[0], id: "abcdef12", rule: "fresh.example" }],
  };
  await page.route("**/subscriptions?revision=rev1", (route) =>
    route.fulfill({ json: { status: "ok", revision: "rev2", updated: { 0: fresh } } }),
  );
  await openSubscriptions(page);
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

test("switching tabs preserves a modified group", async ({ page }) => {
  await open(page);
  await page.locator("input.group-name").fill("changed");
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
  await openSubscriptions(page);
  await expect(page.locator(".subscription-name")).toBeVisible();
  await page.getByRole("tab", { name: "Groups" }).click();
  await expect(page.locator("input.group-name")).toBeVisible();
  expect(await page.locator("input.group-name").inputValue()).toBe("changed");
});
