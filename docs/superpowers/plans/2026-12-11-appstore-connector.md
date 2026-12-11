# App Store connector Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Apple App Store auto-renewable subscriptions become Paymux provider-managed subscriptions. Apple's signed notifications reach `/hooks/{pa}`, an app backend attaches StoreKit purchases with `POST /v1/subscriptions/import`, and apps get the usual `subscription.*` webhooks.

**Architecture:**
- A new connector package `connectors/appstore` verifies Apple JWS (x5c chain to a pinned Apple Root CA G3), calls the App Store Server API with an ES256 JWT, and maps notifications to `connector.Notification`.
- Generic additions:
  - `Info.StoreBilled` keeps the connector out of routing.
  - `SubscriptionSnapshot` carries cancel-at-period-end and provider details, stored in a new `subscriptions.provider_info` column.
  - An optional `connector.TransactionImporter` backs the import endpoint.
  - An optional `connector.EventBackfiller` backs an hourly history job.
- Ordering needs no new code: Paymux already re-fetches provider truth (`subscriptionTruth`) on every notification. Reconciliation already re-fetches open provider subscriptions every 5 minutes.

**Tech Stack:** Go 1.25 stdlib only (`crypto/x509`, `crypto/ecdsa`, `encoding/json`); SQLite and PostgreSQL migrations.

**Spec:** `docs/superpowers/specs/2026-12-11-appstore-connector-design.md`

## Deviations from the spec (rulings)

- **Spec §6 "apply only newer signedDate" is dropped.** `internal/subscriptions/notify.go` `subscriptionTruth` already calls `FetchSubscription` on every notification and applies Apple's current status, so ordering cannot regress.
- **Spec §7 "store_account_token on the customer" is replaced.** Import checks `appAccountToken == store_account_token` and stores the token in `provider_info`. A notification for a subscription not yet imported is recorded in `unknown_provider_objects` by the existing path, and the later import reads Apple's current state. No customer column is added.
- **Spec §6 `trialing`:** `applyProviderStatus` has no trialing path for provider-managed subscriptions, so a free-trial offer maps to `active` with `provider_info.offer = "free_trial"`.

## Global Constraints

- Connector name `appstore`; display name `App Store`; `MerchantOfRecord: true`; `SubscriptionModes: {connector.ProviderManaged}`.
- Config fields, in this order:
  - `environment`: enum `Production` | `Sandbox`.
  - `bundle_id`, `app_apple_id`, `issuer_id`, `key_id`.
  - `private_key`: `x-secret`.
  - `products`: JSON string mapping product id to `{"interval":"month","interval_count":1}`.
- An account's `environment` must be `Sandbox` in test mode and `Production` in live mode. Saving a mismatch is refused.
- API hosts: `https://api.storekit.itunes.apple.com` (Production) and `https://api.storekit-sandbox.itunes.apple.com` (Sandbox).
- JWT for the App Store Server API:
  - ES256; header `alg=ES256`, `kid=key_id`, `typ=JWT`.
  - Claims `iss=issuer_id`, `iat`, `exp=iat+20m`, `aud=appstoreconnect-v1`, `bid=bundle_id`.
  - Cached until 1 minute before expiry.
- Pinned root: Apple Root CA - G3, SHA-256 fingerprint `63:34:3A:BF:B8:9A:6A:03:EB:B5:7E:9B:3F:5F:A7:BE:7C:4F:5C:75:6F:30:17:B3:A8:C4:88:C3:65:3E:91:79`, embedded as PEM. Download it from `https://www.apple.com/certificateauthority/AppleRootCA-G3.cer` and check the fingerprint before committing.
- Event id = `notificationUUID`.
- Price: Apple `price` is in milliunits. Minor units = `price * 10^exponent / 1000`, using the currency exponent Paymux already uses (look up the existing currency-exponent helper in `internal/core` or `pkg`). Round half up.
- No GST invoice and no tax added for App Store payments. The amount recorded is Apple's customer price.
- Never log the private key, a JWT or a full signed payload. Logs may carry ids (`originalTransactionId`, `notificationUUID`).
- Every new `{id}` dashboard route goes in `inOrgExempt` or passes the in-org audit test. Every new API route needs a `RouteScopes` entry and a matching `x-required-scope` in `docs/openapi.yaml`.
- Tests run on SQLite and PostgreSQL (`storetest.EachMigrated`); use a throwaway Postgres container.
- Migrations: next is `0068_subscription_provider_info.sql`, identical names in `internal/migrations/sqlite/` and `internal/migrations/postgres/`.

