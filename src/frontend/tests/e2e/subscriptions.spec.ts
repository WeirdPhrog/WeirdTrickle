import { expect, test, type Page, type Route } from "@playwright/test";

import { mockApi, openApp, openSubscriptions, rule, subscription } from "./mock-api";

type Subscription = {
  id: string;
  name: string;
  interface: string;
  enable: boolean;
  url: string;
  rulesRevision: string;
  lastUpdate: number;
  interval: number;
  rules: { enable: boolean; id: string; rule: string; type: string }[];
};

const makeSubscription = (id: string, url: string, name = `Subscription ${id}`): Subscription => ({
  id,
  name,
  interface: "eth0",
  enable: true,
  url,
  rulesRevision: "original",
  lastUpdate: 1700000000,
  interval: 86400,
  rules: [{ enable: true, id: `${id.slice(0, 4)}aaaa`, rule: `${id}.example.com`, type: "domain" }],
});

async function setupSubscriptions(page: Page, data: Subscription[]) {
  let subscriptions = structuredClone(data);
  let savedBody: { subscriptions: Subscription[] } | null = null;
  let syncBody: { url?: string } | null = null;
  let fetchInterface = "";
  let failSettingsSave = false;
  let failSync = false;

  await mockApi(page, {
    interfaces: [{ id: "blackhole" }, { id: "eth0" }, { id: "wg0", name: "My VPN" }],
  });
  await page.route("**/subscriptions/settings", async (route) => {
    if (route.request().method() === "PUT") {
      if (failSettingsSave) {
        await route.fulfill({ status: 500, json: { error: "disk full" } });
        return;
      }
      fetchInterface = route.request().postDataJSON().fetchInterface;
    }
    await route.fulfill({ json: { fetchInterface } });
  });
  await page.route("**/subscriptions", async (route) => {
    if (route.request().method() === "PUT") {
      savedBody = route.request().postDataJSON();
      subscriptions = (savedBody?.subscriptions ?? []).map((item) => ({
        ...subscriptions.find((previous) => previous.id === item.id),
        ...item,
      }));
      await route.fulfill({ json: { status: "ok" } });
      return;
    }

    await route.fulfill({ json: { subscriptions } });
  });
  await page.route("**/subscriptions/*/sync?scoped=true", async (route) => {
    syncBody = route.request().postDataJSON();
    if (failSync) {
      await route.fulfill({ status: 502, json: { error: "source is unavailable" } });
      return;
    }
    const id = route.request().url().split("/").at(-2);
    const subscription = subscriptions.find((item) => item.id === id);
    if (!subscription) {
      await route.fulfill({ status: 404, json: { error: "subscription not found" } });
      return;
    }

    subscription.url = syncBody?.url ?? subscription.url;
    subscription.rules = [
      { enable: true, id: "87654321", rule: "synced.example.com", type: "domain" },
    ];
    subscription.rulesRevision = "synced";
    subscription.lastUpdate = 1800000000;

    await route.fulfill({
      json: {
        rules: subscription.rules,
        rulesRevision: subscription.rulesRevision,
        lastUpdate: subscription.lastUpdate,
        url: subscription.url,
      },
    });
  });

  await page.goto("/");
  await page.getByRole("tab", { name: "Subscriptions" }).click();
  await expect(page.locator(".subscription-panel")).toHaveCount(data.length);

  return {
    get savedBody() {
      return savedBody;
    },
    get syncBody() {
      return syncBody;
    },
    get fetchInterface() {
      return fetchInterface;
    },
    set failSettingsSave(value: boolean) {
      failSettingsSave = value;
    },
    set failSync(value: boolean) {
      failSync = value;
    },
  };
}

