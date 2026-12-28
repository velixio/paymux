import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Set SHOTS to a directory to also save screenshots.
const shots = process.env.SHOTS;
const shot = async (page: Page, name: string) => {
  if (shots)
    await page.screenshot({ path: `${shots}/${name}.png`, fullPage: true });
};

// By name: the label of a select also holds its options.
const field = (page: Page, name: string) =>
  page.locator(`main [name="${name}"]`);

test("a customer is added once, then invoiced from the list", async ({
  page,
}) => {
  page.setDefaultTimeout(8_000);
  await page.setViewportSize({ width: 1280, height: 900 });
  await login(page);
  await page.goto("/dashboard/customers/new");
  await field(page, "name").fill("Client Ltd");
  await field(page, "email").fill("accounts@example.com");
  await field(page, "country").selectOption({ label: "India" });
  await field(page, "state_code").selectOption({ label: "Maharashtra" });
  await field(page, "line1").fill("5 FC Road");
  await field(page, "city").fill("Pune");
  await field(page, "postal_code").fill("411004");
  await shot(page, "customer-new");
  await page.getByRole("button", { name: "Add the customer" }).click();
  await expect(page).toHaveURL(/\/dashboard\/customers\/cus_/);

  // One page asks for money: by card unless a bank transfer is chosen.
  await page.goto("/dashboard/payments");
  await page.getByRole("link", { name: "New payment link" }).click();
  await expect(page).toHaveURL(/\/dashboard\/payment-links\/new$/);
  await expect(field(page, "app")).toBeVisible();
  await shot(page, "link-new-card");
  await page.getByRole("link", { name: "Bank transfer" }).click();
  await expect(page).toHaveURL(/pay=bank/);
  await field(page, "customer").selectOption({ index: 0 });
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page).toHaveURL(/customer=cus_/);
  await expect(field(page, "currency")).toHaveValue("INR");
  await field(page, "amount").fill("1,180.00");
  await field(page, "description").fill("Support");
  await shot(page, "link-new-bank");
  await page.getByRole("button", { name: "Create and email" }).click();
  await expect(page).toHaveURL(/\/dashboard\/invoices\/inv_/);
  await expect(page.getByText("Unpaid", { exact: true })).toBeVisible();
  await shot(page, "invoice");

  await page.goto("/dashboard/customers");
  await page.getByRole("link", { name: "Client Ltd" }).click();
  await page.getByRole("tab", { name: "Invoices", exact: true }).click();
  await expect(
    page.getByText("₹1,180.00").filter({ visible: true }).first(),
  ).toBeVisible();
  await shot(page, "customer");
  for (const name of ["email-senders", "payout-vouchers"]) {
    await page.goto(`/dashboard/${name}`);
    await expect(
      page.getByRole("heading", { level: 1 }).filter({ visible: true }).first(),
    ).toBeVisible();
    await shot(page, name);
  }
});
