import fs from "fs";
import { expect, test } from "@playwright/test";

import { group, mockApi, openApp } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Import/Export", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);
    await mockApi(page);
    await groupsPage.goto();
  });

  test("should export config", async ({ page }) => {
    // Setup data
    await groupsPage.createGroup();
    await groupsPage.setGroupName(0, "Exported Group");
    await page.evaluate(() => {
      const revoke = URL.revokeObjectURL.bind(URL);
      URL.revokeObjectURL = (url) => {
        revoke(url);
        if (url.startsWith("blob:")) document.body.dataset.releasedUrl = url;
      };
    });

    // Trigger download
    const downloadPromise = page.waitForEvent("download");
    // Click Export button (3rd button in controls)
    await page.locator(".group-controls-actions button").nth(2).click();

    const download = await downloadPromise;
    expect(download.suggestedFilename()).toBe("config.mtrickle");
    const config = JSON.parse(fs.readFileSync(await download.path(), "utf8"));
    expect(config.groups[0].name).toBe("Exported Group");
    expect(config.groups[0].rules).toEqual([]);
    expect(config).not.toHaveProperty("subscriptions");
    await expect(page.locator("body")).toHaveAttribute("data-released-url", download.url());
  });

  test("keeps multi-group imports collapsed and validates the hidden rules", async ({ page }) => {
    const groups = ["One", "Two"].map((name, i) => ({
      name,
      interface: "eth0",
      rules: [
        { name: "rule", rule: i ? "wrong..domain" : "one.example", type: "domain", enable: true },
      ],
    }));
    await page.locator(".group-controls input[type=file]").setInputFiles({
      name: "groups.mtrickle",
      mimeType: "application/json",
      buffer: Buffer.from(JSON.stringify({ groups })),
    });
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "All", exact: true }).click();
    await dialog.getByRole("button", { name: "Import", exact: true }).click();
    await expect(page.locator(".group")).toHaveCount(2);
    await expect(page.locator(".rule")).toHaveCount(0);
    await expect(groupsPage.saveButton).toHaveAccessibleName("Invalid rules");
    await page.locator(".group .rule-issue").click();
    await expect(page.locator(".rule .pattern-input")).toHaveValue("wrong..domain");
    await expect(page.locator(".rule .name input")).toHaveValue("rule");
  });

  test("should import config", async ({ page }) => {
    // Handle file chooser
    const fileChooserPromise = page.waitForEvent("filechooser");
    // Click Import button (2nd button)
    await page.locator(".group-controls-actions button").nth(1).click();

    const fileChooser = await fileChooserPromise;
    await fileChooser.setFiles({
      name: "config.mtrickle",
      mimeType: "application/json",
      buffer: Buffer.from(JSON.stringify({ groups: [group({ name: "Imported Group" })] })),
    });

    // Dialog should appear
    await expect(page.getByRole("dialog")).toBeVisible();

    // Check if the group is listed in the dialog
    await expect(page.getByText("Imported Group")).toBeVisible();

    // Ensure selection by clicking Select All (sometimes selection might default to empty depending on timing)
    await page.getByRole("button", { name: "All", exact: true }).click();

    // Click Import inside the dialog
    // The dialog has a footer with Import button
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "Import" }).click();

    // Verify group added
    await expect(page.locator(".group-wrapper")).toHaveCount(1);
    await expect(page.locator("input.group-name")).toHaveValue("Imported Group");
  });
});

test("an import adds groups at the top or replaces all", async ({ page }) => {
  await openApp(page, { groups: [group({ name: "Old" })] });
  const names = page.locator("input.group-name");
  for (const { replace, name, expected } of [
    { replace: false, name: "Added", expected: ["Added", "Old"] },
    { replace: true, name: "New", expected: ["New"] },
  ]) {
    await page.locator(".group-controls input[type=file]").setInputFiles({
      name: "groups.mtrickle",
      mimeType: "application/json",
      buffer: Buffer.from(JSON.stringify({ groups: [group({ name })] })),
    });
    const dialog = page.getByRole("dialog");
    if (replace) await dialog.getByRole("switch").click();
    await dialog.getByRole("button", { name: "Import", exact: true }).click();
    await expect(page.getByText("Config imported: 1").last()).toBeVisible();
    await expect(names).toHaveCount(expected.length);
    for (const [i, value] of expected.entries()) await expect(names.nth(i)).toHaveValue(value);
    // The dialog starts with adding again.
    await expect(dialog).toHaveCount(0);
  }
});
