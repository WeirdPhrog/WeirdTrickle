import { expect, test } from "@playwright/test";

import { group, openApp, openSubscriptions, rule, subscription } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test("invalid rules outside the current page block saving and retain the unload warning", async ({
  page,
}) => {
  const rules = Array.from({ length: 60 }, (_, index) => rule(index + 1));
  rules[55] = { ...rules[55], type: "subnet6", rule: "1::2::3" };
  await openApp(page, { groups: [group({ rules })] });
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
  await openApp(page, { groups: [group({ rules })] });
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
  await openApp(page, {
    subscriptions: [
      {
        id: "11223344",
        name: "List",
        interface: "eth0",
        enable: true,
        url: "https://one.example/list",
        lastUpdate: 1700000000,
        interval: 86400,
        rules: [rule(1, { type: "subnet6", rule: "1::2::3" })],
      },
    ],
  });
  await openSubscriptions(page);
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
  await openApp(page, {
    groups: [group({ rules })],
    subscriptions: [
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
  });
  await expect(page.locator(".subscription-panel")).toHaveCount(2);
  await expect(page.locator(".rule, .subscription-rule")).toHaveCount(0);
  await openSubscriptions(page);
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
