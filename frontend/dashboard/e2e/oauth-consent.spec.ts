import { createHash, randomBytes } from "node:crypto";
import { expect, test } from "./fixtures";
import { OWNER_EMAIL, OWNER_PASSWORD } from "./global-setup";

// In a real browser, Allow on the consent page leaves the workspace and lands on the
// client's redirect URI with a code (the CSP form-action allows it), and the code
// exchanges for a token carrying every scope ticked.
for (const redirect of [
  "http://127.0.0.1:33418/callback",
  "https://client.invalid/api/mcp/auth_callback",
]) {
  test(`consent redirects to ${redirect}`, async ({
    page,
    request,
    baseURL,
  }) => {
    const reg = await request.post("/oauth/register", {
      data: {
        client_name: "Scratch client",
        redirect_uris: [redirect],
        token_endpoint_auth_method: "none",
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
      },
    });
    expect(reg.status(), await reg.text()).toBe(201);
    const { client_id } = await reg.json();
    const verifier = randomBytes(32).toString("base64url");
    const challenge = createHash("sha256").update(verifier).digest("base64url");

    await page.goto("/dashboard/login");
    await page.getByLabel("Email address").fill(OWNER_EMAIL);
    await page.getByLabel("Password").fill(OWNER_PASSWORD);
    await page
      .getByRole("button", { name: /sign in|log in|continue/i })
      .click();
    await page.waitForURL(/\/dashboard\/(overview)?$/);

    const q = new URLSearchParams({
      response_type: "code",
      client_id,
      redirect_uri: redirect,
      state: "st123",
      code_challenge: challenge,
      code_challenge_method: "S256",
      resource: `${baseURL}/mcp`,
      scope: "read payments refunds",
    });
    let hit = "";
    page.on("request", (r) => {
      if (r.url().startsWith(redirect)) hit = r.url();
    });
    const violations: string[] = [];
    page.on("console", (m) => {
      if (/Content Security Policy|form-action/i.test(m.text()))
        violations.push(m.text());
    });
    await page.goto(`/dashboard/oauth/authorize?${q}`);
    await expect(
      page.getByRole("heading", { name: /Connect Scratch client/ }),
    ).toBeVisible();
    for (const s of ["payments", "refunds"]) {
      const box = page.locator(`input[name=scopes][value=${s}]`);
      if (await box.count()) await box.check();
    }
    await page.getByRole("button", { name: "Allow" }).click();
    await expect.poll(() => hit, { timeout: 10000 }).toContain("code=");
    expect(hit).toContain("state=st123");
    expect(violations).toEqual([]);
    const code = new URL(hit).searchParams.get("code")!;
    const tok = await request.post("/oauth/token", {
      form: {
        grant_type: "authorization_code",
        code,
        client_id,
        redirect_uri: redirect,
        code_verifier: verifier,
        resource: `${baseURL}/mcp`,
      },
    });
    expect(tok.status(), await tok.text()).toBe(200);
    const t = await tok.json();
    expect(t.scope.split(" ").sort()).toEqual(["payments", "read", "refunds"]);
  });
}

test("signing in from the authorize link returns to the consent page", async ({
  page,
  request,
  baseURL,
}) => {
  const redirect = "http://127.0.0.1:33419/callback";
  const reg = await request.post("/oauth/register", {
    data: {
      client_name: "Return client",
      redirect_uris: [redirect],
      token_endpoint_auth_method: "none",
      grant_types: ["authorization_code", "refresh_token"],
      response_types: ["code"],
    },
  });
  expect(reg.status()).toBe(201);
  const { client_id } = await reg.json();
  const challenge = createHash("sha256")
    .update(randomBytes(32).toString("base64url"))
    .digest("base64url");
  const q = new URLSearchParams({
    response_type: "code",
    client_id,
    redirect_uri: redirect,
    state: "s",
    code_challenge: challenge,
    code_challenge_method: "S256",
    resource: `${baseURL}/mcp`,
  });
  await page.goto(`/dashboard/oauth/authorize?${q}`);
  await page.getByLabel("Email address").fill(OWNER_EMAIL);
  await page.getByLabel("Password").fill(OWNER_PASSWORD);
  await page.getByRole("button", { name: /sign in|log in|continue/i }).click();
  await expect(
    page.getByRole("heading", { name: /Connect Return client/ }),
  ).toBeVisible();
});
