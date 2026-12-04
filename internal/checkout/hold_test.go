package checkout_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/checkout"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

func eachHold(t *testing.T, fn func(t *testing.T, e *env)) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnvWith(t, db, fakeconn.RegisterHold("hold"), true)
		// Paymux decides held payments only on accounts set to hold them all.
		if err := db.Write(context.Background(), func(tx store.Tx) error {
			for _, id := range []string{e.pa1, e.pa2} {
				if err := store.SetProviderAccountHold(context.Background(), tx, id, true, time.Now()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		fn(t, e)
	})
}

func authorized(payID string, captureBy time.Time) connector.PaymentSnapshot {
	return connector.PaymentSnapshot{Status: connector.PaymentAuthorized, RawStatus: "authorized", Amount: 50000, Currency: "INR",
		ProviderPaymentID: payID, Method: "card", CaptureBy: captureBy.UnixMilli()}
}

// authorizedPayment starts a checkout and has the provider report it authorized.
func (e *env) authorizedPayment(payID string, captureBy time.Time) (store.Payment, checkout.Started) {
	e.t.Helper()
	p, st := startedAttempt(e.t, e)
	e.setPayment(st.Attempt.ProviderRef, authorized(payID, captureBy))
	return p, st
}

func (e *env) sync(st checkout.Started) error {
	_, err := e.flow.SyncAttempt(ctx, st.Attempt.ID)
	return err
}

func (e *env) holdCalls() (capture, void int) {
	e.fake.Holds(func(h *fakeconn.HoldState) { capture, void = len(h.CaptureCalls), len(h.VoidCalls) })
	return
}

func (e *env) alertKinds() []string {
	var out []string
	for _, a := range e.alerts.all() {
		out = append(out, a.Kind)
	}
	return out
}

func TestHoldCleanPaymentIsCapturedByPaymux(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.authorizedPayment("pay_1", e.clk.Now().Add(48*time.Hour))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 1 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 1/0", c, v)
		}
		got := e.get(p.ID)
		if got.Status != "succeeded" || got.AmountReceived != 50000 {
			t.Fatalf("payment %+v", got)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "captured" || a.AmountReceived != 50000 {
			t.Fatalf("attempt %+v", a)
		}
		// The provider now reports it captured: nothing is captured twice.
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, _ := e.holdCalls(); c != 1 {
			t.Fatalf("captured again: %d calls", c)
		}
	})
}

func TestHoldCaptureFailureIsRetried(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.authorizedPayment("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureErr = errors.New("provider down") })
		if err := e.sync(st); err == nil {
			t.Fatal("a failed capture must fail the sync, so the poller retries it")
		}
		if got := e.get(p.ID); got.Status != "processing" {
			t.Fatalf("payment %s, want processing until the capture works", got.Status)
		}
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureErr = nil })
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if got := e.get(p.ID); got.Status != "succeeded" {
			t.Fatalf("payment %s after the retry", got.Status)
		}
	})
}

func TestHoldRefusedCaptureGoesToReview(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.authorizedPayment("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) {
			h.CaptureErr = fmt.Errorf("%w: capturing is not supported for this payment method", connector.ErrRejected)
		})
		if err := e.sync(st); err != nil {
			t.Fatalf("a refused capture is settled into review, not retried: %v", err)
		}
		got := e.get(p.ID)
		if !core.Held(got) || !got.HasFlag(core.FlagCaptureRefused) {
			t.Fatalf("payment %s %v, want held with %s", got.Status, got.Flags, core.FlagCaptureRefused)
		}
		if !slices.Contains(e.emitted(), "payment.needs_review") {
			t.Errorf("events %v: the app must hear the payment is in review", e.emitted())
		}
		if !slices.Contains(e.alertKinds(), "payment.needs_review") {
			t.Errorf("alerts %v", e.alertKinds())
		}
		// Later snapshots leave it to the operator: no capture storm.
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, _ := e.holdCalls(); c != 1 {
			t.Fatalf("capture calls %d, want 1", c)
		}
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureErr = nil })
		if got, err := e.core.ApproveReview(ctx, audit.System, p.ID); err != nil || got.Status != "succeeded" {
			t.Fatalf("approve: %v %+v", err, got)
		}
	})
}

