# MCP in the hub, with OAuth, roles and an IP allowlist

Date: 2026-12-05. Status: approved in conversation; this document is for review.

## Intent

An operator wants to run Paymux from an AI client (Claude Code, claude.ai, others) by
connecting it to the hub the way any modern MCP server is connected: paste one URL, sign
in to Paymux in a browser, approve what the client may do. No hand-made token, no separate
binary.

The reasons: it is easier to connect from more places; a leaked long-lived token is worse
than short-lived, revocable, audited access; and an administrator must be able to say who
may connect, what each connection may touch, and from which IP addresses.

## Goals

1. The hub serves MCP at `https://<host>/mcp` (Streamable HTTP, protocol 2025-06-18,
   also answering 2025-03-26 and 2024-11-05).
2. The hub is its own OAuth 2.1 authorization server for that resource, per the MCP
   authorization spec: protected resource metadata (RFC 9728), authorization server
   metadata (RFC 8414), dynamic client registration (RFC 7591), authorization code with
   PKCE S256, refresh tokens with rotation, revocation (RFC 7009), resource indicators
   (RFC 8707).
3. Access is the intersection of: the approving user's role **as it is now**, the scopes
   approved at consent, the mode (live or test) and the apps chosen at consent. It is
   checked on every call.
4. A comprehensive tool set (below), grouped into scopes.
5. Refunds are possible, under caps an administrator sets per currency (per refund and
   per rolling 24 hours). No cap set for a currency means no MCP refunds in it.
6. A dashboard page, **AI connections**, lists connections, revokes them, and holds the
   IP allowlist and the refund caps.
7. Once `/mcp` works, the old path is removed: `cmd/paymux-mcp`, the `pmat_` agent tokens,
   `paymux agent-token`, and `/dashboard/agent/v1`.

## Non-goals

- Payouts, provider accounts and their secrets, API keys, webhook endpoint secrets, users,
  roles, the sign-in policy, hub updates, and settings writes are never reachable over MCP.
- Dispute evidence submission (v1 reads disputes only).
- Server-sent events / server-initiated messages: `/mcp` answers POST with JSON; GET
  answers 405.
- Third-party identity providers for the OAuth server; the hub's own sign-in is used.
- Any new Go dependency. Like `internal/oidc`, this uses the standard library only.

## Anti-goals (failure even if it works)

- A connection that can do more than its user can do in the dashboard right now.
- A user locked out of the dashboard by an IP allowlist mistake.
- A consent page an attacker can dress up as a trusted client (the page must show the
  redirect host, not only the self-declared client name).
- Tokens or secrets in logs, audit entries or error messages.
- A refund over the caps, or a refund retried twice because a client resent a call.

## Who can do what

### New role action

`agent.connect` ("Connect AI clients"): may approve an MCP connection. Granted to admin
(as every action) and to the built-in operator; grantable to custom roles; not given to
viewer.

### Scopes (ticked on the consent page)

| Scope | Lets the connection | Also needs the role action |
|---|---|---|
| `read` | list/get payments with attempts and timeline, refunds, customers, disputes, subscriptions, invoices, apps; analytics summary | `payment.read` (refunds: `refund.read`, invoices and apps: `settings.read`) |
| `logs` | read the Logs page entries | `logs.read` |
| `audit` | read the audit log | `audit.read` |
| `payments` | approve, reject, sync a payment; tag or untag fraud; block or unblock a customer | `payment.cancel` |
| `refunds` | create a refund within the caps | `refund.create` |

A tool runs only if the grant has its scope **and** the user's current role has the action.
`read` is always included. The consent page shows only scopes the user's role can use.

### Mode and apps

At consent the user picks the mode (live or test) and either all apps of the org or a list
of them. A connection never sees other modes or apps; list tools filter, get tools answer
not found.

- Logs and audit have no mode column: they are org-wide operational records covering both modes, whatever mode the connection has. `list_logs` on a connection with an app list returns only rows of those apps (no process-wide or app-less rows); `list_audit` has no app column and is refused for a connection with an app list.
- "All apps" includes apps created after consent. *(My call: that is what "all"
  means on the page; a user who wants a fixed set picks the list.)*
- List tools query across the granted apps in one store query (the dashboard's lists
  already span apps), with one cursor over `(created_at, id)`; no fan-out per app.
- Fraud and customer-block tools use `payment.cancel`, the same action as the
  dashboard's buttons.

### Kept rules from the agent API

- Approve, reject and refund require `expected_version` (the version last read); a
  mismatch answers a conflict with the current version.
