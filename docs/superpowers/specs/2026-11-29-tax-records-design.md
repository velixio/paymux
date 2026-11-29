# Tax records: every payment in USD and INR, per-buyer GST invoices

Date: 2026-11-29. Status: approved.

## Why

The business files Indian GST (it has a GSTIN; foreign sales are exports
under a LUT) and an accountant keeps the books. The accountant needs every
payment, its fees and its outcome in both the original currency (mostly USD)
and INR, and a GST invoice to each buyer. Today most of that is missing, so
filing would mean rebuilding it by hand from provider dashboards.

## What exists today

- Paymux already has a GST system (`internal/invoice`): tax entities (GSTIN,
  PAN, state, LUT, invoice series), per-payment invoices and credit notes,
  INR conversion at the RBI/FBIL reference rate of the invoice date
  (`fx_rates`, entered by an operator via dashboard or CLI; invoices wait
  `fx_pending` until then), and monthly GSTR files (sales register, b2b,
  b2cl, b2cs, exp, cdnr/cdnur, documents, exceptions) plus a settlements
  sheet and a provider-fee ITC register.
- None of it is in use on the live install: no tax entity, no app tax
  profile, zero invoices.
- Whop is flagged merchant of record (hard-coded in its connector info and
  stored on the provider account), so `IssueForPayment` skips every Whop
  payment. Whop carries 60 of the 73 paid live payments (54 USD, 6 EUR;
  13 INR are Razorpay).
- Fees: Razorpay attempts carry fee, fee tax, net and settlement (12 of 15).
  Whop attempts carry none (0 of 58), though Whop exposes per-payment fee
  lines (`GET /payments/{id}/fees`: processing %, fixed, orchestration,
  cross-border, FX, Radar, 3DS, dispute alert, ...). Whop shows no sales-tax
  remittance line, consistent with Whop not acting as merchant of record on
  this account.

## Decisions made

- Approach A: switch on and complete Paymux's existing GST system rather
  than build a separate export (one INR computation, one source of truth).
