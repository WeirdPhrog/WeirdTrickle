import { expect, test } from "@playwright/test";

import { group, mockApi, openApp, rule } from "./mock-api";
import { GroupsPage } from "./pages/GroupsPage";

test.describe("Groups Management", () => {
  let groupsPage: GroupsPage;

  test.beforeEach(async ({ page }) => {
    groupsPage = new GroupsPage(page);

    await mockApi(page);
    await groupsPage.goto();
  });

  test("should create a new group with a default rule", async ({ page }) => {
    // Expect no groups initially
    await expect(page.locator(".group-wrapper")).toHaveCount(0);
    // The "No groups yet" placeholder should be visible
    await expect(page.getByText("No groups yet")).toBeVisible();

    // Create group
    await groupsPage.createGroup();

    // Expect 1 group
    await expect(page.locator(".group-wrapper")).toHaveCount(1);

    // Check if default rule is added
    await expect(page.locator(".rule")).toHaveCount(1);
  });

  test("should edit group name", async ({ page }) => {
    await groupsPage.createGroup();
    const newName = "My Test Group";
    await groupsPage.setGroupName(0, newName);

    // Verify input value
    const input = (await groupsPage.getGroupHeader(0)).locator("input.group-name");
    await expect(input).toHaveValue(newName);
  });

  test("should add a rule to a group", async ({ page }) => {
    await groupsPage.createGroup();

    // Add another rule
    await groupsPage.addRuleToGroup(0);

    // Expect 2 rules
    await expect(page.locator(".rule")).toHaveCount(2);
  });

  test("ignores new blank placeholders but protects named and previously saved rules", async ({
    page,
  }) => {
    let saved: { rules: { name: string; rule: string }[] }[] = [];
    await page.route("**/groups?save=true", (route) => {
      saved = route.request().postDataJSON().groups;
      return route.fulfill({ json: { groups: saved } });
    });
    await groupsPage.createGroup();
    await groupsPage.setRulePattern(0, 0, "saved.example");
    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 0, "Keep this");
    await expect(groupsPage.saveButton).toHaveAccessibleName("Invalid rules");
    await groupsPage.setRuleName(0, 0, "");
    await expect(groupsPage.saveButton).not.toHaveClass(/inactive/);
    await groupsPage.save();
    await expect(page.locator(".rule")).toHaveCount(1);
    expect(saved[0].rules.map((r) => r.rule)).toEqual(["saved.example"]);
    await groupsPage.setRulePattern(0, 0, "");
    await expect(page.locator(".group .rule-issue")).toBeVisible();
    await expect(groupsPage.saveButton).toHaveClass(/inactive/);
    await page.locator(".group .rule-issue").hover();
    await page.locator(".group-controls [data-value='Invalid rules']").hover();
    await expect(page.getByRole("tooltip")).toHaveText("Invalid rules");
    await groupsPage.setRulePattern(0, 0, "fixed.example");
    await expect(page.getByRole("tooltip")).toHaveText("Save Changes");
  });

  test("should save changes", async ({ page }) => {
    await groupsPage.createGroup();

    // Fill required fields to make the group valid
    await groupsPage.setGroupName(0, "Valid Group");
    await groupsPage.setRuleName(0, 0, "Valid Rule");
    await groupsPage.setRulePattern(0, 0, "domain.com");

    await expect(groupsPage.saveButton).not.toHaveClass(/inactive/);

    await page.route("**/groups?save=true", (route) => route.fulfill({ json: {} }));
    const saved = page.waitForRequest("**/groups?save=true");
    await groupsPage.save();
    const request = await saved;
    expect(request.method()).toBe("PUT");
    expect(request.postDataJSON().groups).toMatchObject([{ name: "Valid Group" }]);
    await expect(page.getByText("Saved")).toBeVisible();
  });

  test("should enable save after switching rule type to IPv6 for IPv6 pattern", async ({
    page,
  }) => {
    await groupsPage.createGroup();

    await groupsPage.setGroupName(0, "IPv6 Group");
    await groupsPage.setRuleName(0, 0, "IPv6 Rule");
    await groupsPage.setRulePattern(0, 0, "2001:db8::1");

    await expect(groupsPage.saveButton).toHaveClass(/inactive/);

    await groupsPage.setRuleType(0, 0, "IPv6 subnet");

    await expect((await groupsPage.getRule(0, 0)).locator(".pattern input")).not.toHaveClass(
      /invalid/,
    );
    await expect(groupsPage.saveButton).not.toHaveClass(/inactive/);
  });

  test("should delete a rule", async ({ page }) => {
    await groupsPage.createGroup();
    // Initially 1 rule (default)
    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 1, "Second");

    await groupsPage.deleteRule(0, 0); // The new one, still empty.
    await expect(page.locator(".rule")).toHaveCount(1);
    await expect(page.locator(".rule .name input")).toHaveValue("Second");
  });

  test("should delete a group", async ({ page }) => {
    // The one to delete has no name yet, like every new group.
    for (const name of ["Third", "", "First"]) {
      await groupsPage.createGroup();
      await groupsPage.setGroupName(0, name);
    }

    // Handle confirmation dialog
    page.on("dialog", (dialog) => dialog.accept());

    await groupsPage.deleteGroup(1);
    const names = page.locator("input.group-name");
    await expect(names).toHaveCount(2);
    await expect(names.first()).toHaveValue("First");
    await expect(names.last()).toHaveValue("Third");
  });

  test("should sort rules", async ({ page }) => {
    await groupsPage.createGroup();
    // 1st rule
    await groupsPage.setRuleName(0, 0, "Rule B");

    // 2nd rule
    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 0, "Rule A");

    // Initial order: Rule A (top), Rule B (bottom) because addRuleToGroup adds to start (unshift).
    const rules = page.locator(".rule");
    await expect(rules.nth(0).locator(".name input")).toHaveValue("Rule A");
    await expect(rules.nth(1).locator(".name input")).toHaveValue("Rule B");

    // Click Sort by Name (header)
    const nameHeader = page
      .locator(".group-rules-header-column.clickable")
      .filter({ hasText: "Name" });
    await nameHeader.click();

    // 1st click: Ascending -> Rule A, Rule B.
    await expect(rules.nth(0).locator(".name input")).toHaveValue("Rule A");
    await expect(rules.nth(1).locator(".name input")).toHaveValue("Rule B");

    // 2nd click: Descending -> Rule B, Rule A.
    await nameHeader.click();
    await expect(rules.nth(0).locator(".name input")).toHaveValue("Rule B");
    await expect(rules.nth(1).locator(".name input")).toHaveValue("Rule A");
  });

  test("should keep a newly added rule after cycling sort states", async ({ page }) => {
    await groupsPage.createGroup();
    await groupsPage.setGroupName(0, "Sorted Group");

    await groupsPage.setRuleName(0, 0, "Rule B");
    await groupsPage.setRulePattern(0, 0, "b.example.com");

    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 0, "Rule A");
    await groupsPage.setRulePattern(0, 0, "a.example.com");

    const nameHeader = page
      .locator(".group-rules-header-column.clickable")
      .filter({ hasText: "Name" });

    await nameHeader.click();

    await groupsPage.addRuleToGroup(0);
    await groupsPage.setRuleName(0, 0, "Rule C");
    await groupsPage.setRulePattern(0, 0, "c.example.com");

    await expect(page.locator(".rule")).toHaveCount(3);

    await nameHeader.click();
    await nameHeader.click();

    await expect(page.locator(".rule")).toHaveCount(3);
    const ruleNames = await page
      .locator(".rule .name input")
      .evaluateAll((elements) => elements.map((element) => (element as HTMLInputElement).value));
    expect(ruleNames).toHaveLength(3);
    expect(ruleNames).toEqual(expect.arrayContaining(["Rule A", "Rule B", "Rule C"]));

    let savedRuleNames: string[] = [];
    await page.route("**/groups?save=true", async (route) => {
      const body = route.request().postDataJSON();
      expect(body.groups).toHaveLength(1);
      expect(body.groups[0].rules).toHaveLength(3);
      savedRuleNames = body.groups[0].rules.map((rule: { name: string }) => rule.name);
      await route.fulfill({ status: 200, json: {} });
    });

    await expect(groupsPage.saveButton).not.toHaveClass(/inactive/);
    await groupsPage.save();

    await expect(page.getByText("Saved")).toBeVisible();
    expect(savedRuleNames).toEqual(expect.arrayContaining(["Rule A", "Rule B", "Rule C"]));
  });

  test("should toggle group enabled state", async ({ page }) => {
    await groupsPage.createGroup();
    const groupHeader = await groupsPage.getGroupHeader(0);
    const toggle = groupHeader.locator(".enable-group");

    // Initial state: enabled (checked)
    await expect(toggle).toHaveAttribute("aria-checked", "true");

    await toggle.click();
    await expect(toggle).toHaveAttribute("aria-checked", "false");
  });

  test("should collapse and expand group", async ({ page }) => {
    await groupsPage.createGroup();
    // Default is expanded. Content visible.
    await expect(page.locator(".group-rules")).toBeVisible();

    const groupHeader = await groupsPage.getGroupHeader(0);
    const collapseTrigger = groupHeader.locator("[data-collapsible-trigger]");

    // Collapse
    await collapseTrigger.click();
    await expect(page.locator(".group-rules")).toBeHidden();

    // Expand
    await collapseTrigger.click();
    await expect(page.locator(".group-rules")).toBeVisible();
  });

  for (const clipboard of ["missing", "denied"]) {
    test(`falls back to legacy copy and restores focus when Clipboard API is ${clipboard}`, async ({
      page,
    }) => {
      await groupsPage.createGroup();
      await page.locator(".pattern-input").fill("router.example");
      await page.evaluate((mode) => {
        Object.defineProperty(navigator, "clipboard", {
          value:
            mode === "missing"
              ? undefined
              : {
                  writeText: () => Promise.reject(new DOMException("Denied", "NotAllowedError")),
                },
        });
        document.execCommand = (command) => {
          const field = document.activeElement;
          if (command !== "copy" || !(field instanceof HTMLTextAreaElement)) return false;
          document.body.dataset.copied = field.value.slice(
            field.selectionStart,
            field.selectionEnd,
          );
          return true;
        };
      }, clipboard);
      await groupsPage.copyRulePatterns(0);
      await expect(page.getByText("Copied to clipboard")).toBeVisible();
      await expect(page.locator("body")).toHaveAttribute("data-copied", "router.example");
      await expect(
        page.locator('.group-header [data-value="Copy to Clipboard"] button'),
      ).toBeFocused();
    });
  }

  test("should copy non-empty rule patterns to clipboard", async ({ page, context }) => {
    await context.grantPermissions(["clipboard-read", "clipboard-write"]);

    await mockApi(page, {
      groups: [
        group({
          rules: [
            rule(1, { rule: "example.com", type: "namespace" }),
            rule(2, { rule: "   ", type: "namespace" }),
            rule(3, { rule: "192.168.1.1", type: "subnet" }),
          ],
        }),
      ],
    });

    await groupsPage.goto();

    await groupsPage.copyRulePatterns(0);

    await expect(page.getByText("Copied to clipboard")).toBeVisible();
    await expect
      .poll(async () => {
        const text = await page.evaluate(() => navigator.clipboard.readText());
        return text.replace(/\r\n/g, "\n");
      })
      .toBe("example.com\n192.168.1.1");
  });

  test("should show an error when there are no rule patterns to copy", async ({
    page,
    context,
  }) => {
    await context.grantPermissions(["clipboard-read", "clipboard-write"]);

    await mockApi(page, {
      groups: [
        group({
          rules: [
            rule(1, { rule: "", type: "namespace" }),
            rule(2, { rule: "   ", type: "namespace" }),
          ],
        }),
      ],
    });

    await groupsPage.goto();
    await page.evaluate(() => navigator.clipboard.writeText("previous clipboard value"));

    await groupsPage.copyRulePatterns(0);

    await expect(page.getByText("Nothing to copy")).toBeVisible();
    await expect
      .poll(() => page.evaluate(() => navigator.clipboard.readText()))
      .toBe("previous clipboard value");
  });

  test("should paginate rules", async ({ page }) => {
    await mockApi(page, {
      groups: [group({ rules: Array.from({ length: 60 }, (_, i) => rule(i)) })],
    });

    await groupsPage.goto();

    // Check total count header
    await expect(page.locator(".group-rules-header-column.total")).toHaveText("#60");

    // Ensure group is expanded (fetched groups are closed by default)
    const groupRules = page.locator(".group-rules");
    if (!(await groupRules.isVisible())) {
      await page.locator("[data-collapsible-trigger]").first().click();
    }
    await expect(groupRules).toBeVisible();

    // Check visible rules (first page 50)
    await expect(page.locator(".rule")).toHaveCount(50);

    // Check pagination controls
    // Button uses title attribute "Next Page"
    await expect(page.getByTitle("Next Page")).toBeVisible();

    // Go to next page
    await page.getByTitle("Next Page").click();

    // Check remaining 10
    await expect(page.locator(".rule")).toHaveCount(10);
  });

  test("should toggle rule enabled state", async ({ page }) => {
    await groupsPage.createGroup();
    // Use the default rule
    const rule = await groupsPage.getRule(0, 0);
    // Switch in RuleRow is inside .actions -> Tooltip -> Switch
    // Switch renders button[role="switch"]
    const toggle = rule.locator('.actions button[role="switch"]');

    // Initial state: enabled (checked)
    await expect(toggle).toHaveAttribute("aria-checked", "true");

    await toggle.click();
    await expect(toggle).toHaveAttribute("aria-checked", "false");
  });

  test("disabled invalid rules do not block saving but enabled ones do", async ({ page }) => {
    await groupsPage.createGroup();
    await groupsPage.setRulePattern(0, 0, "not a domain");
    await expect(groupsPage.saveButton).toHaveClass(/inactive/);
    const toggle = (await groupsPage.getRule(0, 0)).locator('.actions button[role="switch"]');
    await toggle.click();
    await expect(groupsPage.saveButton).not.toHaveClass(/inactive/);
    await toggle.click();
    await expect(groupsPage.saveButton).toHaveClass(/inactive/);
  });

  test("should change group color", async ({ page }) => {
    await groupsPage.createGroup();
    const groupHeader = await groupsPage.getGroupHeader(0);
    const colorInput = groupHeader.locator('input[type="color"]');
    // color input is often hidden/0-size, force fill
    await colorInput.fill("#ff0000", { force: true });
    await expect(colorInput).toHaveValue("#ff0000");
  });
});

