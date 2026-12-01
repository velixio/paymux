package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// Job kinds of the hold schedules.
const (
	JobHoldDeadlines = "hold.deadlines"
	JobHoldDrift     = "hold.drift"
)

// registerHold installs the jobs of held payments on q: the deadline action
// (every 10 minutes) and the check that every account still holds payments as
// Paymux wants (every 15 minutes).
func (s *Service) registerHold(q *jobs.Queue) error {
	q.Register(JobHoldDeadlines, func(ctx context.Context, _ json.RawMessage) error { return s.o.Core.HoldDeadlines(ctx) })
	q.Register(JobHoldDrift, func(ctx context.Context, _ json.RawMessage) error { return s.CheckHoldDrift(ctx) })
	if err := q.AddSchedule(jobs.Schedule{Name: JobHoldDeadlines, Kind: JobHoldDeadlines, Every: 10 * time.Minute}); err != nil {
		return err
	}
	return q.AddSchedule(jobs.Schedule{Name: JobHoldDrift, Kind: JobHoldDrift, Every: 15 * time.Minute})
}

// holdSnapshot is ToSnapshot for a connector that can hold payments: its
// canceled payments are released holds, not declined cards. Its authorized
// payments are decided by Paymux only on an account set to hold every payment
// (hold_all): a payment the provider held on its own rules (a merchant's
// review rule at Whop) is left to the merchant there, as is one with no
// capture deadline.
func holdSnapshot(live connectors.Live, snap connector.PaymentSnapshot) core.Snapshot {
	out := ToSnapshot(snap)
	if _, ok := live.Connector.(connector.Capturer); ok {
		// A hold has a time the provider acts on its own (CaptureBy). An
		// authorized payment without one is no hold (a Whop crypto payment
		// waiting for its coins): Paymux does not capture it.
		out.Holdable = live.Account.HoldAll && snap.CaptureBy > 0
		out.CaptureBy = snap.CaptureBy
		out.Voided = snap.Status == connector.PaymentCanceled
	}
	return out
}

// applySnapshot applies what the provider says of attempt a and, when Paymux
// must now capture or void the authorization, does so at the provider and
// applies the answer. A capture the provider refuses puts the payment in
// review, held (core.HoldRefusedCapture), so the buyer's app and the operator
// see it. Any other failure returns its error with the payment left as it
// was: the poller and the provider's webhooks come back with the same
// authorized snapshot and try again.
func (s *Service) applySnapshot(ctx context.Context, live connectors.Live, a store.Attempt, snap connector.PaymentSnapshot) (core.ApplyResult, error) {
	res, err := s.o.Core.ApplyAttemptSnapshot(ctx, a.ID, holdSnapshot(live, snap))
	if err == nil && res.Changed {
		s.refreshCryptoInvoice(ctx, live, res.Attempt)
	}
	if err != nil || (!res.CaptureDue && !res.VoidDue) {
		return res, err
	}
	out, err := s.settle(ctx, live, res.Attempt, res.VoidDue)
	if err != nil && res.CaptureDue && errors.Is(err, connector.ErrRejected) {
		p, herr := s.o.Core.HoldRefusedCapture(ctx, res.Attempt.ID, err)
		if herr != nil {
			return core.ApplyResult{}, errors.Join(err, herr)
		}
		res.Payment, res.CaptureDue = p, false
		return res, nil
	}
	return out, err
}

// refreshCryptoInvoice re-reads the crypto invoice of attempt a after its
// payment moved (seen on chain, paid, expired), so the dashboard's crypto
// address list shows where it stands and not what the buyer last saw. A
// connector without crypto checkouts, or a failed read, changes nothing.
func (s *Service) refreshCryptoInvoice(ctx context.Context, live connectors.Live, a store.Attempt) {
	cc, ok := live.Connector.(connector.CryptoCheckout)
	if !ok || a.ProviderRef == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	st, err := cc.CryptoState(cctx, a.ProviderRef)
	if err != nil {
		s.o.Logger.Warn("checkout: crypto invoice not re-read after a payment change", "attempt", a.ID, "account", a.ProviderAccountID, "err", err)
		return
	}
	s.o.Core.UpdateCryptoInvoiceStatus(ctx, a.ProviderAccountID, st.Invoice)
}

