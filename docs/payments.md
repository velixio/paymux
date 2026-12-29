# Payments and routing

A **payment** is your application's request to collect an amount. An **attempt** is an individual interaction with a provider. One payment may have several attempts, so a failed attempt is not always a failed payment.

## End-to-end lifecycle

1. Your backend creates a payment with `POST /v1/payments` and saves its ID.
2. Your frontend sends the customer to the returned `checkout_url`, or passes it to the [JavaScript checkout SDK](javascript-sdk.md).
3. Paymux or the JavaScript SDK collects required billing details and starts an eligible provider attempt.
4. The provider notifies Paymux; Paymux verifies the notification and re-fetches authoritative provider state.
5. The hub commits the state change, ledger entries, and outbound event together.
6. Your application verifies the app webhook and updates its order idempotently.

A browser redirect can happen before confirmation or never arrive. It is navigation, not authority to fulfill an order. An app webhook failing to deliver does not reverse an already captured payment.

## Payment state versus attempt state

| Payment state | Interpretation |
|---|---|
| `created` | The request exists, but collection has not completed. |
| `requires_action` | Customer action is required. |
| `processing` | Confirmation is pending. |
| `succeeded` | Verified successful collection matching the payment. |
| `failed` | The payment has reached a failed outcome; late confirmations still require attention. |
| `expired` | Its payment window (`payment_ttl`) ended with no attempt still open, or the provider never finished it within the 72-hour polling window. |
| `canceled` | The payment was canceled before completion. |
| `needs_review` | The result requires operator review, for example an amount mismatch, a success after cancellation, or a success after several declined cards. |

**Finding out why a payment failed.** `GET /v1/payments/{id}` returns each attempt with its `tries`: every go at paying that the provider reported, oldest first, kept even if a later try succeeds. A try can include its status, method, card details, `three_d_secure.status` (`passed`, `failed` or `not_verified`), `failure_code` and `failure_message`. Providers differ, so any value the provider did not report is left out, and a missing value does not mean a failure. An attempt's own `failure_code` and `failure_message` describe its current state and clear if it succeeds.

Attempt states include `created`, `pending`, `authorized`, `captured`, and `failed`. The public payment-success event is **`payment.succeeded`**, not `payment.captured`. A simulator's failed attempt may leave the payment payable for another attempt.

**Paying twice.** A second successful attempt on a succeeded payment is flagged `duplicate_success` (and refunded automatically when `duplicate_payment_action` is `auto_refund`). Refunding that *extra* attempt does not touch the sale: `amount_refunded` and the `refunded_*` flags stay as they were, no credit note is issued, and the app gets `payment.duplicate_refunded` (the payment carries the `duplicate_refunded` flag) rather than `refund.succeeded`. A refund of the sale itself still works for the full amount.

**How long a payment stays open.** `payment_ttl` (30 minutes by default) is how long a customer can start or retry a payment. `attempt_ttl` (15 minutes by default, from 5 minutes to 24 hours) is how long they have to finish an attempt they started, so an attempt begun just before the end is not cut off: a payment past its expiry waits for that attempt's limit, then expires. A later change to `attempt_ttl` applies to new attempts only. Once the provider reports processing, neither limit applies, and the payment waits for the provider's result. Paymux keeps polling the provider for up to 72 hours (this window is not configurable), so a customer who paid late is still recorded. A payment still `processing` when that window ends, with the provider (asked once more) still not finished, becomes `expired` with a `payment.expired` event; a success the provider reports later is still accepted, flagged `late_success`. A failed payment keeps the status `failed` past its expiry, but can no longer be retried; the dashboard then shows it as **Failed** rather than **Ready to retry**, and an unfinished attempt of a closed payment as **expired**.

**Card testing.** Someone holding stolen cards may try one after another on the same checkout, and some providers keep a checkout open after a decline. Paymux counts the different cards declined (by network and last four digits), using three settings under **Settings → Fraud protection**, each with 0 to turn it off:

- `card_decline_limit` (5 by default): at this many declined cards, the payment is flagged `card_testing` and takes no new attempt.
- `review_after_declined_cards` (3 by default): a success after this many other declined cards goes to `needs_review` with the flag `declined_cards`, instead of `succeeded`. A success on a `card_testing` payment always goes to review.
- `customer_decline_limit` (10 by default): at this many declined cards across one customer's payments, the customer is blocked. A blocked customer cannot start an attempt, and a success of theirs goes to review with the flag `customer_blocked`. The refusal is `403 payment_blocked` with reason `too_many_declines`. Declined cards never stop a checkout at a provider that takes only crypto (CryptoScan): there is no card to test there.

**Refund abuse.** `review_after_refunds` (0, off, by default): a success goes to `needs_review` with the flag `refund_history` when the same customer, or any customer with the same email address (compared without case), already has this many other payments that were refunded (a refund not failed) or disputed. Set it to 1 to review every payment from someone who has had a refund or dispute before. Renewals are left alone.