test("same rule IDs in different groups do not hide unsaved changes", async ({ page }) => {
  await openApp(page, {
    groups: [
      group({ rules: [rule(1, { enable: true })] }),
      group({ id: "abcdef13", rules: [rule(1, { enable: false })] }),
    ],
  });
  await page.locator(".group [data-collapsible-trigger]").first().click();
  const toggle = page.locator(".group").first().locator(".rule [role=switch]");
  await toggle.click();
  await expect(page.locator("#save-changes")).not.toHaveClass(/inactive/);
  await expect
    .poll(() =>
      page.evaluate(() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true }))),
    )
    .toBe(true);
  await toggle.click();
  await expect(page.locator("#save-changes")).toHaveClass(/inactive/);
});

test("failed groups load must not allow replacing the server list with an append", async ({
  page,
}) => {
  const puts = await mockApi(page, { groups: [group({ name: "saved" })] });
  await page.route(
    "**/groups?with_rules=true",
    (route) => route.fulfill({ status: 500, json: { error: "unavailable" } }),
    { times: 1 },
  );
  await page.goto("/");
  await expect(page.getByText("Failed to load groups", { exact: true })).toBeVisible();
  await expect(page.locator(".group-controls-actions input[type=file]")).toHaveCount(0);
  await page.keyboard.press("Control+s");
  expect(puts).toHaveLength(0);
  await page.getByRole("button", { name: "Retry", exact: true }).click();
  await expect(page.locator("input.group-name")).toHaveValue("saved");
});

test.describe("in a language that ignores punctuation", () => {
  test.use({ locale: "th-TH" });

  test("sorting by pattern does not depend on the order before", async ({ page }) => {
    const sorted = ["?.a.example.com", "*.a.example.com", "*.a-b.example.com", "*.ab.example.com"];
    const rules = sorted.map((pattern, i) => rule(i + 1, { type: "wildcard", rule: pattern }));
    await openApp(page, {
      groups: [
        group({ id: "00000001", rules }),
        group({ id: "00000002", rules: [...rules].reverse() }),
      ],
    });
    const groups = page.locator(".group");
    await expect(groups).toHaveCount(2);
    for (const card of await groups.all()) {
      await card.locator("[data-collapsible-trigger]").click();
      await card.locator(".group-rules-header-column.clickable", { hasText: "Pattern" }).click();
      await expect
        .poll(() =>
          card
            .locator(".pattern-input")
            .evaluateAll((inputs: HTMLInputElement[]) => inputs.map((input) => input.value)),
        )
        .toEqual(sorted);
    }
  });
});
