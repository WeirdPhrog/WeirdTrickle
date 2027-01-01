import { expect, test, type Page } from "@playwright/test";

import type { Rule } from "../../src/types";
import * as api from "./mock-api";
import { openApp, openSubscriptions } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

const rule = (index: number, pattern: string, name = "") =>
  api.rule(index, { rule: pattern, name });
const group = (id: string, name: string, rules: Rule[]) => api.group({ id, name, rules });
const feed = (id: string, name: string, pattern: string) =>
  api.subscription({
    id,
    name,
    url: `https://${name.toLowerCase()}.example/list`,
    rules: [rule(1, pattern)],
  });

/** Leaves time for the search to run after every key, as slow typing does. */
async function press(page: Page, ...keys: string[]) {
  for (const key of keys) {
    await page.keyboard.press(key);
    await page.waitForTimeout(250);
  }
}

test("a rule found by search stays editable when it stops matching", async ({ page }) => {
  const puts = await openApp(page, {
    groups: [group("abcdef12", "Work", [rule(1, "old-site.com"), rule(2, "other.example")])],
  });
  const groups = new GroupsPage(page);
  await page.locator(".group [data-collapsible-trigger]").click();
  await groups.search("old-site.com");
  await expect(page.locator(".rule")).toHaveCount(1);

  await page.locator(".pattern-input").click();
  await press(page, "End", "Backspace", "Backspace", "Backspace", "o", "r", "g");
  await expect(page.locator(".pattern-input")).toBeFocused();
  await expect(page.locator(".pattern-input")).toHaveValue("old-site.org");
  await expect(page.locator(".rule")).toHaveCount(1);

  await page.keyboard.press("Control+s");
  await expect.poll(() => puts.at(-1)?.groups[0].rules[0].rule).toBe("old-site.org");

  // Another change searches again and keeps it.
  await groups.addRuleToGroup(0);
  await expect(page.locator(".rule")).toHaveCount(2);
  await expect(page.locator(".pattern-input").last()).toHaveValue("old-site.org");

  // A new query starts from the current values.
  await groups.search("other");
  await expect(page.locator(".rule")).toHaveCount(1);
  await expect(page.locator(".pattern-input")).toHaveValue("other.example");
});

test("names stay editable during a search without showing more rules", async ({ page }) => {
  const puts = await openApp(page, {
    groups: [
      group("abcdef12", "Streaming", [rule(1, "one.example"), rule(2, "two.example")]),
      group("abcdef13", "Shops", [rule(3, "stream.example"), rule(4, "four.example")]),
    ],
  });
  // Groups render one after another, and all() does not wait for them.
  const triggers = page.locator(".group [data-collapsible-trigger]");
  await expect(triggers).toHaveCount(2);
  for (const trigger of await triggers.all()) await trigger.click();
  await new GroupsPage(page).search("stream");
  const first = page.locator(".group-wrapper").first();
  const second = page.locator(".group-wrapper").last();
  await expect(first.locator(".rule")).toHaveCount(2);
  await expect(second.locator(".rule")).toHaveCount(1);

  // Found by its name.
  await first.locator(".group-name").click();
  await press(page, "Control+a", "T", "V");
  await expect(first.locator(".group-name")).toBeFocused();
  await expect(first.locator(".rule")).toHaveCount(2);

  // Found by one of its rules.
  await second.locator(".group-name").click();
  await press(page, "End", "2");
  await expect(second.locator(".group-name")).toBeFocused();
  await expect(second.locator(".rule")).toHaveCount(1);

  await page.keyboard.press("Control+s");
  await expect
    .poll(() => puts.at(-1)?.groups.map((item: any) => item.name))
    .toEqual(["TV", "Shops2"]);

  // Another change searches again, and both still show the same rules.
  await new GroupsPage(page).deleteRule(1, 0);
  await expect(second.locator(".rule")).toHaveCount(0);
  await expect(second).toBeVisible();
  await expect(first.locator(".rule")).toHaveCount(2);
  await new GroupsPage(page).search("tv");
  await expect(second).toBeHidden();
  await expect(first).toBeVisible();
});

