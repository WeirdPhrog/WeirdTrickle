import { expect, test } from "@playwright/test";

import { mockApi } from "./mock-api";

test.describe("Header Settings", () => {
  test.beforeEach(async ({ page }) => {
    await mockApi(page);
    await page.goto("/");
  });

  test("should display version", async ({ page }) => {
    const version = page.locator(".version .version-text");
    await expect(version).toBeVisible();
    await expect(version).toHaveText(/^\d+\.\d+\.\d+$/);
  });

  test("should rotate locale", async ({ page }) => {
    const localeBtn = page.locator(".locale button");

    const flag = (await localeBtn.textContent())!;
    await localeBtn.click();
    await expect(localeBtn).not.toHaveText(flag);
    await localeBtn.click();
    await expect(localeBtn).toHaveText(flag);
  });

  test("keeps the chosen language after a reload", async ({ page }) => {
    const groups = (name: string) => page.getByRole("tab", { name, exact: true });
    await expect(groups("Groups")).toBeVisible();
    await page.locator(".locale button").click();
    await expect(groups("Группы")).toBeVisible();
    await page.reload();
    await expect(groups("Группы")).toBeVisible();
  });

  test("should open info dialog", async ({ page }) => {
    const infoBtn = page.locator(".info button");
    await expect(infoBtn).toBeVisible();

    await infoBtn.click();

    // Check dialog title
    const dialog = page.locator("[data-dialog-content]");
    await expect(dialog).toBeVisible();
    await expect(dialog.getByText("About", { exact: true })).toBeVisible();

    const issueLink = dialog.locator('a[href="https://github.com/WeirdPhrog/WeirdTrickle/issues"]');
    await expect(issueLink).toBeVisible();
    await expect(issueLink.locator("..")).toContainText("Report a WeirdTrickle issue");
    await expect(issueLink).toHaveAttribute("rel", "noopener noreferrer");
    await expect(
      dialog.getByRole("heading", { name: "Based on the original MagiTrickle project" }),
    ).toBeVisible();
    await expect(
      dialog.locator('a[href="https://github.com/WeirdPhrog/WeirdTrickle"]').locator(".."),
    ).toContainText("WeirdTrickle on GitHub");
    await expect(dialog).not.toContainText(/fork/i);
    await expect(dialog.getByText("Official website")).toBeVisible();
    await expect(dialog.getByText("MagiTrickle Bug Tracker")).toBeVisible();
    for (const path of ["MagiTrickle", "MagiTrickle/issues"]) {
      await expect(
        dialog.locator(`a[href="https://github.com/MagiTrickle/${path}"]`),
      ).toBeVisible();
    }

    // The taller About dialog must stay usable on a phone in landscape.
    await page.setViewportSize({ width: 844, height: 390 });
    await expect(dialog.getByText("About", { exact: true })).toBeInViewport();
    await expect(dialog.locator("[data-dialog-close]")).toBeInViewport();
    const build = dialog.locator(".build");
    await build.scrollIntoViewIfNeeded();
    await expect(build).toBeInViewport();

    // Close dialog
    await page.keyboard.press("Escape");
    await expect(dialog).not.toBeVisible();

    // It can be opened again.
    await page.setViewportSize({ width: 1280, height: 720 });
    await infoBtn.click();
    await expect(dialog).toBeVisible();
  });
});
