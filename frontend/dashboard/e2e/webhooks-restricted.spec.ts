import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page, email: string, password: string) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(email);
  await page.getByLabel("Password").fill(password);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Set SHOTS to a directory to also save a screenshot of the Webhooks page.
const shots = process.env.SHOTS;

test("a user limited to an app manages its webhooks on the Webhooks page", async ({
  page,
  browser,
  baseURL,
}) => {
  // The admin makes a role that may change settings, and a user limited to Demo.
  await login(page, OWNER_EMAIL, OWNER_PASSWORD);
  await page.goto("/dashboard/roles");
  await page.locator('input[name="name"]').first().fill("hooks");
  const create = page.locator("form", {
    has: page.getByRole("button", { name: "Create role" }),
  });
  for (const action of [
    "payment.read",
    "settings.read",
    "settings.write",
    "webhook.replay",
  ]) {
    await create.locator(`input[name="action"][value="${action}"]`).check();
  }
  await create.getByRole("button", { name: "Create role" }).click();

  await page.goto("/dashboard/users");
  await page.locator('input[name="email"]').fill("hooks@example.com");
  await page.locator('select[name="role"]').selectOption("hooks");
  await page.locator('input[name="password"]').fill("a-long-enough-password");
  await page.getByRole("button", { name: "Create user" }).click();
  await expect(
    page.getByText("They will set up two-factor authentication"),
  ).toBeVisible();
  await page.goto("/dashboard/users");
  const href = await page
    .getByRole("row", { name: /hooks@example.com/ })
    .getByRole("link", { name: "Manage" })
    .getAttribute("href");
  await page.goto(href!);
  await page.getByLabel("Only these apps").check();
  await page.getByLabel(/Demo/).check();
  await page.getByRole("button", { name: "Save access" }).click();
  await expect(page.getByText("App access updated.")).toBeVisible();

  // The restricted user has Webhooks in the menu and no Connections group.
  const ctx = await browser.newContext({
    baseURL,
    extraHTTPHeaders: { "X-Forwarded-For": "198.18.7.7" },
  });
  const user = await ctx.newPage();
  await login(user, "hooks@example.com", "a-long-enough-password");
  const nav = user.getByRole("navigation", { name: "Workspace navigation" });
  await expect(nav.getByRole("link", { name: "Webhooks" })).toBeVisible();
  await expect(nav.getByText("Connections")).toHaveCount(0);
  await expect(nav.getByRole("link", { name: "Apps" })).toHaveCount(0);
  expect((await user.request.get("/dashboard/apps")).status()).toBe(403);

  await nav.getByRole("link", { name: "Webhooks" }).click();
  await expect(user).toHaveURL(/\/dashboard\/webhooks/);
  await expect(user.getByRole("heading", { name: "Demo" })).toBeVisible();

  // Adding an endpoint shows its signing secret once.
  await user
    .locator('input[name="url"]')
    .first()
    .fill("https://example.com/e2e-hook");
  await user.getByRole("button", { name: "Add endpoint" }).click();
  await expect(user.locator("#revealed-secret")).toContainText("whsec_");
  await user.goto("/dashboard/webhooks");
  await expect(user.locator("#revealed-secret")).toHaveCount(0);
  await expect(
    user.getByRole("cell", { name: "https://example.com/e2e-hook" }),
  ).toBeVisible();
  if (shots) {
    await user.setViewportSize({ width: 1280, height: 900 });
    await user.screenshot({ path: `${shots}/webhooks-desktop.png` });
  }
  await ctx.close();
});
