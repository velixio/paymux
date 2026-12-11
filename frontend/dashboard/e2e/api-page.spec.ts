import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

// Set SHOTS to a directory to also save a screenshot of the API page.
const shots = process.env.SHOTS;

test("the API page links the reference and shows the base URL", async ({
  page,
  baseURL,
}) => {
  await page.setViewportSize({ width: 1280, height: 900 });
  await login(page);
  await page
    .getByRole("navigation", { name: "Workspace navigation" })
    .getByRole("link", { name: "API" })
    .click();
  await expect(page).toHaveURL(/\/dashboard\/api$/);
  await expect(page.getByText("Developers")).toBeVisible();
  const reference = page.getByRole("link", { name: "API reference" });
  await expect(reference).toHaveAttribute("href", "/docs");
  await expect(reference).toHaveAttribute("rel", /noopener/);
  await expect(page.getByText(`${baseURL}/v1`).first()).toBeVisible();
  await expect(page.getByText("/v1/payments").first()).toBeVisible();
  if (shots) await page.screenshot({ path: `${shots}/api-desktop.png` });
});
