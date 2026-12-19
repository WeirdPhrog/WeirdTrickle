import { expect, test, type Page, type Route } from "@playwright/test";

import { GroupsPage } from "./pages/GroupsPage";

const rule = (index: number) => ({
  id: index.toString(16).padStart(8, "0"),
  name: `Rule ${index}`,
  rule: `rule${index}.example.com`,
  type: "domain",
  enable: true,
});
const group = (rules = [rule(1)]) => ({
  id: "abcdef12",
  name: "Test Group",
  rules,
  color: "#000000",
  enable: true,
  interface: "eth0",
});

async function setup(page: Page, groups = [group()], subscriptions: unknown[] = []) {
  await page.route("**/auth", (route) => route.fulfill({ json: { enabled: false } }));
  await page.route("**/groups?with_rules=true", (route) => route.fulfill({ json: { groups } }));
  await page.route("**/interfaces", (route) =>
    route.fulfill({ json: { interfaces: [{ id: "eth0" }] } }),
  );
  await page.route("**/subscriptions/settings", (route) =>
    route.fulfill({ json: { fetchInterface: "" } }),
  );
  await page.route("**/subscriptions", (route) => route.fulfill({ json: { subscriptions } }));
  await page.goto("/");
  await expect(page.locator(".group-controls")).toBeVisible();
}

test("same rule IDs in different groups do not hide unsaved changes", async ({ page }) => {
  await setup(page, [
    group([{ ...rule(1), enable: true }]),
    { ...group([{ ...rule(1), enable: false }]), id: "abcdef13" },
  ]);
  await page.locator(".group [data-collapsible-trigger]").first().click();
  const toggle = page.locator(".group").first().locator(".rule [role=switch]");
  await toggle.click();
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
  await expect
    .poll(() =>
      page.evaluate(() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true }))),
    )
    .toBe(true);
  await toggle.click();
  await expect(page.locator("#save-changes")).toHaveClass(/inactive/);
});

test("tooltip follows keyboard focus and disappears with its trigger", async ({ page }) => {
  await setup(page);
  const control = page.locator('.group [data-value="Delete Group"] button');
  await control.focus();
  const tooltip = page.getByRole("tooltip");
  await expect(tooltip).toHaveText("Delete Group");
  await expect(control).toHaveAttribute("aria-describedby", "global-tooltip");
  await page.keyboard.press("Escape");
  await expect(tooltip).toHaveCount(0);
  await expect(control).not.toHaveAttribute("aria-describedby", "global-tooltip");
  await control.hover();
  await expect(tooltip).toBeVisible();
  page.once("dialog", (dialog) => dialog.accept());
  await control.click();
  await expect(control).toHaveCount(0);
  await expect(tooltip).toHaveCount(0);
});

test("scrollbar follows the active list through resizing, filtering and tab switches", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1100, height: 600 });
  const groups = Array.from({ length: 14 }, (_, i) => ({
    ...group(),
    id: String(10000000 + i),
    name: `Group ${i}`,
  }));
  await setup(page, groups);
  const track = page.locator(".overlay-scrollbar");
  await expect(page.locator(".group")).toHaveCount(groups.length);
  await expect(track).not.toHaveClass(/is-hidden/);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await expect(track).toHaveClass(/is-hidden/);
  await page.getByRole("tab", { name: "Groups" }).click();
  await expect(track).not.toHaveClass(/is-hidden/);
  await page.locator("[data-page-search]:visible").fill("Group 12");
  await expect(track).toHaveClass(/is-hidden/);
  await page.locator("[data-page-search]:visible").clear();
  await expect(track).not.toHaveClass(/is-hidden/);
  await page.setViewportSize({ width: 1100, height: 3000 });
  await expect(track).toHaveClass(/is-hidden/);
});

