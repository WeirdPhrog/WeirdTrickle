import { expect, test } from "@playwright/test";

import { mockApi } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Accessibility", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);
    await mockApi(page);
    await groupsPage.goto();
  });

  test("should focus group name on creation", async ({ page }) => {
    await groupsPage.createGroup();

    // After creation, focus should be on the group name input
    const groupNameInput = page.locator(".group-wrapper").first().locator("input.group-name");
    await expect(groupNameInput).toBeFocused();
  });

  test("should tab through group controls", async ({ page }) => {
    await groupsPage.createGroup();
    const groupNameInput = page.locator(".group-wrapper").first().locator("input.group-name");

    // Focus Name
    await groupNameInput.focus();

    // Tab -> Interface Select (First select in the group)
    await page.keyboard.press("Tab");
    const interfaceTrigger = page
      .locator(".group-wrapper")
      .first()
      .locator("[data-select-trigger]")
      .first();
    await expect(interfaceTrigger).toBeFocused();

    // Tab -> Switch (Enable/Disable)
    await page.keyboard.press("Tab");
    const switchBtn = page.locator(".group-wrapper").first().locator(".enable-group");
    await expect(switchBtn).toBeFocused();

    // Tab -> Delete Group Button
    await page.keyboard.press("Tab");
    const deleteBtn = page
      .locator(".group-wrapper")
      .first()
      .locator('[data-value="Delete Group"] button');
    await expect(deleteBtn).toBeFocused();
  });
});