test("editing on a later page of search results stays on that page", async ({ page }) => {
  await openApp(page, {
    groups: [
      group(
        "abcdef12",
        "Large",
        Array.from({ length: 101 }, (_, i) => rule(i + 1, `cdn${i + 1}.example.com`)),
      ),
    ],
  });
  const groups = new GroupsPage(page);
  await page.locator(".group [data-collapsible-trigger]").click();
  await groups.search("example");
  const nextPage = page.getByRole("button", { name: "Next Page" });
  await nextPage.click();
  const input = page.locator('.rule[data-index="60"] .pattern-input');
  await input.click();
  await press(page, "Home", "a", "-");
  await expect(input).toBeFocused();
  await expect(input).toHaveValue("a-cdn61.example.com");

  // The last page disappears with its only rule. Do not jump to the first one.
  await nextPage.click();
  await expect(page.locator(".rule")).toHaveCount(1);
  await groups.deleteRule(0, 100);
  await expect(page.locator('.rule[data-index="99"]')).toBeVisible();

  await groups.searchInput.fill("");
  await expect(page.locator(".rule")).toHaveCount(50);
  await groups.addRuleToGroup(0);
  await expect(page.locator('.rule[data-index="0"] .name input')).toBeFocused();
});

test("a subscription found by its address stays visible while it is replaced", async ({ page }) => {
  await openApp(page, { subscriptions: [feed("11111111", "Lists", "one.example")] });
  await openSubscriptions(page);
  await page.locator("[data-page-search]:visible").fill("lists.example");
  const url = page.locator(".subscription-url-input");
  await url.click();
  await press(page, "Control+a", "h");
  await expect(url).toBeFocused();
  await expect(page.locator(".subscription-header")).toBeInViewport();
  await expect(page.getByText("No matches found")).toHaveCount(0);
});

test("repeating a search does not bring back rows that stopped matching", async ({ page }) => {
  await openApp(page, {
    groups: [group("abcdef12", "Work", [rule(1, "old-site.com"), rule(2, "old-shop.com")])],
    subscriptions: [feed("11111111", "Lists", "one.example")],
  });
  const groups = new GroupsPage(page);
  await page.locator(".group [data-collapsible-trigger]").click();
  await groups.search("old-");
  await page.locator(".pattern-input").first().fill("new-site.com");
  await expect(page.locator(".rule")).toHaveCount(2);

  await groups.searchInput.fill("");
  await page.waitForTimeout(250);
  await groups.searchInput.fill("old-");
  await expect(page.locator(".rule")).toHaveCount(1);
  await expect(page.locator(".pattern-input")).toHaveValue("old-shop.com");

  await openSubscriptions(page);
  const search = page.locator("[data-page-search]:visible");
  await search.fill("lists.example");
  await page.locator(".subscription-url-input").fill("https://other.test/a.txt");
  await page.waitForTimeout(250);
  await expect(page.locator(".subscription-header")).toBeVisible();
  // Typing on and back again within the search delay also counts.
  await search.press("End");
  await page.keyboard.type("x");
  await page.keyboard.press("Backspace");
  await expect(page.getByText("No matches found")).toBeVisible();
});

test("rules and groups added during a search get focus and keep it", async ({ page }) => {
  await openApp(page, {
    groups: [
      group("abcdef12", "Hidden", [rule(1, "one.example")]),
      group("abcdef13", "Work", [rule(2, "two.example"), rule(3, "found.example")]),
    ],
  });
  const groups = new GroupsPage(page);
  await groups.search("found");
  await expect(page.locator(".group:visible")).toHaveCount(1);
  await page.locator(".group:visible [data-collapsible-trigger]").click();
  await expect(page.locator(".rule:visible")).toHaveCount(1);

  await groups.addRuleToGroup(1);
  const name = page.locator('.rule[data-index="0"] .name input:visible');
  await expect(name).toBeFocused();
  await page.waitForTimeout(400);
  await expect(name).toBeFocused();
  await expect(page.locator(".rule:visible")).toHaveCount(2);

  await groups.createGroup();
  const groupName = page.locator('.group-header[data-group-index="0"] .group-name');
  await expect(groupName).toBeFocused();
  await page.waitForTimeout(400);
  await expect(groupName).toBeFocused();
  await expect(page.locator(".group:visible")).toHaveCount(2);

  // A new group shows all its rules, also those that do not match.
  const added = page.locator(".group:visible").first();
  await added.locator('[data-value="Import Rule List"] button').click();
  await page.locator("[data-dialog-content] textarea").fill("new.example");
  await page.keyboard.press("Control+Enter");
  await expect(added.locator(".pattern-input")).toHaveCount(2);
  await expect(added.locator(".pattern-input").first()).toHaveValue("new.example");
  await page.waitForTimeout(400);
  await expect(added.locator(".pattern-input")).toHaveCount(2);
});

