import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

const visible = (page: Page) =>
  page.locator("section.react-content:not([hidden])");

test("Overview shows what is kept and Fees where the rest went", async ({
  page,
}) => {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
  const tiles = visible(page).locator(".revenue-kpi .kpi-label");
  await expect(tiles).toHaveText(["Gross", "Refunds", "Fees", "You keep"]);

  await page.goto("/dashboard/fees?range=12m");
  const main = visible(page);
  await expect(main.getByRole("heading", { name: /^Fees/ })).toBeVisible();
  await expect(main.locator(".fee-kpis article")).toHaveCount(4);
  await expect(
    main.getByRole("columnheader", { name: "No fee reported" }),
  ).toHaveCount(2);
  await expect(
    main.getByRole("heading", { name: "By payment method" }),
  ).toBeVisible();
  const href = await main
    .getByRole("link", { name: "Download CSV" })
    .getAttribute("href");
  const res = await page.request.get(href!);
  expect(res.status()).toBe(200);
  expect(await res.text()).toContain("start,provider,method,fee_group,fee,currency");
  if (process.env.SHOTS) {
    await page.screenshot({
      path: `${process.env.SHOTS}/fees.png`,
      fullPage: true,
    });
    await page.setViewportSize({ width: 390, height: 840 });
    await page.screenshot({
      path: `${process.env.SHOTS}/fees-phone.png`,
      fullPage: true,
    });
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.goto("/dashboard/overview?range=12m");
    await expect(visible(page).locator(".revenue-chart svg")).toBeVisible();
    await page.screenshot({
      path: `${process.env.SHOTS}/overview.png`,
      fullPage: true,
    });
  }
});
