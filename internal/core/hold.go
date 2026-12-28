package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
)

// Flags of held payments. FlagHeld marks a needs_review payment whose money is
// only authorized at the provider, not captured: approving captures it,
// rejecting voids it. FlagRejected marks a held payment an operator (or the
// deadline) voided; the buyer was never charged.
const (
	FlagHeld     = "held"
	FlagRejected = "rejected"
	// FlagCaptureRefused marks a held payment that passed Paymux's checks but
	// whose provider refused Paymux's capture.
	FlagCaptureRefused = "capture_refused"
	// FlagApproveOnCapture marks a held payment an operator approved whose
	// capture the provider had not confirmed when the approval stopped
	// waiting (Whop captures asynchronously): the snapshot that confirms the
	// capture finishes the approval, so nobody has to approve it again.
	FlagApproveOnCapture = "approve_on_capture"
)

// ApprovalPending reports whether p was approved and waits only for its
// provider to confirm the capture.
func ApprovalPending(p store.Payment) bool {
	return p.Status == string(state.PaymentNeedsReview) && p.HasFlag(FlagApproveOnCapture)
}

// errCaptureUnconfirmed is settleHoldAt's answer when the provider took the
// capture but still reports the payment authorized.
var errCaptureUnconfirmed = errors.New("the provider has not confirmed the capture yet")

// HoldSettler captures or voids the held authorization of an attempt at its
// provider and applies the provider's answer (*checkout.Service). Both are
// safe to repeat. Without one, held payments cannot be approved or rejected.
type HoldSettler interface {
	CaptureAttempt(ctx context.Context, attemptID string) (ApplyResult, error)
	VoidAttempt(ctx context.Context, attemptID string) (ApplyResult, error)
}

// SetHoldSettler sets the settler of held authorizations (call before serving).
func (s *Service) SetHoldSettler(h HoldSettler) { s.holds = h }

// Held reports whether p waits for an operator with its money only authorized.
func Held(p store.Payment) bool {
	return p.Status == string(state.PaymentNeedsReview) && p.HasFlag(FlagHeld)
}

// holdStep decides an authorized attempt of a connector that holds payments.
// A payment that passes the review checks is left for the caller to capture
// (res.CaptureDue); one that does not goes to needs_review with its reason and
// FlagHeld, its money still authorized. An authorization nobody wants (the
// payment was canceled, or is already paid) is to be voided (res.VoidDue).
// The caller holds the payment lock. held reports whether p was written.
func (s *Service) holdStep(ctx context.Context, tx store.Tx, p *store.Payment, a store.Attempt, snap Snapshot, hist declineHistory,
	ipc ipCheck, alerts *[]notify.Alert, res *ApplyResult) (held bool, err error) {
	if snap.Status != state.AttemptAuthorized || !snap.Holdable || a.Status != string(state.AttemptAuthorized) || a.Duplicate {
		return false, nil
	}
	switch state.PaymentStatus(p.Status) {
	case state.PaymentNeedsReview:
		if p.HasFlag(FlagHeld) && snap.CaptureBy > 0 && snap.CaptureBy != p.CaptureBy {
			p.CaptureBy = snap.CaptureBy
			return true, store.UpdatePayment(ctx, tx, p, s.nowUTC())
		}
		return false, nil
	case state.PaymentCanceled, state.PaymentSucceeded:
		res.VoidDue = true
		return false, nil
	case state.PaymentCreated, state.PaymentRequiresAction, state.PaymentProcessing, state.PaymentFailed, state.PaymentExpired:
	default:
		return false, nil
	}
	reason, err := s.reviewReason(ctx, tx, *p, snap, hist, ipc)
	if err != nil {
		return false, err
	}
	if reason == "" && (p.Status == string(state.PaymentFailed) || p.Status == string(state.PaymentExpired)) && !s.nowUTC().Before(p.ExpiresAt) {
		// Authorized after the payment ran out: the app has moved on, so a
		// person decides whether to take the money.
		reason = FlagLateSuccess
	}
	if reason == "" {
		res.CaptureDue = true
		if snap.CaptureBy > 0 && snap.CaptureBy != p.CaptureBy {
			p.CaptureBy = snap.CaptureBy
			return true, store.UpdatePayment(ctx, tx, p, s.nowUTC())
		}
		return false, nil
	}
	p.Status = string(state.PaymentNeedsReview)
	addFlag(p, reason)
	addFlag(p, FlagHeld)
	p.CaptureBy = snap.CaptureBy
	if err := store.UpdatePayment(ctx, tx, p, s.nowUTC()); err != nil {
		return false, err
	}
	*alerts = append(*alerts, notify.Alert{Severity: notify.SeverityWarning, Kind: "payment.needs_review",
		Message: fmt.Sprintf("Payment %s is held: the card is authorized, not charged (%s). Approve it to capture the money or reject it to release the hold.%s",
			p.ID, reasonText(reason), captureByText(p.CaptureBy)),
		Refs: map[string]string{"payment": p.ID, "attempt": a.ID, "app": p.AppID, "reason": reason}})
	return true, s.emitPayment(ctx, tx, "payment.needs_review", *p, reason, a.ID)
}

