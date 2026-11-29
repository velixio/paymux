# Tax Records Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every live payment gets a GST invoice and appears in a monthly accountant register in its own currency, USD and INR, with each provider fee.

**Architecture:** Complete the existing `internal/invoice` GST system rather than build a second export. Four additions: a per-account "not merchant of record" override, a backfill that issues October onward invoices in payment order, a daily FBIL reference-rate job, and an `accountant_register.csv` in the monthly report set. Whop fee lines already arrive through `internal/fees` (d1731dc, `payment_fees`), so this plan reads them and does not fetch fees itself.

**Tech Stack:** Go, SQLite and Postgres migrations, `internal/jobs` queue, server-rendered dashboard templates.

**Spec:** `docs/superpowers/specs/2026-11-29-tax-records-design.md`

## Global Constraints

- Live mode only. Test-mode payments get no invoices and no register rows (whop-test gets the override only so it can be tested).
- No change to existing payment, attempt or ledger rows other than adding fees and invoices.
- No gaps, duplicates or out-of-order numbers in an invoice series; one invoice per payment at most; never an invoice for an unpaid payment.
- No buyer data or amounts sent to an outside service. The rate fetch reads public rates only.
- The series starts at 1 for FY 2026-27. Backfilled invoices carry the payment's IST date and are numbered in payment order.
- Rates: the RBI/FBIL reference rate of the invoice's IST date; on a day with no publication, the last rate published before it.
- Paymux computes no reverse-charge liability. The register names each fee's supplier and its INR value.
- Migrations come in pairs: `internal/migrations/sqlite/0061_*.sql` and `internal/migrations/postgres/0061_*.sql`.
- Commits use the repo identity (velixio) with no attribution trailers. Regenerate `scripts/apisnap` when `pkg/connector` changes.

## Review Focus

1. **A payment with no billing country and no payment country.** Expect no invoice, and a row in `exceptions.csv`. Today `issue` defaults the recipient to `IN`, which would wrongly charge IGST. Test in Task 3.
2. **A backfill run while live issuance is already on, or run twice.** Expect no second invoice and no number issued out of date order. The backfill refuses to issue for a date earlier than the series' latest invoice. Test in Task 3.
3. **A rate already entered by hand.** The FBIL job must never overwrite a `manual` rate. Test in Task 4.
4. **A holiday or weekend invoice date.** The invoice takes the last earlier published rate, and the register shows which date's rate it used. Test in Task 4.
5. **A fee in another currency than the payment** (a Whop fee booked in USD on a EUR payment). It is converted at its own currency's rate, and net is still shown. Test in Task 5.

---

### Task 1: Per-account "not merchant of record" override

**Files:**
- Create: `internal/migrations/{sqlite,postgres}/0061_provider_mor_override.sql` (`ALTER TABLE provider_accounts ADD COLUMN not_merchant_of_record INTEGER NOT NULL DEFAULT 0`; use BOOLEAN-compatible INTEGER on both, as `hold_all` does)
- Modify: `internal/store/customers.go` (field `NotMerchantOfRecord bool`, scan, insert and a new setter)
- Modify: `internal/invoice/invoice.go:250`
- Modify: `internal/dashboard/providers.go` and its template (a switch on the provider page)
- Test: `internal/invoice/mor_test.go`, `internal/dashboard/providers_test.go`

**Interfaces:**
- Produces: `store.SetProviderAccountNotMoR(ctx, tx, id string, on bool, now time.Time) error`; `ProviderAccount.NotMerchantOfRecord bool`.

