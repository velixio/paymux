# Client invoicing: customers, bank accounts, monthly invoices, senders

Date: 2026-12-28. Status: requested by the operator; build on a branch, sample PDF reviewed before release.

## Why

Some clients pay by bank transfer, and their bank asks for the tax invoice
before it sends the money. Today an invoice exists only once a payment has
succeeded, shows no bank details, and the buyer is typed in again each time.

## Goals

- A real, numbered GST invoice before payment, with full bank details.
- Saved customers, each with a usual bank account, picked from a list.
- Monthly invoices issued and emailed without anyone pressing a button.
- Email sent from the address of the product being sold.

Not goals: proformas, part payments, TDS deductions, bank statement import.
Checkout sales keep today's rule: an invoice only on success or approval.

## Approaches

- **A. An invoice is issued on a waiting bank payment (picked).** One payment,
  one invoice, the existing series, reports, credit notes and settlement path.
- **B. A separate invoicing module.** Two sources of numbers and reports that
  can disagree.
- **C. Proforma first, tax invoice on payment.** The operator wants the actual
  invoice, and clients' banks may refuse a proforma.

## Design

### 1. Bank accounts
One Bank transfer provider account per bank account, as many as needed (for
example USD for US clients, USD for others, EUR). New config fields: account
number, IFSC, SWIFT/BIC, IBAN, routing number, bank address, transfer note.
Config is already encrypted. The last four digits are derived. An account with
only its last four digits keeps working but cannot be printed on an invoice.
Lists show the last four digits only.

### 2. Customers
Extend `customers` with a `managed` flag, default bank account, payment days
and "may pay online". A Customers page lists managed ones; checkout buyers do
not appear. Email is required. A customer belongs to one app and mode.

### 3. New invoice
Replaces the typed-buyer form for apps that issue invoices; an app that issues
none keeps Record bank transfer. Choose a customer; their bank account is filled
in and can be changed. Currency is a dropdown that starts with one the account
accepts; another is refused.
Then amount, description and due date. Issuing creates the payment and its
invoice in one transaction, then emails it.
- Mark received finds the existing invoice and issues no second one.
- The invoice keeps a copy of the bank details as they were when issued.
- Cancelling an unpaid invoice issues a full credit note and cancels the
  payment, in one transaction. The number is never reused.
- An unpaid invoice does not expire. It is reported in the month of its date.
- The client's link shows the invoice, PDF, bank details and reference, and
  "Pay online" when allowed. Paying online settles the same payment. The link
  is printed on the invoice.

### 4. PDF
A new template version; issued invoices keep rendering as before. Amounts are
in the invoice currency, with the rupee value when the day's rate is known. An
export with no tax does not wait for the rate; one with tax does, as today.

### 5. Monthly invoices
Customer, bank account, amount, currency, description (`{month}` is filled in),
day 1-28, payment days, start, optional end, pause. A job in IST issues
what is due, hourly from 9 in the morning. One invoice per schedule and month is enforced by a unique key, so
a retry or restart cannot send two. A late run is dated the day it runs. A
failure raises an ops alert and is retried.

### 6. Senders
SMTP senders are stored in the dashboard, password encrypted and never shown
again, with a test button. An app picks its sender; without one the server's
SMTP settings are used. A client invoice is always emailed, whatever
`invoice_delivery` says. With no sender at all the invoice is issued and marked
"not sent", with an alert. A resend uses the same sender.

### 7. Currency fields
Every dashboard form that takes one currency becomes a dropdown, and an app's
accepted currencies a multiple choice. Routing rules keep their list field.

### 8. Payout vouchers
"PAYOUT RECEIVED VOUCHER - Not a tax invoice" records money received from a
payment provider whose sales were invoiced to the buyers. Its own `PRV` numbers
per company and financial year; no GST; in no GST report. It shows gross,
refunds, fees and net, the payout and bank references, and the first and last
invoice covered, which must exist. One live voucher per payout reference; a
voided number is not used again. It must not be called a receipt voucher, which
is a GST document for advances (CGST Rules, rule 50). Use it only once the
accountant and the bank or remittance partner accept it.

## Order of go-live
The series never goes back in date. Past months must be invoiced before the
first client invoice or monthly schedule runs on a live entity.

## Done when
- Issue, email, mark received: one invoice, one number, on SQLite and Postgres.
- Two runs of the monthly job in one month issue one invoice.
- Cancelling gives one credit note; reports balance for the month.
- Two apps send from two addresses. No page, log or audit entry shows a full
  account number except the bank account form and the invoice itself.