func reasonText(reason string) string {
	switch reason {
	case FlagDeclinedCards, FlagCardTesting:
		return "a sign of card testing"
	case FlagCustomerBlocked:
		return "a blocked customer"
	case FlagRefundHistory:
		return "a customer with refunded or disputed payments"
	case FlagVPN:
		return "a VPN, proxy or Tor IP"
	case FlagIPMismatch:
		return "an IP that never opened the pay page"
	case FlagAddressMismatch:
		return "a card address in another country"
	case FlagCountryMismatch:
		return "an IP in another country than the billing address"
	case FlagLateSuccess:
		return "authorized after the payment had expired"
	}
	return reason
}

func captureByText(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return " The provider acts on its own at " + time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 MST") + "."
}

// HoldRefusedCapture puts the payment of attempt attemptID in review, held,
// when its provider refused the capture Paymux owed it after the payment passed
// the review checks (cause is the refusal). Without it the payment would stay
// processing while every poll and webhook tried the same capture again, and
// the buyer and the operator would see nothing. An operator approves it (a
// new capture) or rejects it; hold_deadline_action applies near CaptureBy. A
// payment no longer waiting for that capture is left as it is.
func (s *Service) HoldRefusedCapture(ctx context.Context, attemptID string, cause error) (store.Payment, error) {
	var p store.Payment
	var alerts []notify.Alert
	err := s.db.Write(ctx, func(tx store.Tx) error {
		alerts = nil
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		if p, err = store.GetPaymentForUpdate(ctx, tx, a.PaymentID); err != nil {
			return mapStoreErr(err, "payment")
		}
		if a, err = store.GetAttempt(ctx, tx, attemptID); err != nil {
			return err
		}
		if a.Status != string(state.AttemptAuthorized) || a.Duplicate {
			return nil
		}
		switch state.PaymentStatus(p.Status) {
		case state.PaymentCreated, state.PaymentRequiresAction, state.PaymentProcessing, state.PaymentFailed, state.PaymentExpired:
		default:
			return nil
		}
		p.Status = string(state.PaymentNeedsReview)
		addFlag(&p, FlagCaptureRefused)
		addFlag(&p, FlagHeld)
		if err := store.UpdatePayment(ctx, tx, &p, s.nowUTC()); err != nil {
			return err
		}
		detail := ""
		if cause != nil {
			detail = " The provider answered: " + cause.Error() + "."
		}
		alerts = append(alerts, notify.Alert{Severity: notify.SeverityWarning, Kind: "payment.needs_review",
			Message: fmt.Sprintf("Payment %s is held: the card is authorized, not charged, and the provider refused Paymux's capture.%s Approve it to try the capture again, capture it at the provider, or reject it to release the hold.%s",
				p.ID, detail, captureByText(p.CaptureBy)),
			Refs: map[string]string{"payment": p.ID, "attempt": a.ID, "app": p.AppID, "reason": FlagCaptureRefused}})
		return s.emitPayment(ctx, tx, "payment.needs_review", p, FlagCaptureRefused, a.ID)
	})
	if err == nil {
		s.raise(ctx, alerts)
	}
	return p, err
}

