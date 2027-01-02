import { expect, test } from "@playwright/test";

import { group, openApp, openSubscriptions } from "./mock-api";

// Playwright hides the scrollbars, which take a place of their own on Windows and Linux.
test.use({
  launchOptions: async ({ launchOptions }, use) => {
    await use({ ...launchOptions, ignoreDefaultArgs: ["--hide-scrollbars"] });
  },
});

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 930, height: 700 });
  const groups = Array.from({ length: 12 }, (_, i) =>
    group({ id: String(10000000 + i), name: `Group ${i}` }),
  );
  await openApp(page, { groups });
  await expect(page.locator(".group:visible")).toHaveCount(groups.length);
  const scrollbar = await page.evaluate(
    () => window.innerWidth - document.documentElement.clientWidth,
  );
  expect(scrollbar).toBeGreaterThan(0);
});

test("a tooltip beside the scrollbar stays on one line", async ({ page }) => {
  const tooltip = page.getByRole("tooltip");
  // The place of the former tooltip must not matter, whether it was the same one or a shorter one.
  for (const name of ["Add Group", "Add Group", "Add Group", "Expand Group", "Copy to Clipboard"]) {
    await page.locator(`[data-value="${name}"]:visible`).first().hover();
    await expect(tooltip).toHaveText(name);
    await expect(tooltip).toHaveCSS("opacity", "1");
    const { lines, gap } = await tooltip.evaluate((element) => {
      const text = document.createRange();
      text.selectNodeContents(element);
      const page = document.documentElement.getBoundingClientRect();
      return {
        lines: text.getClientRects().length,
        gap: page.right - element.getBoundingClientRect().right,
      };
    });
    expect(lines).toBe(1);
    expect(gap).toBeGreaterThanOrEqual(8);
    await page.mouse.move(1, 1);
    await expect(tooltip).toHaveCount(0);
  }
});

test("the page stays in place when its scrollbar goes", async ({ page }) => {
  const place = (selector: string) =>
    page
      .locator(selector)
      .first()
      .evaluate((element) => {
        const { x, width } = element.getBoundingClientRect();
        return { x, width };
      });
  const group = await place(".group");
  const nav = await place("nav");

  await page.locator(".group-actions [data-select-trigger]").first().click();
  await expect(page.getByRole("listbox")).toBeVisible();
  expect(await place(".group")).toEqual(group);
  await page.keyboard.press("Escape");

  await page.locator('[data-value="Import Rule List"] button').first().click();
  await expect(page.getByRole("dialog")).toBeVisible();
  expect(await place(".group")).toEqual(group);
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);

  // The other page is too short for a scrollbar.
  await openSubscriptions(page);
  await expect(page.getByText("No subscriptions yet")).toBeVisible();
  expect(await place("nav")).toEqual(nav);
});