test("group-scoped IDs prevent false duplicate markers", async ({ page }) => {
  await setup(page, [
    group(),
    { ...group([{ ...rule(1), rule: "unique.example" }]), id: "abcdef13" },
    { ...group([{ ...rule(1), id: "22222222", rule: "RULE1.Example.COM" }]), id: "abcdef14" },
  ]);
  await expect(page.locator(".group-duplicate-indicator")).toHaveCount(2);
  await page.locator(".group [data-collapsible-trigger]").nth(1).click();
  const unique = page.locator('.rule[data-group-index="1"]');
  await expect(unique).toBeVisible();
  await expect(unique.locator(".duplicate-indicator")).toHaveCount(0);
});

test("group-scoped IDs keep duplicate menu and focus on the right row", async ({ page }) => {
  await setup(page, [group(), { ...group([{ ...rule(1), name: "Other copy" }]), id: "abcdef13" }]);
  await page.locator(".group [data-collapsible-trigger]").first().click();
  await page.locator(".group-duplicate-indicator").first().click();
  const choices = page.locator(".duplicate-conflict-button");
  await expect(choices).toHaveCount(2);
  await choices.filter({ hasText: "Other copy" }).click();
  await expect(page.locator('.rule[data-group-index="1"]')).toHaveAttribute(
    "data-duplicate-highlighted",
    "true",
  );
  await expect(page.locator('.rule[data-group-index="0"]')).not.toHaveAttribute(
    "data-duplicate-highlighted",
    "true",
  );
});

test("group-scoped IDs keep name and pattern matches independent", async ({ page }) => {
  await setup(page, [
    group([{ ...rule(1), name: "Needle" }]),
    { ...group([{ ...rule(1), rule: "needle.example" }]), id: "abcdef13" },
  ]);
  const triggers = page.locator(".group [data-collapsible-trigger]");
  await expect(triggers).toHaveCount(2);
  await triggers.nth(0).click();
  await triggers.nth(1).click();
  await expect(page.locator(".rule:visible")).toHaveCount(2);
  await page.locator("[data-page-search]:visible").fill("needle");
  await expect(page.locator('.rule[data-group-index="0"] .name mark')).toHaveText("Needle");
  await expect(page.locator('.rule[data-group-index="1"] .pattern mark')).toHaveText("needle");
});

test("moving a same-ID rule between groups keeps the list editable and saveable", async ({
  page,
}) => {
  await setup(page, [
    group([{ ...rule(1), name: "Moving" }]),
    { ...group([{ ...rule(1), name: "Existing" }]), id: "abcdef13" },
  ]);
  await page.locator(".group [data-collapsible-trigger]").first().click();
  const groups = page.locator(".group-wrapper");
  await groups.first().locator(".rule .grip").dragTo(groups.last().locator(".group-header"));
  await expect(groups.first().locator(".rule")).toHaveCount(0);
  await groups.last().locator("[data-collapsible-trigger]").click();
  const rules = groups.last().locator(".rule");
  await expect(rules).toHaveCount(2);
  await expect(rules.nth(0).locator(".name input")).toHaveValue("Moving");
  await expect(rules.nth(1).locator(".name input")).toHaveValue("Existing");
  expect(await rules.nth(0).getAttribute("data-uuid")).not.toBe(
    await rules.nth(1).getAttribute("data-uuid"),
  );
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
});

test("invalid rules outside the current page block saving and retain the unload warning", async ({
  page,
}) => {
  const rules = Array.from({ length: 60 }, (_, index) => rule(index + 1));
  rules[55] = { ...rules[55], type: "subnet6", rule: "1::2::3" };
  await setup(page, [group(rules)]);
  const groups = new GroupsPage(page);
  await groups.setGroupName(0, "Edited group");
  await page.locator(".group [data-collapsible-trigger]").click();
  await expect(page.locator(".rule:visible")).toHaveCount(50);
  await expect(page.locator('.rule[data-index="55"]')).toHaveCount(0);
  await expect(groups.saveButton).toHaveClass(/inactive/);
  await groups.search("rule1.example.com");
  await expect(page.locator(".rule")).toHaveCount(1);
  await expect(groups.saveButton).toHaveClass(/inactive/);
  let saves = 0;
  await page.route("**/groups?save=true", (route) => {
    saves++;
    return route.fulfill({ json: {} });
  });
  await page.keyboard.press("Control+s");
  await expect
    .poll(() =>
      page.evaluate(() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true }))),
    )
    .toBe(true);
  expect(saves).toBe(0);
  await page.getByRole("button", { name: "Show first invalid rule" }).click();
  await expect(page.locator('.rule[data-index="55"] .pattern-input.invalid')).toBeVisible();
});