// heldAttempt returns the attempt still authorized at its provider, or the
// one already captured (captured true), or neither.
func heldAttempt(attempts []store.Attempt) (a store.Attempt, captured bool) {
	for _, x := range attempts {
		if x.Duplicate {
			continue
		}
		switch state.AttemptStatus(x.Status) {
		case state.AttemptCaptured:
			return x, true
		case state.AttemptAuthorized:
			a = x
		}
	}
	return a, false
}

// AnyVersion is the expected version that matches every payment.
const AnyVersion int64 = -1

// ErrVersionChanged means the payment's version is not the one the caller
// read: it changed since, and the caller must read it again before acting.
var ErrVersionChanged = errors.New("the payment changed since it was read")

// ErrNeedsHuman means the review is one only a person may settle: the
// payment is tagged fraud or its customer is blocked.
var ErrNeedsHuman = errors.New("this payment is tagged fraud or its customer is blocked: a person must decide")

// ReviewGuard narrows an approve or reject. Version is the payment version
// the caller read (AnyVersion: no check). HumanOnly refuses, with
// ErrNeedsHuman, a payment a person must settle (an agent's request).
type ReviewGuard struct {
	Version   int64
	HumanOnly bool
}

// NoGuard is the guard of a person's approve or reject.
var NoGuard = ReviewGuard{Version: AnyVersion}

func (g ReviewGuard) check(p store.Payment, version int64) error {
	if g.Version != AnyVersion && version != g.Version {
		return ErrVersionChanged
	}
	if g.HumanOnly && (p.HasFlag(FlagFraud) || p.HasFlag(FlagCustomerBlocked)) {
		return ErrNeedsHuman
	}
	return nil
}

// after is the guard to check under the row lock once the provider was asked:
// its snapshot moved the version to version (0: unknown, no version check).
func (g ReviewGuard) after(acted bool, version int64) ReviewGuard {
	if !acted || g.Version == AnyVersion {
		return g
	}
	if version <= 0 {
		g.Version = AnyVersion
	} else {
		g.Version = version
	}
	return g
}

// settleHoldAt captures (or, with void, releases) the authorization of held
// payment id at its provider, when an attempt of it is still authorized; it is
// a no-op for any other payment. It first refuses a payment the guard refuses,
// before the provider is asked. acted reports whether the provider was asked;
// version is the payment's version after the provider's snapshot (0: unknown).
func (s *Service) settleHoldAt(ctx context.Context, id string, void bool, g ReviewGuard) (acted bool, version int64, err error) {
	var p store.Payment
	var attempts []store.Attempt
	err = s.db.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, id); err != nil {
			return err
		}
		attempts, err = store.ListAttempts(ctx, q, id)
		return err
	})
	if err != nil {
		return false, 0, mapStoreErr(err, "payment")
	}
	if err := g.check(p, p.Version); err != nil {
		return false, 0, err
	}
	if !Held(p) {
		return false, 0, nil
	}
	a, captured := heldAttempt(attempts)
	if captured || a.ID == "" {
		return false, 0, nil
	}
	if s.holds == nil {
		return false, 0, newErr(ErrInvalidState, "this payment is held at its provider, which Paymux cannot settle here")
	}
	var res ApplyResult
	if void {
		res, err = s.holds.VoidAttempt(ctx, a.ID)
		return true, res.Payment.Version, err
	}
	res, err = s.holds.CaptureAttempt(ctx, a.ID)
	if err != nil {
		return true, 0, err
	}
	if res.Attempt.Status != string(state.AttemptCaptured) {
		return true, res.Payment.Version, errCaptureUnconfirmed
	}
	return true, res.Payment.Version, nil
}

