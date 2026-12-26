# Invoice Numbering and Bank Transfer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One configurable invoice series per GSTIN, manual bank transfers that join it, and the payment ID printed on every tax document.

**Architecture:** Extend the existing number formatter and `document_series`; add no second counter. Bank transfers are a built-in connector marked `Manual`, settled through `core.ApplyAttemptSnapshot` and `core.ImportProviderRefund`, so the ledger, webhooks, invoices and credit notes need no second path.

**Tech Stack:** Go, SQLite and PostgreSQL, server-rendered dashboard templates.

**Spec:** `docs/superpowers/specs/2026-12-24-invoice-numbering-bank-transfer-design.md`

## Global Constraints

- Follow `docs/superpowers/plans/BUILDER-RULES.md`: TDD, all SQL in `internal/store`, every DB test on both databases, small commits with no trailers.
- A document number has at most 16 characters of `A-Z a-z 0-9 / -`.
- Default for new tax entities: `{prefix}-{yy}-{seq:4}`, `INV`, `CN`, `fiscal_year`. Stored formats of existing entities never change on their own.
- The financial year is 1 April to 31 March, IST.
- Issued documents, numbers and PDFs are never rewritten.
- No merchant or app names in code, docs or commits. Examples use `ABC`.
- Migration 0069 belongs to Task 4, for both databases.

## Review Focus

- A blank number format when editing an entity keeps the stored format (Task 1).
- Two operators clicking Mark received together produce one invoice (Task 4).
- A UTR retyped with spaces or in lower case is still a duplicate (Task 4).
- A next number at or below an issued one is refused (Task 2).
- A payment succeeds when its series is full (Task 2).

---

### Task 1: Year tokens, hyphenated prefixes, new default

**Files:**
- Modify: `internal/tax/classify.go`, `internal/store/taxentities.go`, `internal/invoice/admin.go`, `internal/cli/tax.go`, `internal/dashboard/tax.go`, `web/templates/_dash_entity_form.html`, `docs/runbook.md`
- Test: `internal/tax/classify_test.go`, `internal/invoice/numberformat_test.go`

**Interfaces:**
- Produces: `tax.DefaultNumberFormat = "{prefix}-{yy}-{seq:4}"`; `store.LegacyNumberFormat = "{prefix}/{fy}/{seq:6}"`, replacing `store.DefaultNumberFormat` as the fallback for an empty stored value; `tax.SeriesCapacity(format, prefix string) int64`, the highest sequence that fits in 16 characters, capped at 999999999. `FormatDocumentNumber` keeps its signature.

- [ ] **Step 1: Write the failing tests**

`TestNumberTokens` in `classify_test.go`, all with fy `2627`:

| format | prefix | seq | want |
|---|---|---|---|
| `{prefix}-{yy}-{seq:4}` | `ABC-INV` | 6 | `ABC-INV-27-0006` |
| `{prefix}-{start_year}-{seq:4}` | `INV` | 6 | `INV-2026-0006` |
| `{prefix}-{end_year}-{seq:4}` | `INV` | 6 | `INV-2027-0006` |
| `{prefix}/{fy}/{seq:6}` | `INV` | 123 | `INV/2627/000123` |

Refused: two year tokens in one format; prefixes `-ABC`, `ABC-`, `A--B`, `ABCDEFGHI`.
`SeriesCapacity("{prefix}-{yy}-{seq:4}", "ABC-INV") == 99999`.

`TestNumberFormatDefaults` in `numberformat_test.go`: a new entity with a blank format stores `{prefix}-{yy}-{seq:4}`; updating an entity stored as `{prefix}/{fy}/{seq:6}` with a blank format keeps it, and its next invoice is `INV/2627/000001`. Paid at 2027-03-31 18:29:59 UTC, `ABC-INV` gives `ABC-INV-27-0001`; one second later it gives `ABC-INV-28-0001`.

