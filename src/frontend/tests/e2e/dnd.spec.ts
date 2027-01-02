import { expect, test, type Locator, type Page } from "@playwright/test";

import { group, mockApi, openApp, openSubscriptions, rule, subscription } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Drag and Drop", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);
    await mockApi(page);
    await groupsPage.goto();
  });

  test("cancelling a pointer restores selection on desktop and mobile", async ({ page }) => {
    await groupsPage.createGroup();
    const root = page.locator("html");
    const rule = page.locator(".rule").first();
    await rule.locator(".name input").click();
    await expect(rule).toHaveAttribute("draggable", "true");
    for (const width of [1280, 390]) {
      await page.setViewportSize({ width, height: 800 });
      const target = width === 390 ? rule : rule.locator(".grip");
      await target.dispatchEvent("pointerdown");
      await expect(root).toHaveClass(/dnd-possible/);
      await expect(root).toHaveCSS("user-select", "none");
      await target.dispatchEvent("pointercancel");
      await expect(root).not.toHaveClass(/dnd-possible/);
      await expect(root).toHaveCSS("user-select", "auto");
      await expect(rule).toHaveAttribute("draggable", "true");
      await expect(page.locator(".group")).toHaveAttribute("draggable", "true");
    }
  });

  test("should reorder groups", async ({ page }) => {
    // Create Group A
    await groupsPage.createGroup();
    await groupsPage.setGroupName(0, "Group A");

    // Create Group B (added to top)
    await groupsPage.createGroup();
    await groupsPage.setGroupName(0, "Group B");

    // Initial Order: Group B, Group A.
    await expect(
      groupsPage.page.locator(".group-wrapper").nth(0).locator("input.group-name"),
    ).toHaveValue("Group B");
    await expect(
      groupsPage.page.locator(".group-wrapper").nth(1).locator("input.group-name"),
    ).toHaveValue("Group A");

    // Drag Group B to after Group A
    // Source: Grip of first group (Group B)
    const source = groupsPage.page.locator(".group-wrapper").nth(0).locator(".group-grip");

    // Target: Bottom slot of second group (Group A)
    // Note: Slots might be hidden or 0 height until drag starts?
    // Code says opacity 0, but height 1rem. Pointer events none until drag?
    // css: :global(html[data-dnd-scope="group"]) .group-drop-slot { pointer-events: auto; }
    // So we need to start drag first.

    const sourceBox = await source.boundingBox();

    if (!sourceBox) throw new Error("Source grip not found");

    await page.mouse.move(sourceBox.x + sourceBox.width / 2, sourceBox.y + sourceBox.height / 2);
    await page.mouse.down();

    // Now slots should be active.
    const targetGroup = groupsPage.page.locator(".group-wrapper").nth(1);
    const dropSlot = targetGroup.locator(".group-drop-slot--bottom");
    const targetBox = await dropSlot.boundingBox();

    if (!targetBox) throw new Error("Target slot not found");

    await page.mouse.move(targetBox.x + targetBox.width / 2, targetBox.y + targetBox.height / 2, {
      steps: 10,
    });
    await page.mouse.up();

    // Verify order swapped: Group A, Group B
    await expect(
      groupsPage.page.locator(".group-wrapper").nth(0).locator("input.group-name"),
    ).toHaveValue("Group A");
    await expect(
      groupsPage.page.locator(".group-wrapper").nth(1).locator("input.group-name"),
    ).toHaveValue("Group B");
  });

  test("should reorder rules", async ({ page }) => {
    await groupsPage.createGroup();
    // Default rule is Rule 1
    await groupsPage.setRuleName(0, 0, "Rule 1");

    // Add Rule 2 (added to top)
    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 0, "Rule 2");

    // Initial: Rule 2, Rule 1
    await expect(page.locator(".rule").nth(0).locator(".name input")).toHaveValue("Rule 2");
    await expect(page.locator(".rule").nth(1).locator(".name input")).toHaveValue("Rule 1");

    // Drag Rule 2 (top) to after Rule 1 (bottom)
    const source = page.locator(".rule").nth(0).locator(".grip");
    const target = page.locator(".rule").nth(1);

    const sourceBox = await source.boundingBox();
    const targetBox = await target.boundingBox();

    if (!sourceBox || !targetBox) throw new Error("Box not found");

    await page.mouse.move(sourceBox.x + sourceBox.width / 2, sourceBox.y + sourceBox.height / 2);
    await page.mouse.down();

    // Move to bottom half of target to trigger "after" drop edge
    await page.mouse.move(
      targetBox.x + targetBox.width / 2,
      targetBox.y + targetBox.height * 0.75,
      { steps: 10 },
    );
    await page.mouse.up();

    // Verify order swapped: Rule 1, Rule 2
    await expect(page.locator(".rule").nth(0).locator(".name input")).toHaveValue("Rule 1");
    await expect(page.locator(".rule").nth(1).locator(".name input")).toHaveValue("Rule 2");
  });
  test("should move a rule onto an empty group header", async ({ page }) => {
    await groupsPage.createGroup();
    await groupsPage.setRuleName(0, 0, "Moving rule");
    await groupsPage.createGroup();
    await groupsPage.deleteRule(0, 0);
    const target = page.locator(".group-wrapper").nth(0);
    await expect(target.locator(".rule")).toHaveCount(0);
    await page
      .locator(".group-wrapper")
      .nth(1)
      .locator(".grip")
      .dragTo(target.locator(".group-header"));
    await expect(target.locator(".rule .name input")).toHaveValue("Moving rule");
    await expect(page.locator(".group-wrapper").nth(1).locator(".rule")).toHaveCount(0);
  });

  test("should insert a rule first when dropped onto a populated header", async ({ page }) => {
    await groupsPage.createGroup();
    await groupsPage.setRuleName(0, 0, "Moving rule");
    await groupsPage.createGroup();
    await groupsPage.setRuleName(0, 0, "Existing rule");
    await page
      .locator(".group-wrapper")
      .nth(1)
      .locator(".grip")
      .dragTo(page.locator(".group-header").nth(0));
    const rules = page.locator(".group-wrapper").nth(0).locator(".rule .name input");
    await expect(rules.nth(0)).toHaveValue("Moving rule");
    await expect(rules.nth(1)).toHaveValue("Existing rule");
  });
});