## Review Focus

1. **A sandbox payload posted to a live account, or the reverse:** rejected at verify (400/401), no state change. Test in Task 4.
2. **A signed transaction for another bundle, or one whose `appAccountToken` ≠ `store_account_token`:** import answers 422 `account_mismatch` or `invalid_transaction`, and no row is created. Test in Task 6.
3. **The same notification delivered twice, or a history backfill overlapping live delivery:** exactly one provider event and no duplicate payment. Tests in Tasks 5 and 8.
4. **A routing rule that names `appstore` in a catch-all:** payments and web subscriptions still answer `no_route`. Test in Task 1.
5. **A renewal notification whose transaction is already booked** (both import and DID_RENEW record the same `transactionId`): one payment only. Test in Task 6.

---

### Task 1: Keep store-billed connectors out of routing

**Files:**
- Modify: `pkg/connector/types.go` (Info), `internal/checkout/routing.go` (`RoutingAccounts`, `testOnlyFallback`), `internal/subscriptions/create.go` (`chooseRoute`)
- Test: `internal/checkout/routing_storebilled_test.go`, `internal/subscriptions/storebilled_test.go`

**Interfaces:**
- Produces: `connector.Info.StoreBilled bool` (json `store_billed,omitempty`). Doc: the connector collects in an app store; Paymux never starts a checkout with it.

- [ ] **Step 1: Write failing tests**
  - `TestStoreBilledAccountsAreNeverRouted`: register a fake connector `storebilled-test` with `StoreBilled: true` and all currencies. Link its account to an app with an app routing rule `{"rules":[{"name":"x","when":{},"action":{"kind":"route","targets":[{"connector":"storebilled-test"}]}}]}`. Creating a USD payment in test and live mode returns `ErrNoRoute`. A test-mode payment does not fall back to it either.
  - `TestStoreBilledAccountsAreNotChosenForSubscriptions`: same account. `subscriptions.Create` returns `ErrNoRoute`.
- [ ] **Step 2:** `go test ./internal/checkout/ ./internal/subscriptions/ -run StoreBilled`. Expected: FAIL.
- [ ] **Step 3:** In `RoutingAccounts`, set `Disabled: true` when `info.StoreBilled`. Exclude store-billed accounts in `testOnlyFallback` and in `chooseRoute`'s account loop.
- [ ] **Step 4:** Run again. Expected: PASS. Then `go test ./internal/checkout/ ./internal/subscriptions/ ./internal/routing/`.
- [ ] **Step 5:** Commit `connector: StoreBilled keeps app-store connectors out of routing`.

### Task 2: Provider details on subscriptions

**Files:**
- Modify: `pkg/connector/types.go` (SubscriptionSnapshot), `internal/store/subscriptions.go`, `internal/subscriptions/notify.go` (`applyProviderStatus`), `internal/subscriptions/subscriptions.go` (`View`, `ViewSubscription`)
- Create: `internal/migrations/sqlite/0068_subscription_provider_info.sql`, `internal/migrations/postgres/0068_subscription_provider_info.sql`
- Test: `internal/subscriptions/provider_info_test.go`

**Interfaces:**
- Produces:
  - `connector.SubscriptionSnapshot.CancelAtPeriodEnd *bool` (json `cancel_at_period_end,omitempty`). Nil means unknown, so it is left unchanged.
  - `connector.SubscriptionSnapshot.Details map[string]string` (json `details,omitempty`). These are provider facts shown to apps; the keys are the connector's.
  - `store.Subscription.ProviderInfo map[string]string`, stored as a JSON text column `provider_info` (nullable). Marshalled like `Metadata`.
  - `subscriptions.View.ProviderInfo map[string]string` (json `provider_info,omitempty`).

