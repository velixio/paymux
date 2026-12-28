package core

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

// bankPaymentTTL is how long a bank payment waits for the money.
const bankPaymentTTL = 90 * 24 * time.Hour

// BankPaymentInput is a sale the buyer pays by transfer to a bank account.
type BankPaymentInput struct {
	Scope             Scope
	Actor             audit.Actor
	ProviderAccountID string // the bank account
	Amount            int64  // what the buyer sends, tax included
	Currency          string
	OrderRef          string
	Description       string
	Customer          *CustomerInput
	Country           string
	// CustomerID bills a stored customer of the app instead of Customer.
	CustomerID string
	// Then runs in the same transaction, once the payment exists: the invoice
	// of a client who needs it before paying is issued here. Such a payment
	// waits until it is paid or canceled.
	Then PaymentHook
	// Online names the connectors the buyer may also pay with, on the hosted
	// pay page (OpenPayPage). None by default.
	Online []string
}

// invoicedPaymentTTL is how long a payment invoiced up front waits: an unpaid
// invoice stands until an operator cancels it.
const invoicedPaymentTTL = 10 * 365 * 24 * time.Hour

// CreateBankPayment creates a payment that waits for a bank transfer. Nothing
// is asked of a provider and no route is needed: an operator marks it received.
func (s *Service) CreateBankPayment(ctx context.Context, in BankPaymentInput) (store.Payment, error) {
	cp := CreatePaymentInput{Scope: in.Scope, Amount: in.Amount, Currency: in.Currency, OrderRef: in.OrderRef,
		Description: in.Description, Customer: in.Customer, Country: in.Country, customerID: in.CustomerID}
	if err := ValidateCreatePaymentInput(&cp); err != nil {
		return store.Payment{}, err
	}
	var p store.Payment
	err := s.db.Write(ctx, func(tx store.Tx) error {
		accounts, err := store.ListAppProviderAccounts(ctx, tx, in.Scope.AppID, in.Scope.Mode)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(accounts, func(a store.ProviderAccount) bool { return a.ID == in.ProviderAccountID })
		if i < 0 || !isManual(accounts[i].Connector) || accounts[i].Status != "active" {
			return newErr(ErrInvalid, "choose an active bank account linked to the app")
		}
		pa := accounts[i]
		if len(pa.AcceptedCurrencies) > 0 && !slices.Contains(pa.AcceptedCurrencies, cp.Currency) {
			return newErr(ErrInvalid, "this bank account does not accept %s", cp.Currency)
		}
		// Only its bank account can take the payment, so no checkout can.
		cp.AllowedConnectors = append([]string{pa.Connector}, in.Online...)
		ttl := bankPaymentTTL
		if in.Then != nil {
			ttl = invoicedPaymentTTL
		}
		if p, err = s.createPaymentTx(ctx, tx, cp, newClientSecret(), ttl); err != nil {
			return err
		}
		a := store.Attempt{ID: ids.New("att"), OrgID: p.OrgID, Mode: p.Mode, PaymentID: p.ID,
			ProviderAccountID: pa.ID, ProviderRef: ids.ProviderRef(), Status: string(state.AttemptCreated), FinishBy: p.ExpiresAt,
			CreatedAt: p.CreatedAt, UpdatedAt: p.CreatedAt}
		if err := store.InsertAttempt(ctx, tx, a); err != nil {
			return err
		}
		if in.Then != nil {
			if err := in.Then(ctx, tx, p, a); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: in.Actor, Action: "payment.bank_create", Target: p.ID, After: ViewPayment(p)})
	})
	return p, err
}

// BankReceipt is money that reached the bank account.
type BankReceipt struct {
	Scope      Scope
	Actor      audit.Actor
	PaymentID  string
	Amount     int64
	UTR        string
	ReceivedOn string // YYYY-MM-DD, IST
}

// bankReceipt marks a Snapshot as recorded by an operator.
type bankReceipt struct {
	actor      audit.Actor
	receivedOn string
	at         time.Time // when the money counts as paid
}

// receivedAt is when money that arrived on day counts as paid: now if that is
// today, else noon of that day (IST), as a bank statement gives no time.
func receivedAt(day, now time.Time) time.Time {
	if noon := day.Add(12 * time.Hour); now.Sub(day) >= 24*time.Hour {
		return noon.UTC()
	}
	return now
}

// MarkBankReceived records the transfer that pays a bank payment. It settles
// like any provider's capture, so the ledger, events and invoice follow. An
// amount other than the payment's is refused and records nothing: it is a slip,
// or money for a payment of that amount, which can then still take the UTR. The
// same receipt again changes nothing.
func (s *Service) MarkBankReceived(ctx context.Context, in BankReceipt) (ApplyResult, error) {
	utr, err := normalizeUTR(in.UTR)
	if err != nil {
		return ApplyResult{}, err
	}
	day, err := time.ParseInLocation("2006-01-02", in.ReceivedOn, tax.IST)
	if err != nil {
		return ApplyResult{}, newErr(ErrInvalid, "the date received must be a date like 2026-04-01")
	}
	if day.After(s.nowUTC()) {
		return ApplyResult{}, newErr(ErrInvalid, "the date received is in the future")
	}
	if in.Amount <= 0 || in.Amount > maxAmount {
		return ApplyResult{}, newErr(ErrInvalid, "the amount received must be positive")
	}
	p, a, err := s.bankAttempt(ctx, in.Scope, in.PaymentID)
	if err != nil {
		return ApplyResult{}, err
	}
	if a.Status == string(state.AttemptCaptured) {
		return sameReceipt(ApplyResult{Payment: p, Attempt: a}, in, utr)
	}
	if p.Status == string(state.PaymentCanceled) {
		return ApplyResult{}, newErr(ErrInvalidState, "the payment was canceled: create a new one for this money")
	}
	if in.Amount != p.Amount {
		return ApplyResult{}, newErr(ErrInvalid, "the payment is for %s, not %s: check the amount, and if the buyer sent another one, cancel this payment and create one for what arrived",
			amountText(p.Amount, p.Currency), amountText(in.Amount, p.Currency))
	}
	// Checked before anything is written; the unique index closes the race. The
	// try history cannot tell: it is written before the money is settled.
	var used bool
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		used, err = store.ProviderPaymentSettled(ctx, q, a.ProviderAccountID, utr)
		return
	}); err != nil {
		return ApplyResult{}, err
	}
	if used {
		return s.settledReceipt(ctx, a.ID, in, utr)
	}
	res, err := s.ApplyAttemptSnapshot(ctx, a.ID, Snapshot{Status: state.AttemptCaptured, Amount: in.Amount, Currency: p.Currency,
		Method: "bank_transfer", ProviderPaymentID: utr, receipt: &bankReceipt{actor: in.Actor, receivedOn: in.ReceivedOn, at: receivedAt(day, s.nowUTC())}})
	if err != nil {
		return ApplyResult{}, err
	}
	return sameReceipt(res, in, utr)
}

