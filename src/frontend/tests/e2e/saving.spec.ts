import { expect, test, type Locator, type Page } from "@playwright/test";

import { group, openApp, openSubscriptions, rule, subscription } from "./mock-api";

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

test("spaces around the address in an older configuration are ignored", async ({ page }) => {
  const address = "https://old.example/list";
  const subscriptions = [{ ...sub, url: `  ${address} ` }];
  const puts = await openApp(page, { subscriptions, revision: "rev1" });
  const syncs: unknown[] = [];
  await page.route(/\/sync(\?|$)/, (route) => {
    syncs.push(route.request().postDataJSON());
    return route.fulfill({ json: { rules: sub.rules, lastUpdate: 1800000000 } });
  });
  await openSubscriptions(page);
  const save = page.locator("#save-subscriptions");
  await expect(page.locator(".subscription-name")).toHaveValue("original");
  await expect(save).toHaveClass(/inactive/);

  await page.locator(".subscription-name").fill("renamed");
  await save.click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  expect(puts[0].subscriptions[0].url).toBe(address);
  expect(syncs).toEqual([]);

  await page.locator(".action.sync button").click();
  await expect(page.getByText("Synced", { exact: true })).toBeVisible();
  expect(syncs).toEqual([{ url: address }]);
  await expect(save).toHaveClass(/inactive/);

  await page.locator('[data-value="Add Subscription"] button').click();
  await page.locator("#sub-url").fill(address);
  await expect(page.getByText("Subscription already exists")).toBeVisible();
});

test("an address keeps the spaces inside it while it is typed", async ({ page }) => {
  const puts = await open(page, "rev1");
  const requests: (string | null)[] = [];
  await page.route("**/subscriptions/rules?url=**", (route) => {
    requests.push(new URL(route.request().url()).searchParams.get("url"));
    return route.fulfill({ json: { rules: sub.rules } });
  });
  await page.route(/\/sync(\?|$)/, (route) => {
    requests.push(route.request().postDataJSON().url);
    return route.fulfill({ json: { rules: sub.rules, lastUpdate: 1800000000 } });
  });
  const type = async (field: Locator, address: string) => {
    await field.fill("");
    await field.pressSequentially(` ${address} tw`);
    await field.press("Backspace");
    await field.press("Backspace");
    await field.pressSequentially("two ");
  };
  await openSubscriptions(page);
  const url = page.locator(".subscription-url-input");
  await type(url, "https://typed.example/one");
  await page.keyboard.press("Control+s"); // The field keeps the focus.
  await expect(page.getByText("Saved", { exact: true })).toBeVisible();
  expect(puts[0].subscriptions[0].url).toBe("https://typed.example/one two");
  await page.locator(".subscription-name").focus();
  await expect(url).toHaveValue("https://typed.example/one two");

  await page.locator('[data-value="Add Subscription"] button').click();
  await type(page.locator("#sub-url"), "https://added.example/one");
  await page.locator("#sub-url").press("Enter");
  await expect(page.locator("#sub-name")).toBeVisible();
  // Saving a new address downloads its list.
  expect(requests).toEqual(["https://typed.example/one two", "https://added.example/one two"]);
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

test("an edit of a group itself does not check all rules again", async ({ page }) => {
  const rules = Array.from({ length: 2000 }, (_, i) => rule(i));
  await openApp(page, {
    interfaces: [{ id: "eth0" }, { id: "eth1" }],
    groups: [group({ name: "Long", rules }), group({ id: "abcdef13", rules: [rule(1)] })],
  });
  // Every rule that is read through the state proxies passes here.
  await page.evaluate(() => {
    const { get } = WeakMap.prototype;
    (window as any).reads = 0;
    WeakMap.prototype.get = function (key) {
      (window as any).reads++;
      return get.call(this, key);
    };
  });
  const reads = async (edit: () => Promise<unknown>) => {
    await page.evaluate(() => ((window as any).reads = 0));
    await edit();
    await page.waitForTimeout(300);
    return page.evaluate(() => (window as any).reads as number);
  };
  const long = page.locator(".group").first();
  const save = page.locator("#save-changes");
  await reads(async () => {}); // The first check after loading.
  for (const edit of [
    () => long.locator(".group-name").fill("Renamed"),
    () => long.locator("input[type=color]").fill("#ff0000", { force: true }),
    () => long.locator(".enable-group").click(),
    async () => {
      await long.locator("[data-select-trigger]").click();
      await page.getByRole("option", { name: "eth1" }).click();
    },
  ]) {
    expect(await reads(edit)).toBeLessThan(rules.length);
    await expect(save).not.toHaveClass(/inactive/);
  }
  // Nor does the next search read their texts again.
  const search = page.locator("[data-page-search]:visible");
  await reads(() => search.fill("rule1"));
  await long.locator(".group-name").fill("Renamed again");
  expect(await reads(() => search.fill("rule2"))).toBeLessThan(rules.length);
  await search.fill("");

  const short = page.locator(".group").last();
  await short.locator("[data-collapsible-trigger]").click();
  const pattern = short.locator(".pattern-input");
  expect(await reads(() => pattern.fill("new.example"))).toBeGreaterThan(rules.length);
});