- [ ] **Step 1: Write a failing test** `TestProviderDetailsAndCancelAtPeriodEndAreApplied`. A provider-managed active subscription receives a snapshot `{Status:"active", CancelAtPeriodEnd:&true, Details:{"auto_renew":"false","grace_until":"1765000000000"}}` through `HandleNotification` (with a fake connector whose `FetchSubscription` returns the same snapshot). Assert:
  - `sub.CancelAtPeriodEnd == true`;
  - `ProviderInfo["auto_renew"] == "false"`;
  - one `subscription.updated` event;
  - `ViewSubscription(sub).ProviderInfo` equals the details.

  A second snapshot with `CancelAtPeriodEnd:&false` clears it. A snapshot with nil leaves it unchanged.
- [ ] **Step 2:** Run it. Expected: FAIL.
- [ ] **Step 3:**
  - Migration: `ALTER TABLE subscriptions ADD COLUMN provider_info TEXT;` in both dialects.
  - Store: read and write the column.
  - `applyProviderStatus`: replace `ProviderInfo` when `Details != nil`, set `CancelAtPeriodEnd` when non-nil, and emit `subscription.updated` when either changed and the status did not.
- [ ] **Step 4:** `go test ./internal/subscriptions/ ./internal/store/`, plus the same with `PAYMUX_TEST_POSTGRES_URL`. Expected: PASS. The upgrade-fixture test still passes.
- [ ] **Step 5:** Commit `subscriptions: provider details and cancel-at-period-end from provider snapshots`.

### Task 3: Apple JWS verification

**Files:**
- Create: `connectors/appstore/jws.go`, `connectors/appstore/applerootcag3.pem` (embedded), `connectors/appstore/jws_test.go`, `connectors/appstore/testcerts_test.go` (generates a test root, intermediate and leaf with `crypto/x509` at test time)

**Interfaces:**
- Produces:
  - `type verifier struct { roots *x509.CertPool; now func() time.Time }`
  - `func newVerifier(roots *x509.CertPool, now func() time.Time) *verifier`
  - `func appleRoots() *x509.CertPool`, from the embedded PEM; panics if the PEM is bad.
  - `func (v *verifier) verify(compact string, dst any) error`: checks the header `alg == "ES256"`, `x5c` with exactly 3 certificates (leaf, intermediate, root). It verifies the chain to `v.roots` at `v.now()` with `ExtKeyUsageAny` and checks the leaf signature (ES256 r||s, 64 bytes) over `header.payload`. Then it unmarshals the payload into `dst`.
  - `var errBadSignature = errors.New("appstore: signature or certificate chain invalid")`. Every failure wraps it, and the connector maps it to `connector.ErrInvalidSignature`.

- [ ] **Step 1: Write failing tests** in `jws_test.go`, using a generated test chain:
  - `TestVerifyAcceptsAGoodChain`: decodes `{"a":1}`.
  - `TestVerifyRejects`, a table with: `alg none`, `alg HS256`, an unrelated root, an expired leaf, a payload tampered after signing, a signature of the wrong length, missing `x5c`, an `x5c` of 2 certificates, and non-base64. Each returns an error wrapping `errBadSignature`.
  - `TestEmbeddedAppleRootFingerprint`: SHA-256 of the embedded certificate's DER equals the fingerprint in Global Constraints.
- [ ] **Step 2:** `go test ./connectors/appstore/`. Expected: FAIL.
- [ ] **Step 3:** Implement. Download the root certificate, convert it to PEM (`openssl x509 -inform der`), embed it with `//go:embed`. Use `ecdsa.Verify` with `r`, `s` split from the 64 bytes, and SHA-256 of the signing input.
- [ ] **Step 4:** Run it. Expected: PASS.
- [ ] **Step 5:** Commit `appstore: verify Apple signed payloads against the pinned root`.

### Task 4: Connector skeleton, config, API client, webhook verify and parse

**Files:**
- Create: `connectors/appstore/appstore.go` (Info, config, New, mode check), `connectors/appstore/api.go` (JWT and client), `connectors/appstore/notify.go` (types and mapping), `connectors/appstore/*_test.go`
- Modify: `cmd/paymux/connectors.go`, `pkg/framework/framework.go`, `scripts/capmatrix/main.go` (blank import); `docs/capabilities.md` (if generated by capmatrix, regenerate)
- Modify: `pkg/connector/connector.go` and `internal/connectors/connectors.go` (mode check on account save)

