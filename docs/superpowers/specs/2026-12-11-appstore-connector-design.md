# App Store subscriptions through Paymux: design

Status: proposed, 2026-12-11. Google Play follows the same shape later (section 12).

## 1. Why

VoiceStudio sells Pro on iOS through the App Store (bundle `sh.voicestudio.pro.mobile`, app 6829326272). On the web it already sells through Paymux (Paddle, Whop, Razorpay). Today the plan was for the VoiceStudio backend to talk to Apple directly. That would leave Apple's keys, signature checks and notification recovery in the app backend, and VoiceStudio would need a second billing integration, and a third once Google Play arrives.

Paymux already does that job for the web: provider secrets, verified inbound webhooks, deduplicated events, reconciliation, signed outbound webhooks, audit. Putting the App Store behind Paymux gives VoiceStudio one billing contract for every channel.

**Split of responsibility.**

- **Paymux owns billing facts:** is this purchase genuine, which customer it belongs to, and whether the subscription is active, in grace, refunded or ended, with its period end.
- **The app backend owns entitlements:** licence ids, device seats, trials, admin removal. Paymux never stores licences or seats.

## 2. Goals, non-goals, anti-goals

**Goals**

- Verify App Store purchases and App Store Server Notifications V2 in Paymux, and turn them into Paymux subscriptions and the existing `subscription.*` webhooks.
- Keep one stable Paymux subscription id per Apple subscription, across renewals, upgrades within the group, grace and resubscribes.
- Never lose a notification for long: recover missed ones from Apple's Notification History.
- Route sandbox events to test mode and production events to live mode, by provider account.
- Hold the App Store Server API key in Paymux only, sealed like other provider configs.

**Non-goals (this version)**

- Google Play (section 12).
- Consumables and non-consumables; auto-renewable subscriptions only.
- Starting purchases: the app uses StoreKit on the device, Paymux never shows a checkout for this connector.
- Issuing refunds (Apple decides them) or Apple's CONSUMPTION_REQUEST answers.
- GST invoices: Apple is merchant of record.
- Licence, seat or trial logic.

**Anti-goals (a failure even if it works)**

- Granting access on an unverified payload, or on a payload for another bundle or environment.
- A sandbox purchase (any Apple ID can make one) changing a live subscription.
- Two Paymux subscriptions for one Apple `originalTransactionId`.
- Paymux routing a normal payment or a web subscription to this connector.

## 3. Approaches considered

| Approach | For | Against |
|---|---|---|
| A. App backend talks to Apple directly | Fewest hops; quickest for one app | Apple key and JWS checks in the app backend; separate code for web, Apple, Google; no shared recovery, audit or dashboard |
| **B. Paymux App Store connector (chosen)** | One contract for all channels; secrets, dedupe, recovery, audit and dashboard already exist; Google Play reuses the shape | More work up front (about 1–2 weeks); Paymux sits on the purchase-activation path |
| C. A third-party store service (RevenueCat and similar) | Fastest to ship, handles both stores | Another vendor with customer data; fees; overlaps what Paymux is for |

B was chosen: Paymux is already the billing layer for the web, and the extra hop costs about a second, which licences do not notice.

## 4. Provider accounts and URLs

New connector `appstore`, two provider accounts:

| Account | Mode | Apple environment | Linked app |
|---|---|---|---|
| `appstore-live` | live | Production | `voicestudio` |
| `appstore-sandbox` | test | Sandbox | `voicestudio-test` |

Notification URLs, entered in App Store Connect (App Information → App Store Server Notifications, Version 2):

- Production: `https://paymux.shimul.me/hooks/<appstore-live provider account id>`
- Sandbox: `https://paymux.shimul.me/hooks/<appstore-sandbox provider account id>`

These go through the existing `internal/inbound` handler. No new public route.

**Account config** (sealed, like other provider configs):

| Field | Example | Secret |
|---|---|---|
| `bundle_id` | `sh.voicestudio.pro.mobile` | no |
| `app_apple_id` | `6829326272` | no |
| `issuer_id` | `d5a51171-cff9-4ec7-8092-d7fa1372feeb` | no |
| `key_id` | `P7FDW658LQ` | no |
| `private_key` | the `.p8` contents | **yes** |
| `products` | `{"sh.voicestudio.pro.monthly": {"interval": "month", "interval_count": 1}}` | no |