// An authorized payment with no capture deadline is no hold (a Whop crypto
// payment waiting for its coins): Paymux leaves it to the provider.
func TestHoldAuthorizedWithoutDeadlineIsNotCaptured(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := startedAttempt(e.t, e)
		snap := authorized("pay_1", time.Time{})
		snap.CaptureBy = 0
		e.setPayment(st.Attempt.ProviderRef, snap)
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 0/0", c, v)
		}
		if got := e.get(p.ID); got.Status != "processing" || core.Held(got) {
			t.Fatalf("payment %s %v", got.Status, got.Flags)
		}
	})
}

// flaggedHold has a blocked customer's payment authorized: Paymux holds it.
func (e *env) flaggedHold(payID string, captureBy time.Time) (store.Payment, checkout.Started) {
	e.t.Helper()
	p, st := startedAttempt(e.t, e)
	if _, err := e.core.SetCustomerBlocked(ctx, audit.System, p.CustomerID, true); err != nil {
		e.t.Fatal(err)
	}
	e.setPayment(st.Attempt.ProviderRef, authorized(payID, captureBy))
	if err := e.sync(st); err != nil {
		e.t.Fatal(err)
	}
	// Unblocked again, so the next payment of the customer can start a checkout.
	if _, err := e.core.SetCustomerBlocked(ctx, audit.System, p.CustomerID, false); err != nil {
		e.t.Fatal(err)
	}
	return p, st
}

func TestHoldFlaggedPaymentWaitsForAnOperator(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		by := e.clk.Now().Add(48 * time.Hour)
		p, st := e.flaggedHold("pay_1", by)
		got := e.get(p.ID)
		if got.Status != "needs_review" || !got.HasFlag(core.FlagCustomerBlocked) || !got.HasFlag(core.FlagHeld) || got.CaptureBy != by.UnixMilli() {
			t.Fatalf("payment %+v", got)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "authorized" {
			t.Fatalf("attempt %s, want authorized: the money is not captured", a.Status)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want none", c, v)
		}
		if !slices.Contains(e.alertKinds(), "payment.needs_review") || !slices.Contains(e.emitted(), "payment.needs_review") {
			t.Errorf("alerts %v events %v", e.alertKinds(), e.emitted())
		}
		// Polling the held payment again changes nothing.
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if again := e.get(p.ID); again.Version != got.Version {
			t.Errorf("version %d -> %d on a repeated snapshot", got.Version, again.Version)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d after a repeat", c, v)
		}
	})
}

func TestHoldApproveCaptures(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		got, err := e.core.ApproveReview(ctx, audit.System, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" || got.AmountReceived != p.Amount {
			t.Fatalf("payment %s received %d", got.Status, got.AmountReceived)
		}
		if c, v := e.holdCalls(); c != 1 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 1/0", c, v)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "captured" {
			t.Fatalf("attempt %s", a.Status)
		}
		if !slices.Contains(e.emitted(), "payment.succeeded") {
			t.Errorf("events %v", e.emitted())
		}
	})
}

// A provider may capture a cent more than the price after converting the
// buyer's currency (Whop's total of 50.41 on a 50.40 plan): the buyer paid in
// full, so approving succeeds and books what was received.
func TestHoldApproveAcceptsACaptureAboveTheAmount(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		over := authorized("pay_1", e.clk.Now().Add(48*time.Hour))
		over.Amount = p.Amount + 1
		e.setPayment(st.Attempt.ProviderRef, over)
		got, err := e.core.ApproveReview(ctx, audit.System, p.ID)
		if err != nil || got.Status != "succeeded" {
			t.Fatalf("approve: %v %+v", err, got)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "captured" || a.AmountReceived != p.Amount+1 {
			t.Fatalf("attempt %s received %d", a.Status, a.AmountReceived)
		}
		if got.AmountReceived != p.Amount+1 || e.get(p.ID).AmountReceived != p.Amount+1 {
			t.Fatalf("payment received %d, want %d", e.get(p.ID).AmountReceived, p.Amount+1)
		}
	})
}

