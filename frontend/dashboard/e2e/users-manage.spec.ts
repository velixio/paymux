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
  for (const [tag, width] of [["desktop", 1280], ["mobile", 390]] as const) {
    await page.setViewportSize({ width, height: 1500 });
    await page.screenshot({ path: `${shots}/${name}-${tag}.png`, fullPage: false });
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
  await expect(page.locator("#enrolment-code")).toBeVisible();
  await page.goto("/dashboard/users");
  await shoot(page, "users-list");

  // The list is a plain table with one action.
  const row = page.getByRole("row", { name: /ops@example.com/ });
  await expect(row.getByRole("button")).toHaveCount(0);
  const href = await row.getByRole("link", { name: "Manage" }).getAttribute("href");
  await page.goto(href!);
  await expect(page).toHaveURL(/\/dashboard\/users\/usr_[^/?]+$/);
  await expect(page.getByRole("heading", { name: "ops@example.com" })).toBeVisible();

  // Limit them to one app.
  await page.getByLabel("Only these apps").check();
  await page.getByLabel(/Demo/).check();
  await page.getByRole("button", { name: "Save access" }).click();
  await expect(page).toHaveURL(/\/dashboard\/users\/usr_[^/?]+\?n=apps$/);
  await expect(page.getByText("App access updated.")).toBeVisible();
  await expect(page.getByLabel("Only these apps")).toBeChecked();
  await expect(page.getByLabel(/Demo/)).toBeChecked();
  await shoot(page, "user-page");

  // Back on the list the apps column names it.
  await page.goto("/dashboard/users");
  await expect(page.getByRole("row", { name: /ops@example.com/ })).toContainText("Demo");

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
