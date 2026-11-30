package core_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// decline is a declined try of card last4. Each try is its own provider
// payment, as at a real provider: try only labels it in the test.
var declines int

func decline(try int, last4 string) core.Snapshot {
	declines++
	return core.Snapshot{Status: state.AttemptFailed, FailureCode: "card_declined", FailureMessage: "declined",
		ProviderPaymentID: fmt.Sprintf("pp_d%d_%d", declines, try), Method: "card",
		MethodDetails: connector.PaymentMethodDetails{Card: &connector.CardDetails{Last4: last4, Network: "visa"}}}
}

// paidWith is a capture of amount by card last4, with a risk score.
// Each capture is its own provider payment: one cannot settle two attempts.
var captures int

func paidWith(amount int64, last4 string, score int) core.Snapshot {
	captures++
	return core.Snapshot{Status: state.AttemptCaptured, Amount: amount, Currency: "INR", Method: "card", ProviderPaymentID: fmt.Sprintf("pp_paid%d", captures),
		MethodDetails: connector.PaymentMethodDetails{Card: &connector.CardDetails{Last4: last4, Network: "visa"}},
		Risk:          connector.PaymentRisk{Score: &score}}
}

func (e *env) customerPayment(amount int64, ref string) store.Payment {
	e.t.Helper()
	res, err := e.svc.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: amount, Currency: "INR", OrderRef: "ord-1",
		Customer: &core.CustomerInput{ExternalRef: ref, Email: ref + "@example.com"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return res.Payment
}

func (e *env) alertKinds() []string {
	e.alerts.mu.Lock()
	defer e.alerts.mu.Unlock()
	var out []string
	for _, a := range e.alerts.alerts {
		out = append(out, a.Kind)
	}
	return out
}

func TestSuccessAfterDeclinedCardsGoesToReview(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		// Two other cards declined: under review_after_declined_cards (3).
		p := e.payment(500)
		a := e.attempt(p.ID)
		e.apply(a.ID, decline(1, "1111"))
		e.apply(a.ID, decline(2, "2222"))
		if r := e.apply(a.ID, paidWith(500, "3333", 20)); r.Payment.Status != "succeeded" || r.Payment.HasFlag("late_success") {
			t.Fatalf("two declined cards: %s %v (a success inside the window is not late)", r.Payment.Status, r.Payment.Flags)
		}

		// The paying card declined before counts once: still two other cards.
		p = e.payment(500)
		a = e.attempt(p.ID)
		e.apply(a.ID, decline(1, "1111"))
		e.apply(a.ID, decline(2, "2222"))
		e.apply(a.ID, decline(3, "3333"))
		if r := e.apply(a.ID, paidWith(500, "3333", 20)); r.Payment.Status != "succeeded" {
			t.Fatalf("paying card declined first: %s", r.Payment.Status)
		}

		// Three other cards: review, with the money recorded and no payment.succeeded.
		p = e.payment(500)
		a = e.attempt(p.ID)
		for i, card := range []string{"1111", "2222", "3333"} {
			e.apply(a.ID, decline(i+1, card))
		}
		r := e.apply(a.ID, paidWith(500, "4444", 33))
		if r.Payment.Status != "needs_review" || !r.Payment.HasFlag(core.FlagDeclinedCards) || r.Payment.AmountReceived != 500 {
			t.Fatalf("three declined cards: %+v", r.Payment)
		}
		if ev := e.lastEvent(); ev.Type != "payment.needs_review" {
			t.Fatalf("last event %s", ev.Type)
		}
		if !slices.Contains(e.alertKinds(), "payment.needs_review") {
			t.Errorf("alerts %v", e.alertKinds())
		}

		// An operator approves it: succeeded, with payment.succeeded.
		got, err := e.svc.ApproveReview(ctx, audit.System, p.ID)
		if err != nil || got.Status != "succeeded" {
			t.Fatalf("approve: %s %v", got.Status, err)
		}
		if ev := e.lastEvent(); ev.Type != "payment.succeeded" {
			t.Fatalf("after approve: last event %s", ev.Type)
		}
		if _, err := e.svc.ApproveReview(ctx, audit.System, p.ID); !errors.Is(err, core.ErrInvalidState) {
			t.Fatalf("approved twice: %v", err)
		}
	})
}