**Interfaces:**
- Consumes: `verifier` (Task 3), `Info.StoreBilled` (Task 1), `SubscriptionSnapshot.CancelAtPeriodEnd` and `Details` (Task 2).
- Produces:
  - `connector.ModeChecker interface { CheckMode(mode string) error }`. `internal/connectors` calls it when an account is created or its config changes, and refuses the save with the error message.
  - In `appstore`: `type Connector struct` implementing `connector.Connector`, `connector.SubscriptionManager`, `connector.WebhookEventIDer`, `connector.ConnectionTester` and `connector.ModeChecker`. Plus `(c *Connector) apiGet(ctx, path string, dst any) error` and `(c *Connector) apiPost(ctx, path string, body, dst any) error`.
- Notification mapping, from `ParseWebhook` and `FetchSubscription` alike:
  - `ProviderSubscriptionID` = `originalTransactionId`.
  - `RawStatus` = `notificationType[/subtype]`, or the status-API status number.
  - `Status`:

    | Apple status-API status | Paymux status |
    |---|---|
    | 1 active | `active` |
    | 2 expired | `ended` |
    | 3 billing retry | `past_due` |
    | 4 grace period | `past_due` |
    | 5 revoked | `ended` |

    For a notification without a status, derive it from the type using the table in spec §6.
  - `Amount` and `Currency` come from the latest transaction (price conversion in Global Constraints).
  - `CurrentPeriodStart`/`End` = `purchaseDate`/`expiresDate` (ms).
  - `CancelAtPeriodEnd` = `autoRenewStatus == 0` (from `signedRenewalInfo`).
  - `Details` keys:
    - `original_transaction_id`, `product_id`, `environment`;
    - `auto_renew` (`"true"`/`"false"`);
    - `grace_until` (ms, when `gracePeriodExpiresDate` is set);
    - `end_reason` (`voluntary`, `billing_error`, `price_increase`, `product_unavailable`, `refunded`, `revoked`, when ended);
    - `offer` (`free_trial` when `offerType == 1` and `offerDiscountType == "FREE_TRIAL"`).
  - The notification's `Payment` is set for SUBSCRIBED and DID_RENEW: `ProviderPaymentID = transactionId`, `Status = connector.PaymentSucceeded`, amount and currency as above.
- `FetchSubscription(ref)` → `GET /inApps/v1/subscriptions/{ref.ProviderSubscriptionID}`. Take the `lastTransactions` entry whose `originalTransactionId` matches, and verify both nested JWS.
- `FetchPayment(ref)` → `GET /inApps/v1/transactions/{ref.ProviderPaymentID}`. Verify it and return succeeded, or refunded if `revocationDate` is set.
- `CancelSubscription`, `UpdateSubscriptionAmount`, `CreateSubscriptionCheckout`, `CreateCheckout` → `connector.ErrUnsupported`.
- `HandleReturn` → `ErrUnsupported`.
- `TestConnection` → `POST /inApps/v1/notifications/test`; 200 means ok.
- `VerifyWebhook`:
  1. Parse the body `{"signedPayload": "..."}` and verify the outer JWS.
  2. Check that `data.bundleId` equals the config and `data.appAppleId` equals the config (when set).
  3. Check that `data.environment` equals the config's `environment`.
  4. Verify the nested `signedTransactionInfo` and `signedRenewalInfo` when present.

  A mismatch in step 2 or 3 also returns `ErrInvalidSignature`.
- `WebhookEventID` = `notificationUUID` from the verified payload. Parse without re-verifying only after `VerifyWebhook` has succeeded; `internal/connectors` calls it after verify.
- A TEST notification returns no notifications.

- [ ] **Step 1: Write failing tests.** Use the Task 3 test chain, injected through an unexported package variable `rootsForTest`, and an `httptest` fake for the Apple API, injected through `deps.HTTP` and a config field override `api_base` that is accepted only in tests (an `x-hidden` schema field).
  - `TestConfigSchemaAndInfo`: `Info.StoreBilled`, `MerchantOfRecord`, the six config fields with `private_key` `x-secret`, and `Lookup("appstore")` ok.
  - `TestModeMustMatchEnvironment`: test + Production → error, live + Sandbox → error, test + Sandbox → nil.
  - `TestAPIJWT`: the fake server sees `Authorization: Bearer <jwt>`. Decoding it gives the header `kid` and the claims `iss`, `aud=appstoreconnect-v1`, `bid`, and `exp-iat == 1200`. The signature verifies with the test key's public key. Two calls reuse the same token.
  - `TestVerifyWebhookRejectsOtherBundleAndEnvironment`.
  - `TestParseMapsEveryNotificationType`, a table over every row in spec §6. Expect the status, `CancelAtPeriodEnd`, the `Details` keys, and whether `Payment` is set.
  - `TestWebhookEventIDIsNotificationUUID`.
  - `TestFetchSubscriptionUsesStatusAPI`: maps statuses 1–5.
  - `TestPriceConversion`: USD 9990 milliunits → 999 cents; JPY 1200000 milliunits → 1200; INR 499000 → 49900.
  - `TestUnsupportedOperations`.
  - `internal/connectors`: `TestModeCheckerRefusesMismatchedAccount` creates a test account with Production and expects an error.