// A capture below the amount is not a full payment: approving is refused and
// the payment stays in review for a refund.
func TestHoldApproveRefusesACaptureBelowTheAmount(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		under := authorized("pay_1", e.clk.Now().Add(48*time.Hour))
		under.Amount = p.Amount - 1
		e.setPayment(st.Attempt.ProviderRef, under)
		if _, err := e.core.ApproveReview(ctx, audit.System, p.ID); !errors.Is(err, core.ErrInvalidState) {
			t.Fatalf("approve: %v, want ErrInvalidState", err)
		}
		if got := e.get(p.ID); got.Status != "needs_review" {
			t.Fatalf("payment %s", got.Status)
		}
	})
}

func TestHoldApproveCaptureFailureLeavesItHeld(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureErr = errors.New("provider down") })
		if _, err := e.core.ApproveReview(ctx, audit.System, p.ID); err == nil {
			t.Fatal("approve must fail when the capture does")
		}
		if got := e.get(p.ID); !core.Held(got) {
			t.Fatalf("payment %s %v, want still held", got.Status, got.Flags)
		}
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureErr = nil })
		if got, err := e.core.ApproveReview(ctx, audit.System, p.ID); err != nil || got.Status != "succeeded" {
			t.Fatalf("retry: %v %+v", err, got)
		}
	})
}

func TestHoldRejectVoids(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		got, err := e.core.RejectReview(ctx, audit.System, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "canceled" || !got.HasFlag(core.FlagRejected) {
			t.Fatalf("payment %+v", got)
		}
		if c, v := e.holdCalls(); c != 0 || v != 1 {
			t.Fatalf("capture/void calls %d/%d, want 0/1", c, v)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "failed" {
			t.Fatalf("attempt %s", a.Status)
		}
		if !slices.Contains(e.emitted(), "payment.canceled") {
			t.Errorf("events %v", e.emitted())
		}
		// A released hold is not a declined card.
		var declined map[string]int
		_ = e.db.Read(ctx, func(q store.Querier) (err error) { declined, err = store.DeclinedCards(ctx, q, p.ID); return })
		if len(declined) != 0 {
			t.Errorf("declined cards %v after a void", declined)
		}
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if again := e.get(p.ID); again.Status != "canceled" || again.HasFlag(core.FlagCardTesting) {
			t.Errorf("payment after sync %+v", again)
		}
		// Only a held payment can be rejected.
		if _, err := e.core.RejectReview(ctx, audit.System, p.ID); !errors.Is(err, core.ErrInvalidState) {
			t.Errorf("second reject: %v", err)
		}
	})
}

func TestHoldVoidConfirmedLaterSettlesWhenCanceled(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) { h.VoidStays = true })
		if _, err := e.core.RejectReview(ctx, audit.System, p.ID); err != nil {
			t.Fatal(err)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "authorized" {
			t.Fatalf("attempt %s, want authorized until the provider says canceled", a.Status)
		}
		// Still authorized at the provider: the poll asks it to void again.
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if _, v := e.holdCalls(); v != 2 {
			t.Fatalf("void calls %d, want 2", v)
		}
		e.setPayment(st.Attempt.ProviderRef, connector.PaymentSnapshot{Status: connector.PaymentCanceled, RawStatus: "canceled",
			ProviderPaymentID: "pay_1", Method: "card"})
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "failed" {
			t.Fatalf("attempt %s, want failed", a.Status)
		}
		if got := e.get(p.ID); got.Status != "canceled" {
			t.Fatalf("payment %s", got.Status)
		}
		if _, v := e.holdCalls(); v != 2 {
			t.Fatalf("void calls %d after it settled, want 2", v)
		}
	})
}

func TestHoldDeadlineAppliesTheDefaultAction(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		near, _ := e.flaggedHold("pay_near", e.clk.Now().Add(2*time.Hour))
		far, _ := e.flaggedHold("pay_far", e.clk.Now().Add(10*time.Hour))
		if err := e.core.HoldDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		if got := e.get(near.ID); got.Status != "canceled" || !got.HasFlag(core.FlagRejected) {
			t.Fatalf("near payment %+v, want voided", got)
		}
		if got := e.get(far.ID); !core.Held(got) {
			t.Fatalf("far payment %+v, want untouched", got)
		}
		if !slices.Contains(e.alertKinds(), "payment.hold_deadline") {
			t.Errorf("alerts %v", e.alertKinds())
		}
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "hold_deadline_action", json.RawMessage(`"capture"`)); err != nil {
			t.Fatal(err)
		}
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "hold_deadline_hours", json.RawMessage(`12`)); err != nil {
			t.Fatal(err)
		}
		if err := e.core.HoldDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
		if got := e.get(far.ID); got.Status != "succeeded" {
			t.Fatalf("far payment %+v, want captured by the deadline action", got)
		}
		if c, v := e.holdCalls(); c != 1 || v != 1 {
			t.Fatalf("capture/void calls %d/%d, want 1/1", c, v)
		}
	})
}

