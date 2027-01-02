import { expect, test, type Page } from "@playwright/test";

import { group, mockApi, openApp, openSubscriptions, rule, subscription } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

// Both see all cards in their order, also those that a search hides.
const names = (page: Page) =>
  page
    .locator("input.group-name, input.subscription-name")
    .evaluateAll((inputs: HTMLInputElement[]) => inputs.map((input) => input.value));
const selected = (page: Page) =>
  page
    .locator('.selection-tail[aria-pressed="true"]')
    .evaluateAll((buttons) => buttons.map((b) => b.ariaLabel!.replace("Select item: ", "")));

const cards = (...list: string[]) =>
  list.map((name, i) =>
    group({ id: `0000000${i}`, name, rules: [rule(i, { name: `r-${name}` })] }),
  );

for (const kind of ["groups", "subscriptions"] as const) {
  test(`${kind}: select all during a search takes only the shown ones`, async ({ page }) => {
    const items = ["Alpha", "Beta one", "Beta two"].map((name, i) => {
      const fields = { id: `0000000${i}`, name };
      return kind === "groups" ? group(fields) : subscription(fields);
    });
    await openApp(page, { [kind]: items });
    if (kind === "subscriptions") await openSubscriptions(page);
    await page.locator("[data-page-search]:visible").fill("beta");
    const shown = page.locator(".group-wrapper:visible, .subscription-wrapper:visible");
    await expect(shown).toHaveCount(2);
    await shown.first().hover();
    await page.getByRole("button", { name: "Select item: Beta one", exact: true }).click();
    const bar = page.getByRole("region", { name: "Bulk actions" });
    await bar.getByRole("button", { name: "Select all" }).click();
    await expect.poll(() => selected(page)).toEqual(["Beta one", "Beta two"]);
    await expect(bar.getByRole("status")).toContainText("2 selected");
  });
}

for (const kind of ["groups", "subscriptions"] as const) {
  test(`${kind}: the keyboard does not reach cards that a search hides`, async ({ page }) => {
    const items = ["Alpha", "Needle", "Gamma"].map((name, i) => {
      const fields = { id: `0000000${i}`, name };
      return kind === "groups" ? group(fields) : subscription(fields);
    });
    await openApp(page, { [kind]: items });
    if (kind === "subscriptions") await openSubscriptions(page);
    await page.locator("[data-page-search]:visible").fill("needle");
    await expect(page.locator(".selection-frame:visible")).toHaveCount(1);
    const focusedCard = () =>
      page.evaluate(() => {
        const card = document.activeElement?.closest(".selection-frame");
        return card?.querySelector<HTMLInputElement>('input[type="text"]')?.value;
      });
    // The corner is the last control of a card, the bar of its header is the first.
    const corner = page.getByRole("button", { name: "Select item: Needle", exact: true });
    await corner.focus();
    expect(await focusedCard()).toBe("Needle");
    await page.keyboard.press("Tab");
    expect(await focusedCard()).toBeUndefined();
    await corner.focus();
    for (let i = 0; i < 30 && (await focusedCard()) === "Needle"; i++) {
      await page.keyboard.press("Shift+Tab");
    }
    expect(await focusedCard()).toBeUndefined();
  });
}

for (const kind of ["groups", "subscriptions"] as const) {
  test(`${kind}: deleting the selected ones keeps the others`, async ({ page }) => {
    page.on("dialog", (dialog) => dialog.accept());
    const items = ["Alpha", "Beta", "Gamma", "Delta"].map((name, i) => {
      const fields = { id: `0000000${i}`, name };
      return kind === "groups" ? group(fields) : subscription(fields);
    });
    const puts = await openApp(page, { [kind]: items });
    if (kind === "subscriptions") await openSubscriptions(page);
    for (const index of [0, 2]) {
      await page.locator(".selection-frame").nth(index).hover();
      await page.getByRole("button", { name: `Select item: ${items[index].name}` }).click();
    }
    await page.getByRole("button", { name: "Delete selected", exact: true }).click();
    await expect.poll(() => names(page)).toEqual(["Beta", "Delta"]);
    await expect(page.getByRole("region", { name: "Bulk actions" })).toHaveCount(0);
    await page.locator(kind === "groups" ? "#save-changes" : "#save-subscriptions").click();
    await expect
      .poll(() => puts.at(-1)?.[kind].map((item: any) => item.name))
      .toEqual(["Beta", "Delta"]);
  });
}

