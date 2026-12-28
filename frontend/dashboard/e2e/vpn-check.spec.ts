import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

const visible = (page: Page) =>
  page.locator("section.react-content:not([hidden])");

test("the VPN check is set up from Settings and never shows its key", async ({
  page,
}) => {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
  await page.goto("/dashboard/settings");
  const main = visible(page);
  await main.getByRole("link", { name: "VPN check" }).click();
  await expect(main.getByText("Off: no API key")).toBeVisible();

  await main.getByLabel(/API key/).fill("e2e-secret-key");
  await main.getByLabel(/Lookups per day/).fill("10000");
  await main.getByRole("button", { name: "Save VPN check" }).click();
  const review = page.getByRole("dialog");
  await expect(review).toBeVisible();
  await expect(review).not.toContainText("e2e-secret-key");
  if (process.env.SHOTS)
    await page.screenshot({ path: `${process.env.SHOTS}/vpn-review.png` });
  await review.getByRole("button", { name: /confirm|save|apply/i }).click();
  await expect(main.getByText("On", { exact: true })).toBeVisible();
  await expect(main.getByText("0 of 10,000 used, 10,000 left")).toBeVisible();
  await expect(main.getByRole("button", { name: "Test key" })).toBeVisible();
  expect(await page.content()).not.toContain("e2e-secret-key");
  if (process.env.SHOTS) {
    await page.setViewportSize({ width: 1280, height: 1000 });
    await page.screenshot({ path: `${process.env.SHOTS}/vpn.png` });
    await page.setViewportSize({ width: 390, height: 840 });
    await page.screenshot({ path: `${process.env.SHOTS}/vpn-phone.png` });
  }
});
