package invoice

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/store"
)

// LateIssue is what IssueLate did, or would do, for one payment.
type LateIssue struct {
	PaymentID, Currency string
	Amount              string // received, as a plain decimal in Currency
	// Country is the buyer's country the invoice uses; CountryRecorded is true
	// when the call wrote it on the customer's billing details.
	Country         string
	CountryRecorded bool
	Number, Supply  string
	IssuedAt        time.Time
}

// IssueLate issues the invoice of one paid live payment that has none, dated now
// (not the day it was paid), through the same path and under the same series
// lock as live issuance and the backfill. It is the way to invoice a payment
// the backfill refuses (no_country, or after_series because the series has
// moved on): a today-dated invoice is always in series order, and a valid
// invoice may follow the supply.
//
// A non-empty country is first recorded as the customer's billing country
// (audited as invoice.issue_late; the payment, its attempts and the ledger are
// never edited). It is refused when the customer already has another billing
// country. Merchant-of-record payments, payments that are not paid live
// payments, and payments that already have an invoice are refused (ErrInvalid).
//
// With apply false the same run happens in a transaction that is rolled back,
// so the result shows the number a real run would assign.
func (s *Service) IssueLate(ctx context.Context, actor audit.Actor, paymentID, country string, apply bool) (LateIssue, error) {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country != "" && (len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z') {
		return LateIssue{}, invalid("country %q must be a two-letter ISO code", country)
	}
	var res LateIssue
	err := s.db.Write(ctx, func(tx store.Tx) error {
		p, err := store.GetPaymentForUpdate(ctx, tx, paymentID)
		if errors.Is(err, store.ErrNotFound) {
			return invalid("no payment %q", paymentID)
		}
		if err != nil {
			return err
		}
		if p.Status != "succeeded" || p.Mode != "live" || p.Kind == "mandate_setup" {
			return invalid("payment %s is not a paid live payment (status %s, mode %s, kind %s)", p.ID, p.Status, p.Mode, p.Kind)
		}
		paid, err := store.PaidLivePayments(ctx, tx, time.Time{})
		if err != nil {
			return err
		}
		var attemptID string
		for _, pp := range paid {
			if pp.PaymentID == p.ID {
				attemptID = pp.AttemptID
			}
		}
		if attemptID == "" {
			return invalid("payment %s has no captured attempt, or its app has no tax profile", p.ID)
		}
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		var c store.Customer
		if p.CustomerID != "" {
			if c, err = store.GetCustomer(ctx, tx, p.CustomerID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if c, err = store.BuyerOfPayment(ctx, tx, p.ID, c); err != nil {
				return err
			}
		}
		now := s.now().UTC()
		if country != "" {
			if p.CustomerID == "" || c.ID == "" {
				return invalid("payment %s has no customer record to hold the country", p.ID)
			}
			if old := strings.ToUpper(strings.TrimSpace(c.Billing.Country)); old != "" && old != country {
				return invalid("the customer's billing country is already %s: reissue an invoice to correct it, do not overwrite it here", old)
			}
			if c.Billing.Country != country {
				before := c.Billing.Country
				c.Billing.Country = country
				if err := store.UpdateCustomerBilling(ctx, tx, c.ID, c.Billing, now); err != nil {
					return err
				}
				res.CountryRecorded = true
				if err := audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: actor, Action: "invoice.issue_late", Target: "customer:" + c.ID,
					Before: map[string]string{"billing_country": before}, After: map[string]string{"billing_country": country, "payment": p.ID}}); err != nil {
					return err
				}
			}
		}
		// backfill=true: the series is locked before the number is taken and the
		// app's issue_invoices switch is not consulted (the operator asked).
		inv, reason, err := s.issueForPayment(ctx, tx, p, a, c, now, true)
		if err != nil {
			return err
		}
		switch reason {
		case "", FlagFXPending:
		case reasonAlreadyInvoiced:
			return invalid("payment %s already has invoice %s", p.ID, inv.Number)
		case reasonMerchantOfRec:
			return invalid("payment %s was taken by a merchant-of-record account: the provider invoices it", p.ID)
		case reasonSeriesFull:
			return invalid("the invoice series is full: change the number format or prefix of the tax entity")
		case reasonNoCountry:
			return invalid("payment %s has no buyer country: pass --country", p.ID)
		default:
			return invalid("payment %s is not invoiced (%s)", p.ID, reason)
		}
		cur := firstNonEmpty(a.CurrencyReceived, p.Currency)
		res.PaymentID, res.Currency, res.Amount = p.ID, cur, minorStr(p.AmountReceived, cur)
		res.Number, res.Supply, res.IssuedAt = inv.Number, inv.SupplyType, inv.IssuedAt
		res.Country, err = buyerCountry(ctx, tx, p, c, cur)
		if err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: actor, Action: "invoice.issue_late", Target: inv.ID,
			After: map[string]string{"payment": p.ID, "invoice_number": inv.Number, "country": res.Country}}); err != nil {
			return err
		}
		if !apply {
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	return res, err
}

// LateCreditNote is what IssueLateCreditNote issued, or would issue.
type LateCreditNote struct {
	RefundID, PaymentID, Number, Currency, Amount string
	IssuedAt                                      time.Time
}

// IssueLateCreditNote issues the credit note of one succeeded live refund that
// has none because the series was full, dated now, through the same path as live
// issuance. With apply false nothing is written and the result shows the number
// a real run would assign.
func (s *Service) IssueLateCreditNote(ctx context.Context, actor audit.Actor, refundID string, apply bool) (LateCreditNote, error) {
	var res LateCreditNote
	err := s.db.Write(ctx, func(tx store.Tx) error {
		r, err := store.GetRefund(ctx, tx, refundID)
		if errors.Is(err, store.ErrNotFound) {
			return invalid("no refund %q", refundID)
		}
		if err != nil {
			return err
		}
		if r.Status != "succeeded" || r.Mode != "live" {
			return invalid("refund %s is not a succeeded live refund (status %s, mode %s)", r.ID, r.Status, r.Mode)
		}
		p, err := store.GetPaymentForUpdate(ctx, tx, r.PaymentID)
		if err != nil {
			return err
		}
		a, err := store.GetAttempt(ctx, tx, r.AttemptID)
		if err != nil {
			return err
		}
		if invs, err := store.InvoicesForPayment(ctx, tx, p.ID); err != nil {
			return err
		} else if len(invs) == 0 {
			return invalid("payment %s has no invoice to credit", p.ID)
		}
		notes, err := store.CreditNotesForPayment(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		for _, n := range notes {
			if n.RefundID == r.ID {
				return invalid("refund %s already has credit note %s", r.ID, n.Number)
			}
		}
		cn, err := s.IssueCreditNote(ctx, tx, r, p, a)
		if err != nil {
			return err
		}
		if cn == nil {
			return invalid("refund %s gets no credit note: the credit note series is full, or the deadline for a credit note has passed", r.ID)
		}
		res = LateCreditNote{RefundID: r.ID, PaymentID: p.ID, Number: cn.Number, Currency: r.Currency, Amount: minorStr(r.Amount, r.Currency), IssuedAt: cn.IssuedAt}
		if err := audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: actor, Action: "credit_note.issue_late", Target: cn.ID,
			After: map[string]string{"payment": p.ID, "refund": r.ID, "credit_note_number": cn.Number}}); err != nil {
			return err
		}
		if !apply {
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	return res, err
}
