package checkout_test

import (
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/pkg/connector"
)

// A connector whose lookup takes the money of an approved checkout has to know
// that the payment takes no more: closing the checkout is a job that may not have
// run yet.
func TestALookupSaysThatThePaymentIsClosed(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p := e.payment2()
		st, err := e.flow.StartCheckout(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		var closed []bool
		e.fake.FetchFn = func(ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
			closed = append(closed, ref.Closed)
			return connector.PaymentSnapshot{ProviderRef: st.Attempt.ProviderRef, Status: connector.PaymentRequiresAction, Amount: 50000, Currency: "INR"}, nil
		}
		look := func() {
			t.Helper()
			if _, err := e.flow.SyncAttempt(ctx, st.Attempt.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := e.flow.SyncAttemptLatest(ctx, st.Attempt.ID); err != nil {
				t.Fatal(err)
			}
		}
		look()
		if _, err := e.core.CancelPayment(ctx, e.scope, audit.System, p.ID); err != nil {
			t.Fatal(err)
		}
		look()
		if len(closed) != 4 || closed[0] || closed[1] || !closed[2] || !closed[3] {
			t.Errorf("closed was %v", closed)
		}
	})
}

// A declined payment of an order, then a paid one of the same order: the second
// is booked although the attempt had failed with the first.
func TestAPaymentAfterADeclineOnTheSameOrderIsBooked(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p := e.payment2()
		st, err := e.flow.StartCheckout(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		snap := connector.PaymentSnapshot{ProviderRef: st.Attempt.ProviderRef, ProviderPaymentID: "cap_declined", Status: connector.PaymentFailed, Amount: 50000, Currency: "INR"}
		e.fake.FetchFn = func(connector.PaymentRef) (connector.PaymentSnapshot, error) { return snap, nil }
		if _, err := e.flow.SyncAttempt(ctx, st.Attempt.ID); err != nil {
			t.Fatal(err)
		}
		snap.ProviderPaymentID, snap.Status = "cap_paid", connector.PaymentSucceeded
		if _, err := e.flow.SyncAttempt(ctx, st.Attempt.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.get(p.ID); got.Status != "succeeded" || e.attempts(p.ID)[0].ProviderPaymentID != "cap_paid" {
			t.Errorf("payment %s, attempt %+v", got.Status, e.attempts(p.ID)[0])
		}
	})
}