test.describe("Subscriptions", () => {
  test("invalidates only edited subscription rules and rechecks replacement arrays", async ({
    page,
  }) => {
    const item = makeSubscription("12345678", "https://one.example/list");
    const state = await setupSubscriptions(page, [item]);
    const save = page.locator("#save-subscriptions");
    const issue = page.locator(".subscription-panel .rule-issue");
    await page.locator(".action.collapse button").click();
    const type = page.locator(".subscription-rule-type [data-select-trigger]");
    await type.click();
    await page.getByRole("option", { name: "IPv4 subnet", exact: true }).click();
    await expect(issue).toBeVisible();
    await expect(save).toHaveAccessibleName("Invalid rules");
    await page.locator(".subscription-name").fill("changed");
    await expect(save).toHaveClass(/inactive/);
    await page.keyboard.press("Control+s");
    expect(state.savedBody).toBeNull();
    await type.click();
    await page.getByRole("option", { name: "Domain", exact: true }).click();
    await expect(issue).toHaveCount(0);
    await expect(save).not.toHaveClass(/inactive/);
    await page.route("**/subscriptions/*/sync?scoped=true", (route) =>
      route.fulfill({
        json: {
          rules: [{ ...item.rules[0], type: "subnet" }],
          lastUpdate: 1800000001,
          rulesRevision: "new",
        },
      }),
    );
    await page.locator(".action.sync button").click();
    await expect(issue).toBeVisible();
    await expect(save).toHaveAccessibleName("Invalid rules");
    await page.locator(".subscription-rule [role=switch]").click();
    await expect(issue).toHaveCount(0);
    await expect(save).not.toHaveClass(/inactive/);
  });

  test("shows missing interfaces consistently and keeps the configured value", async ({ page }) => {
    const first = makeSubscription("11111111", "https://one.example/list.txt");
    first.interface = "offline-vpn";
    await setupSubscriptions(page, [
      first,
      makeSubscription("22222222", "https://two.example/list.txt"),
    ]);
    const interfaces = page.locator(".subscription-interface [data-select-trigger]");
    await expect(interfaces.first()).toContainText("offline-vpn");
    await expect(interfaces.first()).toHaveCSS("color", "rgb(170, 170, 170)");
    await expect(interfaces.last()).not.toHaveCSS("color", "rgb(170, 170, 170)");
    await expect(page.locator("#save-subscriptions")).toHaveAccessibleName("No changes to save");
  });

  test("adding a subscription reveals it at the end of a long filtered list", async ({ page }) => {
    const items = Array.from({ length: 18 }, (_, i) =>
      makeSubscription(String(10000000 + i), `https://test.example/${i}`, "Original " + i),
    );
    await setupSubscriptions(page, items);
    await page.locator("[data-page-search]:visible").fill("original");
    await page.route("**/subscriptions/rules?url=**", (route) =>
      route.fulfill({ json: { rules: items[0].rules } }),
    );
    await page.route("**/subscriptions?scoped=true", (route) =>
      route.fulfill({ json: { subscription: route.request().postDataJSON() } }),
    );
    await page.locator('[data-value="Add Subscription"] button').click();
    await page.locator("#sub-url").fill("https://new.example/list");
    await page.getByRole("button", { name: "Next", exact: true }).click();
    await page.locator("#sub-name").fill("New feed");
    await page.getByRole("button", { name: "Add", exact: true }).click();
    const panels = page.locator(".subscription-panel");
    await expect(panels).toHaveCount(19);
    await expect(panels.last().locator(".subscription-name")).toHaveValue("New feed");
    await expect(panels.last().locator(".subscription-header")).toBeInViewport({ ratio: 0.95 });
    await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
  });

  test("stages deletion, handles cancellation and retains the draft on conflict", async ({
    page,
  }) => {
    const first = makeSubscription("a1b2c3d4", "https://one.example/list.txt");
    const second = makeSubscription("b1c2d3e4", "https://two.example/list.txt");
    const state = await setupSubscriptions(page, [first, second]);
    const panels = page.locator(".subscription-panel");
    const save = page.locator("#save-subscriptions");
    const remove = panels.first().locator(".action.delete button");
    page.once("dialog", (dialog) => dialog.dismiss());
    await remove.click();
    await expect(panels).toHaveCount(2);
    await expect(save).toHaveClass(/inactive/);

    page.once("dialog", (dialog) => dialog.accept());
    await remove.click();
    await expect(panels).toHaveCount(1);
    await expect(save).not.toHaveClass(/inactive/);
    expect(state.savedBody).toBeNull();
    await page.locator('[data-value="Add Subscription"] button').click();
    await page.locator("#sub-url").fill(first.url);
    await expect(page.getByText("Save changes before reusing this URL")).toBeVisible();
    await expect(page.getByRole("button", { name: "Next", exact: true })).toBeDisabled();
    await page.keyboard.press("Escape");

    const url = panels.first().locator(".subscription-url-input");
    await url.fill(first.url);
    await panels.first().locator(".action.sync button").click();
    await expect(page.locator(".toast")).toContainText("Save changes before reusing this URL");
    expect(state.syncBody).toBeNull();
    await url.fill(second.url);
    await panels.first().locator(".action.sync button").click();
    await expect(page.getByText("Synced", { exact: true })).toBeVisible();
    await expect(save).not.toHaveClass(/inactive/);
    await page.route(
      "**/subscriptions",
      (route) => route.fulfill({ status: 409, json: { error: "list changed; reload and retry" } }),
      { times: 1 },
    );
    await save.click();
    await expect(page.getByText(/List changed/)).toBeVisible();
    await expect(save).not.toHaveClass(/inactive/);
    await expect(panels).toHaveCount(1);
    expect(state.savedBody).toBeNull();
    await page.reload();
    await expect(panels).toHaveCount(2);
    page.once("dialog", (dialog) => dialog.accept());
    await remove.click();
    await save.click();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    expect(state.savedBody?.subscriptions.map((sub) => sub.id)).toEqual([second.id]);
    await page.reload();
    await expect(panels).toHaveCount(1);
    await expect(page.locator(".subscription-url-input")).toHaveValue(second.url);
  });

  test("saves one shared download interface immediately, restores it and resets to default", async ({
    page,
  }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://one.example/list.txt"),
      makeSubscription("b1c2d3e4", "https://two.example/list.txt"),
    ]);
    const select = page.getByRole("button", { name: "Download interface", exact: true });
    await expect(select).toHaveCount(1);
    await expect(select).toContainText("System default");
    await select.click();
    await expect(page.getByRole("option", { name: "blackhole", exact: true })).toHaveCount(0);
    await page.getByRole("option", { name: "wg0 My VPN" }).click();
    await expect.poll(() => state.fetchInterface).toBe("wg0");
    await expect(select).toBeEnabled();
    await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
    await expect(page.locator(".subscription-interface")).toHaveText(["eth0", "eth0"]);

    await page.reload();
    await page.getByRole("tab", { name: "Subscriptions" }).click();
    await expect(select).toContainText("wg0");
    await select.click();
    await page.getByRole("option", { name: "System default", exact: true }).click();
    await expect.poll(() => state.fetchInterface).toBe("");
    await expect(select).toContainText("System default");
  });

  test("rolls back the selector when saving fails, including on an empty page", async ({
    page,
  }) => {
    const state = await setupSubscriptions(page, []);
    state.failSettingsSave = true;
    const select = page.getByRole("button", { name: "Download interface", exact: true });
    await expect(select).toBeEnabled();
    await select.click();
    await page.getByRole("option", { name: "wg0 My VPN" }).click();
    await expect(page.getByText("Request failed: disk full")).toBeVisible();
    await expect(select).toContainText("System default");
    expect(state.fetchInterface).toBe("");
  });

  test("retains an unavailable interface and offers retry when settings cannot load", async ({
    page,
  }) => {
    await setupSubscriptions(page, []);
    let failLoad = true;
    await page.route("**/subscriptions/settings", (route) =>
      failLoad
        ? route.fulfill({ status: 503, json: { error: "unavailable" } })
        : route.fulfill({ json: { fetchInterface: "offline-vpn" } }),
    );
    await page.reload();
    await page.getByRole("tab", { name: "Subscriptions" }).click();
    const select = page.getByRole("button", { name: "Download interface", exact: true });
    await expect(select).toBeDisabled();
    failLoad = false;
    await page.getByRole("button", { name: "Retry", exact: true }).click();
    await expect(select).toContainText("offline-vpn");
    await expect(select).toBeEnabled();
  });

  test("edits an existing subscription URL and saves it", async ({ page }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://old.example/list.txt"),
    ]);

    const urlInput = page.locator(".subscription-url-input").first();
    await expect(urlInput).toHaveValue("https://old.example/list.txt");

    await urlInput.fill(" https://new.example/list.txt ");

    const saveButton = page.locator("#save-subscriptions");
    await expect(saveButton).not.toHaveClass(/inactive/);
    await saveButton.click();

    await expect(page.getByText("Saved")).toBeVisible();
    expect(state.savedBody?.subscriptions[0].url).toBe("https://new.example/list.txt");

    // Saving a new URL loads its rules at once.
    expect(state.syncBody?.url).toBe("https://new.example/list.txt");
    await expect(saveButton).toHaveClass(/inactive/);
    await page.locator(".action.collapse button").click();
    await expect(page.locator(".subscription-rule:visible")).toContainText("synced.example.com");
  });

  test("keeps the saved URL and previous rules when the new source fails", async ({ page }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://old.example/list.txt"),
      makeSubscription("b1c2d3e4", "https://two.example/list.txt"),
    ]);
    state.failSync = true;
    const panel = page.locator(".subscription-panel").first();
    await panel.locator(".subscription-url-input").fill("https://new.example/list.txt");
    await page.locator("#save-subscriptions").click();

    await expect(page.getByText("source is unavailable")).toBeVisible();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
    await expect(panel.locator(".subscription-url-input")).toHaveValue(
      "https://new.example/list.txt",
    );
    await expect(panel).toContainText("Never updated");
    await panel.locator(".action.collapse button").click();
    await expect(panel.locator(".subscription-rule")).toContainText("a1b2c3d4.example.com");
  });

  test("blocks keyboard edits until the save completes", async ({ page }) => {
    await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://old.example/list.txt", "Original name"),
    ]);
    let release = () => {};
    const syncStarted = new Promise<void>((started) => {
      const gate = new Promise<void>((open) => (release = open));
      void page.route("**/subscriptions/*/sync?scoped=true", async (route) => {
        started();
        await gate;
        await route.fallback();
      });
    });
    const url = page.locator(".subscription-url-input");
    const name = page.locator(".subscription-panel").getByRole("textbox").first();
    await expect(name).toHaveValue("Original name");
    await url.fill("https://new.example/list.txt");
    await url.press("Control+s");
    await syncStarted;

    // The overlay stops the mouse. Look for the field with the keyboard.
    for (let i = 0; i < 40; i++) {
      await page.keyboard.press("Tab");
      if (await name.evaluate((input) => input === document.activeElement)) break;
    }
    await page.keyboard.type("Lost edit");
    await expect(name).toHaveValue("Original name");
    await expect(url).toHaveValue("https://new.example/list.txt");

    release();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    await expect(url).toBeFocused();
    await name.fill("New name");
    await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  });

  test("does not download unchanged sources when saving", async ({ page }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://one.example/list.txt"),
    ]);
    await page.locator(".action.collapse button").click();
    await page.locator(".subscription-rule [role=switch]").click();
    await page.locator("#save-subscriptions").click();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    expect(state.syncBody).toBeNull();
  });

  test("prevents saving duplicate subscription URLs", async ({ page }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://one.example/list.txt", "One"),
      makeSubscription("b1c2d3e4", "https://two.example/list.txt", "Two"),
    ]);

    const urlInputs = page.locator(".subscription-url-input");
    await urlInputs.first().fill("https://two.example/list.txt");

    await expect(urlInputs.first()).toHaveClass(/invalid/);
    await expect(page.locator(".subscription-panel .rule-issue")).toHaveCount(2);
    await expect(page.locator("#save-subscriptions")).toHaveAccessibleName(
      "Subscription already exists",
    );
    await page.locator(".subscription-panel .rule-issue").first().click();
    await expect(urlInputs.first()).toBeFocused();
    await urlInputs.first().fill("bad url");
    await expect(page.locator("#save-subscriptions")).toHaveAccessibleName("Invalid URL");
    await expect(page.locator(".subscription-panel .rule-issue")).toHaveCount(1);
    await expect(page.locator(".url-error")).toHaveCount(0);
    await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
    await page.locator(".action.sync button").first().click();
    await expect(page.locator(".toast")).toContainText("Invalid URL");
    expect(state.syncBody).toBeNull();
  });

  test("syncs with the edited unsaved subscription URL", async ({ page }) => {
    const state = await setupSubscriptions(page, [
      makeSubscription("a1b2c3d4", "https://old.example/list.txt"),
    ]);

    const time = await page.locator(".update-text").textContent();
    await page.locator(".subscription-url-input").first().fill(" https://new.example/list.txt ");
    await page.locator(".action.sync button").first().click();

    await expect(page.getByText("Synced", { exact: true })).toBeVisible();
    expect(state.syncBody?.url).toBe("https://new.example/list.txt");
    await expect(page.locator(".update-text")).not.toHaveText(time!);
    await expect(page.locator(".subscription-url-input").first()).toHaveValue(
      "https://new.example/list.txt",
    );
    await expect(page.locator("#save-subscriptions")).toHaveClass(/inactive/);
    await page.locator(".action.collapse button").click();
    await expect(page.locator(".subscription-rule:visible")).toContainText("synced.example.com");
  });

  test("syncing another subscription preserves an unsaved same-ID rule", async ({ page }) => {
    const first = makeSubscription("a1b2c3d4", "https://one.example/list.txt");
    const second = makeSubscription("b1c2d3e4", "https://two.example/list.txt");
    second.rules[0].id = first.rules[0].id;
    const state = await setupSubscriptions(page, [first, second]);
    const panels = page.locator(".subscription-panel");
    await panels.first().locator(".action.collapse button").click();
    await panels.first().locator(".subscription-rule [role=switch]").click();
    await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);

    await panels.last().locator(".action.sync button").click();
    await expect(page.getByText("Synced", { exact: true })).toBeVisible();
    await panels.last().locator(".action.collapse button").click();
    await expect(panels.last().locator(".subscription-rule")).toContainText("synced.example.com");
    await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
    await page.locator("#save-subscriptions").click();
    await expect(page.getByText("Saved", { exact: true })).toBeVisible();
    expect(state.savedBody?.subscriptions[0].rules[0].enable).toBe(false);
    expect(state.savedBody?.subscriptions[1].rules).toBeUndefined();
    expect(state.savedBody?.subscriptions[0].rulesRevision).toBe("original");
    expect(state.savedBody?.subscriptions[1].rulesRevision).toBe("synced");
  });
});