Your app gets `payment.needs_review`, not `payment.succeeded`, so do not grant access yet. In the dashboard, check the card tries and the risk panel, then either **Approve payment** (the payment becomes `succeeded` and your app gets `payment.succeeded`) or refund it. **Block customer** and **Unblock customer** are on the payment page. These rules do not apply to subscription renewals, which are charged with no customer present. The provider may still accept cards on a checkout Paymux has stopped; such a success goes to review.

**Buyer IP checks.** Paymux records the buyer's IP at checkout: each browser that opens a payment's pay page or starts its browser checkout, and the IP your app sends in the `Paymux-Buyer-IP` header when it creates the payment (the Go SDK's `WithBuyerIP`). In `provider_action` mode the buyer never opens a Paymux page, so send the header there. Paymux compares these IPs with the IP the provider saw pay. Two settings under **Settings → Fraud protection**, both on by default:

- `review_vpn`: a success paid from, or started from, a VPN, proxy or Tor IP goes to `needs_review` with the flag `vpn`. A privacy relay such as iCloud Private Relay does not count. This needs the VPN check, under **Organization settings → VPN check** (see [Dashboard](dashboard.md)). Whatever the setting, a checkout opened from such an IP, or from an IP in another country than the billing address the app sent, also asks the provider for a 3D Secure challenge before the card is charged (Whop: the checkout's `three_ds_level` is `mandate_challenge`); a provider that cannot ask ignores it.
- `review_ip_mismatch`: a success paid from an IP that never opened the pay page goes to `needs_review` with the flag `ip_mismatch`. With an IP lookup (the VPN check or `PAYMUX_IP_LOOKUP_URL`), only an IP in another country than every checkout IP counts, so a phone moving between Wi-Fi and mobile data is not held. Without it, any other IP of the same family (IPv4 or IPv6) counts.

- `review_address_mismatch`: a success whose card billing address, as the buyer entered it at the provider's checkout, is in another country than the billing address your app sent with the payment goes to `needs_review` with the flag `address_mismatch`. Another ZIP or postal code in the same country does not. A side the app or provider did not send is not compared. Only Whop reports the card billing address today.
- `review_country_mismatch`: a success paid from, or started on the pay page from, an IP in another country than the billing address your app sent goes to `needs_review` with the flag `country_mismatch`. It is the review counterpart of the `block_country_mismatch` pre-charge block: turn the block off and keep this on to let buyers abroad or travelling pay and have an operator decide (with a held payment, before the money is captured). It needs an IP lookup (the VPN check or `PAYMUX_IP_LOOKUP_URL`); an IP the lookup cannot place, a payment with no billing country, or a crypto payment, is not judged.

**Closed checkouts.** A provider whose checkout page stays payable after a payment (Whop) has it closed once the payment takes no more payments: when it succeeds, goes to `needs_review` (a held authorization included), is canceled or expires. Paymux archives the checkout's one-time plan and deletes the checkout, so the link shows "no longer available" and nobody can try more cards on it. Refunds, captures and voids of the payment still work. A failed close is retried; a subscription plan is left alone.

**Held payments.** A provider whose connector can capture and void (the `capture` capability) may authorize a card without charging it, so Paymux decides before any money moves. On a provider account that holds payments, a payment that passes every check above is captured by Paymux automatically (only a real hold, with a time the provider acts on its own; an authorized payment without one, such as a Whop crypto payment, is left to the provider); one that fails a check goes to `needs_review` with that reason and the flag `held`, its money only authorized. A payment whose provider refuses Paymux's automatic capture goes there too, with the flag `capture_refused`, an alert and a `payment.needs_review` event, instead of staying `processing` while the capture is tried again. Approve captures it (a new try), then the payment succeeds as usual; Reject voids it, so the buyer is never charged, and the payment becomes `canceled` with the flag `rejected` (and a `payment.canceled` event). The dashboard shows a Held tag and the time the provider captures or drops the hold on its own. Two settings apply when nobody decides in time: `hold_deadline_hours` (default 4) before that time, Paymux applies `hold_deadline_action` (`void`, the default, or `capture`) as the system and raises an alert. The provider page of a connector that can manage holding has a "Hold every payment for Paymux review" switch; Paymux checks every 15 minutes that the provider still agrees and alerts when someone changed it there.

### Refusing a checkout before any charge

A review comes after the card is charged, and the provider keeps its processing fee even when the payment is refunded. These settings, also under **Settings → Fraud protection**, refuse to start a checkout instead, so no card is charged. They apply to live payments only, never to merchant-initiated renewals, and use the payment's checkout IPs (the pay page's, and the `Paymux-Buyer-IP` your app sent):

- `block_vpn_checkout` (on): the IP is a VPN, proxy or Tor exit. Needs the VPN check.
- `block_country_mismatch` (on): the IP is in another country than the billing address your app sent. Needs an IP lookup.
- `block_fraud_linked` (on): the IP or the customer's email address was used on a payment tagged as fraud.
- `ip_payment_limit` (2): payments one IP may start a checkout for in 24 hours; the next is refused. A payment that never started a checkout does not count.
- `ip_decline_limit` (10): different cards declined from one IP in 24 hours, after which that IP cannot start a card checkout. Only card declines count: a crypto invoice that expired unpaid is not one.
- `email_paid_limit` (0, off): paid payments one email address may make in 24 hours.

A crypto checkout (a provider that takes only crypto, such as CryptoScan) is held to none of the IP rules: not the VPN, proxy, country, per-IP or fraud-linked-IP blocks, nor the VPN, IP mismatch and country reviews after payment. Crypto has no chargeback, so a masked IP costs nothing, and many genuine crypto buyers use one. A payment refused by an IP rule for a card can still be paid by crypto. The email rules still apply.

The payment page's **Crypto addresses** panel lists every invoice a crypto provider issued for the payment, first issued first: coin, network, address, exact amount, status and when it was issued (hover for when it was last shown and when it expires). A buyer who switches coins gets a new address; the old one stays listed, so a late transfer to it can be traced. The status follows the payment: when the provider reports the transfer seen, paid or expired, the current invoice is re-read, whether or not the buyer still has the page open.

A refused payment is tagged `risk_blocked`, with a flag naming the rule (such as `blocked_vpn`), audited and alerted once, and stays refused. Your app's checkout action gets `403 payment_blocked` with a `reason` it can show the buyer (`vpn`, `country`, `too_many_attempts`, `too_many_declines` or `email_limit`; none for a fraud link), and the pay page says the payment cannot be completed, without the reason. If the buyer is genuine, **Allow checkout** on the payment page lets it be paid regardless of these rules. The payments list filters on **Blocked before charge**. An IP that cannot be looked up is skipped, never refused.

A payment with no checkout IP (no browser opened the pay page and your app sent none) is not compared. An IP that cannot be looked up is skipped, never held. The payment page's **Checkout IPs** panel lists each checkout IP with its country, network owner (a hosting company rather than an internet provider often means a VPN) and any VPN tag, and the IP that paid, marked **Matches checkout** or **Not a checkout IP**. Approve or refund these reviews as above. When cards are declined on a checkout that already succeeded, the `payment.card_testing` alert says so: the card that paid may be stolen too, and a refund before the cardholder disputes it costs less than the dispute.

A late matching success can move a failed or expired payment to success with a late flag. A success on a checkout the provider kept open after a decline, before the payment's expiry, is not late. Success after cancellation or a currency/amount mismatch goes to review. Another successful attempt on an already succeeded payment triggers duplicate-payment handling. Review the effective `duplicate_payment_action` policy rather than assuming every duplicate is automatically refunded.

## Routing hierarchy

Rules are evaluated at application level, then organization level, then the organization catch-all. Conditions include currency, country, amount, purpose, and metadata. A rule can route to ordered connector/account targets or reject a request with a message.

The target must still be eligible: linked to the app, in the payment's mode, enabled for its currency and purpose, and available under account health rules. A named connector does not magically add an account or grant it a capability. Use the route tester in the dashboard before switching production traffic.

The create-payment `allowed_connectors` field narrows eligible connectors for the payment's lifetime, including retries and fallbacks. It cannot broaden permissions. No eligible route produces `422 no_route`; a rejecting currency rule can produce `currency_not_accepted`.

For local integration, link a test-mode simulator account. Its test fallback avoids the need for a real bank account; the simulator cannot be a live provider account.

## Hosted checkout and links

The create response contains a checkout token shown once and valid until expiry. Treat the URL as a customer capability: do not place it in public logs or analytics.

Hosted checkout executes on Paymux's checkout origin. The JavaScript SDK instead
exchanges the token for a validated provider action from the merchant storefront;
Paymux only answers the exact origin of the payment's `return_url`. It does not
expose the merchant API key or provider signing secrets. Provider SDK checkouts
still load the provider's official browser script and require the matching CSP
allowances on the storefront.

Payment links are reusable or single-use entry pages under `/l/{slug}` that create a payment for a visitor. They can use a fixed amount or bounded customer-chosen amount and may expire or be deactivated. A link can be tied to one provider (`connector`, or **Pay with** in the dashboard), for example `paypal`; without it the routing rules decide. A provider that **no** routing rule sends anything to can still be used this way: link its account to the app and leave it out of the rules, and only the links tied to it use it. A provider that a rule does mention stays under the rules, with their conditions and limits. Create and manage them using `/v1/payment_links`, or in the dashboard with **New payment link**, which opens on card or online; its **Bank transfer** choice [invoices a customer](#invoice-a-customer-before-they-pay) instead. The API reference defines the exact shape and limits.

## Invoice a customer before they pay

Some customers need the tax invoice before their bank sends the money. For an app that issues GST invoices:

1. Once: under **Providers**, add a **Bank transfer** account for each bank account, with the full account number or IBAN, and link it to the app. The details are encrypted and are printed on the invoices that use the account.
2. **Customers > New customer**: name, email, billing address, GSTIN if any, the bank account they pay into and their days to pay. **Also offer Pay online** adds a button to the invoice's page that takes the app's own providers, never a merchant of record, which would invoice the buyer itself.
3. **Payment links > New payment link > Bank transfer**: choose the customer, then the amount (GST included), currency and description. The invoice takes the next number of the series, is dated today and is emailed with its PDF.
4. When the money arrives, open the payment and choose **Mark received**. No second invoice is issued. To undo an unpaid invoice choose **Cancel this payment**: a full credit note is issued.

A **monthly invoice** on the customer's page is issued and emailed by itself on the day you choose (1 to 28), from 9:00 IST. `{month}` in the description becomes the month. If one cannot be issued an alert is raised and it is tried again every hour; it is then dated the day it goes out. Months missed while it was paused are not issued.

An invoice number and date never go backwards. Issue the invoices of past months ([backfill](runbook.md)) before the first of these.

**Email senders** holds the SMTP account each app's invoices are sent from (STARTTLS, usually port 587). An app without one uses the server's `PAYMUX_SMTP_*` settings; with neither, the invoice is issued, marked not sent and an alert is raised.

## Payout vouchers

**Payout vouchers** records money received from a payment provider, for sales already invoiced to the buyers. The PDF is headed "PAYOUT RECEIVED VOUCHER - Not a tax invoice". It has its own numbers (`PRV-27-0001`), charges no GST and is in no GST report. The invoices it covers must exist first. Ask your accountant before relying on it.

## Receive a bank transfer

Every bank transfer starts from an [invoice](#invoice-a-customer-before-they-pay), so the app must issue GST invoices. Paymux never routes a checkout or a subscription to a bank account.

1. When the money arrives, open the invoice's payment, enter the date, the amount and the UTR, and choose **Mark received**. The payment succeeds and your app gets `payment.succeeded`. It counts from the day the money arrived, in reports and in the accountant register (`received_on`).
2. To refund, send the money back from your bank first, then choose **Record refund** with its UTR. The credit note is issued then.

A UTR can be recorded once per bank account, as a payment or as a refund. If one transfer refunded several payments, add a suffix to tell them apart (`UTR123-1`, `UTR123-2`). An amount other than the payment's is refused and nothing is recorded: correct a slip, or choose **Cancel this payment** and create a new payment link for what arrived. If the buyer deducted TDS, ask your accountant first, because an invoice for the smaller amount is not the same thing. The refund API refuses bank transfers, because Paymux cannot send the money.

A bank payment recorded without an invoice by an earlier version is invoiced when you mark it received. If the app's invoice issuance is off then, the [invoice backfill](runbook.md) later dates it by the day the money arrived.

## Cancel an unpaid payment

Use `POST /v1/payments/{id}/cancel` for a payment in a cancellable state. Canceling does not refund captured money, and it cannot prevent a provider from later reporting an in-flight success. Inspect the returned state and handle review alerts.

## Refund captured funds

```sh
curl --fail-with-body "$PAYMUX_URL/v1/payments/$PAYMENT_ID/refunds" \
  -H "Authorization: Bearer $PAYMUX_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: order-1048-refund-1" \
  -d '{"amount":10000,"reason":"customer request"}'
```

A refund starts as pending and is submitted to the provider. Track `refund.succeeded` / `refund.failed` or retrieve `/v1/refunds/{id}`. Creation alone is not final provider confirmation. Refunds require provider support and sufficient unrefunded captured balance; dispute and attempt rules may restrict them.

Paddle refunds a payment only once it has completed it, which is normally moments after the charge. A refund asked for earlier waits and is tried again; if Paddle has not completed the payment 30 minutes after the charge, the refund fails (`refund.failed`) and you can ask for a new one.

Partial refunds do not rename the payment to a refund state: the payment keeps its lifecycle status and exposes refunded amounts and flags. If invoicing applies, the corresponding document correction is a credit note.

## Reconcile uncertainty

When a customer has a provider receipt but your order is unresolved, inspect payment attempts, verified provider state, ledger records, and app deliveries. Reconciliation and replay solve different problems: reconciliation compares provider records, while replay delivers an existing event to your application again. See [troubleshooting](troubleshooting.md) and the [runbook](runbook.md).
