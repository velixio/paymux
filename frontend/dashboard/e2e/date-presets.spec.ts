import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

const visible = (page: Page) =>
  page.locator("section.react-content:not([hidden])");

test("quick date ranges fill in the dates and keep the other filters", async ({
  page,
}) => {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);

  await visible(page)
    .getByRole("link", { name: "Yesterday", exact: true })
    .click();
  await expect(page).toHaveURL(/range=yesterday/);
  await expect(page.locator("#revenue-data")).toHaveAttribute(
    "data-bucket",
    "hour",
  );

  await page.goto("/dashboard/payments?status=succeeded");
  const main = visible(page);
  await expect(main.getByText("From date", { exact: true })).toBeVisible();
  await expect(main.getByText("To date", { exact: true })).toBeVisible();
  const yesterday = main.getByRole("link", { name: "Yesterday", exact: true });
  await yesterday.click();
  await expect(yesterday).toHaveAttribute("aria-current", "page");
  await expect(page).toHaveURL(/status=succeeded/);
  const from = main.locator('input[name="from"]');
  await expect(from).toHaveValue(/^\d{4}-\d\d-\d\d$/);
  await expect(main.locator('input[name="to"]')).toHaveValue(
    await from.inputValue(),
  );
  if (process.env.SHOTS)
    await page.screenshot({ path: `${process.env.SHOTS}/payments.png` });
  await main.getByRole("link", { name: "All time", exact: true }).click();
  await expect(from).toHaveValue("");
  await expect(page).toHaveURL(/status=succeeded/);
  await expect(page).not.toHaveURL(/from=/);
});