test("moving a same-ID rule between groups keeps the list editable and saveable", async ({
  page,
}) => {
  await openApp(page, {
    groups: [
      group({ rules: [rule(1, { name: "Moving" })] }),
      group({ id: "abcdef13", rules: [rule(1, { name: "Existing" })] }),
    ],
  });
  await page.locator(".group [data-collapsible-trigger]").first().click();
  const groups = page.locator(".group-wrapper");
  await groups.first().locator(".rule .grip").dragTo(groups.last().locator(".group-header"));
  await expect(groups.first().locator(".rule")).toHaveCount(0);
  await groups.last().locator("[data-collapsible-trigger]").click();
  const rules = groups.last().locator(".rule");
  await expect(rules).toHaveCount(2);
  await expect(rules.nth(0).locator(".name input")).toHaveValue("Moving");
  await expect(rules.nth(1).locator(".name input")).toHaveValue("Existing");
  expect(await rules.nth(0).getAttribute("data-uuid")).not.toBe(
    await rules.nth(1).getAttribute("data-uuid"),
  );
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
});

test("a rule that got a new ID in another group is unsaved after it returns", async ({ page }) => {
  const puts = await openApp(page, {
    groups: [
      group({ rules: [rule(1, { name: "Moving" })] }),
      group({ id: "abcdef13", rules: [rule(1, { name: "Existing" })] }),
    ],
  });
  const groups = page.locator(".group");
  await groups.first().locator("[data-collapsible-trigger]").click();
  await groups.first().locator(".rule .grip").dragTo(groups.last().locator(".group-header"));
  await expect(groups.first().locator(".rule")).toHaveCount(0);
  await groups.last().locator("[data-collapsible-trigger]").click();
  await groups
    .last()
    .locator(".rule .grip")
    .first()
    .dragTo(groups.first().locator(".group-header"));
  const name = groups.first().locator(".rule .name input");
  await expect(name).toHaveValue("Moving");

  const save = page.locator("#save-changes");
  await expect(save).not.toHaveClass(/inactive/);
  await name.fill("Renamed");
  await name.fill("Moving");
  await expect(save).not.toHaveClass(/inactive/);
  await save.click();
  await expect.poll(() => puts.length).toBe(1);
  expect(puts[0].groups[0].rules[0].id).not.toBe(rule(1).id);
  await expect(save).toHaveClass(/inactive/);
});