// settle captures (or voids) the authorization of attempt a at its provider
// and applies the snapshot the provider answers with.
func (s *Service) settle(ctx context.Context, live connectors.Live, a store.Attempt, void bool) (core.ApplyResult, error) {
	cp, ok := live.Connector.(connector.Capturer)
	if !ok {
		return core.ApplyResult{}, core.NewError(core.ErrInvalidState, "the provider connector cannot capture or void payments")
	}
	ref := connector.PaymentRef{ProviderRef: a.ProviderRef, ProviderOrderID: a.ProviderOrderID, ProviderPaymentID: a.ProviderPaymentID}
	cctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	call, verb := cp.Capture, "capture"
	if void {
		call, verb = cp.Void, "void"
	}
	snap, err := call(cctx, ref)
	if err != nil {
		s.o.Logger.Warn("checkout: the provider did not "+verb+" a held payment; it is tried again", "attempt", a.ID, "account", a.ProviderAccountID, "err", err)
		return core.ApplyResult{}, fmt.Errorf("checkout: %s of attempt %s: %w", verb, a.ID, err)
	}
	if !void {
		snap = s.awaitCapture(ctx, live, a, ref, snap)
	}
	res, err := s.o.Core.ApplyAttemptSnapshot(ctx, a.ID, holdSnapshot(live, snap))
	if err == nil {
		// Still authorized (a void the provider confirms later): the next
		// snapshot settles it, and the poller asks again until it does.
		res.CaptureDue, res.VoidDue = false, false
	}
	return res, err
}

// captureConfirmWaits are the pauses before each re-read of a capture the
// provider answered still authorized: Whop captures asynchronously, and its
// payment reads paid a second or so later.
var captureConfirmWaits = []time.Duration{time.Second, 2 * time.Second, 3 * time.Second}

// awaitCapture re-reads a payment whose capture was answered still authorized
// until the provider reports it paid, for a few seconds at most; snap is
// returned as it last read. A read that fails leaves the answer as it was:
// the provider's webhook and the poller confirm the capture later.
func (s *Service) awaitCapture(ctx context.Context, live connectors.Live, a store.Attempt, ref connector.PaymentRef, snap connector.PaymentSnapshot) connector.PaymentSnapshot {
	for _, wait := range captureConfirmWaits {
		if snap.Status != connector.PaymentAuthorized {
			return snap
		}
		select {
		case <-ctx.Done():
			return snap
		case <-time.After(wait):
		}
		fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		next, err := live.Connector.FetchPayment(fctx, ref)
		cancel()
		if err != nil || next.ProviderPaymentID != snap.ProviderPaymentID || !snapshotIsOurs(a, next) {
			return snap
		}
		snap = next
	}
	return snap
}

func (s *Service) settleAttempt(ctx context.Context, attemptID string, void bool) (core.ApplyResult, error) {
	a, err := s.o.Core.GetAttempt(ctx, attemptID)
	if err != nil {
		return core.ApplyResult{}, err
	}
	noteAttempt(ctx, a)
	live, err := s.o.Conns.Get(ctx, a.ProviderAccountID)
	if err != nil {
		return core.ApplyResult{}, err
	}
	return s.settle(ctx, live, a, void)
}

// CaptureAttempt captures the held authorization of an attempt (an operator
// approved the payment) and applies the provider's answer.
func (s *Service) CaptureAttempt(ctx context.Context, attemptID string) (core.ApplyResult, error) {
	return s.settleAttempt(ctx, attemptID, false)
}

// VoidAttempt releases the held authorization of an attempt (an operator
// rejected the payment) and applies the provider's answer.
func (s *Service) VoidAttempt(ctx context.Context, attemptID string) (core.ApplyResult, error) {
	return s.settleAttempt(ctx, attemptID, true)
}

