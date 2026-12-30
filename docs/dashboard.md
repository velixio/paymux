# Dashboard operations

The dashboard operates the hub's existing records. It is not the public website or its sample payment demo. Sign in on your own hub under `/dashboard/`, check the selected mode, and confirm the application and provider account before changing anything.

## Navigation and roles

The navigation groups payment operations, billing, integration configuration, and administration. Available pages and actions depend on your role.

| Built-in role | Intended access |
|---|---|
| Viewer | Read payment and refund records and settings. |
| Developer | Viewer access plus webhook endpoints: add an endpoint, choose its events, change its URL, rotate its signing secret, disable or delete it, and replay deliveries. No refunds, keys or other settings. Developers manage webhooks on the **Webhooks** page. |
| Operator | Viewer access plus operational actions such as payment cancellation, refunds, dispute handling, replay, and invoice reissue. |
| Admin | Configuration, app/key/provider management, payouts, users, roles, and audit access. |

Custom roles can receive explicit actions. User and role management remain administrator-only. A hidden action is not an invitation to call its URL directly: the server checks permissions on writes as well. API key scopes are a separate control from dashboard roles.

The **API** page (under Developers, open to every signed-in user, including users limited to some apps) gathers what you need to call the API: the base URL, links to the API reference and the OpenAPI spec, how to authenticate, your apps and their ids, a quick-start `curl`, the endpoint list, how to verify webhook signatures and the MCP address. It never shows a key.

## Signing in, "Remember me" and your sessions

The login page has a **Remember me for 30 days** checkbox, off by default (the number is the setting `session_remember_days`; 0 hides the checkbox). Without it a sign-in ends after 12 hours idle or 7 days at most (`session_idle_hours`, `session_max_days`). With it the sign-in lasts up to the chosen number of days from the moment you signed in, as long as you use it at least once in that many days; both limits are that number, and using the dashboard does not extend it. You still enter the password and the authenticator code every time you sign in. The three settings are on *Settings*, under *Sign-in sessions*, with the value in effect and where it comes from.

**Your sessions** (the link in the header) lists where you are signed in, with *Sign out* for each, *Sign out all other sessions* and *Change password* (which ends every session, this one too). The Users page shows how many live sessions each user has. On a user's *Manage* page, administrators see each session: browser and system, IP address, network, location (with a GeoIP database, see `PAYMUX_GEOIP_DB`), first and last activity, and when it ends, and can sign out one session or every session (*Sign out everywhere*). Creating keys, changing roles and similar actions ask for your password and code again when the last full sign-in is more than 12 hours old.

## Applications and keys

An application owns its API integration and webhook endpoints. Every application is either a live app or a test app, with its own id. Creating one makes both: a live app with the slug you choose and its test twin (`<slug>-test`), each with its own id. A test app's keys, webhook endpoints, provider accounts and records are all test-mode, and a live app's are all live, so nothing done to a test app (revoking a key, deleting a webhook, unlinking a provider) can touch live data. The Apps page lists the apps of the selected mode, and switching modes on an app's page opens its twin. Settings, branding and the tax profile start as a copy of the twin's and are changed separately from then on. A custom domain serves the pay pages of both apps. Apps made before this split were live apps with test keys; on the first start after the upgrade Paymux gives each a test twin and moves its test-mode keys, webhook endpoints, provider links and records there, leaving every live row on the same app id. Its detail tabs include keys, webhooks, branding, providers, domains, tax, and settings. **Branding → Accepted currencies** is an optional allow-list: blank stays dynamic and permits any currency supported by the selected provider route; for example `USD, INR, EUR` rejects every other currency before checkout.

- Create keys with minimal required scopes; a key always has its app's mode. Copy new secret material when displayed; it is not recoverable from a later page visit.
- Revoke unused keys after migrating callers. Do not rotate a key without updating its consumers.
- Link eligible provider accounts to the app. A provider account existing in the organization does not by itself make it available to every app.
- Keep app return URLs, domain settings, and webhook receiver destinations distinct.

## Provider accounts

