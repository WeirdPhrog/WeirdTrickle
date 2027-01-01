import { expect, test } from "@playwright/test";

import { group, openApp, openSubscriptions } from "./mock-api";

test("scrollbar follows the active list through resizing, filtering and tab switches", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1100, height: 600 });
  const groups = Array.from({ length: 14 }, (_, i) => ({
    ...group(),
    id: String(10000000 + i),
    name: `Group ${i}`,
  }));
  await openApp(page, { groups: groups });
  const track = page.locator(".overlay-scrollbar");
  await expect(page.locator(".group")).toHaveCount(groups.length);
  await expect(track).not.toHaveClass(/is-hidden/);
  await openSubscriptions(page);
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