for (const kind of ["groups", "subscriptions"] as const) {
  test(`${kind}: refusing a deletion changes nothing and Escape clears the selection`, async ({
    page,
  }) => {
    const questions: string[] = [];
    page.on("dialog", async (dialog) => {
      questions.push(dialog.message());
      await dialog.dismiss();
    });
    const all = ["Alpha", "Beta", "Gamma"];
    const items = all.map((name, i) => {
      const fields = { id: `0000000${i}`, name };
      return kind === "groups" ? group(fields) : subscription(fields);
    });
    await openApp(page, { [kind]: items });
    if (kind === "subscriptions") await openSubscriptions(page);
    const title = kind === "groups" ? "Delete Group" : "Delete Subscription";
    await page.locator(`[data-value="${title}"] button`).first().click();
    await expect.poll(() => questions.length).toBe(1);
    const note = "Deletions take effect when you save.";
    expect(questions[0]).toBe(`Delete this ${kind.slice(0, -1)}?\n${note}`);

    for (const index of [0, 2]) {
      await page.locator(".selection-frame").nth(index).hover();
      await page.getByRole("button", { name: `Select item: ${all[index]}` }).click();
    }
    await page.getByRole("button", { name: "Delete selected", exact: true }).click();
    await expect.poll(() => questions.length).toBe(2);
    expect(questions[1]).toBe(`Delete selected items? (2)\n${note}`);
    expect(await names(page)).toEqual(all);
    expect(await selected(page)).toEqual(["Alpha", "Gamma"]);
    const save = page.locator(kind === "groups" ? "#save-changes" : "#save-subscriptions");
    await expect(save).toHaveAccessibleName("No changes to save");

    await page.keyboard.press("Escape");
    await expect(page.getByRole("region", { name: "Bulk actions" })).toHaveCount(0);
    expect(await selected(page)).toEqual([]);
  });
}

for (const kind of ["groups", "subscriptions"] as const) {
  test(`${kind}: no card is shown before all are ready`, async ({ page }) => {
    await page.addInitScript(() => {
      const seen = ((window as any).seen = new Set<string>());
      const look = () => {
        const shown = (selector: string) =>
          [...document.querySelectorAll(selector)].some((element) => element.checkVisibility());
        const loading = shown('.placeholder [data-variant="loading"]');
        if (loading) seen.add("loading");
        if (loading && shown(".selection-frame")) seen.add("cards while loading");
        if (loading && document.querySelector(".selection-frame")) seen.add("hidden cards");
        requestAnimationFrame(look);
      };
      requestAnimationFrame(look);
    });
    const items = Array.from({ length: 40 }, (_, i) => {
      const fields = { id: String(10000000 + i), name: `Card ${i}` };
      return kind === "groups" ? group(fields) : subscription(fields);
    });
    await openApp(page, { [kind]: items });
    if (kind === "subscriptions") await openSubscriptions(page);
    await expect(page.locator(".selection-frame:visible")).toHaveCount(40);
    const seen = await page.evaluate(() => [...(window as any).seen].sort());
    expect(seen).toEqual(["hidden cards", "loading"]);
  });
}

test("the bar of selected items keeps its width when the number gets longer", async ({ page }) => {
  await openApp(page, { groups: cards(..."ABCDEFGHIJKL") });
  await page.locator(".selection-frame").first().hover();
  await page.getByRole("button", { name: "Select item: A", exact: true }).click();
  const bar = page.getByRole("region", { name: "Bulk actions" });
  const width = () => bar.evaluate((node) => (node as HTMLElement).offsetWidth);
  const before = await width();
  await bar.getByRole("button", { name: "Select all" }).click();
  await expect(bar.getByRole("status")).toContainText("12 selected");
  expect(await width()).toBe(before);
});

test("subscriptions are found by name, address and rule", async ({ page }) => {
  const item = (id: string, name: string, url: string, pattern: string) =>
    subscription({ id, name, url, rules: [{ ...subscription().rules[0], rule: pattern }] });
  await openApp(page, {
    subscriptions: [
      item("aa000001", "Alpha", "https://one.example/list", "first.test"),
      item("aa000002", "Beta", "https://two.example/list", "second.test"),
      item("aa000003", "Gamma", "https://three.example/list", "third.test"),
    ],
  });
  await openSubscriptions(page);
  const shown = page.locator(".subscription-wrapper:visible input.subscription-name");
  for (const [query, name] of [
    ["alph", "Alpha"],
    ["TWO.example", "Beta"],
    ["third.", "Gamma"],
  ]) {
    await page.locator("[data-page-search]:visible").fill(query);
    await expect(shown).toHaveCount(1);
    await expect(shown).toHaveValue(name);
  }
});

