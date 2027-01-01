import { expect, test } from "@playwright/test";

import { group, mockApi, openApp, rule } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Groups Search", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);

    await mockApi(page, {
      groups: [
        group({ id: "1", name: "Group Alpha", rules: [] }),
        group({ id: "2", name: "Group Beta", rules: [] }),
      ],
    });
    await groupsPage.goto();
  });

  test("should filter groups by name", async ({ page }) => {
    await expect(page.locator(".group-wrapper")).toHaveCount(2);

    await groupsPage.search("Alpha");
    // Count visible groups only
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(1);

    // Check visible group name
    await expect(page.locator(".group-wrapper:visible input.group-name")).toHaveValue(
      "Group Alpha",
    );
    // Ensure Beta is not visible (checking by value in invisible elements is tricky,
    // but we verified count is 1. We can assume the visible one is Alpha).

    await groupsPage.search("Beta");
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(1);
    await expect(page.locator(".group-wrapper:visible input.group-name")).toHaveValue("Group Beta");
  });

  test("should clear search results when cleared", async ({ page }) => {
    await groupsPage.search("Alpha");
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(1);

    await groupsPage.search("");
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(2);
  });

  test("should not intercept Ctrl+F while a dialog is open", async ({ page }) => {
    await expect(groupsPage.searchInput).toBeAttached();
    await page.locator(".info button").click();
    await expect(page.locator('[data-dialog-content][data-state="open"]')).toBeVisible();

    const browserSearchWasPrevented = await page.evaluate(() => {
      const event = new KeyboardEvent("keydown", {
        bubbles: true,
        cancelable: true,
        code: "KeyF",
        ctrlKey: true,
      });
      window.dispatchEvent(event);
      return event.defaultPrevented;
    });

    expect(browserSearchWasPrevented).toBe(false);
  });

  test("should clear and collapse page search on Escape", async ({ page }) => {
    await groupsPage.search("Alpha");
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(1);

    await page.keyboard.press("Escape");

    await expect(groupsPage.searchInput).toHaveValue("");
    await expect(groupsPage.searchInput).not.toBeFocused();
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(2);
  });

  test("should filter rules by name", async ({ page }) => {
    await mockApi(page, {
      groups: [
        group({
          rules: [
            rule(1, { name: "Alpha Rule", rule: "a" }),
            rule(2, { name: "Beta Rule", rule: "b" }),
          ],
        }),
      ],
    });

    await groupsPage.goto();

    await page.locator(".group [data-collapsible-trigger]").click();
    await expect(page.locator(".rule:visible")).toHaveCount(2);

    await groupsPage.search("Alpha");
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .name input").first()).toHaveValue("Alpha Rule");

    await groupsPage.search("Beta");
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .name input").first()).toHaveValue("Beta Rule");
  });

  test("should filter rules by pattern", async ({ page }) => {
    await mockApi(page, {
      groups: [
        group({
          rules: [
            rule(1, { name: "Google", rule: "google.com" }),
            rule(2, { name: "Local", rule: "192.168.1.1", type: "subnet" }),
          ],
        }),
      ],
    });

    await groupsPage.goto();

    // Search by pattern part
    await page.locator(".group [data-collapsible-trigger]").click();
    await groupsPage.search("192");
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .pattern input").first()).toHaveValue("192.168.1.1");

    // Search by other pattern
    await groupsPage.search("google");
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .pattern input").first()).toHaveValue("google.com");
  });

  test("should highlight matched text in group name, rule name, and pattern", async ({ page }) => {
    await mockApi(page, {
      groups: [
        group({
          name: "Zeta Group",
          rules: [
            rule(1, { id: "r-name", name: "Alpha Rule", rule: "first.example.com" }),
            rule(2, { id: "r-pattern", name: "Network Rule", rule: "needle.example.com" }),
          ],
        }),
      ],
    });

    await groupsPage.goto();

    const card = page.locator(".group-wrapper").first();
    const groupNameOverlay = card.locator(".group-name-field .group-name-search-overlay");
    await card.locator("[data-collapsible-trigger]").click();

    await groupsPage.search("zeta");
    await expect(page.locator(".group-wrapper:visible")).toHaveCount(1);
    await expect(groupNameOverlay.locator("mark")).toHaveCount(1);
    await expect(groupNameOverlay.locator("mark").first()).toHaveText("Zeta");
    await expect(card.locator(".rule .search-highlight-overlay mark")).toHaveCount(0);

    await groupsPage.search("alpha");
    await expect(card.locator(".rule")).toHaveCount(1);
    const nameMatchedRule = card.locator('.rule[data-uuid="r-name"]');
    await expect(nameMatchedRule.locator(".name .search-highlight-overlay mark")).toHaveCount(1);
    await expect(
      nameMatchedRule.locator(".name .search-highlight-overlay mark").first(),
    ).toHaveText("Alpha");
    await expect(nameMatchedRule.locator(".pattern .search-highlight-overlay mark")).toHaveCount(0);
    await expect(groupNameOverlay.locator("mark")).toHaveCount(0);

    await groupsPage.search("needle");
    await expect(card.locator(".rule")).toHaveCount(1);
    const patternMatchedRule = card.locator('.rule[data-uuid="r-pattern"]');
    await expect(patternMatchedRule.locator(".pattern .search-highlight-overlay mark")).toHaveCount(
      1,
    );
    await expect(
      patternMatchedRule.locator(".pattern .search-highlight-overlay mark").first(),
    ).toHaveText("needle");
    await expect(patternMatchedRule.locator(".name .search-highlight-overlay mark")).toHaveCount(0);
    await expect(groupNameOverlay.locator("mark")).toHaveCount(0);
  });
});

test("group-scoped IDs keep name and pattern matches independent", async ({ page }) => {
  await openApp(page, {
    groups: [
      group({ rules: [rule(1, { name: "Needle" })] }),
      group({ id: "abcdef13", rules: [rule(1, { rule: "needle.example" })] }),
    ],
  });
  const triggers = page.locator(".group [data-collapsible-trigger]");
  await expect(triggers).toHaveCount(2);
  await triggers.nth(0).click();
  await triggers.nth(1).click();
  await expect(page.locator(".rule:visible")).toHaveCount(2);
  await page.locator("[data-page-search]:visible").fill("needle");
  await expect(page.locator('.rule[data-group-index="0"] .name mark')).toHaveText("Needle");
  await expect(page.locator('.rule[data-group-index="1"] .pattern mark')).toHaveText("needle");
});