func TestHoldDriftRaisesAnAlertOnce(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		drift := func() int {
			n := 0
			for _, k := range e.alertKinds() {
				if k == "provider.hold_drift" {
					n++
				}
			}
			return n
		}
		// Start from the default: Paymux wants no holding on either account.
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			for _, id := range []string{e.pa1, e.pa2} {
				if err := store.SetProviderAccountHold(ctx, tx, id, false, time.Now()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Paymux wants no holding and the provider holds: drift.
		e.fake.Holds(func(h *fakeconn.HoldState) { h.Hold = connector.HoldState{On: true, Detail: "rule_9"} })
		for range 2 {
			if err := e.flow.CheckHoldDrift(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if drift() != 2 { // both accounts of the fake provider differ, once each
			t.Fatalf("drift alerts %d, want 1 per account for a standing difference", drift())
		}
		// Turning it on through Paymux records the wish: no difference now.
		st, err := e.flow.SetAccountHold(ctx, audit.System, e.pa1, true)
		if err != nil || !st.On {
			t.Fatalf("SetAccountHold: %+v %v", st, err)
		}
		if err := e.flow.CheckHoldDrift(ctx); err != nil {
			t.Fatal(err)
		}
		// Others on the provider account list still differ (pa2 wants none).
		before := drift()
		// Someone turns it off at the provider: pa1 now differs.
		e.fake.Holds(func(h *fakeconn.HoldState) { h.Hold = connector.HoldState{On: false} })
		if err := e.flow.CheckHoldDrift(ctx); err != nil {
			t.Fatal(err)
		}
		if drift() != before+1 {
			t.Fatalf("no drift alert after the provider turned holding off (%d)", drift())
		}
		var wanted bool
		_ = e.db.Read(ctx, func(q store.Querier) error {
			pa, err := store.GetProviderAccount(ctx, q, e.pa1)
			wanted = pa.HoldAll
			return err
		})
		if !wanted {
			t.Error("hold_all not recorded")
		}
	})
}

// An account not set to hold every payment leaves a payment the provider held
// on its own rules (a merchant's review rule at Whop) to the merchant there.
func TestHoldOnlyDecidedWhenTheAccountHoldsAll(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			for _, id := range []string{e.pa1, e.pa2} {
				if err := store.SetProviderAccountHold(ctx, tx, id, false, time.Now()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, st := e.authorizedPayment("pay_own_rule", e.clk.Now().Add(48*time.Hour))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want none", c, v)
		}
	})
}

// A caller holding a stale version asks the provider for nothing.
func TestHoldApproveAndRejectRefuseAStaleVersion(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		held := e.get(p.ID)
		if _, err := e.core.ApproveReviewGuarded(ctx, audit.System, p.ID, core.ReviewGuard{Version: held.Version - 1}); !errors.Is(err, core.ErrVersionChanged) {
			t.Fatalf("approve: %v", err)
		}
		if _, err := e.core.RejectReviewGuarded(ctx, audit.System, p.ID, core.ReviewGuard{Version: held.Version + 1}); !errors.Is(err, core.ErrVersionChanged) {
			t.Fatalf("reject: %v", err)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want none", c, v)
		}
		got, err := e.core.ApproveReviewGuarded(ctx, audit.System, p.ID, core.ReviewGuard{Version: held.Version})
		if err != nil || got.Status != "succeeded" {
			t.Fatalf("approve at the read version: %v %+v", err, got)
		}
		if c, _ := e.holdCalls(); c != 1 {
			t.Fatalf("capture calls %d, want 1", c)
		}
	})
}

