import { expect, test } from "@playwright/test";

import { mockApi } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Feedback Components", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);
    await mockApi(page);
    await groupsPage.goto();
  });

  test("should show overlay on loading", async ({ page }) => {
    await groupsPage.createGroup();
    await groupsPage.setGroupName(0, "G");
    await groupsPage.setRuleName(0, 0, "R");
    await groupsPage.setRulePattern(0, 0, "p");

    // Mock slow save
    let requests = 0;
    await page.route("**/groups?save=true", async (route) => {
      requests++;
      // Wait a bit to ensure overlay appears
      await page.waitForTimeout(500);
      await route.fulfill({ status: 200, json: {} });
    });

    // Click save but don't await immediately
    const savePromise = groupsPage.save();

    // Check overlay visible
    const overlay = page.locator(".overlay");
    await expect(overlay).toBeVisible();

    // Nothing can start a second request meanwhile
    await expect(groupsPage.saveButton).toHaveClass(/inactive/);
    await expect(groupsPage.saveButton).toHaveAccessibleName("saving changes...");
    await page.keyboard.press("Control+s");

    await savePromise;

    // Check overlay hidden after finish
    await expect(overlay).toBeHidden();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    expect(requests).toBe(1);
  });

  test("messages show whether something failed", async ({ page }) => {
    const message = (text: string) => page.locator(".toast", { hasText: text });
    await page.locator('[data-value="Export Config"] button').click();
    await expect(message("Empty config exported")).toHaveAttribute("style", /yellow/);
    await expect(message("Empty config exported")).toHaveRole("status");

    await groupsPage.createGroup();
    await groupsPage.save();
    await expect(message("Saved")).toHaveAttribute("style", /green/);
    await expect(message("Saved")).toHaveRole("status");

    await page.route("**/groups?save=true", (route) => route.fulfill({ status: 500, json: {} }));
    await groupsPage.setGroupName(0, "Renamed");
    await groupsPage.save();
    await expect(message("Request failed")).toHaveAttribute("style", /red/);
    await expect(message("Request failed")).toHaveRole("alert");
  });
});