func TestApproveRefusesOtherReviews(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p := e.payment(500)
		r := e.apply(e.attempt(p.ID).ID, core.Snapshot{Status: state.AttemptCaptured, Amount: 499, Currency: "INR"})
		if r.Payment.Status != "needs_review" {
			t.Fatalf("setup: %s", r.Payment.Status)
		}
		if _, err := e.svc.ApproveReview(ctx, audit.System, p.ID); !errors.Is(err, core.ErrInvalidState) {
			t.Fatalf("an amount mismatch was approved: %v", err)
		}
	})
}

func TestDeclinedCardsStopThePayment(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p := e.payment(500)
		a := e.attempt(p.ID)
		for i, card := range []string{"1111", "2222", "3333", "4444"} {
			e.apply(a.ID, decline(i+1, card))
		}
		if got := e.get(p.ID); got.HasFlag(core.FlagCardTesting) {
			t.Fatalf("flagged at four cards: %v", got.Flags)
		}
		e.apply(a.ID, decline(5, "1111")) // a card already counted
		if got := e.get(p.ID); got.HasFlag(core.FlagCardTesting) {
			t.Fatalf("a repeated card counted twice: %v", got.Flags)
		}
		e.apply(a.ID, decline(6, "5555"))
		if got := e.get(p.ID); !got.HasFlag(core.FlagCardTesting) {
			t.Fatalf("not flagged at five cards: %v", got.Flags)
		}
		if !slices.Contains(e.alertKinds(), "payment.card_testing") {
			t.Errorf("alerts %v", e.alertKinds())
		}
		if _, err := e.svc.CreateAttempt(ctx, p.ID, e.pa); !errors.Is(err, core.ErrBlocked) || core.BlockedReason(err) != "too_many_declines" {
			t.Fatalf("a stopped payment took a new attempt: %v", err)
		}
		// The provider's checkout may still be open: a success there goes to review.
		r := e.apply(a.ID, paidWith(500, "6666", 20))
		if r.Payment.Status != "needs_review" || !r.Payment.HasFlag(core.FlagCardTesting) {
			t.Fatalf("success after the stop: %+v", r.Payment)
		}
	})
}

func TestCustomerBlockedAfterDeclinedCards(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "customer_decline_limit", json.RawMessage(`6`)); err != nil {
			t.Fatal(err)
		}
		first := e.customerPayment(500, "u-1")
		a := e.attempt(first.ID)
		for i, card := range []string{"1111", "2222", "3333"} {
			e.apply(a.ID, decline(i+1, card))
		}
		second := e.customerPayment(500, "u-1")
		b := e.attempt(second.ID)
		e.apply(b.ID, decline(4, "1111")) // the same card again
		e.apply(b.ID, decline(5, "4444"))
		e.apply(b.ID, decline(6, "5555"))
		if _, err := e.svc.CreateAttempt(ctx, e.customerPayment(500, "u-1").ID, e.pa); err != nil {
			t.Fatalf("blocked at five cards: %v", err)
		}
		e.apply(b.ID, decline(7, "6666"))
		if !slices.Contains(e.alertKinds(), "customer.blocked") {
			t.Fatalf("no block at six cards: %v", e.alertKinds())
		}
		third := e.customerPayment(500, "u-1")
		if _, err := e.svc.CreateAttempt(ctx, third.ID, e.pa); !errors.Is(err, core.ErrBlocked) || core.BlockedReason(err) != "too_many_declines" {
			t.Fatalf("a blocked customer started an attempt: %v", err)
		}
		// Crypto takes no card, so declined cards do not stop it.
		if _, err := e.svc.CreateAttempt(ctx, third.ID, e.cryptoAccount()); err != nil {
			t.Fatalf("a blocked customer could not pay by crypto: %v", err)
		}
		if _, err := e.svc.CreateAttempt(ctx, e.customerPayment(500, "u-2").ID, e.pa); err != nil {
			t.Fatalf("another customer was refused: %v", err)
		}

		// A success of theirs on an attempt already open goes to review.
		r := e.apply(b.ID, paidWith(500, "7777", 20))
		if r.Payment.Status != "needs_review" || !r.Payment.HasFlag(core.FlagCustomerBlocked) {
			t.Fatalf("blocked customer's success: %+v", r.Payment)
		}

		changed, err := e.svc.SetCustomerBlocked(ctx, audit.System, third.CustomerID, false)
		if err != nil || !changed {
			t.Fatalf("unblock: %v %v", changed, err)
		}
		if _, err := e.svc.CreateAttempt(ctx, third.ID, e.pa); err != nil {
			t.Fatalf("after unblock: %v", err)
		}
	})
}

