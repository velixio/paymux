import { expect, test, type Page } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

async function login(page: Page) {
  await page.goto("/dashboard/login");
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await page.waitForURL(/\/dashboard\/(overview)?$/);
}

const visible = (page: Page) =>
  page.locator("section.react-content:not([hidden])");

// The live connection refreshes pages in the background. With nothing new on
// the server that must leave the page, and a text selection in it, alone.
for (const path of ["/dashboard/overview", "/dashboard/payments"])
  test(`a refresh without new data leaves ${path} alone`, async ({ page }) => {
    await login(page);
    await page.goto(path);
    const row = visible(page).locator("table tbody tr").first();
    await expect(row).toBeAttached();
    // The chart loads on its own and then fits itself to the page.
    await page.waitForLoadState("networkidle").catch(() => {});
    await page.waitForTimeout(500);
    await visible(page).evaluate((section) => {
      const w = window as unknown as { __changes: string[] };
      w.__changes = [];
      new MutationObserver((list) => {
        for (const m of list)
          w.__changes.push(`${m.type} ${m.target.nodeName} ${m.attributeName}`);
      }).observe(section, {
        childList: true,
        subtree: true,
        characterData: true,
        attributes: true,
      });
      getSelection()!.selectAllChildren(section.querySelector("h1")!);
    });
    const selected = await page.evaluate(() => getSelection()!.toString());
    expect(selected).not.toBe("");

    const answered = page.waitForResponse(
      (r) => new URL(r.url()).pathname === path && r.ok(),
    );
    // Not a mouse click, which would clear the selection by itself.
    await page
      .getByRole("button", { name: /refresh/i })
      .first()
      .evaluate((button: HTMLButtonElement) => button.click());
    await (await answered).finished();
    await page.waitForTimeout(300);

    expect(await page.evaluate(() => getSelection()!.toString())).toBe(
      selected,
    );
    expect(
      await page.evaluate(
        () => (window as unknown as { __changes: string[] }).__changes,
      ),
    ).toEqual([]);
  });