test("a new search returns to the first page of the rules", async ({ page }) => {
  const rules = Array.from({ length: 160 }, (_, i) => rule(i + 1, { name: `Entry ${i + 1}` }));
  await openApp(page, { groups: [group({ name: "Long", rules })] });
  await page.locator(".group [data-collapsible-trigger]").first().click();
  const next = page.getByRole("button", { name: "Next Page" });
  await next.click();
  await next.click();
  await expect(page.locator(".page-number")).toHaveText("3 / 4");
  await new GroupsPage(page).search("entry");
  await expect(page.locator(".page-number")).toHaveText("1 / 4");
});

test("a group can be dropped before the first group that the search shows", async ({ page }) => {
  await openApp(page, { groups: cards("Alpha", "Beta one", "Beta two") });
  await new GroupsPage(page).search("beta");
  const shown = page.locator(".group-wrapper:visible");
  await expect(shown).toHaveCount(2);
  await shown.nth(1).locator(".group-grip").hover({ trial: true });
  const grip = (await shown.nth(1).locator(".group-grip").boundingBox())!;
  await page.mouse.move(grip.x + grip.width / 2, grip.y + grip.height / 2);
  await page.mouse.down();
  const slot = shown.first().locator(".drop-slot.before");
  const box = (await slot.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2, { steps: 10 });
  await page.mouse.up();
  await expect.poll(() => names(page)).toEqual(["Alpha", "Beta two", "Beta one"]);
});

test("rules are imported into the right group after another was deleted", async ({ page }) => {
  page.on("dialog", (dialog) => dialog.accept());
  await openApp(page, { groups: cards("Alpha", "Beta", "Gamma") });
  await page
    .locator(".group-wrapper")
    .first()
    .locator('[data-value="Delete Group"] button')
    .click();
  await expect.poll(() => names(page)).toEqual(["Beta", "Gamma"]);
  await page
    .locator(".group-wrapper")
    .nth(1)
    .locator('[data-value="Import Rule List"] button')
    .click();
  await page.locator("[data-dialog-content] textarea").fill("new.example.com");
  await page.keyboard.press("Control+Enter");
  const patterns = page.locator(".group-wrapper").nth(1).locator(".rule .pattern input");
  await expect(patterns).toHaveCount(2);
  await expect(patterns.first()).toHaveValue("new.example.com");
  const first = page.locator(".group-wrapper").first();
  await first.locator('[data-value="Expand Group"] button').click();
  await expect(first.locator(".rule")).toHaveCount(1);
});

test("deleting a selected group by its own button updates the selection", async ({ page }) => {
  page.on("dialog", (dialog) => dialog.accept());
  await openApp(page, { groups: cards("Alpha", "Beta", "Gamma") });
  for (const [index, name] of ["Alpha", "Beta"].entries()) {
    await page.locator(".group-wrapper").nth(index).hover();
    await page.getByRole("button", { name: `Select item: ${name}`, exact: true }).click();
  }
  const bar = page.getByRole("region", { name: "Bulk actions" });
  await expect(bar.getByRole("status")).toContainText("2 selected");
  await page
    .locator(".group-wrapper")
    .first()
    .locator('[data-value="Delete Group"] button')
    .click();
  await expect.poll(() => names(page)).toEqual(["Beta", "Gamma"]);
  expect(await selected(page)).toEqual(["Beta"]);
  await expect(bar.getByRole("status")).toContainText("1 selected");
});

test("a list that shrinks after a sync still shows rules", async ({ page }) => {
  const rules = Array.from({ length: 160 }, (_, i) => rule(i + 1));
  await openApp(page, { subscriptions: [subscription({ rules })] });
  await page.route("**/subscriptions/*/sync*", (route) =>
    route.fulfill({ json: { ...subscription(), rules: rules.slice(0, 60), rulesRevision: "new" } }),
  );
  await openSubscriptions(page);
  await page.locator(".action.collapse button").click();
  const next = page.locator(".subscription-panel").getByRole("button", { name: "Next Page" });
  await next.click();
  await next.click();
  await next.click();
  await expect(page.locator(".page-number")).toHaveText("4 / 4");
  await page.locator('[data-value="Sync Subscription"] button').click();
  await expect(page.locator(".page-number")).toHaveText("1 / 2");
  await expect(page.locator(".subscription-rule:visible")).toHaveCount(50);
  await expect(page.locator(".subscription-rule-value").first()).toHaveText("rule1.example.com");
});