/** Moves the pointer onto an element. A height of 0.25 means its upper half. */
async function pointAt(page: Page, element: Locator, height = 0.5) {
  const box = (await element.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height * height, { steps: 5 });
}

async function startDrag(page: Page, element: Locator) {
  // Cards that were just added are still moving.
  await element.hover({ trial: true });
  await pointAt(page, element);
  await page.mouse.down();
}

const values = (inputs: Locator) =>
  inputs.evaluateAll((elements) => elements.map((element) => (element as HTMLInputElement).value));

/** What a drag changes outside the lists. */
const traces = (page: Page) =>
  page.evaluate(() => ({
    classes: document.documentElement.className.match(/dnd-\w+/g) ?? [],
    scope: document.documentElement.getAttribute("data-dnd-scope"),
    select: getComputedStyle(document.documentElement).userSelect,
    marked: document.querySelectorAll(".dragging, .dragover").length,
    fixed: document.querySelectorAll(":scope > body > div[style*='fixed']").length,
    selectable: document.body.dispatchEvent(
      new Event("selectstart", { bubbles: true, cancelable: true }),
    ),
  }));

const named = (name: string, count: number, offset = 0) =>
  Array.from({ length: count }, (_, i) =>
    rule(offset + i + 1, {
      name: `${name} ${i + 1}`,
      rule: `${name}-${i + 1}.example`.toLowerCase(),
    }),
  );

/** Two open groups: First with three rules and Second with two. */
async function openTwoGroups(page: Page) {
  await openApp(page, {
    groups: [
      group({ id: "abcdef12", name: "First", rules: named("A", 3) }),
      group({ id: "abcdef13", name: "Second", rules: named("B", 2) }),
    ],
  });
  const groups = page.locator(".group-wrapper");
  for (const i of [0, 1]) await groups.nth(i).locator("[data-collapsible-trigger]").click();
  await expect(page.locator(".rule")).toHaveCount(5);
  return [groups.first(), groups.last()];
}

const rulesOf = (card: Locator) => values(card.locator(".rule .name input"));

test("a rule goes to the line that is shown while it is dragged", async ({ page }) => {
  const [first, second] = await openTwoGroups(page);
  const lines = page.locator(".rule.dragover");
  const drawn = (edge: "top" | "bottom") =>
    lines.evaluate((row, edge) => {
      const line = getComputedStyle(row, "::after");
      return `${line.content} ${line.height} at ${line[edge]}`;
    }, edge);
  await startDrag(page, first.locator(".grip").first());

  // A rule cannot be dropped onto itself.
  await pointAt(page, first.locator(".rule").first(), 0.75);
  await expect(first.locator(".rule").first()).toHaveAttribute("data-drop", "denied");
  await expect(lines).toHaveCount(0);

  // Rules of different groups may have the same ID.
  await pointAt(page, second.locator(".rule").first(), 0.25);
  await expect(lines).toHaveCount(1);
  await expect(second.locator(".rule").first()).toHaveClass(/dragover/);
  await expect(lines).toHaveAttribute("data-drop-edge", "before");
  expect(await drawn("top")).toBe('"" 3px at -1.5px');

  await pointAt(page, second.locator(".rule").first(), 0.75);
  await expect(lines).toHaveAttribute("data-drop-edge", "after");
  expect(await drawn("bottom")).toBe('"" 3px at -1.5px');
  await page.mouse.up();
  await expect.poll(() => rulesOf(second)).toEqual(["B 1", "A 1", "B 2"]);
  expect(await rulesOf(first)).toEqual(["A 2", "A 3"]);

  await startDrag(page, first.locator(".grip").last());
  await pointAt(page, first.locator(".rule").first(), 0.25);
  await expect(lines).toHaveAttribute("data-drop-edge", "before");
  await page.mouse.up();
  await expect.poll(() => rulesOf(first)).toEqual(["A 3", "A 2"]);
});

