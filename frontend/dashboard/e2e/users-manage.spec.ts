import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Set SHOTS to a directory to also save screenshots of the two pages.
const shots = process.env.SHOTS;
async function shoot(page: Page, name: string) {
  if (!shots) return;
  for (const [tag, width] of [
    ["desktop", 1280],
    ["mobile", 390],
  ] as const) {
    await page.setViewportSize({ width, height: 1500 });
    await page.screenshot({
      path: `${shots}/${name}-${tag}.png`,
      fullPage: false,
    });
  }
  await page.setViewportSize({ width: 1280, height: 900 });
}

test("an admin manages a user from their own page: role, app access, disable", async ({
  page,
}) => {
  await login(page);
  await page.goto("/dashboard/users");
  await page.locator('input[name="email"]').fill("ops@example.com");
  await page.locator('select[name="role"]').selectOption("operator");
  await page.locator('input[name="password"]').fill("a-long-enough-password");
  await page.getByRole("button", { name: "Create user" }).click();
  await expect(
    page.getByText("They will set up two-factor authentication"),
  ).toBeVisible();
  await page.goto("/dashboard/users");
  await shoot(page, "users-list");

  // The list is a plain table with one action.
  const row = page.getByRole("row", { name: /ops@example.com/ });
  await expect(row.getByRole("button")).toHaveCount(0);
  const href = await row
    .getByRole("link", { name: "Manage" })
    .getAttribute("href");
  await page.goto(href!);
  await expect(page).toHaveURL(/\/dashboard\/users\/usr_[^/?]+$/);
  await expect(
    page.getByRole("heading", { name: "ops@example.com" }),
  ).toBeVisible();

  // The app list opens only for "Only these apps".
  const picker = page.locator(".app-picker");
  await expect(page.getByLabel("All apps")).toBeChecked();
  await expect(picker).toBeHidden();
  await shoot(page, "user-page-all");

  // Limit them to one app.
  await page.getByLabel("Only these apps").check();
  await expect(picker).toBeVisible();
  await page.getByLabel(/Demo/).check();
  await page.getByRole("button", { name: "Save access" }).click();
  await expect(page).toHaveURL(/\/dashboard\/users\/usr_[^/?]+\?n=apps$/);
  await expect(page.getByText("App access updated.")).toBeVisible();
  await expect(page.getByLabel("Only these apps")).toBeChecked();
  await expect(page.getByLabel(/Demo/)).toBeChecked();
  await shoot(page, "user-page");

  // Back on the list the apps column names it.
  await page.goto("/dashboard/users");
  await expect(
    page.getByRole("row", { name: /ops@example.com/ }),
  ).toContainText("Demo");

  // Role and disable come back to the same page.
  await page.goto(href!);
  await page.locator('select[name="role"]').selectOption("viewer");
  await page.getByRole("button", { name: "Save role" }).click();
  await expect(page.getByText("Role updated.")).toBeVisible();
  await page.getByRole("button", { name: "Disable user" }).click();
  // Disabling is a destructive action: the shell asks first.
  await page.getByRole("button", { name: "Confirm change" }).click();
  await expect(page.getByText("User disabled and signed out.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Enable user" })).toBeVisible();
});

test("an admin sees where a user is signed in and ends one session", async ({
  page,
  browser,
  baseURL,
}) => {
  await login(page);
  await page.goto("/dashboard/users");
  await page.locator('input[name="email"]').fill("sess@example.com");
  await page.locator('select[name="role"]').selectOption("viewer");
  await page.locator('input[name="password"]').fill("a-long-enough-password");
  await page.getByRole("button", { name: "Create user" }).click();
  await expect(
    page.getByText("They will set up two-factor authentication"),
  ).toBeVisible();

  // The user signs in from another network.
  const ctx = await browser.newContext({
    baseURL,
    extraHTTPHeaders: { "X-Forwarded-For": "198.18.9.9" },
    userAgent:
      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
  });
  const user = await ctx.newPage();
  await user.goto("/dashboard/login");
  await user.getByLabel("Email address").fill("sess@example.com");
  await user.getByLabel("Password").fill("a-long-enough-password");
  await user.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await user.waitForURL(/\/dashboard\/(overview)?$/);

  // The list counts it; the user's page lists it and opens its details.
  await page.goto("/dashboard/users");
  const row = page.getByRole("row", { name: /sess@example.com/ });
  await expect(row).toContainText("1 active");
  const href = await row
    .getByRole("link", { name: "Manage" })
    .getAttribute("href");
  await page.goto(href!);
  const sessions = page.locator("#sessions");
  await expect(sessions).toContainText("1 active");
  const item = sessions.locator("details.session-item");
  await expect(item).toContainText("Chrome on Windows");
  await expect(item).toContainText("Active just now");
  await item.locator("summary").click();
  await expect(item).toContainText("198.18.9.9");
  await expect(item).toContainText("First activity");
  await shoot(page, "user-sessions");

  await item.getByRole("button", { name: "Sign out this session" }).click();
  await page.getByRole("button", { name: "Confirm change" }).click();
  await expect(page.getByText("Session signed out.")).toBeVisible();
  await expect(page.locator("#sessions")).toContainText("0 active");
  // The user's next request finds them signed out.
  await user.goto("/dashboard/overview");
  await expect(user).toHaveURL(/\/dashboard\/login/);
  await ctx.close();
});

test("you set up or change your own authenticator from the account page", async ({
  page,
}) => {
  await login(page);
  await page.goto("/dashboard/account");
  await page.getByRole("link", { name: /Set up|Change authenticator/ }).click();
  await page.waitForURL(/\/dashboard\/account\/2fa$/);
  await expect(
    page.getByRole("img", { name: "QR code for your authenticator app" }),
  ).toBeVisible();
  await page.getByText("Can't scan it?").click();
  await expect(page.locator("#totp-secret")).toHaveText(/^[A-Z2-7]{16,}$/);
  await shoot(page, "account-2fa");

  // A wrong code keeps the old authenticator and says so.
  await page.getByLabel("6-digit code").fill("000000");
  await page.getByRole("button", { name: "Confirm" }).click();
  await expect(page.getByText(/Invalid code/)).toBeVisible();
});