- [ ] **Step 2:** `go test ./connectors/appstore/ ./internal/connectors/`. Expected: FAIL.
- [ ] **Step 3:** Implement. The ES256 JWT is signed with `ecdsa.Sign` on the parsed PKCS#8 key and encoded r||s as 32 bytes each. The client uses `deps.HTTP`. Register with `connector.Register("appstore", New, info)` in `init()` and add the three blank imports.
- [ ] **Step 4:** Run it plus `go build ./...` and `go test ./scripts/... ./docs/`. Expected: PASS. The capability matrix doc is regenerated if its test demands it.
- [ ] **Step 5:** Commit `appstore: connector, API client, notifications`.

### Task 5: Notifications end to end through the hub

**Files:**
- Test: `internal/subscriptions/appstore_flow_test.go` or `internal/inbound/appstore_test.go`, wherever an existing end-to-end inbound test lives (find the one that posts to `/hooks/{pa}` and runs the process job)
- Modify only if the tests show a gap.

**Interfaces:** Consumes Tasks 1–4.

- [ ] **Step 1: Write failing tests.** Use the real `appstore` connector with the test chain and the fake API; post signed payloads to `/hooks/{pa}`.
  - `TestAppStoreRenewalFlow`: an imported, active subscription. Fixture: insert it via `store.InsertSubscription` with `ProviderSubscriptionID` set, until Task 6 lands. Post DID_RENEW, process jobs, and assert:
    - the subscription is active with the new period end;
    - one renewal payment with `provider_payment_id = transactionId` and no tax added;
    - a `subscription.renewed` event.

    Post the same payload again: still one provider event and one payment.
  - `TestAppStoreExpiryAndAutoRenewOff`: DID_CHANGE_RENEWAL_STATUS/AUTO_RENEW_DISABLED gives `cancel_at_period_end` and `subscription.updated`. Then EXPIRED/VOLUNTARY gives `ended`, `end_reason=voluntary` and `subscription.ended`.
  - `TestAppStoreGrace`: DID_FAIL_TO_RENEW/GRACE_PERIOD gives `past_due`, `grace_until` set and `subscription.past_due`.
  - `TestAppStoreNotificationBeforeImport`: an unknown `originalTransactionId` gives a row in `unknown_provider_objects` and no error.
  - `TestAppStoreSandboxPayloadToLiveAccount`: 401, no provider event processed.
- [ ] **Step 2:** Run. Expected: FAIL or PASS. A failure points at a gap to fix: for example `recordProviderRenewal` calling `FetchPayment` (the fake must serve `/inApps/v1/transactions/{id}`), or tax being added. If tax is added, make `chargeAmount` skip tax when the provider account's connector has `StoreBilled`; renewal input carries `ProviderAccountID`.
- [ ] **Step 3:** Fix the gaps found, smallest change each.
- [ ] **Step 4:** Run the tests and `go test ./internal/...`, SQLite and Postgres. Expected: PASS.
- [ ] **Step 5:** Commit `appstore: notifications drive subscriptions end to end`.

### Task 6: Import endpoint

**Files:**
- Modify: `pkg/connector/connector.go` (interface), `connectors/appstore/import.go` (new), `internal/subscriptions/import.go` (new), `internal/httpapi/subscriptions.go`, `internal/httpapi/httpapi.go` (route and scope), `docs/openapi.yaml`, `docs/billing.md`
- Test: `connectors/appstore/import_test.go`, `internal/subscriptions/import_test.go`, `internal/httpapi/subscriptions_import_test.go`