test("invalid rules are reachable alongside duplicates, including on another page", async ({
  page,
}) => {
  const rules = Array.from({ length: 60 }, (_, i) => rule(i + 1));
  rules[1].rule = "RULE1.example.com";
  rules[2] = { ...rules[2], rule: "bad..name", enable: false };
  rules[55].rule = "bad..name";
  await setup(page, [group(rules)]);
  const jump = page.getByRole("button", { name: "Show first invalid rule" });
  await expect(page.locator(".group-duplicate-indicator")).toBeVisible();
  await expect(jump).toBeVisible();
  await jump.click();
  const input = page.locator('.rule[data-index="55"] .pattern-input');
  await expect(input).toBeVisible();
  await expect(input).toBeFocused();
  await input.fill("fixed.example");
  await expect(jump).toHaveCount(0);
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
  await expect(page.locator(".group-duplicate-indicator")).toBeVisible();
});

test("invalid subscription rules can be disabled without losing the remaining edits", async ({
  page,
}) => {
  await setup(
    page,
    [],
    [
      {
        id: "11223344",
        name: "List",
        interface: "eth0",
        enable: true,
        url: "https://one.example/list",
        lastUpdate: 1700000000,
        interval: 86400,
        rules: [{ ...rule(1), type: "subnet6", rule: "1::2::3" }],
      },
    ],
  );
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator(".subscription-url-input").fill("https://two.example/list");
  await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
  await expect(page.locator(".subscription-rule")).toHaveCount(0);
  await expect(page.locator("#save-subscriptions")).toHaveAccessibleName("Invalid rules");
  await page.getByRole("button", { name: "Show first invalid rule" }).click();
  await expect(page.locator(".subscription-rule .invalid")).toBeVisible();
  await page.locator(".subscription-rule [role=switch]").click();
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  await expect(page.locator(".subscription-panel .rule-issue")).toHaveCount(0);
});

test("collapsed cards render rules on demand and keep the first invalid page reachable", async ({
  page,
}) => {
  const rules = Array.from({ length: 85 }, (_, i) => rule(i + 1));
  rules[70] = { ...rules[70], type: "subnet", rule: "203.0.113.1/33" };
  await setup(
    page,
    [group(rules)],
    [
      {
        id: "abcdef10",
        name: "One",
        interface: "eth0",
        enable: true,
        url: "https://one.example/list",
        rules,
      },
      {
        id: "abcdef11",
        name: "Two",
        interface: "eth0",
        enable: true,
        url: "https://two.example/list",
        rules,
      },
    ],
  );
  await expect(page.locator(".subscription-panel")).toHaveCount(2);
  await expect(page.locator(".rule, .subscription-rule")).toHaveCount(0);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await page.locator("[data-page-search]:visible").fill("example.com");
  await expect(page.locator(".subscription-panel:visible")).toHaveCount(2);
  const panels = page.locator(".subscription-panel");
  await panels.first().locator(".rule-issue").click();
  const bad = panels.first().locator('.subscription-rule[data-index="70"]');
  await expect(bad.locator("[data-select-trigger]")).toBeFocused();
  await expect(panels.first().locator(".subscription-rule")).toHaveCount(35);
  await expect(panels.last().locator(".subscription-rule")).toHaveCount(0);
  await bad.locator("[role=switch]").click();
  await expect(panels.first().locator(".rule-issue")).toHaveCount(0);
  await expect(panels.last().locator(".rule-issue")).toHaveCount(1);
  await panels.first().locator(".action.collapse button").click();
  await expect(page.locator(".subscription-rule")).toHaveCount(0);
  await expect(page.locator("#save-subscriptions")).toHaveAccessibleName("Invalid rules");
});

