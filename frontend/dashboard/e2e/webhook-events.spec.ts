import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Set SHOTS to a directory to also save screenshots of the picker.
const shots = process.env.SHOTS;

test("the event list opens only for Selected events", async ({ page }) => {
  await login(page);
  await page.goto("/dashboard/apps");
  const href = await page
    .getByRole("link", { name: "Demo", exact: true })
    .first()
    .getAttribute("href");
  await page.goto(href!.split("?")[0] + "?tab=webhooks");

  const form = page.locator("form", {
    has: page.getByRole("button", { name: "Add endpoint" }),
  });
  const picker = form.locator(".event-picker");
  await expect(form.getByText("All events", { exact: true })).toBeVisible();
  await expect(picker).toBeHidden();
  if (shots) await form.screenshot({ path: `${shots}/events-all.png` });

  await form.getByText("Selected events", { exact: true }).click();
  await expect(picker).toBeVisible();
  for (const group of ["Payments", "Refunds", "Subscriptions", "Payouts"])
    await expect(picker.getByText(group, { exact: true })).toBeVisible();
  if (shots) await form.screenshot({ path: `${shots}/events-selected.png` });

  await form.getByText("All events", { exact: true }).click();
  await expect(picker).toBeHidden();

  // Subscribe to two events, then the edit view opens with them ticked.
  await form.getByText("Selected events", { exact: true }).click();
  await form.locator('input[name="url"]').fill("https://example.com/picked");
  await picker.getByText("payment.succeeded", { exact: true }).click();
  await picker.getByText("refund.succeeded", { exact: true }).click();
  await form.getByRole("button", { name: "Add endpoint" }).click();
  await expect(
    page.getByText("Signing secret for https://example.com/picked"),
  ).toBeVisible();

  const row = page.getByRole("row", { name: /example\.com\/picked/ });
  await expect(row).toContainText("payment.succeeded, refund.succeeded");
  await row.getByRole("link", { name: "Edit webhook" }).click();
  const edit = page.locator("form", {
    has: page.getByRole("button", { name: "Save endpoint" }),
  });
  await expect(edit.locator(".event-picker")).toBeVisible();
  await expect(edit.locator('input[value="payment.succeeded"]')).toBeChecked();
  await expect(edit.locator('input[value="payment.failed"]')).not.toBeChecked();

  // The edit view: a header, then Endpoint, Signing secret, Delete and
  // Recent deliveries cards, without the endpoint list.
  await expect(
    page.getByRole("heading", { name: "Edit webhook" }),
  ).toBeVisible();
  for (const h of [
    "Endpoint",
    "Signing secret",
    "Delete webhook",
    "Recent deliveries",
  ])
    await expect(
      page.getByRole("heading", { name: h, exact: true }),
    ).toBeVisible();
  await expect(page.getByRole("button", { name: "Add endpoint" })).toHaveCount(
    0,
  );
  if (shots) {
    await page.setViewportSize({ width: 1280, height: 2400 });
    await page.evaluate(() =>
      document.querySelectorAll("*").forEach((el) => (el.scrollTop = 0)),
    );
    await page.screenshot({ path: `${shots}/edit-webhook.png` });
    await page.setViewportSize({ width: 1280, height: 720 });
  }

  await edit.getByText("All events", { exact: true }).click();
  await expect(edit.locator(".event-picker")).toBeHidden();
  await edit.getByRole("button", { name: "Save endpoint" }).click();
  await page.waitForLoadState("networkidle");
  const saved = page.locator("form", {
    has: page.getByRole("button", { name: "Save endpoint" }),
  });
  await expect(
    saved.locator('input[name="event_scope"][value="all"]'),
  ).toBeChecked();
  await expect(saved.locator(".event-picker")).toBeHidden();
});
