import { expect, test } from "@playwright/test";

import { mockApi } from "./mock-api";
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
