import { expect, test } from "@playwright/test";

import { group, mockApi, openApp } from "./mock-api";
import { AuthPage } from "./pages/AuthPage";

test.describe("Authentication", () => {
  let authPage: AuthPage;

  test.beforeEach(async ({ page }) => {
    authPage = new AuthPage(page);
    await mockApi(page);
    await page.route("**/auth", (route) => route.fulfill({ json: { enabled: true } }));
  });

  test("should display login form", async ({ page }) => {
    await authPage.goto();
    await expect(authPage.loginInput).toBeVisible();
    await expect(authPage.passwordInput).toBeVisible();
    await expect(authPage.loginInput).toHaveAttribute("autocomplete", "username");
    await expect(authPage.passwordInput).toHaveAttribute("autocomplete", "current-password");
    await authPage.loginInput.fill("admin");
    await authPage.passwordInput.fill("test");
    await expect(authPage.passwordInput).toHaveAttribute("type", "password");
    await page.getByRole("button", { name: "Show password" }).click();
    await expect(authPage.passwordInput).toHaveAttribute("type", "text");
    await page.getByRole("button", { name: "Hide password" }).click();
    await expect(authPage.passwordInput).toHaveAttribute("type", "password");
    await expect(authPage.passwordInput).toHaveValue("test");
  });

  test("should login successfully", async ({ page }) => {
    // Mock login success
    await page.route("**/auth", (route) =>
      route.request().method() === "POST"
        ? route.fulfill({ json: { token: "fake-token" } })
        : route.fallback(),
    );
    await authPage.goto();
    await authPage.login("admin", "admin");

    // Expect redirection to AppLayout (check for group controls or something)
    await expect(page.locator(".group-controls")).toBeVisible();
  });

  test("should show error on failure", async ({ page }) => {
    // Mock login failure
    await page.route("**/auth", (route) =>
      route.request().method() === "POST"
        ? route.fulfill({ status: 403, json: { error: "Invalid credentials" } })
        : route.fallback(),
    );

    await authPage.goto();
    await authPage.login("admin", "wrong");

    await expect(authPage.signInButton).toHaveClass(/fail/);
    await expect(page.locator(".toast")).toHaveText(["Login failed"]);
  });

  test("shows only the request error if the login service fails", async ({ page }) => {
    await page.route("**/auth", (route) =>
      route.request().method() === "POST" ? route.fulfill({ status: 503 }) : route.fallback(),
    );
    await authPage.goto();
    await authPage.login("admin", "test");
    await expect(page.locator(".toast")).toHaveText(["Request failed"]);
  });
});

test("saved authentication survives reloading the page", async ({ page }) => {
  await openApp(page, { groups: [group()] });
  await page.evaluate(() => localStorage.setItem("auth", '{"value":"saved-token"}'));
  await page.route("**/auth", (route) => route.fulfill({ json: { enabled: true } }));
  let authorization: string | undefined;
  await page.route("**/groups?with_rules=true", (route) => {
    authorization = route.request().headers().authorization;
    return route.fulfill({ json: { groups: [group()] } });
  });
  await page.reload();
  await expect(page.locator(".group-controls")).toBeVisible();
  expect(authorization).toBe("Bearer saved-token");
});

test("an expired session returns to the login form without an error message", async ({ page }) => {
  await openApp(page, { groups: [group()] });
  await page.evaluate(() => localStorage.setItem("auth", '{"value":"old-token"}'));
  await page.route("**/auth", (route) => route.fulfill({ json: { enabled: true } }));
  await page.route("**/groups?with_rules=true", (route) =>
    route.fulfill({ status: 401, json: { error: "Unauthorized" } }),
  );
  await page.reload();
  await expect(new AuthPage(page).signInButton).toBeVisible();
  expect(await page.locator(".toast").count()).toBe(0);
  await expect.poll(() => page.evaluate(() => localStorage.getItem("auth"))).not.toContain("old");
});