// holdDrift remembers, in memory, what was last alerted for each account, so
// a standing difference is raised once and not every run.
type holdDrift struct {
	mu   sync.Mutex
	seen map[string]string
}

// CheckHoldDrift compares what each provider account that can hold payments
// reports (connector.HoldManager) with what Paymux wants (the account's
// hold_all flag) and alerts when someone changed it at the provider.
func (s *Service) CheckHoldDrift(ctx context.Context) error {
	var accounts []store.ProviderAccount
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) { accounts, err = store.ListActiveProviderAccounts(ctx, q); return }); err != nil {
		return err
	}
	for _, pa := range accounts {
		live, err := s.o.Conns.Get(ctx, pa.ID)
		if err != nil {
			continue
		}
		hm, ok := live.Connector.(connector.HoldManager)
		if !ok {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		st, err := hm.HoldState(fctx)
		cancel()
		if err != nil {
			s.o.Logger.Warn("hold: the provider's hold setting could not be read", "account", pa.ID, "err", err)
			continue
		}
		s.noteHoldDrift(ctx, pa, st)
	}
	return nil
}

func (s *Service) noteHoldDrift(ctx context.Context, pa store.ProviderAccount, st connector.HoldState) {
	s.drift.mu.Lock()
	defer s.drift.mu.Unlock()
	if st.On == pa.HoldAll {
		delete(s.drift.seen, pa.ID)
		return
	}
	key := fmt.Sprintf("%t/%t", st.On, pa.HoldAll)
	if s.drift.seen[pa.ID] == key || s.o.Alerts == nil {
		return
	}
	want, got := "hold every payment", "does not hold payments"
	if !pa.HoldAll {
		want, got = "not hold payments", "holds every payment"
	}
	err := s.o.Alerts.Raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.hold_drift",
		Message: fmt.Sprintf("Provider account %s (%s) should %s for Paymux's review, but at the provider it %s (%s). Someone changed it there; set it again on the provider page.",
			pa.Name, pa.ID, want, got, st.Detail),
		Refs: map[string]string{"provider_account": pa.ID}})
	if err == nil {
		s.drift.seen[pa.ID] = key
	}
}

// SetAccountHold turns holding of every new payment on or off at the provider
// account's connector, records the wish for the drift check and returns the
// state the provider reports back.
func (s *Service) SetAccountHold(ctx context.Context, actor audit.Actor, accountID string, on bool) (connector.HoldState, error) {
	live, err := s.o.Conns.Get(ctx, accountID)
	if err != nil {
		return connector.HoldState{}, err
	}
	hm, ok := live.Connector.(connector.HoldManager)
	if !ok {
		return connector.HoldState{}, core.NewError(core.ErrInvalidState, "this provider cannot hold payments for review")
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	st, err := hm.SetHold(fctx, on)
	if err != nil {
		return connector.HoldState{}, err
	}
	err = s.o.DB.Write(ctx, func(tx store.Tx) error {
		if err := store.SetProviderAccountHold(ctx, tx, accountID, on, s.o.Now().UTC()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: live.Account.OrgID, Actor: actor, Action: "provider_account.hold",
			Target: accountID, Before: map[string]any{"hold_all": live.Account.HoldAll}, After: map[string]any{"hold_all": on, "detail": st.Detail}})
	})
	return st, err
}

// AccountHoldState reads the hold state at the provider account's connector;
// ok is false when the connector cannot hold payments.
func (s *Service) AccountHoldState(ctx context.Context, accountID string) (st connector.HoldState, ok bool, err error) {
	live, err := s.o.Conns.Get(ctx, accountID)
	if err != nil {
		return st, false, err
	}
	hm, ok := live.Connector.(connector.HoldManager)
	if !ok {
		return st, false, nil
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	st, err = hm.HoldState(fctx)
	return st, true, err
}