The list shows account, connector, mode, status, currencies, and purposes. Open an account for credentials, app links, provider-specific configuration, and the provider webhook URL. The detail page also retains inbound payload/header history, processing errors, matched Paymux transactions, and trace-log links. Webhook URLs are deliberately absent from the list.

Register that exact account URL in the provider dashboard. A provider account's webhook secret is not your app endpoint's `whsec_` signing secret. For Zoho connection and callback registration, follow the [runbook](runbook.md).

## Trace a payment

Start with the payment ID or your order reference in **Payments**. Inspect:

The payment page is one screen. The header gives the amount, status, ID, order reference, app and creation time, with **Refund**, **Tag as fraud**, **Sync from provider**, **Send status webhook** and the payment's logs beside it. A banner says what needs you: a payment under review (with **Approve** and **Reject**), a checkout fraud protection blocked (with **Allow checkout**), a failure, or webhook deliveries that are failing. A strip then shows the fee, the net, the card or method that paid, the customer and the risk. Below it:

1. **Timeline**: one line per step, to the second, in time order: created, checkout started, each try (captured, authorized or its error, with card, bank and 3D Secure result; an authorized one says that it is not charged, and names the provider when the provider, not Paymux, has to finish it), under review with the reason, approved, rejected or tagged as fraud and by whom, refunds and who made them. Who acted is named to roles that can read the audit log, and reads "a team member" to others. **Provider IDs and logs** opens within a try. **All events** adds ledger records and other events to the same list.
2. **Webhooks**: each event sent for the payment, with each endpoint's result. A failing one is open, with **Retry** per endpoint and **Redeliver to all**.
3. **Money**: amount, received, the provider's fee and tax on the fee, net, and refunded. The fee is the provider's own figure: from the settlement once one lists the payment, otherwise as the provider reported it at capture (Whop does). The note under it says which. A provider that itemizes its fees (Whop, from its ledger; Paddle, from the transaction and its approved refund adjustments, where a fee Paddle keeps on a refund stays in the fees) shows them grouped instead, processing, refund and dispute fees, each opening to its lines, and Net is what the payment left in the account: received less refunds and every fee, so a fully refunded payment shows the fees it still cost. The `fees.sync` job reads these every 10 minutes, 40 payments a run, newest first: once after capture, again for an hour after a refund or dispute changes, and back through older payments until all are read. **Sync from provider** reads them at once.
4. **Customer**: name, email, phone and address, the merchant reference, legal name and GSTIN if present, and their other payments in the same mode.
5. **Risk**: the provider's checks as ticks and crosses for the latest try that has them, and the IPs that opened the checkout and paid.

Anything a provider didn't send is left out, and is never shown as a failed check. Simulator payments also have **Test tools**.