**Interfaces:**
- Produces:
  - `connector.TransactionImporter interface { ImportTransaction(ctx context.Context, signed string) (ImportedTransaction, error) }`.
  - `connector.ImportedTransaction struct { Subscription SubscriptionSnapshot; Payment PaymentSnapshot; AccountToken string; Interval string; IntervalCount int; ProductID string }`.
  - The appstore implementation verifies the JWS, checks the bundle and environment, and reads the interval from the `products` config. An unknown product gives `connector.ErrInvalidRequest` (or the nearest existing sentinel), and the error message names the product id.
  - `subscriptions.ImportInput struct { Scope core.Scope; Connector, Signed, AccountToken string; Customer *core.CustomerInput }`.
  - `func (s *Service) Import(ctx, in ImportInput) (store.Subscription, bool /*created*/, error)`.
  - New errors: `subscriptions.ErrAccountMismatch` (422 `account_mismatch`), `ErrAlreadyAttached` (409 `already_attached`), `ErrInvalidTransaction` (422 `invalid_transaction`).
- `Import` behaviour:
  1. Find the app's linked active provider accounts of `in.Connector` in `in.Scope.Mode`; none → `ErrNoRoute`.
  2. Call `ImportTransaction` on the live connector; a verify failure → `ErrInvalidTransaction`.
  3. Require `AccountToken` to match case-insensitively → else `ErrAccountMismatch`.
  4. Look up by `GetSubscriptionByProviderID`. Same customer `external_ref` → refresh through `HandleNotification` with the fetched truth, then return (`created=false`). Different customer → `ErrAlreadyAttached`.
  5. Otherwise, in one transaction:
     - upsert the customer;
     - insert a provider-managed subscription: status from the fetched truth, amount, currency and interval from the import, a random `ProviderRef` (`ids.ProviderRef()`), a random `CheckoutTokenHash`, `ExpiresAt` = period end;
     - set `ProviderInfo` from the details plus `app_account_token`;
     - emit `subscription.created`, then `subscription.activated` if it is active.
  6. After commit, record the purchase payment through the same path as renewals (`recordProviderRenewal`, deduped by `transactionId`).
- HTTP: `POST /v1/subscriptions/import`, scope `subscriptions:write`, idempotent.
  - Body: `{connector, signed_transaction, store_account_token, customer}`. `customer.external_ref` and `store_account_token` are required.
  - Answers 201 when created, 200 when already attached, with the subscription object.

- [ ] **Step 1: Write failing tests.**
  - `subscriptions`:
    - `TestImportCreatesOneSubscription`: created, then a second call returns the same id with `created=false`.
    - `TestImportRefusesAnotherAccountsToken`.
    - `TestImportRefusesAlreadyAttachedToAnotherCustomer`.
    - `TestImportUnknownProduct`.
    - `TestImportWrongEnvironment`: a Sandbox transaction with a live key gives `ErrInvalidTransaction`.
    - `TestImportThenRenewalBooksOnePaymentPerTransaction`: import the purchase transaction T1, then DID_RENEW with T2 gives two payments, and DID_RENEW for T1 again gives none.
  - `httpapi`: `TestImportEndpoint` covers 201, 200, 409, 422 (`account_mismatch`) and 403 (without `subscriptions:write`). The OpenAPI scope test passes.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run `go test ./connectors/appstore/ ./internal/subscriptions/ ./internal/httpapi/ ./docs/`, SQLite and Postgres. Expected: PASS.
- [ ] **Step 5:** Commit `subscriptions: import App Store purchases`.

### Task 7: Refunds and revokes

**Files:**
- Modify: `connectors/appstore/notify.go`, `connectors/appstore/appstore.go` (Refunder, if needed)
- Test: extend `appstore_flow_test.go`

**Interfaces:**
- REFUND and REVOKE notifications return two notifications:
  - a `NotifySubscription` (status from `FetchSubscription`; `end_reason` = `refunded` or `revoked`);
  - a `NotifyRefund` with `RefundSnapshot{ProviderRefundID: "refund:"+transactionId, ProviderPaymentID: transactionId, Amount, Currency, Status: succeeded}`.