test("closing a subscription preview cancels stale results before reopening", async ({ page }) => {
  await setup(page, []);
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  let oldRequest: Route | undefined;
  await page.route("**/subscriptions/rules?url=**", (route) => {
    if (route.request().url().includes("old.example")) {
      oldRequest = route;
      return;
    }
    return route.fulfill({ json: { rules: [rule(1), rule(2)] } });
  });
  const add = page.locator('[data-value="Add Subscription"] button');
  await add.click();
  const dialog = page.locator("[data-dialog-content]");
  await expect(dialog.locator("#sub-url")).toBeFocused();
  await expect(dialog.getByRole("button", { name: "Close", exact: true })).toBeVisible();
  await dialog.locator("#sub-url").fill("https://old.example/list");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await expect.poll(() => Boolean(oldRequest)).toBe(true);
  await expect(dialog.locator("#sub-url")).toBeDisabled();
  await dialog.locator(".close").click();
  await add.click();
  await dialog.locator("#sub-url").fill("https://new.example/list");
  await oldRequest!.fulfill({ json: { rules: [rule(99)] } }).catch(() => {});
  await expect(dialog.locator("#sub-url")).toHaveValue("https://new.example/list");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await expect(dialog.locator(".rules-count-row .total")).toHaveText("Found rules: 2");
  await expect(dialog.locator(".helper-text")).not.toHaveClass(/visible/);
});

test("import immediately after a type change uses the current type", async ({ page }) => {
  await setup(page, [group([])]);
  await page.locator('[data-value="Import Rule List"] button').click();
  const dialog = page.locator("[data-dialog-content]");
  await dialog.locator("textarea").fill("example.com");
  await dialog.locator("textarea").blur();
  await expect(dialog.locator(".results-view .badge")).toHaveText("namespace");
  await dialog.locator("[data-select-trigger]").click();
  await page.getByRole("option", { name: "Wildcard", exact: true }).click();
  await page.keyboard.press("Control+Enter");
  await expect(dialog).toBeHidden();
  await expect(page.locator(".rule .type")).toContainText("Wildcard");
});

test("closing an import preview leaves the next dialog empty", async ({ page }) => {
  await setup(page, [group([])]);
  const importButton = page.locator('[data-value="Import Rule List"] button');
  await importButton.click();
  const dialog = page.locator("[data-dialog-content]");
  await dialog.locator("textarea").fill("old.example.com");
  await dialog.locator("textarea").blur();
  await dialog.locator(".close").click();
  await importButton.click();
  await expect(dialog.locator("textarea")).toBeEnabled();
  await expect(dialog.locator("textarea")).toHaveValue("");
  await dialog.locator("textarea").fill("new.example.com");
  await page.keyboard.press("Control+Enter");
  await expect(dialog).toBeHidden();
  await expect(page.locator(".rule .pattern-input")).toHaveValue("new.example.com");
});

for (const storageMode of ["corrupt", "blocked"] as const) {
  test(`WebUI starts with ${storageMode} browser storage`, async ({ page }) => {
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(error.message));
    await page.addInitScript((mode) => {
      if (mode === "corrupt") {
        localStorage.setItem("auth", "null");
        localStorage.setItem("locale", '{"value":"missing-locale"}');
      } else {
        Storage.prototype.getItem = () => {
          throw new DOMException("Blocked", "SecurityError");
        };
        Storage.prototype.setItem = () => {
          throw new DOMException("Full", "QuotaExceededError");
        };
      }
    }, storageMode);
    await setup(page);
    await expect(page.locator(".group-name")).toHaveValue("Test Group");
    expect(errors).toEqual([]);
  });
}

test("saved authentication survives reloading the page", async ({ page }) => {
  await setup(page);
  await page.evaluate(() => localStorage.setItem("auth", '{"value":"saved-token"}'));
  await page.route("**/auth", (route) => route.fulfill({ json: { enabled: true } }));
  let authorization: string | undefined;
  await page.route("**/groups?with_rules=true", (route) => {
    authorization = route.request().headers().authorization;
    return route.fulfill({ json: { groups: [group()] } });
  });
  await page.reload();
  await expect(page.locator(".group-controls")).toBeVisible();
  expect(authorization).toBe("Bearer saved-token");
});