func amountText(minor int64, currency string) string {
	s, err := money.FormatDecimal(minor, currency)
	if err != nil {
		return currency
	}
	return s + " " + currency
}

// settledReceipt answers a receipt whose UTR is already recorded: the attempt
// it settled, or ErrConflict when that is another payment's.
func (s *Service) settledReceipt(ctx context.Context, attemptID string, in BankReceipt, utr string) (ApplyResult, error) {
	res, err := s.unchanged(ctx, attemptID)
	if err != nil {
		return ApplyResult{}, err
	}
	return sameReceipt(res, in, utr)
}

// sameReceipt checks that the attempt is settled by this very receipt.
func sameReceipt(res ApplyResult, in BankReceipt, utr string) (ApplyResult, error) {
	switch {
	case res.Attempt.Status != string(state.AttemptCaptured):
		return ApplyResult{}, newErr(ErrConflict, "UTR %s is already recorded on another payment", utr)
	case res.Attempt.ProviderPaymentID != utr:
		return ApplyResult{}, newErr(ErrInvalidState, "the payment was already received with UTR %s", res.Attempt.ProviderPaymentID)
	case res.Attempt.AmountReceived != in.Amount || res.Attempt.ReceivedOn != in.ReceivedOn:
		return ApplyResult{}, newErr(ErrInvalidState, "the payment was already received: %s on %s",
			amountText(res.Attempt.AmountReceived, res.Attempt.CurrencyReceived), res.Attempt.ReceivedOn)
	}
	return res, nil
}

// BankRefund is money the operator sent back to the buyer.
type BankRefund struct {
	Scope     Scope
	Actor     audit.Actor
	PaymentID string
	Amount    int64
	UTR       string // of the transfer that sent the money back
	Reason    string
}

// RecordBankRefund books a refund the operator sent by bank transfer, and its
// credit note. The same refund again changes nothing.
func (s *Service) RecordBankRefund(ctx context.Context, in BankRefund) (ImportedRefund, error) {
	utr, err := normalizeUTR(in.UTR)
	if err != nil {
		return ImportedRefund{}, err
	}
	if len(in.Reason) > 500 {
		return ImportedRefund{}, newErr(ErrInvalid, "reason too long (max 500)")
	}
	_, a, err := s.bankAttempt(ctx, in.Scope, in.PaymentID)
	if err != nil {
		return ImportedRefund{}, err
	}
	res, err := s.ImportProviderRefund(ctx, a.ID, ProviderRefund{ProviderRefundID: utr, Status: state.RefundSucceeded, Amount: in.Amount,
		Currency: a.CurrencyReceived, recorded: &recordedRefund{actor: in.Actor, reason: strings.TrimSpace(in.Reason)}})
	if err != nil {
		return ImportedRefund{}, err
	}
	if res.Refund.Amount != in.Amount {
		return ImportedRefund{}, newErr(ErrConflict, "a refund with UTR %s is already recorded for another amount", utr)
	}
	return res, nil
}

// bankAttempt loads a bank payment of the scope and its one attempt.
func (s *Service) bankAttempt(ctx context.Context, sc Scope, paymentID string) (store.Payment, store.Attempt, error) {
	p, err := s.GetPayment(ctx, sc, paymentID)
	if err != nil {
		return p, store.Attempt{}, err
	}
	var a store.Attempt
	err = s.db.Read(ctx, func(q store.Querier) error {
		attempts, err := store.ListAttempts(ctx, q, p.ID)
		if err != nil {
			return err
		}
		for _, x := range attempts {
			pa, err := store.GetProviderAccount(ctx, q, x.ProviderAccountID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if isManual(pa.Connector) {
				a = x
				return nil
			}
		}
		return newErr(ErrInvalid, "the payment is not a bank transfer")
	})
	return p, a, err
}

func isManual(name string) bool {
	_, info, ok := connector.Lookup(name)
	return ok && info.Manual
}

var utrRE = regexp.MustCompile(`^[A-Z0-9/-]{1,64}$`)

// normalizeUTR makes one form of a bank reference however it was typed.
func normalizeUTR(raw string) (string, error) {
	utr := strings.ToUpper(strings.Join(strings.Fields(raw), ""))
	if !utrRE.MatchString(utr) {
		return "", newErr(ErrInvalid, "the UTR must be 1-64 letters, digits, / or -")
	}
	return utr, nil
}
