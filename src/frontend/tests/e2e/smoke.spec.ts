import { expect, test } from "@playwright/test";

import { group, openApp } from "./mock-api";

test("has title", async ({ page }) => {
  await page.goto("/");
  await expect(page).toHaveTitle(/WeirdTrickle/);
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
    await openApp(page, { groups: [group()] });
    await expect(page.locator(".group-name")).toHaveValue("Test Group");
    expect(errors).toEqual([]);
  });
}