- Per-buyer invoices for Whop payments too (the accountant's answer): the
  business, not Whop, is the seller to the buyer.
- Every figure in the original currency and in INR; USD shown as well for
  non-USD payments.

## Goals

1. **Per-account merchant-of-record override.** An operator can mark a
   provider account "not merchant of record" (dashboard, provider page;
   audited). `IssueForPayment` then invoices its payments. Default stays as
   today; whop-live and whop-test get it set.
2. **Turn invoicing on** for the voicestudio live app: the operator creates
   the tax entity (GSTIN, legal name, address, state, LUT number and
   validity, invoice prefix) in the existing Tax pages and enables
   `issue_invoices` on the app's tax profile. Foreign buyers get zero-rated
   export invoices under the LUT; Indian buyers get IGST or CGST+SGST by the
   existing rules.
3. **Whop fees on every payment.** On capture (and by backfill for past
   payments) fetch Whop's fee lines, store the total fee and net on the
   attempt and keep the itemised lines (type, origin, label, amount,
   settlement amount, currency) so reports can show each fee. Whop fees carry
   no Indian GST (fee tax 0; Whop is a foreign supplier, so no ITC; the
   accountant decides any reverse-charge treatment, see Open questions).
4. **Automatic daily reference rates.** A daily job fetches the RBI/FBIL
   reference rate for every currency Paymux has invoices in (USD, EUR, GBP,
   JPY at least) and records it with `SetFXRate` (source noted), so invoices
   leave `fx_pending` without anyone typing rates. Manual entry stays as the
   fallback and wins over nothing but is never overwritten by the job once
   set. A missing rate (holiday) uses the rule in Left to the builder.
5. **Accountant register.** A monthly per-payment CSV (added to the existing
   report set and zip): IST date, invoice number, payment id, provider,
   method, buyer country, supply type (export/LUT, B2B, B2C), original
   currency and gross, USD gross, RBI rate and INR gross, each fee line in
   original currency and INR, GST on fees, net in both, refunds and dispute
   adjustments (with credit note numbers), settlement/payout id and date when
   known. Totals row per currency.
6. **Crypto payments** (CryptoScan, priced in USD) are invoiced like card
   payments at the USD reference rate; fees as the connector reports them.

## Non-goals

- Filing returns or talking to the GST portal (e-invoicing/IRP stays as it
  is today, off unless already configured).
- Income-tax computation, bank realisation matching (FIRC/BRC), or the INR
  actually credited to the bank on Whop payouts.
- Test-mode payments.

## Anti-goals (a failure even if it works)

- Any change to existing live payment, attempt or ledger data other than
  adding fees and invoices.
- Gaps, duplicates or out-of-order numbers in the invoice series.
- Two invoices for one payment, or an invoice for an unpaid one.
- Buyer details or amounts sent to any outside service (the rate fetch reads
  public rates only).

## Approaches considered

- **A. Complete the existing GST system (chosen).** Invoices, INR and GSTR
  files already exist; the work is the MoR override, Whop fees, automatic
  rates and the register. One place computes INR.
- **B. Separate accountant export only.** Faster, but no GST invoices or
  GSTR files, and a second INR computation that can disagree with the first.
- **C. Do it in the accountant's software from provider exports.** Leaves
  Paymux out; the per-buyer invoice and the rate discipline still have to be
  done by hand every month.

## Backfill of past payments

There are 73 paid live payments from October and November with no invoice.
The builder adds a one-off, operator-run backfill (CLI, dry run first) that
fetches Whop fees for past captures and issues the missing invoices from
October in payment order before live issuance is switched on, so the series
stays in date order.

## Calls made for the builder (check these)

- **Buyer data.** Every paid live payment carries a buyer country (all 73,
  Whop included), and the app sends the billing address and an optional
  GSTIN. Classification uses the app's billing details first, then the
  payment's country. A payment with neither is issued nothing and listed in
  the existing exceptions sheet for the operator.
- **Invoice value.** The amount the buyer paid (Whop collects no sales tax on
  this account, so gross is the taxable value of a zero-rated export).
- **Fee currencies.** Each fee line is converted at the reference rate of its
  own currency on the payment's IST date; net is shown in the payment's
  currency and in INR.
- **Backfill mechanics.** Backfilled invoices carry the payment date as the
  invoice date and are numbered in payment order. Live issuance stays off
  until the backfill finishes, then is switched on; payments in between are
  picked up by the same backfill run.
- **Scope.** Live mode only. The rate job fetches the currencies that have
  live invoices. whop-test gets the override only so it can be tested.
- **Refunds and disputes.** The existing credit-note flows (refund
  succeeded, dispute credit note from the dashboard) are connector-agnostic
  and apply to Whop once its payments have invoices; no new provider work.

## Answers (2026-11-29)

1. Backfill invoices from October (the first live payment), dated on each
   payment's IST date, numbered in payment order.
2. No invoices were issued outside Paymux: the series starts at 1 this
   financial year.
3. The RBI/FBIL reference rate of the invoice date is fine (the last rate
   published before it on a holiday).
4. Reverse charge on Whop's fees was not decided. Builder's call: the
   register names each fee's supplier (Whop, foreign) and its INR value so the
   accountant can apply reverse charge; Paymux computes no reverse-charge
   liability.

## Left to the builder

- Where the itemised Whop fee lines live (new table vs JSON on the attempt).
- The reference-rate source and parser (FBIL publishes daily reference rates;
  RBI's archive is the fallback), and the holiday rule (last published rate
  before the date is the common practice; confirm against Rule 34 CGST
  guidance and note it in the docs).
- Whether Whop payouts can be listed through the API to fill settlements; if
  not, settlement columns stay blank for Whop.
- Fee fetch timing and retries (rate limit 2/s), and the dashboard wording.
