import { expect, test, type Page } from "@playwright/test";

import { group, openApp, openSubscriptions, rule, subscription } from "./mock-api";

const dialogOf = (page: Page) => page.getByRole("dialog");

/** Opens the preview of a file with these groups. */
async function chooseConfig(page: Page, names: string[]) {
  const groups = names.map((name, i) => group({ id: `0000000${i}`, name, rules: [rule(i)] }));
  await page.locator(".group-controls input[type=file]").setInputFiles({
    name: "groups.mtrickle",
    mimeType: "application/json",
    buffer: Buffer.from(JSON.stringify({ groups })),
  });
  await expect(dialogOf(page)).toBeVisible();
}

const groupNames = (page: Page) =>
  page
    .locator("input.group-name")
    .evaluateAll((inputs: HTMLInputElement[]) => inputs.map((input) => input.value));

test("only the chosen groups of a file are imported", async ({ page }) => {
  await openApp(page, { groups: [group({ name: "Old" })] });
  await chooseConfig(page, ["One", "", "Three"]);
  const dialog = dialogOf(page);
  await expect(dialog).toContainText("groups.mtrickle");
  // A group without a name is shown by its number.
  const option = (name: string) => dialog.getByRole("checkbox", { name });
  const count = dialog.locator(".selected-count");
  await expect(count).toHaveText("3 / 3");

  await dialog.getByRole("button", { name: "Reset", exact: true }).click();
  await expect(count).toHaveText("0 / 3");
  await expect(option("One")).not.toBeChecked();
  const warning = dialog.getByText("Select at least one group");
  await expect(warning).toHaveCount(0);
  await dialog.getByRole("button", { name: "Import", exact: true }).click();
  await expect(warning).toBeVisible();

  await dialog.getByText("Three", { exact: true }).click();
  await expect(option("Three")).toBeChecked();
  // The box and its mark are drawn beside the real checkbox.
  const box = (name: string) => option(name).locator("+ .box");
  await expect(box("Three").locator("svg")).toHaveCSS("opacity", "1");
  await expect(box("One").locator("svg")).toHaveCSS("opacity", "0");
  const colour = (name: string) => box(name).evaluate((el) => getComputedStyle(el).backgroundColor);
  expect(await colour("Three")).not.toBe(await colour("One"));
  await expect(warning).toHaveCount(0);
  await option("Group 2").focus();
  await page.keyboard.press("Space");
  await expect(option("Group 2")).toBeChecked();
  await expect(count).toHaveText("2 / 3");
  await dialog.getByRole("button", { name: "All", exact: true }).click();
  await expect(option("One")).toBeChecked();
  await dialog.getByText("One", { exact: true }).click();
  await expect(option("One")).not.toBeChecked();
  await dialog.getByRole("button", { name: "Import", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect.poll(() => groupNames(page)).toEqual(["", "Three", "Old"]);
});

test("a closed import of a file changes nothing and the next one starts afresh", async ({
  page,
}) => {
  await openApp(page, { groups: [group({ name: "Old" })] });
  const dialog = dialogOf(page);
  for (const close of [
    () => dialog.getByRole("button", { name: "Cancel", exact: true }).click(),
    () => dialog.getByRole("button", { name: "Close", exact: true }).click(),
    () => page.keyboard.press("Escape"),
    () => page.mouse.click(5, 300),
  ]) {
    await chooseConfig(page, ["One", "Two"]);
    await expect(dialog.locator(".selected-count")).toHaveText("2 / 2");
    await expect(dialog.getByRole("switch")).not.toBeChecked();
    await dialog.getByText("One", { exact: true }).click();
    await dialog.getByRole("switch").click();
    await close();
    await expect(dialog).toHaveCount(0);
  }
  expect(await groupNames(page)).toEqual(["Old"]);
  await expect(page.locator("#save-changes")).toHaveAccessibleName("No changes to save");
});

test("rules are imported from the menu of a group on a phone", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openApp(page, {
    groups: ["First", "Second"].map((name, i) => group({ id: `0000000${i}`, name, rules: [] })),
  });
  await page.locator(".group [data-dropdown-menu-trigger]").nth(1).click();
  await page.getByText("Import Rule List", { exact: true }).click();
  const dialog = dialogOf(page);
  const field = dialog.locator("textarea");
  await expect(field).toBeFocused();
  // Nothing to import: the dialog stays.
  await dialog.getByRole("button", { name: "Import", exact: true }).click();
  await expect(field).toHaveClass(/invalid/);
  await dialog.locator("textarea").fill("one.example");
  await dialog.getByRole("button", { name: "Import", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.locator(".group").nth(1).locator(".pattern-input")).toHaveValue("one.example");
  await expect(page.locator(".group").nth(0).locator(".rule")).toHaveCount(0);
});

/** Opens the page of subscriptions; `answers` tells what the download of a list returns. */
async function openAddDialog(page: Page, answers: { rules: unknown[] | null }) {
  const interfaces = [{ id: "eth0" }, { id: "wg0", name: "VPN" }];
  await openApp(page, { interfaces, subscriptions: [subscription({ name: "Old" })] });
  await openSubscriptions(page);
  const urls: string[] = [];
  await page.route("**/subscriptions/rules?url=**", (route) => {
    urls.push(new URL(route.request().url()).searchParams.get("url")!);
    return answers.rules
      ? route.fulfill({ json: { rules: answers.rules } })
      : route.fulfill({ status: 502, json: { error: "source is unavailable" } });
  });
  const added: any[] = [];
  await page.route("**/subscriptions?scoped=true", (route) => {
    added.push(route.request().postDataJSON());
    return route.fulfill({ json: { subscription: added.at(-1) } });
  });
  await page.locator('[data-value="Add Subscription"] button').click();
  return { dialog: dialogOf(page), urls, added };
}

test("a subscription can be added with the keyboard alone", async ({ page }) => {
  const answers: { rules: unknown[] | null } = { rules: null };
  const { dialog, urls, added } = await openAddDialog(page, answers);
  const error = dialog.locator(".helper-text.visible");
  const url = dialog.locator("#sub-url");
  await expect(url).toBeFocused();
  await expect(dialog.getByText("Failed to fetch rules")).toBeHidden();
  // Enter does nothing while the address cannot be used.
  for (const address of ["", "ftp://new.example/list", subscription().url]) {
    await url.fill(address);
    await url.press("Enter");
  }
  await expect(error).toHaveText("Subscription already exists");
  await expect(dialog.getByRole("button", { name: "Next", exact: true })).toBeDisabled();
  expect(urls).toEqual([]);

  await url.fill("https://new.example/list");
  await expect(error).toHaveCount(0);
  await url.press("Enter");
  await expect(error).toHaveText("Failed to fetch rules");
  await url.fill("https://new.example/list?a=1");
  await expect(error).toHaveCount(0);
  answers.rules = [rule(1), rule(2), rule(3, { type: "subnet", rule: "192.0.2.0/24" })];
  await url.press("Enter");
  await expect(dialog.locator("#sub-name")).toBeFocused();
  expect(urls).toEqual(["https://new.example/list", "https://new.example/list?a=1"]);
  await expect(dialog.locator(".rules-count-row")).toHaveText(/Found rules: 3\s+\(2 .+, 1 .+\)/);

  await page.keyboard.type("New feed");
  await page.keyboard.press("Enter");
  await expect(dialog).toHaveCount(0);
  await expect(page.locator(".subscription-name").last()).toHaveValue("New feed");
  expect(added).toHaveLength(1);
  expect(added[0]).toMatchObject({
    name: "New feed",
    url: "https://new.example/list?a=1",
    interface: "eth0",
    interval: 86400,
  });
  expect(added[0].rules).toHaveLength(3);
});

test("after a failed download the address can be corrected at once", async ({ page }) => {
  await page.clock.install();
  const answers: { rules: unknown[] | null } = { rules: null };
  const { dialog, urls } = await openAddDialog(page, answers);
  const error = dialog.locator(".helper-text.visible");
  await page.keyboard.type("https://new.example/lis");
  await page.keyboard.press("Enter");
  await expect(error).toHaveText("Failed to fetch rules");
  // The message waits for an edit or another attempt.
  await page.clock.fastForward(60_000);
  await expect(error).toBeVisible();
  const next = dialog.getByRole("button", { name: "Next", exact: true });
  await expect(next).toHaveClass(/fail/);
  let answer = () => {};
  await page.route(
    "**/subscriptions/rules?url=**",
    async (route) => {
      await new Promise<void>((resolve) => (answer = resolve));
      await route.fallback();
    },
    { times: 1 },
  );
  await page.keyboard.press("Enter");
  await expect(next).toBeDisabled();
  await expect(error).toHaveCount(0);
  await page.keyboard.type("ignored");
  await page.keyboard.press("Enter");
  answer();
  await expect(error).toBeVisible();
  expect(urls).toHaveLength(2);
  answers.rules = [rule(1)];
  await page.keyboard.type("t");
  await expect(error).toHaveCount(0);
  await page.keyboard.press("Enter");
  await expect(dialog.locator("#sub-name")).toBeFocused();
  expect(urls.at(-1)).toBe("https://new.example/list");
});

test("a closed dialog for a new subscription starts afresh", async ({ page }) => {
  const answers: { rules: unknown[] | null } = { rules: null };
  const { dialog, added } = await openAddDialog(page, answers);
  const url = dialog.locator("#sub-url");
  const name = dialog.locator("#sub-name");
  const next = dialog.getByRole("button", { name: "Next", exact: true });
  const reopen = async () => {
    await page.keyboard.press("Escape");
    await expect(dialog).toHaveCount(0);
    await page.locator('[data-value="Add Subscription"] button').click();
    await expect(url).toHaveValue("");
    await expect(dialog.locator(".helper-text.visible")).toHaveCount(0);
  };
  await url.fill("https://new.example/list");
  await next.click();
  await expect(dialog.getByText("Failed to fetch rules")).toBeVisible();
  await reopen();
  answers.rules = [rule(1)];
  await url.fill("https://new.example/list");
  await next.click();
  await name.fill("New feed");
  await reopen();
  await url.fill("https://new.example/list");
  await next.click();
  await expect(name).toHaveValue("");
  expect(added).toEqual([]);
});

test("the chosen interval and interface belong to the added subscription only", async ({
  page,
}) => {
  const { dialog, added } = await openAddDialog(page, { rules: [rule(1)] });
  const open = async (address: string) => {
    await dialog.locator("#sub-url").fill(address);
    await dialog.getByRole("button", { name: "Next", exact: true }).click();
    await expect(dialog.locator(".rules-count-row")).toContainText("Found rules: 1");
  };
  await open("https://new.example/1");
  // Enter in a menu chooses an option and does not add the subscription yet.
  await dialog.locator(".interval-select [data-select-trigger]").focus();
  await page.keyboard.press("Enter");
  await page.getByRole("option", { name: "week", exact: true }).hover();
  await page.keyboard.press("Enter");
  await expect(dialog.locator(".interval-select")).toContainText("week");
  await dialog.locator(".interface-select [data-select-trigger]").click();
  await page.getByRole("option", { name: /^wg0/ }).click();
  await expect(dialog).toBeVisible();
  expect(added).toEqual([]);
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.locator(".subscription-panel")).toHaveCount(2);

  await page.locator('[data-value="Add Subscription"] button').click();
  await open("https://new.example/2");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.locator(".subscription-panel")).toHaveCount(3);
  expect(added.map((item) => [item.interval, item.interface])).toEqual([
    [604800, "wg0"],
    [86400, "eth0"],
  ]);
});