test("a sync during a search shows the rules that match now", async ({ page }) => {
  const rules = (...patterns: string[]) => patterns.map((p, i) => rule(i + 1, { rule: p }));
  const before = rules("one.example", "found.example", "two.example");
  await openApp(page, { subscriptions: [subscription({ rules: before })] });
  let after = rules("two.example", "three.example", "four.example", "found.example");
  await page.route("**/subscriptions/*/sync*", (route) =>
    route.fulfill({ json: { ...subscription(), rules: after, rulesRevision: "new" } }),
  );
  await openSubscriptions(page);
  await page.locator(".action.collapse button").click();
  await page.locator("[data-page-search]:visible").fill("found");
  const shown = page.locator(".subscription-rule-value:visible");
  await expect(shown).toHaveText(["found.example"]);
  await page.locator(".subscription-name").click();

  // Every text that appears, also for one frame only.
  const texts = page.evaluate(async () => {
    const texts = new Set<string>();
    document.querySelector<HTMLElement>('[data-value="Sync Subscription"] button')!.click();
    const end = performance.now() + 700;
    while (performance.now() < end) {
      await new Promise(requestAnimationFrame);
      for (const el of document.querySelectorAll(".subscription-rule-value"))
        texts.add(el.textContent!.trim());
    }
    return [...texts];
  });
  expect(await texts).toEqual(["found.example"]);
  await expect(page.locator(".subscription-rule:visible")).toHaveAttribute("data-index", "3");

  // Its name was edited, so it stays even when nothing in it matches any more.
  after = rules("two.example");
  await page.locator('[data-value="Sync Subscription"] button').click();
  await expect(shown).toHaveCount(0);
  await expect(page.locator(".subscription-header")).toBeInViewport();
  await expect(page.getByText("No matches found")).toHaveCount(0);

  // Saving another address loads its rules too.
  after = rules("four.example", "found.again");
  await page.locator(".subscription-url-input").fill("https://other.example/list");
  await page.locator("#save-subscriptions").click();
  await expect(shown).toHaveText(["found.again"]);
});

test("a failed load can be repeated", async ({ page }) => {
  let fail = true;
  await mockApi(page, { groups: cards("Alpha") });
  await page.route("**/groups?with_rules=true", (route) =>
    fail ? route.fulfill({ status: 500, json: { error: "broken" } }) : route.fallback(),
  );
  await page.goto("/");
  await expect(page.getByText("Failed to load groups")).toBeVisible();
  fail = false;
  await page.getByRole("button", { name: "Retry" }).click();
  await expect.poll(() => names(page)).toEqual(["Alpha"]);
});

test("adding a group keeps the page of the others", async ({ page }) => {
  const rules = Array.from({ length: 160 }, (_, i) => rule(i + 1));
  await openApp(page, { groups: [group({ name: "Long", rules })] });
  await page.locator(".group [data-collapsible-trigger]").click();
  await page.getByRole("button", { name: "Next Page" }).click();
  await expect(page.locator(".page-number")).toHaveText("2 / 4");
  await new GroupsPage(page).createGroup();
  await expect(page.locator(".group-wrapper")).toHaveCount(2);
  await expect(page.locator(".page-number")).toHaveText("2 / 4");
});

test("an import keeps the page of the other groups", async ({ page }) => {
  const rules = Array.from({ length: 160 }, (_, i) => rule(i + 1));
  await openApp(page, { groups: [group({ name: "Long", rules })] });
  await page.locator(".group [data-collapsible-trigger]").click();
  await page.getByRole("button", { name: "Next Page" }).click();
  await expect(page.locator(".page-number")).toHaveText("2 / 4");
  await page.locator(".group-controls input[type=file]").setInputFiles({
    name: "groups.mtrickle",
    mimeType: "application/json",
    buffer: Buffer.from(JSON.stringify({ groups: [group({ name: "Imported" })] })),
  });
  await page.getByRole("dialog").getByRole("button", { name: "Import", exact: true }).click();
  await expect.poll(() => names(page)).toEqual(["Imported", "Long"]);
  await expect(page.locator(".page-number")).toHaveText("2 / 4");
});

test("deleting a group during a search never shows groups that do not match", async ({ page }) => {
  page.on("dialog", (dialog) => dialog.accept());
  // Enough rules that searching again takes more than one frame.
  const rules = Array.from({ length: 20000 }, (_, i) => rule(i + 1));
  const [first, second, third, last] = cards("Match A", "Other", "Match B", "Large");
  await openApp(page, { groups: [first, second, third, { ...last, rules }] });
  await new GroupsPage(page).search("match");
  await expect(page.locator(".group-wrapper:visible")).toHaveCount(2);
  const shown = await page.evaluate(async () => {
    const names = new Set<string>();
    document.querySelector<HTMLElement>('[data-value="Delete Group"] button')!.click();
    const end = performance.now() + 700;
    while (performance.now() < end) {
      await new Promise(requestAnimationFrame);
      for (const input of document.querySelectorAll<HTMLInputElement>("input.group-name"))
        if (input.checkVisibility()) names.add(input.value);
    }
    return [...names];
  });
  expect(shown).toEqual(["Match B"]);
});