The environment is fixed by the account's mode: test means Sandbox, live means Production. It is not a config field, so one cannot be pointed at the other.

## 5. The connector

**`connector.Info`**

- `Capabilities`: webhooks, subscription fetch and cancel-not-supported. No checkout capability.
- `MerchantOfRecord: true`.
- `SubscriptionModes`: provider-managed.
- `Currencies`: all App Store currencies. These are informational, because routing never picks the connector.
- `WebhookEvents`: the notification types in section 6.

**Never routed.** Routing must skip any account whose connector cannot start a checkout. Add `Info.StoreBilled bool`; `routing.Choose` and `checkout.RoutingAccounts` drop store-billed accounts. A test asserts that a catch-all rule naming `appstore` still returns `no_route` for a payment.

**`CreateCheckout`, `CreateSubscriptionCheckout`:** return `ErrUnsupported`.

**`VerifyWebhook`**

1. Parse `signedPayload` as a compact JWS (ES256).
2. Take the `x5c` chain from the header. Verify the leaf → intermediate → **Apple Root CA - G3** (pinned in the binary, not fetched). Check validity periods at `signedDate`, then the signature.
3. Check that `data.bundleId` and `data.appAppleId` equal the config, and that `data.environment` matches the account's mode.
4. Do the same chain check on the nested `signedTransactionInfo` and `signedRenewalInfo`.
5. Reject if any step fails (400, logged, no state change).

OCSP and revocation checks are left out of version 1 and noted in section 11.

**`WebhookEventIDer`:** the event id is `notificationUUID`. The existing dedupe in `provider_events` makes repeats no-ops.

**`ParseWebhook`:** builds one `connector.Notification` with a `SubscriptionSnapshot` (mapping in section 6):

- `ProviderSubscriptionID` = `originalTransactionId`.
- `ProviderRef` = `appAccountToken`, lowercased UUID.
- Amount from the transaction `price`, converted from milliunits to the currency's minor units, and its `currency`.
- Period from `purchaseDate` to `expiresDate`.

**`FetchSubscription`:** App Store Server API `GET /inApps/v1/subscriptions/{originalTransactionId}`, mapped the same way. It is used whenever a notification is ambiguous and by reconciliation.

**App Store Server API client**

- Base URL `https://api.storekit.itunes.apple.com`, or `https://api.storekit-sandbox.itunes.apple.com` in test mode.
- Bearer JWT (ES256): header `kid` = `key_id`; claims `iss` = `issuer_id`, `aud` = `appstoreconnect-v1`, `bid` = `bundle_id`, `iat`, `exp` ≤ 20 minutes. The token is cached until 1 minute before expiry.
- Uses the shared `connector.HTTPClient`: call recording, redaction and host allow-list for those two hosts.

**`ConnectionTester`:** `POST /inApps/v1/notifications/test`, which asks Apple to send a TEST notification. The dashboard shows whether it arrived.

## 6. Notification mapping

| Apple `notificationType` / subtype | Paymux status | Paymux webhook |
|---|---|---|
| SUBSCRIBED / INITIAL_BUY, RESUBSCRIBE | `active` (or `trialing` if `offerType` is a free trial) | `subscription.activated` |
| DID_RENEW (any subtype) | `active`, new period | `subscription.renewed` |
| DID_FAIL_TO_RENEW / GRACE_PERIOD | `past_due`, `grace_until` = `gracePeriodExpiresDate` | `subscription.past_due` |
| DID_FAIL_TO_RENEW (no subtype: billing retry, no grace) | `past_due`, no `grace_until` | `subscription.past_due` |
| GRACE_PERIOD_EXPIRED | `past_due` (still retrying, no access) | `subscription.updated` |
| EXPIRED (any subtype) | `ended`, `end_reason` from subtype | `subscription.ended` |
| DID_CHANGE_RENEWAL_STATUS / AUTO_RENEW_DISABLED | unchanged; `cancel_at_period_end = true` | `subscription.updated` |
| DID_CHANGE_RENEWAL_STATUS / AUTO_RENEW_ENABLED | unchanged; `cancel_at_period_end = false` | `subscription.updated` |
| REFUND | `ended`, `end_reason = refunded`; a refund record on the period's payment | `subscription.ended`, `refund.succeeded` |
| REVOKE (Family Sharing removed) | `ended`, `end_reason = revoked` | `subscription.ended` |
| REFUND_REVERSED | back to what `FetchSubscription` says | `subscription.updated` |
| DID_CHANGE_RENEWAL_PREF, OFFER_REDEEMED, PRICE_INCREASE, RENEWAL_EXTENDED | refreshed from the payload | `subscription.updated` |
| TEST | nothing stored; marks the connection test as received | none |
| Anything else | stored as a provider event, ignored | none |