- [ ] **Step 2: Run them.** `go test ./internal/tax ./internal/invoice -run 'TestNumber'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Both `prefixRE` become `^[A-Z0-9]+(-[A-Z0-9]+)*$` with a length check of 1-8. `ValidNumberFormat` and `checkPrefix` test with sequence 9999 instead of 999999. Fallbacks for an empty stored format use the legacy constant. The entity form shows a sample number and "Room for N documents a year" from `SeriesCapacity`.
- [ ] **Step 4: Run `go test ./internal/tax ./internal/invoice ./internal/dashboard ./internal/cli ./internal/store`.** Expected: PASS. Existing tests that name a stored format must pass unchanged; only tests of the default may change.
- [ ] **Step 5: Update the number format text in `docs/runbook.md` and commit.** `feat(tax): year tokens, hyphenated prefixes and a shorter default number`

### Task 2: Next number and full series

**Files:**
- Modify: `internal/store/taxentities.go`, `internal/invoice/admin.go`, `internal/invoice/invoice.go`, `internal/dashboard/tax.go`, `web/templates/dash_tax_entity.html`, `internal/cli/tax.go`, `docs/runbook.md`
- Test: `internal/invoice/numberformat_test.go`, `internal/dashboard/tax_test.go`

**Interfaces:**
- Consumes: `tax.SeriesCapacity`.
- Produces: `func (s *Service) SetNextNumber(ctx context.Context, actor audit.Actor, entityID, kind, prefix string, next int64) error`; `store.SetNextDocumentNumber(ctx context.Context, tx Tx, entityID, kind, prefix, seriesYear string, next int64) error`; alert kinds `tax.series_nearly_full` and `tax.series_full`.

- [ ] **Step 1: Write the failing tests**
  - `TestSetNextNumber`: set invoice `ABC-INV` to 6; the next two invoices are `ABC-INV-27-0006` and `-0007`; the first from 1 April 2027 IST is `ABC-INV-28-0001`. Setting 7 or 5 now returns `ErrInvalid`. Audit has `tax_series.next_number` with the old and new values.
  - `TestSetNextCreditNoteNumber`: set `ABC-CN` to 3; a refund gives `ABC-CN-27-0003`, and the invoice series is unaffected.
  - `TestSeriesFull`: set next to 99999. That payment gets `ABC-INV-27-99999` and raises `tax.series_nearly_full`. The next payment is `succeeded`, has no invoice and raises `tax.series_full`; the stored next number is still 100000.
- [ ] **Step 2: Run them.** `go test ./internal/invoice -run 'TestSetNext|TestSeriesFull'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `SetNextDocumentNumber` locks the series, then refuses a value not above both `maxIssuedSeq` and `next_number - 1`. The service refuses a value over capacity. Check capacity under the series lock **before** taking a number, for invoices and credit notes alike. A full series returns no document, as `reasonNoCountry` does, using a new `reasonSeriesFull`. Raise the 90% alert once per series and year.
- [ ] **Step 4: Add the dashboard form** on the tax entity page, one row per series, guarded like the entity edit form, and `paymux tax set-next --entity ID --kind invoice|credit_note [--prefix P] --next N`. Test that a user without the entity edit permission gets 403.
- [ ] **Step 5: Run `go test ./internal/invoice ./internal/dashboard ./internal/cli ./internal/store`.** Expected: PASS.
- [ ] **Step 6: Document and commit.** `feat(tax): continue a series from a chosen number`

### Task 3: Reference on documents and in search

**Files:**
- Modify: `internal/invoice/render/document.go`, `internal/invoice/render/render.go`, `internal/invoice/renderjob.go`, `web/templates/invoice.html`, `internal/store/dashboard.go`
- Test: `internal/invoice/render/render_test.go`, `internal/store/dashboard_test.go`

**Interfaces:**
- Produces: `render.Document.Reference string`, the payment ID.

- [ ] **Step 1: Write the failing tests.** The rendered invoice and credit note contain `Reference: pay_1`, and `Provider reference: X` when `PaymentRef` is `X`. In `TestSearchPayments`, searching `abc-inv-27-0006` and a credit note number each return only their payment.
- [ ] **Step 2: Run them.** `go test ./internal/invoice/render ./internal/store -run 'Reference|TestSearchPayments'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Fill `Reference` from the document's `PaymentID`, and relabel the current line `Provider reference`. Search adds a case-insensitive prefix match on `invoices.number` and `credit_notes.number`. Payment ID and UTR (`provider_payment_id`) are already searched.
- [ ] **Step 4: Run `go test ./internal/invoice/... ./internal/store`.** Expected: PASS.
- [ ] **Step 5: Commit.** `feat(invoice): print the payment reference and search by document number`

### Task 4: Bank transfer in the core

**Files:**
- Create: `connectors/bank/bank.go`, `connectors/bank/bank_test.go`, `internal/core/banktransfer.go`, `internal/core/banktransfer_test.go`, `internal/migrations/{sqlite,postgres}/0069_bank_transfer.sql`
- Modify: `pkg/connector/types.go`, `internal/checkout/routing.go`, `internal/subscriptions/create.go`, `internal/core/payments.go`, `internal/core/refunds.go`, `internal/store/attempts.go`, `internal/invoice/register.go`, `cmd/paymux/connectors.go`, `pkg/framework/framework.go`, `scripts/capmatrix/main.go`

**Interfaces:**
- Produces:

```go
// pkg/connector: Info.Manual bool `json:"manual,omitempty"`; an operator
// records the money, so routing and refund.submit never use the connector.

type BankPaymentInput struct {
	Scope             Scope
	Actor             audit.Actor
	ProviderAccountID string // the bank account
	Amount            int64
	Currency          string
	OrderRef          string
	Description       string
	Customer          *CustomerInput
	Country           string
}
func (s *Service) CreateBankPayment(ctx context.Context, in BankPaymentInput) (store.Payment, error)

type BankReceipt struct {
	Scope      Scope
	Actor      audit.Actor
	PaymentID  string
	Amount     int64
	UTR        string
	ReceivedOn string // YYYY-MM-DD, IST
}
func (s *Service) MarkBankReceived(ctx context.Context, in BankReceipt) (ApplyResult, error)