test("the header of a group takes every rule except its first one", async ({ page }) => {
  const [first] = await openTwoGroups(page);
  const header = first.locator(".group-header");
  await startDrag(page, first.locator(".grip").first());
  await pointAt(page, header);
  await expect(header).toHaveAttribute("data-drop", "denied");
  await expect(page.locator(".dragover")).toHaveCount(0);
  await page.mouse.up();
  expect(await rulesOf(first)).toEqual(["A 1", "A 2", "A 3"]);

  await startDrag(page, first.locator(".grip").nth(1));
  await pointAt(page, header);
  await expect(header).toHaveClass(/dragover/);
  await page.mouse.up();
  await expect.poll(() => rulesOf(first)).toEqual(["A 2", "A 1", "A 3"]);
});

test("a target is marked only while the pointer is on it", async ({ page }) => {
  const [first, second] = await openTwoGroups(page);
  const target = second.locator(".group-header");
  // The second time also shows that the drop before has ended.
  for (const name of ["A 1", "A 2"]) {
    await startDrag(page, first.locator(".grip").first());
    // Its children also report that the pointer leaves them.
    for (const child of [".group-grip", "input.group-name", ".group-actions"]) {
      await pointAt(page, target.locator(child));
      await expect(target).toHaveClass(/dragover/);
    }
    const box = (await target.boundingBox())!;
    await page.mouse.move(2, box.y + box.height / 2, { steps: 5 });
    await expect(page.locator(".dragover")).toHaveCount(0);
    await expect(target).not.toHaveAttribute("data-drop", "allowed");
    await pointAt(page, target);
    await page.mouse.up();
    await expect.poll(async () => (await rulesOf(second))[0]).toBe(name);
  }
});

test("a group is not dropped where rules go", async ({ page }) => {
  const [first, second] = await openTwoGroups(page);
  await startDrag(page, first.locator(".group-grip"));
  for (const target of [".group-header", ".rule >> nth=0"]) {
    await pointAt(page, second.locator(target));
    await expect(page.locator(".dragging")).toHaveCount(1);
    await expect(page.locator(".dragover")).toHaveCount(0);
  }
  await page.mouse.up();
  expect([await rulesOf(first), await rulesOf(second)]).toEqual([
    ["A 1", "A 2", "A 3"],
    ["B 1", "B 2"],
  ]);
});

for (const end of ["dropped", "dropped beside a target", "cancelled", "deleted"]) {
  test(`a rule that is ${end} leaves no trace of the drag`, async ({ page }) => {
    const [first, second] = await openTwoGroups(page);
    const before = await traces(page);
    expect(before.selectable).toBe(true);
    const source = first.locator(".rule").nth(1);
    await startDrag(page, source.locator(".grip"));
    await pointAt(page, second.locator(".rule").first(), 0.75);
    expect(await traces(page)).toEqual({
      classes: ["dnd-dragging"],
      scope: "rule",
      select: "none",
      marked: 2,
      fixed: before.fixed + 1,
      selectable: false,
    });
    if (end === "cancelled") await page.keyboard.press("Escape");
    if (end === "dropped beside a target") await page.mouse.move(2, 2, { steps: 5 });
    if (end === "deleted") {
      await source
        .locator('[data-value="Delete Rule"] button')
        .evaluate((el) => (el as HTMLElement).click());
      await expect(first.locator(".rule")).toHaveCount(2);
    } else {
      await page.mouse.up();
    }
    await expect.poll(() => traces(page)).toEqual(before);
    if (end === "deleted") await page.mouse.up();
    expect(await rulesOf(first)).toEqual(
      end === "dropped" || end === "deleted" ? ["A 1", "A 3"] : ["A 1", "A 2", "A 3"],
    );
    expect(await rulesOf(second)).toEqual(
      end === "dropped" ? ["B 1", "A 2", "B 2"] : ["B 1", "B 2"],
    );

    // The next drag works as usual.
    await startDrag(page, second.locator(".grip").last());
    await pointAt(page, second.locator(".rule").first(), 0.25);
    await page.mouse.up();
    await expect.poll(async () => (await rulesOf(second))[0]).toBe("B 2");
  });
}