- A payment tagged fraud, or whose customer is blocked, cannot be approved over MCP.
- Every answer is headed by the untrusted-data note from `cmd/paymux-mcp`.
- Approving a held payment whose capture the provider confirms late answers success with
  the `approve_on_capture` flag (PR #154).

### Administration

- Every user with `agent.connect` sees their own connections and can revoke them.
- The built-in admin (`settings.admin`) sees and revokes all connections, edits the IP
  allowlist and the refund caps.
- A user disabled, or whose role loses `agent.connect`, has every connection stop working
  at once (checked per call), and their refresh tokens are refused.

## Flow

1. The client calls `/mcp` without a token and gets 401 with
   `WWW-Authenticate: Bearer resource_metadata="https://<host>/.well-known/oauth-protected-resource"`.
2. It reads the protected resource metadata (resource `https://<host>/mcp`, authorization
   server `https://<host>`), then `/.well-known/oauth-authorization-server`.
3. It registers at `/oauth/register`: public clients only (`token_endpoint_auth_method:
   none`), `grant_types` authorization_code and refresh_token, redirect URIs that are
   https, or http on a loopback address (127.0.0.1, [::1], localhost; any port, RFC 8252).
   Registration is rate-limited per IP. A registered client that no user approves within
   24 hours is deleted.
4. It sends the user to `/oauth/authorize` with PKCE S256 (required; `plain` refused),
   `state`, `resource=https://<host>/mcp` (required, exact), and scopes.
5. The user signs in to the dashboard as usual (password, 2FA, or SSO). The consent page
   needs a recent sign-in (the dashboard's existing recent-auth window) and the
   `agent.connect` action. It shows the client name, **the redirect host in bold**,
   whether this client was seen before, the scopes the role allows (pre-ticked: `read`
   only), mode, and apps. Allow or Deny.
6. The code (single use, 60 s, bound to client, redirect URI, PKCE challenge, user, grant)
   goes back to the redirect URI; the client trades it at `/oauth/token`.
7. The token endpoint answers an access token (1 hour) and a refresh token. Refresh
   rotates: each refresh token is single use; a reused one revokes the whole grant
   (theft signal) and raises an alert. A refresh token expires after 30 days unused, and
   every grant after 90 days, when the user approves again.
8. `/oauth/revoke` revokes a token (and with a refresh token, the grant).

Tokens are opaque random strings with prefixes `pmoa_` (access) and `pmor_` (refresh),
stored only as SHA-256 hashes (`auth.HashToken`), never logged. The access token is bound
to the resource `https://<host>/mcp` and is refused anywhere else.

## The /mcp endpoint

- POST with one JSON-RPC message (batches refused); `initialize`, `tools/list`,
  `tools/call`, `ping`, notifications answered 202.
- `Origin` header: absent (non-browser clients) or the hub's own origin; anything else 403
  (DNS rebinding defence from the MCP spec).
- Rate limits (per grant, registration per IP) and the last-used throttle are kept in
  memory in the hub process: one hub runs per deployment. *(My call.)*
- Consent errors: an unknown client or a redirect URI that does not match the
  registration gets an error page, never a redirect. After those check out, Deny, or a
  user without `agent.connect`, redirects with `error=access_denied` and the `state`.
- Each call: IP allowlist, token valid and unexpired, grant not revoked, user enabled,
  role action and scope, mode and app, rate limit (120 calls a minute per grant), then
  the tool.
- Each `tools/call` that changes something is audited as the user, with actor detail
  naming the grant and client (`via: mcp`, `grant`, `client`), before and after, like
  the dashboard's own entries. Reads are not audited one by one; the grant's last-used
  time and IP are updated (at most once a minute).

## Tools

All list tools take `limit` (max 100) and a `cursor`; all money is in minor units with a
currency.

- `whoami`: user, role, grant scopes, mode, apps.
- `list_apps`
- `list_payments` (status, app, flag, customer, created from/to, search) / `get_payment`
  (attempts, card tries, timeline, refunds)
- `approve_payment`, `reject_payment`, `sync_payment` (payments)
- `mark_fraud`, `unmark_fraud`, `block_customer`, `unblock_customer` (payments)
- `list_refunds` / `get_refund`
- `create_refund` (refunds): `payment_id`, `expected_version`, `amount` (0: all
  refundable), `reason` (required), `idempotency_key` (required; a repeat with the same key
  answers the first result)
  - `expected_version` is the payment's version, checked inside `CreateRefund`'s payment
    lock (a new optional field in `CreateRefundInput`, like `ReviewGuard`). *(My call.)*
  - The idempotency key is stored namespaced per grant (`mcp:<grant id>:<key>`), so it
    never collides with an app's API keys or another connection's. A repeat with the
    same key and different payment or amount answers a conflict, as core does today.
    *(My call.)*
  - The refund is sent to the provider by the existing `refund.submit` job
    (`checkout.SubmitRefund`), as dashboard refunds are.
- `list_customers` / `get_customer`
- `list_disputes` / `get_dispute`
- `list_subscriptions` / `get_subscription`
- `list_invoices` / `get_invoice`
- `get_analytics`: totals, succeeded/failed counts, refunds, by currency, for a date range
  (max 366 days)
- `list_logs` (logs), `list_audit` (audit)

Tools reuse the dashboard's and core's existing reads and actions; none of them bypasses
`core`.

## Refund caps

- Set by the built-in admin on the AI connections page, per currency: max per refund and
  max per rolling 24 hours, in that currency's major units on the page, stored in minor
  units.
- The 24-hour cap counts refunds created over MCP in the org (all connections), pending or
  succeeded, in that currency.
- Two refunds at once must not both pass the cap. The payment row lock in
  `core.CreateRefund` is per payment and does not serialise refunds on different
  payments, so the cap check takes a per-org, per-currency counter row
  (`mcp_refund_usage`, `SELECT ... FOR UPDATE` on Postgres; SQLite's single writer)
  inside the `CreateRefund` transaction, through a new optional `CreateRefundInput`
  field (a cap policy). *(Builder-check answer, my call.)*
- The 24-hour sum counts MCP refunds that are pending or succeeded; failed and canceled
  ones do not count, so a provider refusal does not eat the cap. *(My call.)*
- No cap set for a currency: MCP refunds in it are refused with a message naming the
  page where caps are set.
- Each MCP refund raises an alert (Telegram/email as configured) naming the user, client,
  payment and amount.
- `InitiatedBy` is `mcp`.

## IP allowlist

- On the AI connections page; the built-in admin edits it. Entries are IP addresses or
  CIDR blocks (IPv4 and IPv6), each with an optional note. `/0` blocks are refused.
- Empty list: any address may use MCP.
- Applies to `/mcp`, `/oauth/token`, `/oauth/register` and `/oauth/revoke`. It does **not**
  apply to `/oauth/authorize` and the consent page (those are the user's browser, governed
  by dashboard sign-in), nor to the dashboard, so nobody is locked out.
- The client IP is `clientip.From` with the configured trusted proxies, as elsewhere.
- Saving shows the IP the page was loaded from and warns when it is not on the list,
  noting that an MCP client may connect from a different address (claude.ai connects from
  Anthropic's servers).
- A refused call answers 403 `ip_not_allowed` and is logged at Info with the IP (no token).
- Every change is audited.

## AI connections page

Settings section nav entry "AI connections". Columns: client name, redirect host, user,
scopes, mode, apps, created, last used (time, IP), expires. Actions: Revoke. Admin sees
all; others see their own. Below: the IP allowlist and the refund caps (admin only).
Phone layout follows the card pattern (#151).

A new connection raises an alert to admins: "<user> connected <client> (<scopes>, <mode>)".

## Data

New tables (both dialects, next migration numbers):

- `oauth_clients`: id, name, redirect_uris (JSON), created_at, created_ip, approved_at.
- `oauth_grants`: id, org_id, user_id, client_id, scopes (JSON), mode, app_ids (JSON, empty
  = all), created_at, expires_at, revoked_at, revoked_by, last_used_at, last_used_ip.
- `oauth_codes`: hash, grant_id, redirect_uri, code_challenge, expires_at, used_at.
- `oauth_tokens`: hash, grant_id, kind (access/refresh), expires_at, used_at (refresh),
  parent_hash (refresh rotation chain).
- `mcp_ip_allow` (or an org setting): org_id, cidr, note, created_at, created_by.
- Refund caps: org settings keys `mcp_refund_cap_per_refund` and `mcp_refund_cap_daily`
  as currency→minor-units maps, through the existing settings service.

Expired codes, tokens and unapproved clients are swept by housekeeping.

## Removing the old path

In a separate, later PR, after `/mcp` has been checked by hand with Claude Code against
the live hub *(my call: dropping `agent_tokens` cannot be undone)*: delete `cmd/paymux-mcp`, `internal/cli/agent_token.go`,
the `agent_tokens` table (a migration that drops it), `/dashboard/agent/v1` and its tests,
and the docs that mention them. Update the user's Claude Code config from the stdio
command to the URL (`claude mcp add --transport http paymux https://<host>/mcp`).

## Testing

- Unit tests per piece: metadata documents, registration validation, PKCE, code reuse,
  refresh rotation and reuse revocation, resource binding, scope × role matrix (a table
  test over every tool), mode and app filtering, IP allowlist matching and the excluded
  paths, refund caps under concurrent calls (Postgres and SQLite), idempotency key, Origin.
- One end-to-end test that runs the whole OAuth flow against a test hub with a scripted
  client and calls a tool.
- Manual check: connect Claude Code to the dev hub by URL.

## Left to the builder

- File layout (a new `internal/mcp` package for the protocol and tools and
  `internal/oauth` for the server is the expected shape).
- Exact copy on the consent and connections pages, following the dashboard's tone.
- Table and column names, within the shape above.
- Whether the IP allowlist is a table or a settings key.
