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

  // The PDF opens in a new tab; a month downloads as one archive. The PDF is
  // rendered by a job, so wait for its link.
  await expect(async () => {
    await page.goto("/dashboard/invoices");
    await expect(
      page.getByRole("link", { name: "View", exact: true }),
    ).toBeVisible({ timeout: 1_000 });
  }).toPass({ timeout: 20_000 });
  const view = page.getByRole("link", { name: "View", exact: true });
  await expect(view).toHaveAttribute("target", "_blank");
  const pdf = await page.request.get((await view.getAttribute("href"))!);
  expect(pdf.headers()["content-disposition"]).toMatch(/^inline;/);
  expect((await pdf.body()).subarray(0, 5).toString()).toBe("%PDF-");
  // The month section must not take the j/k keys from the invoice list.
  await page.keyboard.press("j");
  await expect(page.locator("tr[data-nav-row]")).toContainText("Client Ltd");
  await page.getByText("Download a month (ZIP)").click();
  await shot(page, "invoices-months");
  const download = page.waitForEvent("download");
  await page.getByRole("link", { name: /^[A-Z][a-z]+ \d{4}$/ }).click();
  expect((await download).suggestedFilename()).toMatch(
    /^invoices-\d{4}-\d{2}(-test)?\.zip$/,
  );

  // An invoice issued in another tool is kept with its PDF and listed too.
  await page.goto("/dashboard/invoices");
  await page
    .getByRole("link", { name: "Add an invoice issued elsewhere" })
    .click();
  await expect(page).toHaveURL(/\/dashboard\/outside-invoices\/new$/);
  await field(page, "source").fill("Othertool");
  await field(page, "number").fill("OLD-0001");
  await field(page, "issued_on").fill("2026-01-05");
  await field(page, "buyer").fill("Globex Ltda");
  await field(page, "amount").fill("7,700.00");
  await field(page, "pdf").setInputFiles({
    name: "OLD-0001.pdf",
    mimeType: "application/pdf",
    buffer: Buffer.from("%PDF-1.4 original"),
  });
  await shot(page, "outside-new");
  await page.getByRole("button", { name: "Add the invoice" }).click();
  await expect(page).toHaveURL(/\/dashboard\/outside-invoices\/xinv_/);
  await expect(page.getByText("Globex Ltda")).toBeVisible();
  await shot(page, "outside");
  await page.goto("/dashboard/invoices");
  await expect(page.getByText("Issued in Othertool")).toBeVisible();
  await page.getByText("Download a month (ZIP)").click();
  await expect(page.getByText("1 issued elsewhere")).toBeVisible();
  await shot(page, "invoices-both");

  await page.goto("/dashboard/customers");
  await page.getByRole("link", { name: "Client Ltd" }).click();
  // The customer's own tab, after the open page of the same name in the top bar.
  await page.getByRole("tab", { name: "Invoices", exact: true }).last().click();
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