**Ordering.** Apple does not promise order. Each notification is applied only if its `signedDate` is newer than the subscription's last applied one. If it is older, or the type is not in the table, Paymux calls `FetchSubscription` and applies Apple's current status instead. The existing `staleevent` path does this for other connectors.

**Payments.** Each INITIAL_BUY, RESUBSCRIBE and DID_RENEW records a captured payment on the subscription:
- amount = customer price;
- `provider_payment_id` = `transactionId`;
- no fees, because Apple's commission is unknown per transaction;
- `merchant_of_record = provider`.

This makes the payments list and the analytics show App Store revenue at customer price, labelled as such.

## 7. Attaching a purchase: `POST /v1/subscriptions/import`

The purchase starts on the device, so Paymux learns of it from the app backend. This is new, and generic: Google Play will use the same endpoint.

```json
POST /v1/subscriptions/import
Idempotency-Key: <stable per transaction>
{
  "connector": "appstore",
  "signed_transaction": "<JWS from StoreKit 2 Transaction.jwsRepresentation>",
  "customer": { "external_ref": "acct_123", "email": "buyer@example.com" },
  "store_account_token": "6f1c...-uuid"
}
```

Needs scope `subscriptions:write`. The app's mode picks the provider account: a test key goes to sandbox, a live key to production.

Steps:
1. Verify the JWS as in section 5.
2. Require `appAccountToken == store_account_token`. If they differ, refuse with 422 `account_mismatch`, so one account cannot claim another's purchase.
3. Refuse a transaction whose environment does not match the key's mode with 422 `environment_mismatch`.
4. Look up the subscription by `(provider_account_id, originalTransactionId)`:
   - If it exists for the same customer, refresh it and answer 200 with it.
   - If it exists for a different customer, answer 409 `already_attached`.
   - Otherwise create it as provider-managed, call `FetchSubscription` for the authoritative state, and answer 201.

Paymux stores `store_account_token` on the customer, unique per app. A later notification for a subscription Paymux has never seen (bought before import, or import lost) is matched by its `appAccountToken`. If no customer has that token, Paymux keeps the event as an unknown provider object (the existing `unknown_provider_objects` table) and attaches it when the import arrives.

The response is the normal subscription object, plus `store`: `{ "original_transaction_id", "product_id", "auto_renew", "grace_until", "environment" }`.

## 8. Recovery and reconciliation

- **Notification History.** A job runs hourly per `appstore` account. It calls `POST /inApps/v1/notifications/history` for the window since its last successful run minus 1 hour (the first run covers 7 days), follows `paginationToken`, and feeds each item through the same verify-and-apply path. `notificationUUID` dedupe makes overlaps harmless.
- **Daily status sweep.** For every non-ended App Store subscription whose period ended more than 1 hour ago, call `FetchSubscription` and apply the result. This catches anything history missed.
- **Alerts.** Raise an alert when history fails three runs in a row or a JWS check fails, through the existing alertcenter.

## 9. Test mode, sandbox and App Review

Sandbox events land on the test account and reach the app backend through `voicestudio-test`'s webhook endpoint with `livemode: false`. App Review buys with sandbox Apple IDs against the production build, which means against real VoiceStudio accounts. The backend therefore applies `livemode: false` events only to accounts it has marked as review or test accounts, and ignores and logs them for everyone else. That rule lives in the app backend. Paymux only guarantees that a sandbox event is never live.

