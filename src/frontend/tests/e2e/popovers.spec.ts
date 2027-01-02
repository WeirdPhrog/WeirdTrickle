import { expect, test } from "@playwright/test";

import { mockApi, subscription } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

for (const viewport of [
  { width: 1280, height: 900 },
  { width: 540, height: 800 },
]) {
  test(`subscription menu stays above the next card and keeps the selected interface (${viewport.width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize(viewport);
    await mockApi(page, {
      interfaces: Array.from({ length: 10 }, (_, i) => ({ id: `eth${i}` })),
      subscriptions: [subscription({ id: "10000001" }), subscription({ id: "10000002" })],
    });
    await page.goto("/");
    if (viewport.width < 700) await page.getByRole("button", { name: "Open menu" }).click();
    await page.getByRole("tab", { name: "Subscriptions" }).click();
    const triggers = page.locator(".subscription-interface [data-select-trigger]");
    await triggers.first().click();
    await page.getByRole("option", { name: "eth5", exact: true }).click();
    await expect(triggers.first()).toContainText("eth5");
    await expect(triggers.last()).toContainText("eth0");
    await expect(triggers.first()).toBeFocused();
    await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);

    const interval = page.locator(".update-interval [data-select-trigger]");
    await interval.first().click();
    const list = page.getByRole("listbox");
    // The last option must be over the next card, or the click proves nothing.
    const next = (await page.locator(".subscription-panel").last().boundingBox())!;
    const box = (await list.boundingBox())!;
    expect(box.y + box.height).toBeGreaterThan(next.y);
    await list.getByRole("option").last().click();
    await expect(list).toHaveCount(0);
    await expect(interval.first()).toContainText("week");
    await expect(interval.last()).toContainText("day");
  });

  test(`interface list stays clickable over the next group (${viewport.width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize(viewport);
    await mockApi(page, {
      interfaces: Array.from({ length: 8 }, (_, i) => ({ id: `eth${i}`, name: `Network ${i}` })),
    });
    const groups = new GroupsPage(page);
    await groups.goto();
    await groups.createGroup();
    await groups.createGroup();

    const trigger = page.locator(".group-header [data-select-trigger]").first();
    await trigger.click();
    const list = page.getByRole("listbox");
    await expect(list).toBeVisible();
    // Visibility alone misses clipping and overlapping siblings: hit-test the
    // portion of the popup that extends into the next group's rectangle.
    await expect
      .poll(async () =>
        list.evaluate((element) => {
          const next = document.querySelectorAll(".group")[1].getBoundingClientRect();
          const popup = element.getBoundingClientRect();
          const x = Math.max(popup.left, next.left) + 8;
          const y = Math.max(popup.top, next.top) + 8;
          return (
            y < Math.min(popup.bottom, next.bottom) &&
            element.contains(document.elementFromPoint(x, y))
          );
        }),
      )
      .toBe(true);

    await page.getByRole("option", { name: "eth4 Network 4", exact: true }).click();
    await expect(trigger).toContainText("eth4");
    await expect(list).toHaveCount(0);
    await trigger.click();
    await page.keyboard.press("Escape");
    await expect(list).toHaveCount(0);
    await expect(trigger).toBeFocused();
  });
}