test("a wide page drags only by the grips, a narrow one by the whole rule", async ({ page }) => {
  const [first, second] = await openTwoGroups(page);
  const order = async () => [await rulesOf(first), await rulesOf(second)];
  const before = await order();
  const moveRule = async () => {
    await startDrag(page, first.locator(".rule .actions").first());
    await pointAt(page, second.locator(".rule").first(), 0.25);
    const { classes } = await traces(page);
    await page.mouse.up();
    return classes;
  };
  expect(await moveRule()).toEqual([]);
  expect(await order()).toEqual(before);

  await page.setViewportSize({ width: 390, height: 1600 });
  await expect(first.locator(".rule .grip").first()).toBeHidden();
  expect(await moveRule()).toEqual(["dnd-dragging"]);
  await expect.poll(order).toEqual([
    ["A 2", "A 3"],
    ["A 1", "B 1", "B 2"],
  ]);
});

for (const kind of ["group", "subscription"]) {
  test(`only slots that would move a ${kind} are marked`, async ({ page }) => {
    const ids = ["aaaaaaaa", "bbbbbbbb", "cccccccc"];
    await openApp(page, {
      groups: ids.map((id) => group({ id })),
      subscriptions: ids.map((id) => subscription({ id })),
    });
    if (kind === "subscription") await openSubscriptions(page);
    const cards = page.locator(`.${kind}-wrapper:visible`);
    await expect(cards).toHaveCount(3);
    const slots = page.locator(`.${kind}-drop-slot:visible`);
    await expect(slots).toHaveCount(4);

    await startDrag(page, cards.nth(1).locator(`.${kind}-grip`));
    // The second and the third slot are beside the card itself.
    for (const [index, moves] of [true, false, false, true].entries()) {
      const slot = slots.nth(index);
      await pointAt(page, slot);
      await expect(slot).toHaveAttribute("data-drop", moves ? "allowed" : "denied");
      await expect(page.locator(".dragover")).toHaveCount(moves ? 1 : 0);
    }
    await page.mouse.up();
  });

  test(`a ${kind} goes to the slot between two others`, async ({ page }) => {
    const ids = ["aaaaaaaa", "bbbbbbbb", "cccccccc"];
    await openApp(page, {
      groups: ids.map((id) => group({ id, name: id[0] })),
      subscriptions: ids.map((id) => subscription({ id, name: id[0] })),
    });
    if (kind === "subscription") await openSubscriptions(page);
    const cards = page.locator(`.${kind}-wrapper:visible`);
    await expect(cards).toHaveCount(3);

    // The card itself is not dragged, only its grip.
    await startDrag(page, cards.first().locator("[data-collapsible-trigger]"));
    await pointAt(page, cards.last());
    await expect(page.locator(".dragging")).toHaveCount(0);
    await page.mouse.up();

    // Firefox sends no dragend if the drop moves the element, and opens what nobody takes.
    await page.evaluate(() => {
      addEventListener("dragend", (event) => event.stopImmediatePropagation(), true);
      addEventListener("drop", (event) => {
        document.body.dataset.taken = String(event.defaultPrevented);
      });
    });
    const order = () => values(cards.locator(`input.${kind}-name`));
    const drag = async (from: number, to: number, side: "top" | "bottom") => {
      await startDrag(page, cards.nth(from).locator(`.${kind}-grip`));
      await pointAt(page, cards.nth(to).locator(`.${kind}-drop-slot--${side}`));
      await expect(page.locator(".dragover")).toHaveCount(1);
      await expect(page.locator(".dragover")).toHaveCSS("opacity", "1");
      await page.mouse.up();
      await expect(page.locator("body")).toHaveAttribute("data-taken", "true");
      await expect(page.locator(".dragging")).toHaveCount(0);
      await expect(cards.nth(to).locator(`.${kind}-drop-slot--${side}`)).toHaveCSS("opacity", "0");
    };
    await drag(2, 0, "top");
    await expect.poll(order).toEqual(["c", "a", "b"]);
    await drag(0, 1, "bottom");
    await expect.poll(order).toEqual(["a", "c", "b"]);
    await drag(2, 0, "bottom");
    await expect.poll(order).toEqual(["a", "b", "c"]);
  });
}