## 10. Dashboard

- **Providers:** add `appstore` with the config fields above. The private key is write-only, like other secrets. Show both notification URLs with copy buttons, plus "Send test notification".
- **Subscriptions:** show "App Store", the `original_transaction_id`, auto-renew and grace. Hide Cancel, Change amount and Refund, with the reason "Managed in the App Store".
- **Payments:** label App Store payments "Customer price; Apple's commission not shown". Hide Refund.

## 11. Security

- Pin Apple Root CA G3 in the binary, and check the full chain and validity for the outer payload and both nested JWS.
- Check the bundle id, app id and environment against the account.
- Dedupe on `notificationUUID`, and apply only newer `signedDate`s.
- Keep the `.p8` key sealed and never log it. Only the two Apple API hosts may be called.
- Bind import to `appAccountToken`, so a stolen signed transaction is useless without the account token. The app must set `appAccountToken` on every purchase.
- Audit: imports (`subscription.import`), status changes from Apple (`subscription.provider_update`), config changes.
- Left for later: OCSP for Apple's intermediate certificate. Apple rotates it rarely, and the pinned root plus validity dates bound the risk.

## 12. Google Play later

Same contract:
- connector `googleplay`;
- Real-time Developer Notifications by Pub/Sub push to `/hooks/{pa}`, verified with the push subscription's OIDC token;
- import with `purchase_token` instead of `signed_transaction`;
- `FetchSubscription` through `purchases.subscriptionsv2.get`;
- `obfuscatedExternalAccountId` in the role of `appAccountToken`.

No app-backend change beyond turning on the offer.

## 13. What the app backend does

1. When buying with StoreKit 2, set `appAccountToken` to the account's stable UUID.
2. After `Transaction.updates` or a purchase, send `jwsRepresentation` to its own server, which calls `POST /v1/subscriptions/import`. Grant access from the returned status, then call `finish()` on the transaction.
3. Key the licence on the Paymux subscription id, which never changes across renewals. That fixes the "licence id changed on renewal" bug.
4. Consume `subscription.activated`, `renewed`, `past_due`, `updated`, `ended` and `refund.succeeded` webhooks. Extend, grace, end or revoke the licence and release seats. Licence removal by an admin stays a backend action and needs nothing from Paymux.
5. Apply `livemode: false` only to review and test accounts.
6. Never call Apple's servers.

## 14. Testing

- Unit tests with a test root CA injected into the verifier: good chain, wrong root, expired leaf, wrong bundle, wrong environment, tampered payload, nested JWS bad.
- A table test for every mapping row in section 6, including out-of-order delivery.
- An import test: match, mismatch, already attached, duplicate, environment mismatch, notification before import.
- A routing test: an App Store account is never chosen.
- A history test: an Apple API fake with pagination, overlap dedupe and restart from the stored cursor.
- One manual end-to-end run in the sandbox: a sandbox purchase, a renewal (accelerated in sandbox), DID_CHANGE_RENEWAL_STATUS, EXPIRED, a refund through the sandbox tools, and Notification History recovery after pointing the sandbox URL away for an hour.

## 15. Rollout

1. Ship the connector, import endpoint, routing guard, history job and dashboard, with tests on SQLite and PostgreSQL.
2. Create `appstore-sandbox`, link it to `voicestudio-test`, set the sandbox URL in App Store Connect, send a test notification, and run the sandbox end-to-end run.
3. The app backend switches the sandbox flow to Paymux.
4. Create `appstore-live`, link it to `voicestudio`, set the production URL, then backfill: import existing live subscribers from the app backend's stored transactions, and let a 30-day Notification History run catch up.
5. Remove direct Apple code from the app backend.

## 16. Decisions left to the builder

- Exact names of the new fields on the subscription object (`store`, `end_reason`, `grace_until`), within the shape above.
- Whether `StoreBilled` is a new `Info` field or a capability flag.
- How the hourly history job is scheduled: the existing jobs queue is preferred.
