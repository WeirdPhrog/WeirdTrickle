import { expect, test } from "@playwright/test";

import { group, mockApi, openApp } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Import Rules Dialog", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);

    await mockApi(page, { groups: [group({ rules: [] })] });
    await groupsPage.goto();
  });

  test("localizes the imported count and subscription search", async ({ page }) => {
    await page.evaluate(() => localStorage.setItem("locale", JSON.stringify({ value: "ru" })));
    await page.reload();
    await page.locator('[data-value="Импортировать список"] button').click();
    await page.locator("[data-dialog-content] textarea").fill("one.example.com\ntwo.example.com");
    await page.keyboard.press("Control+Enter");
    await expect(page.locator(".toast")).toContainText("Импортировано правил: 2");
    await page.getByRole("tab", { name: "Подписки" }).click();
    await expect(page.getByPlaceholder("Поиск по подпискам и правилам...")).toBeAttached();
  });

  async function openImportDialog(page: any) {
    // Locate the import button using the tooltip value wrapper
    const wrapper = page.locator('[data-value="Import Rule List"]');
    const btn = wrapper.locator("button");
    await expect(btn).toBeVisible();
    await btn.click();

    const dialog = page.locator("[data-dialog-content]");
    await expect(dialog).toBeVisible();
    return dialog;
  }

  test("should open dialog and import rules", async ({ page }) => {
    const dialog = await openImportDialog(page);
    await expect(dialog.getByText("Import Rule List")).toBeVisible();

    const textarea = dialog.locator("textarea");
    await expect(textarea).toBeVisible();

    // Type rules
    const rulesText = `example.com
192.168.1.1
*.example.net`;
    await textarea.fill(rulesText);
    await textarea.blur();

    await expect(dialog.locator(".results-view")).toBeVisible();

    // Check badges in results view specifically (avoid count badges in stats)
    await expect(dialog.locator(".results-view .badge", { hasText: "namespace" })).toBeVisible();
    await expect(dialog.locator(".results-view .badge", { hasText: "IPv4" })).toBeVisible();
    await expect(dialog.locator(".results-view .badge", { hasText: "wildcard" })).toBeVisible();

    // Check stats (counts)
    await expect(dialog.locator(".count-badge", { hasText: "namespace" })).toContainText("1");

    // Import
    await dialog.getByRole("button", { name: "Import" }).click();

    // Dialog should close
    await expect(dialog).toBeHidden();

    // Check if rules are added to the group
    await expect(page.locator(".rule")).toHaveCount(3);

    // Verify values
    // pattern input has class .pattern-input
    await expect(page.locator(".rule .pattern-input").nth(0)).toHaveValue("example.com");
    await expect(page.locator(".rule .pattern-input").nth(1)).toHaveValue("192.168.1.1");
    await expect(page.locator(".rule .pattern-input").nth(2)).toHaveValue("*.example.net");
  });

  test("should handle invalid lines", async ({ page }) => {
    const dialog = await openImportDialog(page);
    const textarea = dialog.locator("textarea");

    // "[" is invalid
    await textarea.fill(`[
valid.com`);
    await textarea.blur();

    await expect(dialog.locator(".results-view")).toBeVisible();

    // Check invalid line
    await expect(dialog.locator(".line-row.invalid")).toBeVisible();
    await expect(dialog.locator(".line-row.invalid")).toContainText("[");

    // Check stats
    await expect(dialog.locator(".count-badge", { hasText: "INVALID" })).toBeVisible();

    // Import
    await dialog.getByRole("button", { name: "Import" }).click();

    // Check rules - only valid one should be imported
    await expect(dialog).toBeHidden();
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .pattern-input").first()).toHaveValue("valid.com");
  });

  test("should respect rule type selection", async ({ page }) => {
    const dialog = await openImportDialog(page);
    const textarea = dialog.locator("textarea");

    await textarea.fill("*.example.com");
    await textarea.blur();

    await expect(dialog.locator(".results-view .badge")).toBeVisible();

    const selectTrigger = dialog.locator("[data-select-trigger]");
    await selectTrigger.click();
    await expect(page.getByRole("option", { name: "Regex", exact: true })).toHaveCount(0);

    const option = page.getByRole("option", { name: "Wildcard" });

    await option.click();

    const wildcardBadge = dialog.locator(".results-view .badge", { hasText: "wildcard" });
    await expect(wildcardBadge).toBeVisible({ timeout: 15000 });

    await dialog.getByRole("button", { name: "Import" }).click();

    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule")).toContainText("Wildcard");
  });

  // The press of the mouse opens the preview of the typed rules, which used to move the buttons
  // away from the pointer, so that its release did not click them.
  for (const name of ["Import", "Close"]) {
    test(`"${name}" is clicked at its edge while rules are typed`, async ({ page }) => {
      const dialog = await openImportDialog(page);
      await dialog.locator("textarea").pressSequentially("one.example");
      const box = (await dialog.getByRole("button", { name, exact: true }).boundingBox())!;
      const edge = name === "Import" ? 3 : box.height - 3;
      await page.mouse.move(box.x + box.width / 2, box.y + edge);
      await page.mouse.down();
      await expect(dialog.locator(".count-badge")).toBeVisible();
      await page.waitForTimeout(200);
      await page.mouse.up();
      await expect(dialog).toHaveCount(0);
      await expect(page.locator(".rule")).toHaveCount(name === "Import" ? 1 : 0);
    });
  }

  test("pasting rules opens a preview and edits update the submitted values", async ({ page }) => {
    const dialog = await openImportDialog(page);
    const input = dialog.locator("textarea");
    await input.evaluate((node: HTMLTextAreaElement) => {
      node.value = "old.example";
      node.dispatchEvent(new InputEvent("input", { inputType: "insertFromPaste", bubbles: true }));
    });
    await expect(dialog.locator(".line-text")).toHaveText("old.example");
    await dialog.locator(".results-view").click();
    await input.fill("new.example\nnew.example");
    await page.keyboard.press("Control+Enter");
    await expect(dialog).toBeHidden();
    await expect(page.locator(".rule .pattern-input")).toHaveValue("new.example");
  });

  test("saving as soon as possible sends every batch of imported rules", async ({ page }) => {
    const dialog = await openImportDialog(page);
    const patterns = Array.from({ length: 901 }, (_, i) => "host" + i + ".example");
    await dialog.locator("textarea").fill(patterns.join("\n"));
    await page.route("**/groups?save=true*", (route) => route.fulfill({ json: {} }));
    const saved = page.waitForRequest(
      (req) => req.method() === "PUT" && req.url().includes("/groups?save=true"),
    );
    // Click at the first opportunity, even between two batches on fast machines.
    await page.evaluate(() => {
      const observer = new MutationObserver(() => {
        const save = document.querySelector<HTMLButtonElement>("#save-changes:not(.inactive)");
        if (save && !save.disabled) {
          observer.disconnect();
          save.click();
        }
      });
      observer.observe(document.body, { childList: true, subtree: true, attributes: true });
    });
    await page.keyboard.press("Control+Enter");
    const rules = (await saved).postDataJSON().groups[0].rules;
    expect(rules).toHaveLength(patterns.length);
    expect(rules.map((rule: { rule: string }) => rule.rule)).toEqual(patterns);
  });

  test("auto import ignores comments before splitting on commas", async ({ page }) => {
    const dialog = await openImportDialog(page);
    const input = dialog.locator("textarea");
    await input.fill(
      "# excluded, 198.51.100.0/24\nreal.example # note, fake.example\nok.example,192.0.2.0/24",
    );
    await input.blur();
    await expect(dialog.locator(".results-view .badge")).toHaveText([
      "namespace",
      "namespace",
      "IPv4",
    ]);
    await dialog.getByRole("button", { name: "Import", exact: true }).click();
    const patterns = page.locator(".rule .pattern-input");
    await expect(patterns).toHaveCount(3);
    await expect(patterns.nth(0)).toHaveValue("real.example");
    await expect(patterns.nth(1)).toHaveValue("ok.example");
    await expect(patterns.nth(2)).toHaveValue("192.0.2.0/24");
  });

  test("auto import rejects malformed IPv4 instead of treating it as a namespace", async ({
    page,
  }) => {
    const dialog = await openImportDialog(page);
    const input = dialog.locator("textarea");
    await input.fill("203.0.113.999\n203.0.113.1\n203.0.113.999.example");
    await input.blur();
    await expect(dialog.locator(".results-view .badge")).toHaveText([
      "INVALID",
      "IPv4",
      "namespace",
    ]);
    await dialog.getByRole("button", { name: "Import", exact: true }).click();
    await expect(page.locator(".rule .pattern-input")).toHaveCount(2);
    await expect(page.locator(".rule .pattern-input").first()).toHaveValue("203.0.113.1");
  });

  test("auto import skips unsupported syntax", async ({ page }) => {
    const dialog = await openImportDialog(page);
    await dialog.locator("textarea").fill("example.com\n^(.+)+\\.example\\.com$");
    await dialog.locator("textarea").blur();
    await expect(dialog.locator(".line-row.invalid")).toHaveCount(1);
    await dialog.getByRole("button", { name: "Import", exact: true }).click();
    await expect(dialog).toBeHidden();
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .pattern-input")).toHaveValue("example.com");
  });
});