test("a list without rules cannot be added", async ({ page }) => {
  const { dialog, added } = await openAddDialog(page, { rules: [] });
  await dialog.locator("#sub-url").fill("https://new.example/list");
  await dialog.locator("#sub-url").press("Enter");
  await expect(dialog.locator("#sub-name")).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(dialog.getByRole("button", { name: "Add", exact: true })).toBeDisabled();
  expect(added).toEqual([]);
});

test("the interval of a subscription is changed in its panel", async ({ page }) => {
  // Hand-edited intervals stay as they are, and a missing one is a day.
  const intervals = [3600, 12345, undefined];
  const puts = await openApp(page, {
    subscriptions: intervals.map((interval, i) =>
      subscription({ id: `1000000${i}`, interval: interval as number }),
    ),
  });
  await openSubscriptions(page);
  const triggers = page.locator(".update-interval [data-select-trigger]");
  await expect(triggers.nth(0)).toContainText("hour");
  await expect(triggers.nth(1)).toContainText("12345");
  await expect(triggers.nth(2)).toContainText("day");
  const save = page.locator("#save-subscriptions");
  await expect(save).toHaveAccessibleName("No changes to save");
  await triggers.nth(0).click();
  await page.getByRole("option", { name: "6 hours", exact: true }).click();
  await save.click();
  await expect
    .poll(() => puts.at(-1)?.subscriptions.map((item: any) => item.interval))
    .toEqual([21600, 12345, undefined]);
});