The **Money** panel links the invoices and credit notes issued for the payment. A bank transfer also has **Mark received**, then **Record refund**: see [payments](payments.md#receive-a-bank-transfer). Disputes have their own page.

When a provider reports a fraud review, the top tile shows its score and the **Risk** panel shows the address, ZIP or postal code, CVV and 3D Secure results, then the location, buyer IP and authorization code. The Low (below 40), Medium (40-74) and High (75+) labels are Paymux display bands, not a provider verdict. Paymux collects this as soon as a payment arrives, and a background job fills in existing payments at up to 20 a minute without changing their status. If the provider has no score yet, Paymux asks once more about ten minutes later; a score finished after that appears after **Sync from provider**. This data is available in the dashboard only, not the API or application webhooks.

A payment held in review because of declined cards (flag `declined_cards`, `card_testing`, `customer_blocked`, `vpn`, `ip_mismatch` or `address_mismatch`) shows **Approve payment**: it moves the payment to `succeeded` and sends your app `payment.succeeded`. Refund it instead if the buyer is not genuine. The **Customer** panel shows when a customer is blocked from paying, with **Block customer** or **Unblock customer**. **Tag as fraud** marks any payment with the `fraud` flag (a stolen card, card testing, a fraud alert from the provider) and **Remove fraud tag** clears it; the tag changes nothing else, so refund the payment and block the customer as needed. The payments list shows a **Fraud** badge and filters by tag (**Any tag**: fraud, card testing, declined cards, blocked customer, VPN, IP mismatch and the other review flags). These buttons need `payment.cancel` and `payment.read`, and each use is in the audit log. The **Checkout IPs** panel shows the IPs that opened the pay page, with country, network and VPN tags, and whether the IP that paid is one of them. In the payments list, a row shows the country flag of its first checkout IP as soon as the payment has one, and the card billing country flag once a provider reports it. The Risk panel's **Card billing address** is the address the buyer entered at the provider, and says **Order billed to …** when it is in another country than the order's. See [Payments](payments.md) for the rules and their settings.

A refund request or replay action is different from provider reconciliation. Use the detail page to confirm the target, review the action, and inspect the final server response. Payment and attempt status are explained in [payments](payments.md).

## Settings and inheritance

Organization settings are grouped by purpose. App settings show effective values and sources and allow supported overrides. Switching groups retains edits; a navigation warning lets you keep editing or discard unsaved changes. A review dialog precedes configured changes.

Save and confirm the effective value. A validation error leaves the submitted value available to correct; it does not mean the new policy became active. Resetting an app override restores inheritance from the organization.

Routing settings include a route tester. Verify the intended application, currency, amount, country, and purpose before applying new traffic rules.

Routing rules can also cap successful sales or captured amount per UTC day, week, or month. When a rule's limit is exhausted, evaluation continues to the next matching rule or catch-all. Amount limits use minor units. These counters are routing controls, not an accounting limit; the ledger and provider remain authoritative.

**Organization settings → Notifications** sends selected mode-specific events to an email address, a Telegram chat, or both. Payment messages include the amount and, when collected, the customer's email and country. In Telegram, a payment's created, action-required, processing, succeeded, failed, canceled and expired events update one message per payment. It shows the failed attempts grouped by reason, with times in UTC. Under **Telegram sound**, choose which events ping the chat; `payment.succeeded`, `refund.succeeded`, `dispute.opened` and `dispute.lost` do by default, and an event you add starts silent. Silent events post or edit without a ping. Edits should not send a notification, which has been tested only against a fake Bot API, so a later payment event with sound on posts a new message at the bottom of the chat and deletes the old one; a message past Telegram's 48-hour deletion limit stays. Paymux also posts a new message when the old one can no longer be edited, for example after the automatic deletion. **Send a test message** posts a sample with made-up data to the saved chat, with or without sound, for the message type you choose. A payment already in progress when you upgrade also gets a new message on its next event, and if Paymux stops after Telegram accepts a message but before saving its ID, a retry can post a duplicate. Other events, including `payment.needs_review`, post their own message, and email stays one message per event. Telegram bot tokens are encrypted and shown only while entered. Telegram messages can be kept or deleted automatically after 1–47 hours; 47 hours is the default because the Bot API cannot delete messages once they are 48 hours old. The deletion is a durable job, so it survives a Paymux restart. Recommended events cover payment creation/success/failure, refunds, and disputes; customize the comma-separated list when an operator should receive fewer messages.

**Organization settings → VPN check** looks up buyers' IPs at vpnapi.io to tell a VPN, proxy or Tor exit. Turn it on or off, save the API key (encrypted, never shown again) and set your plan's lookups per day. The page shows today's use and what is left, counted by Paymux because vpnapi.io reports no balance: lookups made elsewhere with the same key are not included, and the count starts again at 00:00 UTC. **Test key** looks up one public address. Paymux warns the Telegram chat and email address set under Notifications (the live ones, or the test ones when live has none on) and keeps an alert when less than 10% is left, the limit is reached, the key is refused, or three lookups in a row fail, at most once a day for each. While the check is off or a lookup fails, payments go through without it. What happens to a match is set by `review_vpn` and `block_vpn_checkout`.

## Subscriptions: changing the amount

On a subscription's page, *Change the amount* sets a new amount per period (from the next period; for a subscription Paymux bills itself the difference can also be charged for the current one). The control follows what the provider can do (`connector.Info.CanChangeSubscriptionAmount`): where it keeps the plan of a subscription paid by a given method (Razorpay does for cards and UPI), the form is not shown and the page says *the provider cannot change the plan of a card subscription; cancel it and start a new one*. If a change is attempted anyway, or the provider refuses it, the page shows the same words or the provider's own message (with secrets removed) instead of a generic error. The change is audited as `subscription.update`. The other controls (cancel, a new checkout link for a customer who has to authorise a mandate, the simulator's renewal) appear only where they apply to the subscription's billing model.

## Disputes, reconciliation, and alerts

Use **Disputes** to track due dates, inspect provider capabilities, upload evidence, and submit or accept supported actions. Some providers require manual dispute entry. An evidence file being uploaded locally is not equivalent to a successful provider submission.

Use **Reconciliation** to compare hub records with a provider and inspect unresolved items. After an outage or restore, run it for affected accounts before assuming your records are current.

Use **Logs** (permission `logs.read`: admins, or a custom role you give it) to investigate a failure: the errors and warnings kept in the database, failed provider calls with their redacted request and response, rejected API and webhook requests and failed jobs. Filter by time, level, kind, connector, account, request id, payment id, any other id and text; follow an id to the rows that share it; export the filtered rows as JSON lines. Payments, attempts, refunds and subscriptions link to their own logs. See the runbook's *Logs* section.

Use **Update** (admins only) to install a newer release: it shows the running and the latest version with a link to the release notes, then downloads, verifies (checksum and cosign signature, always) and installs it and restarts Paymux onto the new binary. The button is disabled, with the reason, when `cosign` is missing or the binary cannot be replaced (then update with your package manager or image). An older or the same release needs the *Force* box. Take a backup first; the migrations run on the restart. Details and limits are in [Upgrades](upgrades.md#updating-from-the-dashboard).

Use **Alerts** to triage retained operational alerts. Acknowledgement records that someone reviewed the alert; it does not repair the underlying condition. Review the audit log for administrative changes.

## Overview and payment analytics

**Overview** combines the revenue summary with a compact payment-health chart and the top customer countries. Use **Analytics** for the detailed view: created, paid, failed, waiting/review, and expired/canceled payment cohorts; country rankings and CSV export; provider and payment-method attempt performance; and the most frequent provider failure reasons.

Analytics can be filtered by date range, app, currency, customer country, and time bucket. Counts are grouped by the payment creation time, while each payment is classified by its current status. Provider and method tables are attempt-level, so a failed retry followed by a successful retry remains visible. Country uses the payment routing country when present and otherwise the stored customer billing country. **Payments** links in the country table open the matching transactions.

When `default_currency` is set, a payment in another currency shows its amount in the default currency first and the currency the customer paid in beneath it, on **Payments** and on the payment's page (with fees, refunds and net). For USD, Paymux uses the worth the provider reported for the charge where it reports one (Whop does). Otherwise it converts at the rate of the payment's day, and marks the figure with ≈. A payment with no usable rate shows only the currency paid. **Analytics** then opens on *All, converted*, at the same daily rates as Overview; pick a currency to see it on its own. These figures are for reading only: invoices, refunds and the ledger keep the currency paid, and the amount that reaches your balance can differ.

Live and test data are always isolated by the dashboard mode switch. Overview and Analytics combine currencies only when `default_currency` is set (see below), at daily rates that can differ from what providers settle. Provider settlement data remains authoritative.

Operational pages update automatically while the dashboard is open. A single authenticated server-sent events stream carries lightweight change notices scoped to the signed-in organisation and selected mode; it never sends payment or webhook payloads. The browser coalesces bursts and reloads clean Overview, Analytics, Fees, Payments, Subscriptions, Invoices, Disputes, Reconciliation, Reports, and Alerts data. Pages with unsaved edits are left alone. The status bar shows **Live** when the stream is connected and **Reconnecting** while the browser resumes it using the last event ID.

**Fees** (under Operations) adds up what the providers charged, by provider, by payment method, by fee type and over time, each with its rate of gross so that the costliest stand out, with the same date, app and currency filters as Overview and a CSV of every line. A payment's fee is the itemized lines where its provider gives them, otherwise the fee and tax its settlement or capture reported. It is dated by the charge; refund and dispute fees are dated by their own day. A payment with no fee reported is counted beside the totals and never taken as free. The figures leave out your own costs, so *You keep* is not profit.

**Payments**, **Audit log** and **Logs** have quick date ranges above their filters: Today, Yesterday, 7D, 30D, This month, Last month and All time. They fill in the From and To dates and keep the other filters. Overview, Fees and Analytics have Yesterday too, shown by hour and compared with the day before. Days follow the dashboard's time zone.

## Tabs, revenue chart and shortcuts

The dashboard keeps pages open as tabs. Overview is pinned. Alt-click a link (or open a page from the pinned Overview) to open it in a new tab; reload the browser and your tabs come back. A tab with unsaved edits shows a dot and asks before it closes. A page that shows a secret only once, such as a new API key, closes its content when you leave the tab, so copy the secret before switching. Shortcuts: `[` and `]` switch tabs, `g` then `1` to `9` jumps to a tab, `g w` closes the current tab, `g t` reopens the last closed one, `Ctrl+K` (or `/`) opens the command bar and `?` lists all shortcuts. In tables, `j` and `k` move between rows, `Enter` opens one and `Alt+Enter` opens it in a new tab.

Overview, Fees and Analytics open on **This month** (the 1st up to today). The revenue section supports Today, Yesterday, 7D, 30D, This month, Last month, 3M, 6M, 12M, YTD, All time, and custom dates; hour, day, week, month, and quarter buckets; and app and currency filters. Gross, refunds, fees and **You keep** (gross less refunds and provider fees) include change against the previous period of the same length, and **Download CSV** exports the buckets. While `default_currency` is `off`, USD is preferred when it has activity; otherwise the chart uses the active native currency with the highest activity measured in minor units. The currency picker and native-currency breakdown show each currency without estimated conversion.

To report all revenue in one currency, pick a code such as USD for `default_currency` on *Settings*, under *Reporting* (the default, `off`, keeps the behaviour above). Overview and its CSV then convert every other currency at the rates on *FX rates*, day by day and through INR, so converting into a currency other than INR also needs a rate for that currency. Where you have stored no rate for a day, indicative market rates fill the gap (European Central Bank rates from Frankfurter, fetched automatically; turn this off with `fx_provider` under *Reporting*), and the page says when they were used. Market rates are listed separately on *FX rates* and are never used for invoices or GST. Only rates fetched since the provider was turned on exist, so older days are marked as estimated unless you store a rate for them. A day without its own rate uses the latest earlier rate (or else the earliest later one) and the page marks the totals as estimated; a currency with no rate at all is left out and named on the page. These figures are for reporting only and can differ from what providers settle. Picking a single currency in the filter still shows that currency's native amounts.

The command bar finds pages, open tabs and actions, opens a payment, subscription, invoice or dispute by its id, and searches payments, subscriptions and invoices for an email address or any text. On list pages, **Save filter** keeps the current filters as a chip in this browser; the invoice list also searches by invoice number or buyer.

## Themes and responsive behavior

The React dashboard uses a compact application shell with a fixed header and independently scrolling content. Collapse the desktop sidebar to an icon rail using **Collapse sidebar**; **Expand sidebar** restores labels. The browser remembers the choice. Changing routes starts the content at the top, and changing sidebar size keeps current form edits.

The dashboard has a personal light/dark control and responsive navigation. The **Appearance** page chooses the organisation's dashboard theme (Stripe, Paddle, Midnight or your own); each person can pick their own on the **Account** page. Making, editing, exporting and importing themes is covered in [Dashboard themes](themes.md). Per-app customer-page themes are a separate setting on the same page. The marketing site's saved theme does not configure your hub. On narrow screens, tables can scroll inside their containers and navigation opens in a sheet.

## Browser errors and uncertain writes

If a write fails at the network layer, inspect the authoritative detail page before repeating it. A closed dialog or interrupted browser connection does not prove a server operation was canceled. For API-backed automation use stable idempotency keys; for dashboard operations verify the resulting resource and audit entry.
