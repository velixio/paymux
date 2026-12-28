package invoice

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/velixio/paymux/connectors/bank"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice/render"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

// upFront is what an invoice issued before payment has beyond any other: the
// day it is due and the bank account it asks the client to pay into.
type upFront struct {
	dueOn string
	payTo json.RawMessage
}

// upFrontOf is the terms a reissue of inv keeps: nil for an ordinary invoice,
// and once p is paid, as nothing is due any more.
func upFrontOf(inv store.Invoice, p store.Payment) *upFront {
	if inv.DueOn == "" || p.AmountReceived > 0 {
		return nil
	}
	return &upFront{dueOn: inv.DueOn, payTo: inv.PayTo}
}

// IssueUpFront returns the hook that invoices a bank payment as it is created,
// for a client who needs the invoice to send the money (core.BankPaymentInput
// Then). dueOn is an IST day, YYYY-MM-DD. The money, when it arrives, finds
// this invoice and issues no other. Unlike a payment that succeeded, one that
// cannot be invoiced is refused: nothing is created.
func (s *Service) IssueUpFront(dueOn string) core.PaymentHook {
	return func(ctx context.Context, tx store.Tx, p store.Payment, a store.Attempt) error {
		now := s.now().UTC()
		if _, err := time.ParseInLocation("2006-01-02", dueOn, tax.IST); err != nil {
			return invalid("the due date must be a date like 2026-04-01")
		}
		if dueOn < istDate(now) {
			return invalid("the due date is in the past")
		}
		prof, err := store.GetAppTaxProfile(ctx, tx, p.AppID)
		if errors.Is(err, store.ErrNotFound) || err == nil && !prof.IssueInvoices {
			return invalid("invoicing is off for this app: turn it on in the app's tax profile")
		}
		if err != nil {
			return err
		}
		if p.CustomerID == "" {
			return invalid("choose the customer to invoice")
		}
		c, err := store.GetCustomer(ctx, tx, p.CustomerID)
		if err != nil {
			return err
		}
		payTo, err := s.payTo(ctx, tx, a.ProviderAccountID)
		if err != nil {
			return err
		}
		inv, err := s.issue(ctx, tx, p, a, c, prof, now, nil, &upFront{dueOn: dueOn, payTo: payTo})
		if errors.Is(err, errSeriesFull) {
			return invalid("the invoice series is full: change the number format or prefix of the tax entity")
		}
		if err != nil {
			return err
		}
		if inv == nil {
			return invalid("enter the customer's country: it decides the GST")
		}
		return nil
	}
}

// payTo is the bank account's details as an invoice keeps them.
func (s *Service) payTo(ctx context.Context, q store.Queryer, accountID string) (json.RawMessage, error) {
	pa, err := store.GetProviderAccount(ctx, q, accountID)
	if err != nil {
		return nil, err
	}
	if pa.Connector != bank.Name {
		return nil, invalid("choose a bank account")
	}
	if s.box == nil {
		return nil, errors.New("invoice: no key to read the bank account's details")
	}
	raw, err := s.box.Open(pa.ConfigEnc, secrets.AADProviderConfig(pa.ID))
	if err != nil {
		return nil, fmt.Errorf("invoice: details of bank account %s: %w", pa.ID, err)
	}
	d, err := bank.ParseDetails(raw)
	if err != nil {
		return nil, invalid("the details of bank account %s are not valid: open it under Providers", pa.Name)
	}
	if !d.Payable() {
		return nil, invalid("bank account %s has only its last four digits: add the full number or the IBAN under Providers", pa.Name)
	}
	return json.Marshal(payDetails{Details: d})
}

// payDetails is what store.Invoice.PayTo holds. The link lets the client open
// the invoice online; only its hash is kept elsewhere, so it is here for the
// PDF and the email.
type payDetails struct {
	bank.Details
	URL    string `json:"url,omitempty"`
	Online bool   `json:"online,omitempty"`
}

// payOnline reports whether inv may be paid on the hosted pay page.
func payOnline(inv store.Invoice) bool {
	var d payDetails
	return inv.DueOn != "" && json.Unmarshal(inv.PayTo, &d) == nil && d.Online
}

func tokenMatches(token, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(hashToken(token)), []byte(hash)) == 1
}

// due is what the PDF prints of an invoice issued before payment.
func due(inv store.Invoice) (*render.Due, error) {
	var d payDetails
	if err := json.Unmarshal(inv.PayTo, &d); err != nil {
		return nil, fmt.Errorf("invoice %s: bank details: %w", inv.ID, err)
	}
	on, err := time.ParseInLocation("2006-01-02", inv.DueOn, tax.IST)
	if err != nil {
		return nil, fmt.Errorf("invoice %s: due date: %w", inv.ID, err)
	}
	out := &render.Due{On: on, URL: d.URL, Note: d.Note}
	for _, kv := range [][2]string{{"Account holder", d.AccountName}, {"Bank", d.BankName}, {"Bank address", d.BankAddress},
		{"Account number", d.AccountNumber}, {"IBAN", d.IBAN}, {"IFSC", d.IFSC}, {"Routing number", d.RoutingNumber},
		{"SWIFT/BIC", d.SWIFT}, {"Payment reference", inv.Number}} {
		if kv[1] != "" {
			out.Details = append(out.Details, kv)
		}
	}
	return out, nil
}

// OnPaymentCanceled is the core.PaymentHook that credits, in full, the unpaid
// invoice of a payment canceled before the money came. A number that was
// issued is never taken back.
func (s *Service) OnPaymentCanceled(ctx context.Context, tx store.Tx, p store.Payment, _ store.Attempt) error {
	invs, err := store.InvoicesForPayment(ctx, tx, p.ID)
	if err != nil {
		return err
	}
	for _, inv := range invs {
		if inv.DueOn == "" {
			continue
		}
		prior, err := store.CreditNotesForInvoice(ctx, tx, inv.ID)
		if err != nil {
			return err
		}
		if len(prior) > 0 { // reissued: credited then
			continue
		}
		now := s.now().UTC()
		deadline, hasCutoff, err := s.creditNoteDeadline(ctx, tx, inv.OrgID, inv.IssuedAt)
		if err != nil {
			return err
		}
		if hasCutoff && now.After(deadline) {
			return invalid("the last day to issue a credit note for invoice %s has passed", inv.Number)
		}
		_, err = s.insertCreditNote(ctx, tx, inv, creditRefs{PaymentID: p.ID},
			amountsOf(inv.Taxable, inv.CGST, inv.SGST, inv.IGST, inv.Total), "Invoice canceled before payment", now)
		if errors.Is(err, errSeriesFull) {
			return invalid("the credit note series is full: change the number format or prefix of the tax entity")
		}
		if err != nil {
			return err
		}
	}
	return nil
}