- Read `internal/checkout/jobs.go` `importProviderRefund` to see what it needs from the connector (likely `Refunder.FetchRefund`). If needed, implement `Refund` → `ErrUnsupported` and `FetchRefund` from Get Transaction Info (succeeded when `revocationDate` is set).
- Do not advertise `CapRefund`, so the dashboard hides the Refund button.

- [ ] **Step 1: Write a failing test.** `TestAppStoreRefundEndsAndBooksRefund`: an imported subscription with its purchase payment. Post REFUND for that `transactionId` and assert:
  - the subscription is `ended` with `end_reason=refunded`;
  - one refund with `initiated_by=provider` on that payment;
  - the events `subscription.ended` and `refund.succeeded`.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run. Expected: PASS.
- [ ] **Step 5:** Commit `appstore: refunds and revokes end the subscription and book the refund`.

### Task 8: Notification history backfill job

**Files:**
- Modify: `pkg/connector/connector.go`, `connectors/appstore/history.go` (new), `internal/inbound/` or `internal/connectors/` (job; put it next to the code that inserts `provider_events`)
- Create: migration `0069_event_backfill_cursor.sql`, or reuse an existing per-account KV (`connector.Deps.KV`). Prefer the KV if it is persistent; read `pkg/connector/kv.go` and its host implementation.
- Test: `connectors/appstore/history_test.go` and the job's test.

**Interfaces:**
- Produces:
  - `connector.EventBackfiller interface { BackfillEvents(ctx context.Context, since time.Time) ([]WebhookRequest, error) }`.
  - The appstore implementation: `POST /inApps/v1/notifications/history` with `{"startDate": since ms, "endDate": now ms}`, following `paginationToken`. It returns each `signedPayload` as a `WebhookRequest{Body: {"signedPayload": ...}}`.
- Job: kind `connectors.backfill_events`, schedule every hour. For every active account whose connector implements `EventBackfiller`:
  1. `since` = the last success minus 1 hour, or now minus 7 days the first time.
  2. Each request goes through the same verifier and `InsertProviderEvent` dedupe path as `ServeHTTP` (extract that into a shared function rather than duplicating it).
  3. On success, store the new cursor.
  4. On three consecutive failures, raise an alert, kind `provider.backfill_failed`.

- [ ] **Step 1: Write failing tests.**
  - `TestHistoryPaginates`: a fake Apple API with 2 pages yields 3 requests.
  - `TestBackfillDedupesAgainstLiveDelivery`: one notification delivered live, then the backfill returns it again plus a new one → 2 provider events in total, and the processed state is right.
  - `TestBackfillCursorAdvancesOnlyOnSuccess`.
  - `TestBackfillAlertsAfterThreeFailures`.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run, SQLite and Postgres. Expected: PASS.
- [ ] **Step 5:** Commit `connectors: hourly event backfill; App Store notification history`.

### Task 9: Dashboard and docs

**Files:**
- Modify:
  - `internal/dashboard/providers.go` or `web/templates/dash_provider.html`: for a `StoreBilled` connector, label the webhook URL "App Store Server Notifications URL (Version 2)" and add the sentence "Use the Production URL from the live account and the Sandbox URL from the test account."
  - The subscription page: show `provider_info` as a small table, and hide Cancel and Change amount when the connector lacks the capability (check the current gating first).
  - `docs/connectors.md`: an App Store section with setup steps.
  - `docs/billing.md`: import.
  - `docs/webhooks.md`: `provider_info` on subscription events.
- Test: `internal/dashboard/appstore_test.go`

- [ ] **Step 1: Write failing tests.**
  - `TestAppStoreProviderPageShowsNotificationURL`: the new account page shows `/hooks/<id>` and the label.
  - `TestAppStoreSubscriptionPageHidesUnsupportedActions`: no cancel or amount forms; `original_transaction_id` is shown.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement and write the docs.
- [ ] **Step 4:** `go test ./internal/dashboard/ ./internal/web/ ./docs/`. Expected: PASS.
- [ ] **Step 5:** Commit `dashboard, docs: App Store connector`.

### Final

- [ ] Full `go vet ./... && go test ./...` (SQLite), then the dashboard, subscriptions, httpapi, store and connectors packages against Postgres. `frontend` vitest and dashboard e2e if any template changed.
- [ ] Whole-branch review on the most capable model.
- [ ] Push `feat/appstore` and open a PR. Merging, deploying and creating the live provider accounts need the user's approval.
