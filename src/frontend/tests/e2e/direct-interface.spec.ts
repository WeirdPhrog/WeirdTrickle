import { expect, test } from "@playwright/test";

import { group, mockApi, subscription } from "./mock-api";

const interfaces = [
  { id: "blackhole" },
  { id: "direct" },
  { id: "wg1", name: "Second VPN" },
  { id: "wg0", name: "My VPN" },
];

test("groups can bypass VPN routing; subscriptions cannot", async ({ page }) => {
  const puts = await mockApi(page, {
    interfaces,
    groups: [group({ interface: "wg0" })],
    subscriptions: [subscription({ interface: "wg0" })],
  });
  await page.goto("/");

  const optionLabels = () => page.locator('[role="option"] .option-label').allInnerTexts();
  const groupInterface = page.locator(".group-actions [data-select-trigger]").first();
  await groupInterface.click();
  // "No VPN" first, "blackhole" last, tunnels in the server's order.
  await expect.poll(optionLabels).toEqual(["No VPN", "wg1", "wg0", "blackhole"]);
  await page.getByRole("option", { name: /^No VPN/ }).click();
  await expect(groupInterface).toContainText("No VPN");
  await expect(groupInterface).toContainText("System route");
  await page.locator("#save-changes").click();
  await expect.poll(() => puts.at(-1)?.groups[0].interface).toBe("direct");

  const corner = page.getByRole("button", { name: /^Select item/ });
  const bulkInterface = page
    .getByRole("region", { name: "Bulk actions" })
    .getByRole("button", { name: "Interface", exact: true });
  await corner.click();
  await bulkInterface.click();
  await expect.poll(optionLabels).toEqual(["No VPN", "wg1", "wg0", "blackhole"]);
  await page.keyboard.press("Escape");

  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await corner.click();
  await bulkInterface.click();
  await expect.poll(optionLabels).toEqual(["wg1", "wg0", "blackhole"]);
  await page.keyboard.press("Escape");
  await page.locator(".subscription-interface [data-select-trigger]").first().click();
  await expect.poll(optionLabels).toEqual(["wg1", "wg0", "blackhole"]);
  await expect(page.getByRole("option", { name: /^No VPN/ })).toHaveCount(0);
  await expect(page.getByRole("option", { name: "direct", exact: true })).toHaveCount(0);
});
