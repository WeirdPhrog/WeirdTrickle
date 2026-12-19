import { expect, test } from "@playwright/test";

import { GroupsPage } from "./pages/GroupsPage";

for (const viewport of [
  { width: 1280, height: 900 },
  { width: 540, height: 800 },
]) {
  test(`subscription menu stays above the next card and keeps the selected interface (${viewport.width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize(viewport);
    await page.route("**/auth", (route) => route.fulfill({ json: { enabled: false } }));
    await page.route("**/groups?with_rules=true", (route) =>
      route.fulfill({ json: { groups: [] } }),
    );
    await page.route("**/interfaces", (route) =>
      route.fulfill({
        json: { interfaces: Array.from({ length: 10 }, (_, i) => ({ id: `eth${i}` })) },
      }),
    );
    await page.route("**/subscriptions/settings", (route) =>
      route.fulfill({ json: { fetchInterface: "" } }),
    );
    await page.route("**/subscriptions", (route) =>
      route.fulfill({
        json: {
          subscriptions: [1, 2].map((i) => ({
            id: String(10000000 + i),
            name: `List ${i}`,
            url: `https://test.example/${i}`,
            enable: true,
            interface: "eth0",
            interval: 86400,
            rules: [],
          })),
        },
      }),
    );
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
  });

  test(`interface list stays clickable over the next group (${viewport.width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize(viewport);
    await page.route("**/auth", (route) => route.fulfill({ json: { enabled: false } }));
    await page.route("**/groups?with_rules=true", (route) =>
      route.fulfill({ json: { groups: [] } }),
    );
    await page.route("**/interfaces", (route) =>
      route.fulfill({
        json: {
          interfaces: Array.from({ length: 8 }, (_, i) => ({
            id: `eth${i}`,
            name: `Network ${i}`,
          })),
        },
      }),
    );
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