type BankRefund struct {
	Scope     Scope
	Actor     audit.Actor
	PaymentID string
	Amount    int64
	UTR       string
}
func (s *Service) RecordBankRefund(ctx context.Context, in BankRefund) (ImportedRefund, error)
```

- Migration: `ALTER TABLE payment_attempts ADD COLUMN received_on TEXT NOT NULL DEFAULT ''`; `store.Attempt.ReceivedOn string`.

- [ ] **Step 1: Write the failing tests**
  - `TestBankPaymentWaits`: a created payment is unpaid, has one attempt on the bank account and no invoice, and expires in 90 days.
  - `TestMarkBankReceived`: the payment is `succeeded`, method `bank_transfer`, provider payment ID `UTR123`, `received_on` as given; `payment.succeeded` is emitted once and one invoice is issued, dated today rather than the received date.
  - `TestMarkBankReceivedTwice`: the same call again, and two at once, leave one ledger entry and one invoice.
  - `TestBankUTRUnique`: ` utr 123 ` on another payment of the same bank account is `ErrConflict` and leaves it unpaid; on another bank account it is accepted.
  - `TestBankAmountMismatch`: a short amount goes to `needs_review` with no invoice.
  - `TestBankReceiptRefused`: `ErrInvalid` for an empty UTR, a future date, an amount of 0, or a payment that is not a bank transfer; `ErrInvalidState` for a canceled one.
  - `TestBankNeverRouted`: with only a bank account linked, a normal payment and a subscription get no route.
  - `TestRecordBankRefund`: a refund gives one credit note, and repeating its UTR adds none. `CreateRefund` on a bank payment is `ErrNotRefundable`, with a message to record the refund instead. A refund over the balance is `ErrRefundExceeds`.
- [ ] **Step 2: Run them.** `go test ./connectors/bank ./internal/core -run 'Bank'`. Expected: FAIL.
- [ ] **Step 3: Implement the connector.** Name `bank`, display name `Bank transfer`, `Manual: true`, method `bank_transfer`; config fields account name, bank name, last four digits. Every provider call returns an unsupported error. Treat `Manual` like `StoreBilled` in `RoutingAccounts` and subscription creation, but **not** in invoicing: these payments are invoiced.
- [ ] **Step 4: Implement `banktransfer.go`.** Normalise a UTR by removing spaces and upper-casing it. `CreateBankPayment` shares `CreatePayment`'s validation, tax and customer code but skips the route check and risk rules. `MarkBankReceived` calls `ApplyAttemptSnapshot`; because that call silently ignores a provider payment ID already bound elsewhere, check for it first and also turn an unchanged, unpaid result into `ErrConflict`. `RecordBankRefund` checks the balance, then calls `ImportProviderRefund` with status succeeded. Audit all three: `payment.bank_create`, `payment.bank_received`, `refund.bank_recorded`.
- [ ] **Step 5: Add `received_on` as the last column of `accountant_register.csv`,** with a test for a bank and a provider payment (empty).
- [ ] **Step 6: Run `go test ./connectors/bank ./internal/core ./internal/checkout ./internal/subscriptions ./internal/invoice ./internal/store ./internal/migrations`.** Expected: PASS.
- [ ] **Step 7: Commit in small steps.** `feat(bank): record bank transfers as payments`

### Task 5: Bank transfer in the dashboard

**Files:**
- Create: `internal/dashboard/banktransfer.go`, `internal/dashboard/banktransfer_test.go`, `web/templates/dash_bank_transfer.html`
- Modify: `internal/dashboard/pages.go`, `internal/dashboard/payments.go`, `web/templates/dash_payment.html`, `web/templates/dash_payments.html`, `docs/payments.md`, `docs/runbook.md`, `docs/capabilities.md`

**Interfaces:**
- Consumes: the three Task 4 methods.
- Produces: `GET` and `POST /payments/bank-transfer` and `POST /payments/{id}/bank-received` with `authz.PaymentCreate`; `POST /payments/{id}/bank-refund` with `authz.RefundCreate`.

- [ ] **Step 1: Write the failing tests.** Create, mark received and refund work end to end, and the payment page then shows the invoice and credit note numbers. A user without the permission, or without access to the app, is refused and nothing changes. A repeated UTR shows "This UTR is already recorded on another payment." and keeps the typed values. The payment page of a normal payment shows neither form.
- [ ] **Step 2: Run them.** `go test ./internal/dashboard -run 'BankTransfer'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Payments gets a **Record bank transfer** button. The form has app, bank account, buyer name, email, country, state, GSTIN, legal name, address, amount, currency, order reference and description, using the existing billing validation. An unpaid bank payment shows its reference and **Mark received** (date, amount, UTR); a paid one shows **Record refund** (amount, UTR) in place of the refund button.
- [ ] **Step 4: Run `go test ./internal/dashboard`.** Expected: PASS.
- [ ] **Step 5: Document the flow, regenerate the capability matrix and commit.** `feat(dashboard): record and settle bank transfers`
- [ ] **Step 6: Run the full gate once.** Check `free -h` and `df -h` first, then `bash scripts/ci.sh`. Expected: exit 0.

## Not covered here

Moving an app that issues its own invoices, and setting the live next number, are separate steps that need the operator.