// An agent's approval of a held payment whose customer is blocked, or that
// is tagged fraud, captures nothing.
func TestHoldHumanOnlyApprovalRefusesAFlaggedHoldBeforeCapturing(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		if _, err := e.core.SetFraud(ctx, audit.System, p.ID, true); err != nil {
			t.Fatal(err)
		}
		held := e.get(p.ID)
		if _, err := e.core.ApproveReviewGuarded(ctx, audit.System, p.ID, core.ReviewGuard{Version: held.Version, HumanOnly: true}); !errors.Is(err, core.ErrNeedsHuman) {
			t.Fatalf("approve: %v", err)
		}
		if c, _ := e.holdCalls(); c != 0 {
			t.Fatalf("capture calls %d, want 0", c)
		}
	})
}

// failedTry is a decline of try payID.
func failedTry(payID string) connector.PaymentSnapshot {
	return connector.PaymentSnapshot{Status: connector.PaymentFailed, RawStatus: "failed", Amount: 50000, Currency: "INR",
		ProviderPaymentID: payID, Method: "card", ErrorCode: "card_declined", ErrorMessage: "declined"}
}

// A provider keeps its checkout open after a decline: another card authorized
// there, before the payment expires, is held and captured like any other.
func TestHoldAuthorizationAfterADeclineIsCaptured(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := startedAttempt(t, e)
		e.setPayment(st.Attempt.ProviderRef, failedTry("pay_declined"))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if got := e.get(p.ID); got.Status != "failed" {
			t.Fatalf("after the decline: %+v", got)
		}
		e.setPayment(st.Attempt.ProviderRef, authorized("pay_retry", e.clk.Now().Add(48*time.Hour)))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 1 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 1/0", c, v)
		}
		got := e.get(p.ID)
		if got.Status != "succeeded" || got.AmountReceived != 50000 {
			t.Fatalf("payment %+v", got)
		}
		if a := e.attempts(p.ID)[0]; a.Status != "captured" || a.ProviderPaymentID != "pay_retry" || a.FailureMessage != "" {
			t.Fatalf("attempt %+v", a)
		}
	})
}

// Authorized after the payment expired: held for a person, not captured.
func TestHoldAuthorizationAfterExpiryWaitsForAnOperator(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := startedAttempt(t, e)
		e.setPayment(st.Attempt.ProviderRef, failedTry("pay_declined"))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		e.clk.Add(48 * time.Hour)
		e.setPayment(st.Attempt.ProviderRef, authorized("pay_retry", e.clk.Now().Add(48*time.Hour)))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 0/0", c, v)
		}
		got := e.get(p.ID)
		if got.Status != "needs_review" || !got.HasFlag(core.FlagHeld) || !got.HasFlag(core.FlagLateSuccess) {
			t.Fatalf("payment %+v", got)
		}
		// Nothing is charged yet, so the operator can approve it: the hold is
		// captured and the payment succeeds.
		if !core.Approvable(got) {
			t.Fatal("a held late success is not approvable")
		}
		approved, err := e.core.ApproveReview(ctx, audit.System, p.ID)
		if err != nil || approved.Status != "succeeded" || approved.AmountReceived != p.Amount {
			t.Fatalf("approve: %v %+v", err, approved)
		}
		if c, v := e.holdCalls(); c != 1 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 1/0", c, v)
		}
	})
}

// The try that failed, reported authorized late, does not reopen the attempt.
func TestHoldStaleAuthorizationOfTheFailedTryIsIgnored(t *testing.T) {
	eachHold(t, func(t *testing.T, e *env) {
		p, st := startedAttempt(t, e)
		e.setPayment(st.Attempt.ProviderRef, failedTry("pay_1"))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		e.setPayment(st.Attempt.ProviderRef, authorized("pay_1", e.clk.Now().Add(48*time.Hour)))
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if c, v := e.holdCalls(); c != 0 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 0/0", c, v)
		}
		if got := e.get(p.ID); got.Status != "failed" {
			t.Fatalf("payment %+v", got)
		}
	})
}

