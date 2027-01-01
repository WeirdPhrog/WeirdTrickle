import { expect, test } from "@playwright/test";

import { group, mockApi, openApp, rule } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

const DUPLICATE_PATTERN = "shared.example.com";

test.describe("Duplicate Indicators", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);

    await mockApi(page, {
      groups: [
        group({
          id: "g-large",
          rules: Array.from({ length: 60 }, (_, i) =>
            rule(i, i === 0 || i === 55 ? { rule: DUPLICATE_PATTERN } : {}),
          ),
        }),
        group({
          id: "g-second",
          rules: [
            rule(101, { id: "81000001", name: "Second Duplicate", rule: DUPLICATE_PATTERN }),
            rule(102),
          ],
        }),
        group({ id: "g-clean", rules: [rule(103)] }),
      ],
    });

    await groupsPage.goto();
  });

  test("should show duplicate markers across groups and paginated rules", async ({ page }) => {
    const groupHeaders = page.locator(".group-header");
    await expect(groupHeaders).toHaveCount(3);

    await expect(groupHeaders.nth(0).locator(".group-duplicate-indicator")).toBeVisible();
    await expect(groupHeaders.nth(1).locator(".group-duplicate-indicator")).toBeVisible();
    await expect(groupHeaders.nth(2).locator(".group-duplicate-indicator")).toHaveCount(0);

    await groupHeaders.nth(0).locator("[data-collapsible-trigger]").click();
    const largeGroup = page.locator(".group-wrapper").nth(0);
    await expect(largeGroup.locator(".rule")).toHaveCount(50);

    await expect(
      largeGroup.locator('.rule[data-group-index="0"][data-index="0"] .duplicate-indicator'),
    ).toBeVisible();
    await expect(
      largeGroup.locator('.rule[data-group-index="0"][data-index="1"] .duplicate-indicator'),
    ).toHaveCount(0);

    await largeGroup.getByTitle("Next Page").click();
    await expect(largeGroup.locator(".rule")).toHaveCount(10);
    await expect(
      largeGroup.locator('.rule[data-group-index="0"][data-index="55"] .duplicate-indicator'),
    ).toBeVisible();

    await groupHeaders.nth(1).locator("[data-collapsible-trigger]").click();
    const secondGroup = page.locator(".group-wrapper").nth(1);
    await expect(
      secondGroup.locator('.rule[data-group-index="1"][data-index="0"] .duplicate-indicator'),
    ).toBeVisible();
  });

  test("should render duplicate conflict menu and focus selected conflict", async ({ page }) => {
    const firstGroupHeader = page.locator(".group-header").nth(0);
    await firstGroupHeader.locator(".group-duplicate-indicator").click();

    const duplicateMenu = page.locator(".group-duplicate-menu-list");
    await expect(duplicateMenu).toBeVisible();

    const conflictButtons = duplicateMenu.locator(".duplicate-conflict-button");
    await expect(conflictButtons).toHaveCount(3);
    await expect(conflictButtons.filter({ hasText: "Second Duplicate" })).toHaveCount(1);

    await conflictButtons.filter({ hasText: "Second Duplicate" }).click();

    const focusedRule = page.locator('.rule[data-group-uuid="g-second"][data-uuid="81000001"]');
    await expect(focusedRule).toBeVisible();
    await expect(focusedRule).toHaveAttribute("data-duplicate-highlighted", "true");
    await expect(focusedRule).not.toHaveAttribute("data-duplicate-highlighted", "true");
  });
});

test.describe("Duplicate Indicators - empty patterns", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);

    await mockApi(page, {
      groups: [
        group({ id: "g-empty-a", rules: [rule(1, { rule: "" }), rule(2, { rule: "   " })] }),
        group({ id: "g-empty-b", rules: [rule(3, { rule: "" }), rule(4, { rule: "   " })] }),
      ],
    });

    await groupsPage.goto();
  });

  test("should ignore empty and whitespace-only patterns in duplicate detection", async ({
    page,
  }) => {
    const groupHeaders = page.locator(".group-header");
    await expect(groupHeaders).toHaveCount(2);

    await expect(groupHeaders.nth(0).locator(".group-duplicate-indicator")).toHaveCount(0);
    await expect(groupHeaders.nth(1).locator(".group-duplicate-indicator")).toHaveCount(0);

    await groupHeaders.nth(0).locator("[data-collapsible-trigger]").click();
    await groupHeaders.nth(1).locator("[data-collapsible-trigger]").click();

    await expect(page.locator(".duplicate-indicator")).toHaveCount(0);
  });
});

test("group-scoped IDs prevent false duplicate markers", async ({ page }) => {
  await openApp(page, {
    groups: [
      group(),
      group({ id: "abcdef13", rules: [rule(1, { rule: "unique.example" })] }),
      group({ id: "abcdef14", rules: [rule(1, { id: "22222222", rule: "RULE1.Example.COM" })] }),
    ],
  });
  await expect(page.locator(".group-duplicate-indicator")).toHaveCount(2);
  await page.locator(".group [data-collapsible-trigger]").nth(1).click();
  const unique = page.locator('.rule[data-group-index="1"]');
  await expect(unique).toBeVisible();
  await expect(unique.locator(".duplicate-indicator")).toHaveCount(0);
});

test("group-scoped IDs keep duplicate menu and focus on the right row", async ({ page }) => {
  await openApp(page, {
    groups: [group(), group({ id: "abcdef13", rules: [rule(1, { name: "Other copy" })] })],
  });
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
