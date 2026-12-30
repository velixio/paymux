import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

// The dashboard at phone width (390px): a list shows each row as a card, so
// nothing a row says is hidden off to the right.
async function signIn(page: Page) {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Tables that are wider than their box, other than those that opt out.
const clippedTables = (page: Page) =>
  page.evaluate(() =>
    Array.from(
      document.querySelectorAll<HTMLElement>(
        '.react-content table.operational-table:not([data-phone="scroll"])',
      ),
    )
      .filter(
        (t) =>
          t.scrollWidth > t.clientWidth + 1 ||
          t.getBoundingClientRect().right > innerWidth + 1,
      )
      .map((t) => t.outerHTML.slice(0, 120)),
  );

test("on a phone every list fits the screen", async ({ page }) => {
  await signIn(page);
  for (const path of [
    "payments",
    "subscriptions",
    "invoices",
    "audit",
    "logs",
    "users",
    "account",
    "providers",
    "settings/ai-connections",
  ]) {
    await page.goto(`/dashboard/${path}`);
    await expect(
      page.locator(".react-content table.operational-table").first(),
    ).toBeVisible();
    expect(await clippedTables(page), path).toEqual([]);
  }
});

test("on a phone a payment's amount is on screen", async ({ page }) => {
  await signIn(page);
  await page.goto("/dashboard/payments");
  const amount = page.locator('td[data-label="Amount"]').first();
  await expect(amount).toBeInViewport();
  const box = await amount.boundingBox();
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
});

test("on a phone the range presets fit and the payment filters fold away", async ({
  page,
}) => {
  await signIn(page);
  for (const path of ["overview", "analytics", "payments", "audit", "logs"]) {
    await page.goto(`/dashboard/${path}`);
    const presets = page.locator("nav.range-presets").first();
    await expect(presets).toBeVisible();
    expect(
      await presets.evaluate((n) => n.scrollWidth - n.clientWidth),
    ).toBeLessThanOrEqual(1);
    expect(
      await presets.evaluate((n) =>
        Math.max(
          ...[...n.children].map((a) => a.getBoundingClientRect().height),
        ),
      ),
    ).toBeLessThan(40);
  }

  await page.goto("/dashboard/audit");
  await expect(
    page.locator("form.filters .filters-toggle").first(),
  ).toBeVisible();

  await page.goto("/dashboard/payments");
  const filters = page.locator("form.filters").first();
  const toggle = filters.locator(".filters-toggle");
  await expect(filters.getByRole("searchbox")).toBeVisible();
  await expect(filters.locator('select[name="app"]')).toBeHidden();
  const row = page
    .locator(".react-content table.operational-table tbody tr")
    .first();
  expect((await row.boundingBox())!.y).toBeLessThan(844);
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await expect(filters.locator('select[name="app"]')).toBeVisible();
});

test("on a desktop the filters stay open and have no toggle", async ({
  page,
}) => {
  await signIn(page);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto("/dashboard/payments");
  const filters = page.locator("form.filters").first();
  await expect(filters.locator(".filters-toggle")).toBeHidden();
  await expect(filters.locator('select[name="app"]')).toBeVisible();
});