// A provider that captures asynchronously answers the capture still
// authorized: the approval waits for it to read paid and goes through.
func TestHoldApproveWaitsForAnAsynchronousCapture(t *testing.T) {
	defer checkout.SetCaptureConfirmWaits([]time.Duration{time.Millisecond, time.Millisecond})()
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureStale = true })
		got, err := e.core.ApproveReview(ctx, audit.System, p.ID)
		if err != nil || got.Status != "succeeded" || got.AmountReceived != p.Amount {
			t.Fatalf("approve: %v %+v", err, got)
		}
		if c, v := e.holdCalls(); c != 1 || v != 0 {
			t.Fatalf("capture/void calls %d/%d, want 1/0", c, v)
		}
	})
}

// A capture the provider confirms only after the approval stopped waiting
// keeps the approval: the payment waits with FlagApproveOnCapture, and the
// snapshot that confirms the capture (a webhook, a sync) finishes it, so the
// operator clicks Approve once.
func TestHoldApprovalFinishesWhenTheCaptureIsConfirmedLater(t *testing.T) {
	defer checkout.SetCaptureConfirmWaits([]time.Duration{time.Millisecond})()
	eachHold(t, func(t *testing.T, e *env) {
		by := e.clk.Now().Add(48 * time.Hour)
		p, st := e.flaggedHold("pay_1", by)
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureLater = true })
		user := audit.Actor{Type: audit.ActorUser, ID: "usr_1"}
		got, err := e.core.ApproveReview(ctx, user, p.ID)
		if err != nil || got.Status != "needs_review" || !core.ApprovalPending(got) {
			t.Fatalf("approve before the capture is confirmed: %v %+v", err, got)
		}
		// Approving again while the provider still confirms changes nothing.
		if got, err = e.core.ApproveReview(ctx, user, p.ID); err != nil || !core.ApprovalPending(got) {
			t.Fatalf("second approve: %v %+v", err, got)
		}
		paid := authorized("pay_1", by)
		paid.Status, paid.RawStatus = connector.PaymentSucceeded, "paid"
		e.setPayment(st.Attempt.ProviderRef, paid)
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		got = e.get(p.ID)
		if got.Status != "succeeded" || got.AmountReceived != p.Amount || core.ApprovalPending(got) || got.HasFlag(core.FlagApproveOnCapture) {
			t.Fatalf("after the capture is confirmed: %+v", got)
		}
		if n := e.emittedCount(p.ID, "payment.succeeded"); n != 1 {
			t.Fatalf("payment.succeeded events %d, want 1", n)
		}
		// A later look at the same paid payment approves nothing twice.
		if err := e.sync(st); err != nil {
			t.Fatal(err)
		}
		if n := e.emittedCount(p.ID, "payment.succeeded"); n != 1 {
			t.Fatalf("payment.succeeded events after a resync %d, want 1", n)
		}
		if n := e.count("SELECT COUNT(*) FROM audit_log WHERE target = ? AND action = ? AND actor_id = ?", p.ID, "payment.approve_requested", "usr_1"); n != 1 {
			t.Fatalf("approve_requested entries by the user %d, want 1", n)
		}
		if n := e.count("SELECT COUNT(*) FROM audit_log WHERE target = ? AND action = ?", p.ID, "payment.approve"); n != 1 {
			t.Fatalf("approve entries %d, want 1", n)
		}
	})
}

// A rejection while the approval waits for the capture wins: the payment is
// not approved when the provider's answer comes.
func TestHoldRejectWhileAnApprovalWaitsCancelsIt(t *testing.T) {
	defer checkout.SetCaptureConfirmWaits([]time.Duration{time.Millisecond})()
	eachHold(t, func(t *testing.T, e *env) {
		p, _ := e.flaggedHold("pay_1", e.clk.Now().Add(48*time.Hour))
		e.fake.Holds(func(h *fakeconn.HoldState) { h.CaptureLater = true })
		if _, err := e.core.ApproveReview(ctx, audit.System, p.ID); err != nil {
			t.Fatal(err)
		}
		got, err := e.core.RejectReview(ctx, audit.System, p.ID)
		if err != nil || got.Status != "canceled" || core.ApprovalPending(got) {
			t.Fatalf("reject: %v %+v", err, got)
		}
	})
}

func (e *env) emittedCount(objectID, typ string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev.ObjectID == objectID && ev.Type == typ {
			n++
		}
	}
	return n
}