// RejectReview voids a payment held with its money only authorized, on an
// operator's word: the provider releases the hold so the buyer is never
// charged, and the payment is canceled with the flag rejected. A void the
// provider only confirms later settles when a later snapshot says canceled.
func (s *Service) RejectReview(ctx context.Context, actor audit.Actor, paymentID string) (store.Payment, error) {
	return s.RejectReviewGuarded(ctx, actor, paymentID, NoGuard)
}

// RejectReviewGuarded is RejectReview refusing what g refuses: before the
// provider is asked, and again under the row lock (against the version the
// provider's snapshot left when it was asked).
func (s *Service) RejectReviewGuarded(ctx context.Context, actor audit.Actor, paymentID string, g ReviewGuard) (store.Payment, error) {
	var p store.Payment
	acted, version, err := s.settleHoldAt(ctx, paymentID, true, g)
	if err != nil {
		return p, err
	}
	g = g.after(acted, version)
	err = s.db.Write(ctx, func(tx store.Tx) error {
		var err error
		if p, err = store.GetPaymentForUpdate(ctx, tx, paymentID); err != nil {
			return mapStoreErr(err, "payment")
		}
		if err := g.check(p, p.Version); err != nil {
			return err
		}
		if !Held(p) {
			return newErr(ErrInvalidState, "only a payment held with an authorized, uncaptured card can be rejected")
		}
		attempts, err := store.ListAttempts(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if _, captured := heldAttempt(attempts); captured {
			return newErr(ErrInvalidState, "the money was captured already; approve the payment, or refund it")
		}
		before := ViewPayment(p)
		p.Status = string(state.PaymentCanceled)
		addFlag(&p, FlagRejected)
		if err := store.UpdatePayment(ctx, tx, &p, s.nowUTC()); err != nil {
			return err
		}
		if err := s.emitPayment(ctx, tx, "payment.canceled", p, FlagRejected, ""); err != nil {
			return err
		}
		if err := s.canceled(ctx, tx, p); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: actor, Action: "payment.reject",
			Target: p.ID, Before: before, After: ViewPayment(p)})
	})
	return p, err
}

// holdDeadlineBatch bounds the held payments one HoldDeadlines run looks at.
const holdDeadlineBatch = 500

// HoldDeadlines applies hold_deadline_action to every held payment still in
// review within hold_deadline_hours of the time its provider acts on its own
// (CaptureBy): it captures it, or voids it, as the system, and alerts. A
// payment that cannot be settled now is tried again on the next run.
func (s *Service) HoldDeadlines(ctx context.Context) error {
	var held []store.Payment
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		held, err = store.ListHeldPayments(ctx, q, holdDeadlineBatch)
		return
	}); err != nil {
		return err
	}
	now := s.nowUTC()
	for _, p := range held {
		var hours int
		var action string
		err := s.db.Read(ctx, func(q store.Querier) error {
			var err error
			if hours, err = s.intPolicy(ctx, q, p.AppID, "hold_deadline_hours"); err != nil {
				return err
			}
			v, err := s.policy(ctx, q, p.AppID, "hold_deadline_action")
			if err != nil {
				return err
			}
			return json.Unmarshal(v.Raw, &action)
		})
		if err != nil {
			return err
		}
		if now.Before(time.UnixMilli(p.CaptureBy).Add(-time.Duration(hours) * time.Hour)) {
			continue
		}
		verb := "voided"
		if action == "capture" {
			verb = "captured"
			_, err = s.ApproveReview(ctx, audit.System, p.ID)
		} else {
			_, err = s.RejectReview(ctx, audit.System, p.ID)
		}
		if err != nil {
			slog.Warn("core: the hold deadline action failed; retried on the next run", "payment", p.ID, "action", action, "err", err)
			continue
		}
		s.raise(ctx, []notify.Alert{{Severity: notify.SeverityWarning, Kind: "payment.hold_deadline",
			Message: fmt.Sprintf("Payment %s was still held when its provider's deadline came near, so Paymux %s it (hold_deadline_action).%s", p.ID, verb, captureByText(p.CaptureBy)),
			Refs:    map[string]string{"payment": p.ID, "app": p.AppID, "action": action}}})
	}
	return nil
}
