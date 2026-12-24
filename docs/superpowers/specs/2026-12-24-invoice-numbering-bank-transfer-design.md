# Invoice numbering per GSTIN, manual bank transfers, one reference

Date: 2026-12-24. Status: approved.

## Why

Several apps sell under one GSTIN, and some buyers pay straight into the bank
account. The operator needs one consecutive invoice series per GSTIN whatever
the app or payment route, able to continue a series already in use, and one
reference that ties order, payment, invoice and credit note together.

## What exists today

- A tax entity holds a GSTIN, prefixes, number format and April reset; apps
  link to it through their tax profile. `store.NextDocumentNumber` is the one
  numbering function; apps without a prefix of their own share its series.
- An invoice is issued when a payment becomes `succeeded`, including by
  approval of a `needs_review` payment. Refunds issue credit notes.
- Prefixes are 1-5 of A-Z and 0-9. The only year token is `{fy}` (`2627`).
  Formats must leave room for sequence 999999. A series starts at 1.
- PDFs print the provider's reference, not the payment ID.
- There is no way to record money received outside a provider.

## Approaches

- **A. Paymux issues for every app (picked).** One counter per GSTIN and one
  set of GST reports. Needs a bank transfer entry.
- **B. Each app issues in a series of its own.** Legal, but gives several
  reports, and every app must solve bank transfers.
- **C. Apps ask Paymux only for a number.** Rejected: a number taken by an app
  that then fails leaves a gap, and Paymux could not report the document.

## Design

### 1. Numbering

- New tokens beside `{fy}`: `{yy}` (`27`, the year the financial year ends),
  `{start_year}` (`2026`) and `{end_year}` (`2027`). At most one year token.
  All follow the financial year in IST, never the calendar year.
- Default for **new** tax entities: `{prefix}-{yy}-{seq:4}`, prefixes `INV` and
  `CN`, reset each April: `INV-27-0001`. Existing entities keep their stored
  format; an update that omits the format keeps the current one.
- A prefix may have inner hyphens, up to 8 characters: `ABC-INV` gives
  `ABC-INV-27-0006`; `ABC-CN` gives `ABC-CN-27-0001`.
- The 16-character limit stays. A format and prefix must fit at least 9999. The
  form shows a sample number and how many documents fit in a year.
- An alert is raised at 90% of that capacity. When a series is full the payment
  still succeeds, with no invoice and an alert; it must not roll back.
- **Next number**, per series (invoice and credit note), for the current
  financial year only. It must be above every number issued, and can be corrected
  until the next document is issued. It is audited. The next April starts at 1.

### 2. Manual bank transfer

- A built-in bank transfer provider; one provider account per bank account. It
  is never offered at checkout or picked by routing.
- **Create:** app, buyer (name, email, state or country, optional GSTIN),
  amount, currency, description. The payment waits as unpaid with its reference.
- **Mark received:** date received, amount and UTR. It goes through the same
  settlement path as provider payments, so the ledger, webhooks, review and
  invoice behave alike. A different amount is refused and records
  nothing, so a slip can be corrected and the UTR stays free (changed after the
  final review: a payment in review could not be corrected).
- A UTR is unique per bank account. A repeated submit changes nothing.
- The invoice is dated the day of acceptance; the date received is kept and
  appears in the accountant register.
- **Refund:** the operator sends the money, then records it with its UTR. The
  credit note is issued through the existing refund path.
- Both actions need a payment-write permission and are audited.

### 3. Reference

- The reference is the payment ID: it exists from creation and never
  changes. No second identifier is added.
- New invoice and credit note PDFs print it, beside the provider reference or
  UTR. Issued PDFs are not rewritten.
- Dashboard search finds a payment by reference, invoice or credit note number,
  or UTR.
- The buyer sees the reference from the start and receives the invoice, with its
  number, once the payment is accepted.

## Not in this work

- Moving an app that issues its own invoices to Paymux: a separate change. That
  app must stop issuing first; the next number is then set from the last one
  used, just before go-live.
- Bank statement import, automatic matching, and creating bank transfers by API.

## Open questions

- **TDS.** An Indian business buyer may deduct TDS and pay less than the invoice
  total. Until decided, a short amount is refused.
- For the CA: the GST month when money arrives in one month and is accepted in
  the next.

## Done when

- Two apps on one GSTIN share consecutive numbers under concurrent payments, and
  a second GSTIN counts separately.
- A series set to 6 issues `ABC-INV-27-0006`, then `ABC-INV-28-0001` on 1 April
  2027 IST; an invoice of January 2027 still says `27`.
- Existing entities issue exactly the numbers they would have before.
- A bank transfer issues nothing until marked received, then one invoice; a
  refund issues one credit note; all carry the same reference.
- Tests pass on SQLite and Postgres.