test("a drag may start after the pointer was released or without it", async ({ page }) => {
  const [first] = await openTwoGroups(page);
  const before = await traces(page);
  const rule = first.locator(".rule").first();
  const grip = rule.locator(".grip");
  // Returns whether the last event was not refused.
  const send = (...events: string[]) =>
    grip.evaluate((grip, events) => {
      const results = events.map((type) => {
        const target = type === "dragstart" ? grip.closest(".rule")! : grip;
        return target.dispatchEvent(new Event(type, { bubbles: true, cancelable: true }));
      });
      return results.pop();
    }, events);
  const end = async () => {
    expect((await traces(page)).classes).toEqual(["dnd-dragging"]);
    expect((await traces(page)).selectable).toBe(false);
    await rule.dispatchEvent("dragend");
    expect(await traces(page)).toEqual(before);
  };
  // Safari may release the pointer first.
  expect(await send("pointerdown", "pointerup", "dragstart")).toBe(true);
  await end();
  // The release does not end a press that follows at once.
  await send("pointerdown", "pointerup", "pointerdown");
  await page.waitForTimeout(50);
  expect(await send("dragstart")).toBe(true);
  await end();

  // Without the pointer it is unknown whether it was on the grip.
  expect(await send("dragstart")).toBe(false);
  expect(await traces(page)).toEqual(before);
  await page.setViewportSize({ width: 390, height: 1600 });
  await expect(grip).toBeHidden();
  expect(await send("dragstart")).toBe(true);
  await end();
});

test("pressing a grip or a field lasts only as long as the rule", async ({ page }) => {
  const [first] = await openTwoGroups(page);
  const before = await traces(page);
  const rule = first.locator(".rule").first();
  await rule.locator(".name input").dispatchEvent("pointerdown");
  await expect(rule).toHaveAttribute("draggable", "false");
  expect(await traces(page)).toEqual(before);
  await rule.locator(".grip").dispatchEvent("pointerdown");
  await expect(rule).toHaveAttribute("draggable", "true");
  expect((await traces(page)).selectable).toBe(false);
  await rule.locator('[data-value="Delete Rule"] button').evaluate((el: HTMLElement) => el.click());
  await expect(first.locator(".rule")).toHaveCount(2);
  expect(await traces(page)).toEqual(before);
});

test("the picture under the pointer names what is dragged", async ({ page }) => {
  await page.addInitScript(() => {
    const pictures: string[] = [];
    Object.assign(window, { pictures });
    // Firefox drags nothing without data.
    addEventListener("dragstart", (event) => {
      if (!event.dataTransfer!.types.length) pictures.push("no data");
    });
    DataTransfer.prototype.setDragImage = (image) => {
      pictures.push((image as HTMLElement).innerText.replace(/\s+/g, " ").trim());
    };
  });
  const [first] = await openTwoGroups(page);
  for (const grip of [".rule .grip", ".group-grip"]) {
    await startDrag(page, first.locator(grip).first());
    await page.mouse.move(2, 2, { steps: 5 });
    await page.mouse.up();
  }
  expect(await page.evaluate(() => (window as unknown as { pictures: string[] }).pictures)).toEqual(
    ["A 1", "First • 3"],
  );
});