test("closing a subscription preview cancels stale results before reopening", async ({ page }) => {
  await openApp(page);
  await openSubscriptions(page);
  let oldRequest: Route | undefined;
  await page.route("**/subscriptions/rules?url=**", (route) => {
    if (route.request().url().includes("old.example")) {
      oldRequest = route;
      return;
    }
    return route.fulfill({ json: { rules: [rule(1), rule(2)] } });
  });
  const add = page.locator('[data-value="Add Subscription"] button');
  await add.click();
  const dialog = page.locator("[data-dialog-content]");
  await expect(dialog.locator("#sub-url")).toBeFocused();
  await expect(dialog.getByRole("button", { name: "Close", exact: true })).toBeVisible();
  await dialog.locator("#sub-url").fill("https://old.example/list");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await expect.poll(() => Boolean(oldRequest)).toBe(true);
  await expect(dialog.locator("#sub-url")).not.toBeEditable();
  const aborted = page.waitForEvent("requestfailed");
  await dialog.locator(".close").click();
  expect((await aborted).url()).toContain("old.example");
  await add.click();
  await dialog.locator("#sub-url").fill("https://new.example/list");
  await oldRequest!.fulfill({ json: { rules: [rule(99)] } }).catch(() => {});
  await expect(dialog.locator("#sub-url")).toHaveValue("https://new.example/list");
  await dialog.getByRole("button", { name: "Next", exact: true }).click();
  await expect(dialog.locator(".rules-count-row .total")).toHaveText("Found rules: 2");
  await expect(dialog.locator(".helper-text")).not.toHaveClass(/visible/);
  expect(await page.locator(".toast").count()).toBe(0);
});

test("manual sync of unchanged feed must preserve a pending disable", async ({ page }) => {
  await openApp(page, { subscriptions: [subscription()] });
  await openSubscriptions(page);
  await page.locator(".action.collapse button").click();
  const toggle = page.locator(".subscription-rule [role=switch]");
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-checked", "false");
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  await page.locator(".action.sync button").first().click();
  await expect(page.getByText("Save rule changes before syncing")).toBeVisible();
  await expect(page.locator("#save-subscriptions")).not.toHaveClass(/inactive/);
  expect(await toggle.getAttribute("aria-checked")).toBe("false");
});