- [ ] **Step 1: Write the failing tests.** `TestNotMerchantOfRecordAccountIsInvoiced`: a Whop-like connector (`IsMerchantOfRecord` returns true), with the account flag set, makes `IssueForPayment` return an invoice. Without the flag it returns nil (today's behaviour, kept). `TestProviderPageTogglesMerchantOfRecord`: a POST from an owner sets the flag, writes the audit action `provider_account.mor_override` with before and after, and a viewer gets 403.
- [ ] **Step 2: Run them.** `go test ./internal/invoice/ ./internal/dashboard/ -run 'MerchantOfRecord'` fails.
- [ ] **Step 3: Implement.** In `IssueForPayment`: `if !pa.NotMerchantOfRecord && (pa.MerchantOfRecord || s.isMoR(pa.Connector)) { return nil, nil }`. The switch label: "Paymux issues the GST invoice (the provider is not merchant of record on this account)". It is shown only for connectors whose info says merchant of record.
- [ ] **Step 4: Run the tests and `go vet ./...`.** They pass.
- [ ] **Step 5: Commit.** `invoice: a provider account can be marked not merchant of record, so its payments get GST invoices`

### Task 2: Classification that never guesses India

**Files:**
- Modify: `internal/invoice/invoice.go:345-360` (recipient), `internal/invoice/reports.go` (`exceptionsSheet`)
- Test: `internal/invoice/country_test.go`

**Interfaces:**
- Consumes: `store.Payment.CustomerCountry` (or whatever 0059 added; read `internal/migrations/sqlite/0059_payments_customer.sql` for the column name).
- Produces: alert `AlertNoCountry = "tax.no_country"` in `internal/invoice/taxalerts.go` (same pattern as `AlertFXPending`, target the payment ID). `exceptionsSheet` lists the month's open `tax.no_country` alerts with reason `no_country`.

- [ ] **Step 1: Write the failing tests.**
  - `TestRecipientFallsBackToPaymentCountry`: billing country empty and payment country `US` gives a zero-rated export.
  - `TestNoCountryIssuesNothingAndListsException`: both empty gives no invoice, the series counter is not advanced, and `exceptions.csv` for the month has a row with the payment ID and `no_country`.
- [ ] **Step 2: Run them.** They fail; the second shows an IN invoice being issued.
- [ ] **Step 3: Implement.** Recipient country: billing first, then payment country. If neither is set, raise `tax.no_country` in the same tx and return nil, nil.
- [ ] **Step 4: Run** `go test ./internal/invoice/`. It passes.
- [ ] **Step 5: Commit.** `invoice: the buyer's country falls back to the payment's; a payment with neither is listed, not invoiced as Indian`

### Task 3: Backfill CLI, dated and in order

**Files:**
- Modify: `internal/invoice/invoice.go` (`issue` takes an issue time)
- Create: `internal/invoice/backfill.go`
- Modify: `internal/cli/tax.go` (new subcommand `paymux tax backfill-invoices`)
- Test: `internal/invoice/backfill_test.go`

**Interfaces:**
- Produces: `func (s *Service) Backfill(ctx context.Context, actor audit.Actor, from time.Time, apply bool) (BackfillReport, error)`; `type BackfillReport struct { Rows []BackfillRow; Issued, Skipped, Exceptions int }`; `BackfillRow{PaymentID, PaidAt (IST date), Supply, Currency, Amount, Number, Reason string}`.
- CLI: `paymux tax backfill-invoices --from 2026-10-01 [--apply]`. It is a dry run without `--apply` and prints one row per payment.

- [ ] **Step 1: Write the failing tests.**
  - `TestBackfillIssuesInPaymentOrderWithPaymentDates`: three succeeded live payments on 2026-10-03, 10-01 and 11-02 (created in that order). After `apply`, the numbers are 1, 2 and 3 in paid-date order, and `IssuedAt` is each payment's capture time.
  - `TestBackfillDryRunWritesNothing`: the counts are the same as above, and zero invoices exist afterwards.
  - `TestBackfillTwiceIssuesNothingNew`.
  - `TestBackfillRefusesDatesBeforeTheSeriesLatest`: an invoice exists dated 11-05, and a pending payment from 11-01 is reported with reason `after_series` and not issued.
  - `TestBackfillSkipsTestModeAndUnpaid`.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** Use the capture time (the attempt's `updated_at` at success, or the success event time if stored). It runs in one transaction per payment, in order, and stops on the first error with the rows so far. It audits `invoice.backfill` with the counts. Live issuance stays switched off by the operator until the run ends; the CLI prints that reminder.
- [ ] **Step 4: Run** `go test ./internal/invoice/ ./internal/cli/`. It passes.
- [ ] **Step 5: Commit.** `invoice: paymux tax backfill-invoices issues past payments' invoices in payment order, dry run first`

### Task 4: Daily FBIL reference rates

**Files:**
- Create: `internal/fxref/fxref.go`, `internal/fxref/fxref_test.go`, `internal/fxref/testdata/fbil.json`
- Modify: `internal/invoice/fx.go` (accept source `fbil`; holiday lookup), the job registration where `fxmarket` registers (`JobRefresh` pattern)
- Modify: `internal/cli/tax.go` (`paymux tax fx import <file.csv>` for history)
- Test: `internal/invoice/fx_convert_test.go`

**Interfaces:**
- Produces: `const JobFetch = "fx.reference_fetch"`; `func Parse(body []byte) ([]Rate, error)` where `Rate{Date string; Currency string; INRPerUnit string}`. The parser scales "INR / 100 JPY" and "INR / 10000 IDR" to one unit. Also `func (s *Service) RateFor(ctx, currency, date) (rate, rateDate string, ok bool)`, which returns the rate of `date`, else the latest earlier one.

- [ ] **Step 1: Pin the source.** `GET https://www.fbil.org.in/wasdm/refrates/fetch?authenticated=false` returns JSON rows with `processRunDate`, `subProdName` ("INR / 1 USD") and `rate`. Its date parameters were ignored when checked on 2026-11-29: it returned only the latest two days. So the job fetches daily and keeps what it sees, and October and November history comes from `paymux tax fx import`, a CSV of `date,currency,rate` copied from FBIL's archive page. Save one real response as `testdata/fbil.json`.
- [ ] **Step 2: Write the failing tests.**
  - `TestParseScalesPerHundred`: JPY per 100 is divided by 100.
  - `TestFetchNeverOverwritesManual`: a manual USD rate for 11-20 survives the job.
  - `TestHolidayUsesLastEarlierRate`: an invoice dated Sunday 11-22 gets Friday 11-20's rate, and its `fx_source` is `fbil:2026-11-20`.
  - `TestRateJobSendsNoBuyerData`: the HTTP fake asserts the request has no query or body beyond `authenticated=false`.
- [ ] **Step 3: Run them.** They fail.
- [ ] **Step 4: Implement.** The job runs hourly from 13:30 IST and fetches when the newest stored `fbil` date is older than today's IST date. It stores only currencies with live invoices, plus USD, EUR, GBP and JPY. After each store it calls the existing clearing path (`SetFXRate`) for that date, and also for following dates still `fx_pending` that have no rate of their own (the holiday rule). Allow source `fbil` alongside `manual` and `provider`. Document the holiday rule in `docs/tax.md` as "last published rate before the date (Rule 34 CGST: the reference rate on the date of supply; practice for non-publication days)".
- [ ] **Step 5: Run** `go test ./internal/fxref/ ./internal/invoice/`. It passes.
- [ ] **Step 6: Commit.** `fx: daily FBIL reference rates for invoices, a CSV import for history, and the last earlier rate on holidays`

### Task 5: Accountant register

**Files:**
- Create: `internal/invoice/register.go`, `internal/invoice/register_test.go`
- Modify: `internal/invoice/reports.go` (`Reports` appends the sheet)

**Interfaces:**
- Consumes: `store.PaymentFee` rows (`internal/store/fees.go`), `RateFor` from Task 4, invoices and credit notes for the month.
- Produces: `accountant_register.csv`. Columns, in order: `ist_date, invoice_number, payment_id, provider, method, buyer_country, supply_type, currency, gross, usd_gross, inr_rate, inr_rate_date, inr_gross, fee_supplier, fee_label, fee_currency, fee_amount, fee_inr, gst_on_fees, net, net_inr, refunds, refunds_inr, credit_notes, settlement_id, settlement_date`. There is one row per payment, plus one extra row per further fee line, where the payment columns repeat and only the fee columns change. A totals row follows per currency.

- [ ] **Step 1: Write the failing tests.**
  - `TestRegisterRowPerPaymentAndFee`: a USD Whop payment with three fee lines gives three rows, the INR columns are filled at the invoice's rate, and the supplier is `Whop (foreign)`.
  - `TestRegisterFeeInOtherCurrency`: a EUR payment with a USD fee converts the fee at the USD rate of the payment's IST date, and `net` is in EUR.
  - `TestRegisterRefundShowsCreditNote`.
  - `TestRegisterTotalsPerCurrency`.
  - `TestRegisterBlankINRWhilePending`: the INR cells are empty and `inr_rate` is `pending`.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** Use the existing `csvTable`, `csvCell` (CSV-injection safe) and `minorStr` helpers. Razorpay fee tax goes to `gst_on_fees`; Whop's is 0. `usd_gross` is the gross itself for a USD payment; otherwise it is `inr_gross / USD rate of the same date`, rounded to cents, and the docs call it derived.
- [ ] **Step 4: Run** `go test ./internal/invoice/`. It passes.
- [ ] **Step 5: Commit.** `invoice: a monthly accountant register with every payment and fee in its currency, USD and INR`

### Task 6: Docs and the live switch-on runbook

**Files:**
- Modify: `docs/tax.md` (or the existing invoicing doc: find it with `git grep -l "fx_pending" docs`), `docs/runbook.md`

- [ ] **Step 1:** Document the override, backfill, rate job, import and register.
- [ ] **Step 2:** Write the runbook. Take a pg_dump first. Then, in order: create the tax entity (operator: GSTIN, legal name, address, state, LUT number and validity, invoice prefix); give the voicestudio live app a tax profile with `issue_invoices` off; set the override on whop-live; run `paymux tax fx import` for October and November; run `paymux tax backfill-invoices --from 2026-10-01` as a dry run and review it; run it again with `--apply`; turn `issue_invoices` on; download November's report zip.
- [ ] **Step 3:** Run `go vet ./... && go test ./...` and `go run ./scripts/apisnap` (no diff expected). They pass.
- [ ] **Step 4: Commit.** `docs: tax records, the backfill and switching invoicing on`

## Operator inputs needed before the live run (not code)

GSTIN, legal name, registered address and state, LUT ARN and validity dates, invoice prefix, and October to November FBIL rates (CSV) if the archive cannot be fetched.