func TestLaterTryKeepsThePayingTrysRisk(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p := e.payment(500)
		a := e.attempt(p.ID)
		high := 92
		d := decline(1, "1111")
		d.Risk = connector.PaymentRisk{Score: &high}
		e.apply(a.ID, d)
		e.apply(a.ID, paidWith(500, "2222", 33))
		later := decline(2, "3333")
		later.Risk = connector.PaymentRisk{Score: &high}
		r := e.apply(a.ID, later)
		var risk connector.PaymentRisk
		if err := json.Unmarshal([]byte(r.Attempt.RiskDetails), &risk); err != nil || risk.Score == nil || *risk.Score != 33 {
			t.Fatalf("attempt risk %s, want the paying try's score 33", r.Attempt.RiskDetails)
		}
	})
}

func init() {
	connector.Register("fakecrypto", func(json.RawMessage, connector.Deps) (connector.Connector, error) { return nil, nil },
		connector.Info{Methods: []string{"crypto"}})
}

// cryptoAccount adds a provider account whose connector takes only crypto.
func (e *env) cryptoAccount() string {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_crypto", OrgID: store.DefaultOrgID, Mode: e.scope.Mode,
			Connector: "fakecrypto", Name: "Crypto", Status: "active", CreatedAt: time.Now()})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return "pa_crypto"
}

// cardless is a declined try whose provider reported no card.
func cardless(try int) core.Snapshot {
	s := decline(try, "")
	s.MethodDetails = connector.PaymentMethodDetails{}
	return s
}

// A buyer retrying one card, with some tries reported without the card, is not
// blocked for many cards; a provider that never reports cards still counts
// each try.
func TestCardlessTriesAreTheReportedCardAgain(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "customer_decline_limit", json.RawMessage(`3`)); err != nil {
			t.Fatal(err)
		}
		a := e.attempt(e.customerPayment(500, "u-1").ID)
		e.apply(a.ID, decline(1, "8083"))
		for i := 2; i <= 6; i++ {
			e.apply(a.ID, cardless(i))
		}
		e.apply(a.ID, decline(7, "8083"))
		if slices.Contains(e.alertKinds(), "customer.blocked") {
			t.Fatalf("one card retried blocked the customer: %v", e.alertKinds())
		}
		e.apply(a.ID, decline(8, "2222"))
		e.apply(a.ID, decline(9, "3333"))
		if !slices.Contains(e.alertKinds(), "customer.blocked") {
			t.Fatalf("no block at three cards: %v", e.alertKinds())
		}

		b := e.attempt(e.customerPayment(500, "u-2").ID)
		for i := 1; i <= 3; i++ {
			e.apply(b.ID, cardless(i))
		}
		if _, err := e.svc.CreateAttempt(ctx, e.customerPayment(500, "u-2").ID, e.pa); !errors.Is(err, core.ErrBlocked) {
			t.Fatalf("three tries with no card reported did not block: %v", err)
		}
	})
}