test("import immediately after a type change uses the current type", async ({ page }) => {
  await openApp(page, { groups: [group({ rules: [] })] });
  await page.locator('[data-value="Import Rule List"] button').click();
  const dialog = page.locator("[data-dialog-content]");
  await dialog.locator("textarea").fill("example.com");
  await dialog.locator("textarea").blur();
  await expect(dialog.locator(".results-view .badge")).toHaveText("namespace");
  await dialog.locator("[data-select-trigger]").click();
  await page.getByRole("option", { name: "Wildcard", exact: true }).click();
  await page.keyboard.press("Control+Enter");
  await expect(dialog).toBeHidden();
  await expect(page.locator(".rule .type")).toContainText("Wildcard");
});

test("closing an import preview leaves the next dialog empty", async ({ page }) => {
  await openApp(page, { groups: [group({ rules: [] })] });
  const importButton = page.locator('[data-value="Import Rule List"] button');
  await importButton.click();
  const dialog = page.locator("[data-dialog-content]");
  await dialog.locator("textarea").fill("old.example.com");
  await dialog.locator("textarea").blur();
  await dialog.locator(".close").click();
  await importButton.click();
  await expect(dialog.locator("textarea")).toBeEnabled();
  await expect(dialog.locator("textarea")).toHaveValue("");
  await dialog.locator("textarea").fill("new.example.com");
  await page.keyboard.press("Control+Enter");
  await expect(dialog).toBeHidden();
  await expect(page.locator(".rule .pattern-input")).toHaveValue("new.example.com");
});