test("a rule added during a search stays visible in the group it is moved to", async ({ page }) => {
  await openApp(page, {
    groups: [
      group("abcdef12", "From", [rule(1, "found.example")]),
      group("abcdef13", "To", [rule(2, "found.test"), rule(3, "hidden.test")]),
    ],
  });
  const groups = new GroupsPage(page);
  const shown = page.locator(".group-wrapper");
  await expect(shown).toHaveCount(2);
  for (const index of [0, 1]) await shown.nth(index).locator("[data-collapsible-trigger]").click();
  await groups.search("found");
  await groups.addRuleToGroup(0);
  await groups.setRulePattern(0, 0, "added.example");
  await shown
    .first()
    .locator('.rule[data-index="0"] .grip')
    .dragTo(shown.last().locator(".group-header"));
  const patterns = shown.last().locator(".pattern-input");
  await expect(patterns).toHaveCount(2);
  await page.waitForTimeout(400);
  await expect(patterns.first()).toHaveValue("added.example");
  await expect(patterns.last()).toHaveValue("found.test");
  await expect(shown.first().locator(".pattern-input")).toHaveCount(1);
});

test("a subscription added during a search is shown as the backend returns it", async ({
  page,
}) => {
  await openApp(page, {
    revision: "rev1",
    subscriptions: [
      feed("11111111", "First", "first.test"),
      feed("22222222", "Second", "second.test"),
    ],
  });
  await page.route("**/subscriptions/rules?url=**", (route) =>
    route.fulfill({ json: { rules: [rule(1, "third.test")] } }),
  );
  const requests: URL[] = [];
  await page.route(/\/subscriptions(\?.*)?$/, (route) => {
    const request = route.request();
    if (request.method() !== "POST") return route.fallback();
    requests.push(new URL(request.url()));
    const subscription = { ...request.postDataJSON(), name: "From the backend" };
    return route.fulfill({ json: { revision: "rev2", subscription } });
  });
  await openSubscriptions(page);
  await page.locator("[data-page-search]:visible").fill("first");
  const shown = page.locator(".subscription-wrapper:visible .subscription-name");
  await expect(shown).toHaveCount(1);
  await page.locator('[data-value="Add Subscription"] button').click();
  await page.locator("#sub-url").fill("https://third.example/list");
  const dialog = page.locator("[data-dialog-content]");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await dialog.locator("#sub-name").fill("Third");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(shown).toHaveCount(2);
  await page.waitForTimeout(400);
  await expect(shown.last()).toHaveValue("From the backend");
  expect(requests.map(({ searchParams }) => Object.fromEntries(searchParams))).toEqual([
    { revision: "rev1", scoped: "true" },
  ]);
});

for (const action of ["deleted", "moved"]) {
  test(`a rule with the ID of one that was ${action} is shown only if it matches`, async ({
    page,
  }) => {
    await openApp(page, {
      groups: [
        group("abcdef12", "First", [rule(1, "found.example"), rule(2, "found.test")]),
        // Found by its name, so that it shows the rule that does not match.
        group("abcdef13", "Found", [rule(1, "other.test")]),
      ],
    });
    const groups = new GroupsPage(page);
    const [first, second] = [0, 1].map((i) => page.locator(".group-wrapper").nth(i));
    await expect(page.locator(".group-wrapper")).toHaveCount(2);
    for (const card of [first, second]) await card.locator("[data-collapsible-trigger]").click();
    await groups.search("found");
    await expect(first.locator(".rule")).toHaveCount(2);

    // Focus keeps a rule visible while it is edited.
    await first.locator(".pattern-input").first().click();
    if (action === "deleted") await groups.deleteRule(0, 0);
    else await first.locator(".grip").first().dragTo(second.locator(".group-header"));
    await expect(first.locator(".pattern-input")).toHaveCount(1);

    await second.locator(".grip").last().dragTo(first.locator(".group-header"));
    await expect(second.locator(".rule")).toHaveCount(action === "deleted" ? 0 : 1);
    await page.waitForTimeout(400);
    await expect(first.locator(".pattern-input")).toHaveCount(1);
    await expect(first.locator(".pattern-input")).toHaveValue("found.test");
    await groups.searchInput.fill("");
    await expect(first.locator(".pattern-input")).toHaveCount(2);
    await expect(first.locator(".pattern-input").first()).toHaveValue("other.test");
  });
}
