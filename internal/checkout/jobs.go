package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/disputes"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/inbound"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/logctx"
	"github.com/velixio/paymux/internal/payouts"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// JobPoll is the scheduled poller job.
const JobPoll = "poll.due"

// PollWindow is how long a non-terminal attempt or refund is polled.
const PollWindow = 72 * time.Hour

// CheckoutPollGrace is how long after its checkout expires an attempt that is
// still only "created" (the customer may have paid at the provider and never
// come back) keeps being polled.
const CheckoutPollGrace = 60 * time.Minute

var pollLadder = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// PollDelay is the wait before poll number count+1 (spec section 6: 1m, 2m,
// 5m, 15m, 1h, 6h, then every 24h).
func PollDelay(count int) time.Duration {
	return pollLadder[min(max(count, 0), len(pollLadder)-1)]
}

var checkoutLadder = []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}

// CheckoutPollDelay is the wait before poll number count+1 of a started
// checkout: 2m, 5m, 10m, 20m, then every 30m, until the checkout's expiry plus
// CheckoutPollGrace.
func CheckoutPollDelay(count int) time.Duration {
	return checkoutLadder[min(max(count, 0), len(checkoutLadder)-1)]
}

// Register installs the job handlers (refund.submit, provider event
// processing, polling) on q and schedules the poller every minute.
func (s *Service) Register(q *jobs.Queue) error {
	q.Register(core.JobRefundSubmit, s.SubmitRefund)
	q.Register(inbound.JobProcess, s.ProcessProviderEvent)
	q.Register(inbound.JobFetchOnly, s.ProcessProviderEvent)
	q.Register(JobPoll, func(ctx context.Context, _ json.RawMessage) error { return s.PollDue(ctx) })
	q.Register(core.JobCheckoutClose, s.CloseCheckouts)
	q.Register(JobRiskBackfill, func(ctx context.Context, _ json.RawMessage) error { return s.BackfillRisk(ctx) })
	if err := q.AddSchedule(jobs.Schedule{Name: JobRiskBackfill, Kind: JobRiskBackfill, Every: time.Minute}); err != nil {
		return err
	}
	if err := s.registerHold(q); err != nil {
		return err
	}
	return q.AddSchedule(jobs.Schedule{Name: JobPoll, Kind: JobPoll, Every: time.Minute})
}

// ---- inbound provider events ----

// ProcessProviderEvent handles provider_event.process and .fetch_only jobs.
// A webhook is only a hint: for every notification it looks the object up
// among the delivering account's own attempts and refunds, fetches the
// provider's truth through the connector and applies that. Only verified
// events, and event types the provider never signs (fetch_only), get here: an
// event whose signature fails is kept as evidence and never processed.
// Objects Paymux does not know are recorded, not guessed.
func (s *Service) ProcessProviderEvent(ctx context.Context, payload json.RawMessage) error {
	var jp inbound.JobPayload
	if err := json.Unmarshal(payload, &jp); err != nil {
		return jobs.Permanent(fmt.Errorf("checkout: bad job payload: %w", err))
	}
	var ev store.ProviderEventRow
	err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		ev, err = store.GetProviderEventByID(ctx, q, jp.ProviderEventID)
		return
	})
	if err != nil {
		return jobs.Permanent(fmt.Errorf("checkout: provider event %s: %w", jp.ProviderEventID, err))
	}
	if ev.ProviderAccountID != jp.ProviderAccountID {
		return jobs.Permanent(errors.New("checkout: provider event belongs to another account"))
	}
	s.o.Logger.Debug("checkout: processing provider event", "event", ev.ID, "account", ev.ProviderAccountID, "verified", ev.Verified)
	live, err := s.o.Conns.Get(ctx, ev.ProviderAccountID)
	if err != nil {
		return jobs.Permanent(err)
	}
	var headers map[string][]string
	_ = json.Unmarshal(ev.Headers, &headers)
	notes, err := live.Connector.ParseWebhook(ctx, connector.WebhookRequest{Method: "POST", Headers: headers, Body: ev.Body,
		ReceivedAt: ev.ReceivedAt.UnixMilli()})
	if err != nil {
		s.o.Logger.Warn("checkout: provider event does not parse", "event", ev.ID, "account", ev.ProviderAccountID, "err", err)
		s.markProcessed(ctx, ev.ID, "parse: "+err.Error())
		return jobs.Permanent(err)
	}
	var firstErr error
	for _, n := range notes {
		if err := s.handleNotification(ctx, ev, n); err != nil {
			s.o.Logger.Error("checkout: notification failed", "event", ev.ID, "kind", n.Kind, "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return firstErr // the job retries; applying is idempotent
	}
	s.markProcessed(ctx, ev.ID, "")
	return nil
}

func (s *Service) markProcessed(ctx context.Context, id, errText string) {
	err := s.o.DB.Write(ctx, func(tx store.Tx) error {
		return store.MarkProviderEventProcessed(ctx, tx, id, s.o.Now().UTC(), errText)
	})
	if err != nil {
		s.o.Logger.Error("checkout: marking event processed", "event", id, "err", err)
	}
}

// recordNotifiedTry keeps what a signed event says about a failed try. Fetching
// only shows a provider's latest go, so a failure the customer has moved past
// would be lost. An unsigned event is a hint, never history.
func (s *Service) recordNotifiedTry(ctx context.Context, ev store.ProviderEventRow, a store.Attempt, ps connector.PaymentSnapshot) {
	failed := ps.ErrorCode != "" || ps.ErrorMessage != "" || ps.Status == connector.PaymentFailed
	if !ev.Verified || !failed {
		return
	}
	if snapshotIsOurs(a, ps) && (ps.TryID != "" || ps.ProviderPaymentID != "") {
		s.o.Core.RecordTry(ctx, a, ToSnapshot(ps))
	}
	live, err := s.o.Conns.Get(ctx, a.ProviderAccountID)
	if err != nil {
		s.o.Logger.Warn("checkout: provider try history could not be fetched", "attempt", a.ID, "err", err)
		return
	}
	s.recordProviderPaymentAttempts(ctx, a, live.Connector, connector.PaymentRef{ProviderRef: a.ProviderRef,
		ProviderOrderID: firstNonEmpty(a.ProviderOrderID, ps.ProviderOrderID), ProviderPaymentID: firstNonEmpty(ps.ProviderPaymentID, a.ProviderPaymentID)})
}

func (s *Service) handleNotification(ctx context.Context, ev store.ProviderEventRow, n connector.Notification) error {
	account := ev.ProviderAccountID
	switch {
	case n.Kind == connector.NotifyPayment && n.Payment != nil:
		ps := n.Payment
		var a store.Attempt
		err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
			a, err = store.FindAttempt(ctx, q, account, ps.ProviderRef, ps.ProviderOrderID, ps.ProviderPaymentID)
			return
		})
		if errors.Is(err, store.ErrNotFound) {
			return s.recordUnknown(ctx, ev, "payment", firstNonEmpty(ps.ProviderPaymentID, firstNonEmpty(ps.ProviderOrderID, ps.ProviderRef)), n)
		}
		if err != nil {
			return err
		}
		s.recordNotifiedTry(ctx, ev, a, *ps)
		res, err := s.syncAttempt(ctx, a.ID, connector.PaymentRef{ProviderOrderID: ps.ProviderOrderID, ProviderPaymentID: ps.ProviderPaymentID})
		if err == nil && s.o.Subs != nil {
			err = s.o.Subs.ReconcilePayment(ctx, res.Payment.ID) // a renewal moves its subscription
		}
		if err == nil {
			err = s.recordMatch(ctx, ev.ID, "payment", res.Payment.ID, res.Payment.ID, firstNonEmpty(ps.ProviderPaymentID, ps.ProviderOrderID))
		}
		return err
	case n.Kind == connector.NotifyRefund && n.Refund != nil:
		rs := n.Refund
		var r store.Refund
		err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
			r, err = store.FindRefund(ctx, q, account, rs.ProviderRef, rs.ProviderRefundID)
			return
		})
		if errors.Is(err, store.ErrNotFound) {
			// A refund made at the provider (its dashboard, a resolution
			// centre): fetch it and book it as initiated_by=provider.
			return s.importProviderRefund(ctx, ev, n)
		}
		if err != nil {
			return err
		}
		_, err = s.syncRefund(ctx, r.ID, rs.ProviderRefundID)
		if err == nil {
			err = s.recordMatch(ctx, ev.ID, "refund", r.ID, r.PaymentID, firstNonEmpty(rs.ProviderRefundID, rs.ProviderRef))
		}
		return err
	case n.Kind == connector.NotifyDispute && n.Dispute != nil:
		if s.o.Disputes == nil {
			return s.recordUnknown(ctx, ev, "dispute", n.Dispute.ProviderDisputeID, n)
		}
		// The disputes service fetches the dispute from the provider (scoped to
		// this account) and applies that, not the notification.
		result, err := s.o.Disputes.SyncNotification(ctx, account, n)
		if errors.Is(err, disputes.ErrUnknownPayment) || errors.Is(err, disputes.ErrNoReader) || errors.Is(err, connector.ErrNotFound) {
			return s.recordUnknown(ctx, ev, "dispute", n.Dispute.ProviderDisputeID, n)
		}
		if err == nil {
			err = s.recordMatch(ctx, ev.ID, "dispute", result.Dispute.ID, result.Dispute.PaymentID, n.Dispute.ProviderDisputeID)
		}
		return err
	case n.Kind == connector.NotifyPayout && n.Payout != nil:
		id := firstNonEmpty(n.Payout.ProviderRef, n.Payout.ProviderPayoutID)
		if s.o.Payouts == nil {
			return s.recordUnknown(ctx, ev, "payout", id, n)
		}
		// The payouts service finds the payout among this account's, fetches
		// it from the provider and applies that, not the notification.
		err := s.o.Payouts.SyncNotification(ctx, account, n)
		if errors.Is(err, payouts.ErrUnknownPayout) {
			return s.recordUnknown(ctx, ev, "payout", id, n)
		}
		return err
	}
	if (n.Kind == connector.NotifySubscription || n.Kind == connector.NotifyMandate) && s.o.Subs != nil {
		err := s.o.Subs.HandleNotification(ctx, account, n)
		if errors.Is(err, ErrUnknownObject) {
			id := n.EventID
			if n.Subscription != nil {
				id = n.Subscription.ProviderSubscriptionID
			} else if n.Mandate != nil {
				id = n.Mandate.ProviderMandateID
			}
			return s.recordUnknown(ctx, ev, string(n.Kind), id, n)
		}
		return err
	}
	id := n.EventID
	return s.recordUnknown(ctx, ev, string(n.Kind), id, n)
}

func (s *Service) recordMatch(ctx context.Context, eventID, objectType, objectID, paymentID, providerID string) error {
	return s.o.DB.Write(ctx, func(tx store.Tx) error {
		return store.InsertProviderEventMatch(ctx, tx, store.ProviderEventMatch{ProviderEventID: eventID, ObjectType: objectType,
			ObjectID: objectID, PaymentID: paymentID, ProviderID: providerID, CreatedAt: s.o.Now().UTC()})
	})
}

func (s *Service) recordUnknown(ctx context.Context, ev store.ProviderEventRow, kind, providerID string, n connector.Notification) error {
	detail, _ := json.Marshal(n)
	return s.o.DB.Write(ctx, func(tx store.Tx) error {
		return store.InsertUnknownObject(ctx, tx, store.UnknownObject{ID: ids.New("uo"), ProviderAccountID: ev.ProviderAccountID,
			ProviderEventID: ev.ProviderEventID, Kind: kind, ProviderID: providerID, Detail: string(detail), CreatedAt: s.o.Now().UTC()})
	})
}

// ---- refunds ----

func toRefundSnapshot(s connector.RefundSnapshot) core.RefundSnapshot {
	out := core.RefundSnapshot{ProviderRefundID: s.ProviderRefundID}
	switch s.Status {
	case connector.RefundSucceeded:
		out.Status = state.RefundSucceeded
	case connector.RefundFailed:
		out.Status = state.RefundFailed
		out.FailureReason = s.RawStatus
	default:
		out.Status = state.RefundPending
	}
	return out
}

type refundJob struct {
	RefundID string `json:"refund_id"`
}

// SubmitRefund handles the refund.submit job: it sends the pending refund to
// the provider with provider_ref as the idempotency token (so retries are
// safe) and applies the answer. A provider refusal (ErrNotRefundable) fails
// the refund; any other error is returned so the job retries.
func (s *Service) SubmitRefund(ctx context.Context, payload json.RawMessage) error {
	var jp refundJob
	if err := json.Unmarshal(payload, &jp); err != nil || jp.RefundID == "" {
		return jobs.Permanent(errors.New("checkout: bad refund.submit payload"))
	}
	r, err := s.o.Core.GetRefundByID(ctx, jp.RefundID)
	if err != nil {
		return jobs.Permanent(err)
	}
	if r.Status != string(state.RefundPending) {
		return nil // finished (or failed) already
	}
	if r.InitiatedBy == "provider" {
		return nil // the provider made this refund itself: never send it again
	}
	// CreateRefund refuses a disputed payment, but a dispute can open while the
	// refund waits here; sending it then would pay the customer twice.
	p, err := s.o.Core.GetPaymentByID(ctx, r.PaymentID)
	if err != nil {
		return err
	}
	if p.HasFlag("disputed") || p.HasFlag("dispute_lost") {
		return s.failRefund(ctx, r, "the payment went into dispute before the refund was sent; the money is already being taken back")
	}
	a, err := s.o.Core.GetAttempt(ctx, r.AttemptID)
	if err != nil {
		return jobs.Permanent(err)
	}
	noteAttempt(ctx, a)
	logctx.Note(ctx, "refund_id", r.ID)
	live, err := s.o.Conns.Get(ctx, a.ProviderAccountID)
	if err != nil {
		return err
	}
	rf, ok := live.Connector.(connector.Refunder)
	if !ok {
		return s.failRefund(ctx, r, "the provider connector does not support refunds")
	}
	if a.ProviderPaymentID == "" {
		return errors.New("checkout: attempt has no provider payment id yet; retrying")
	}
	rctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	snap, err := rf.Refund(rctx, connector.RefundRequest{ProviderRef: r.ProviderRef, ProviderPaymentID: a.ProviderPaymentID,
		Amount: r.Amount, Currency: r.Currency, Reason: r.Reason})
	var nr connector.ErrNotRefundable
	if errors.As(err, &nr) {
		return s.failRefund(ctx, r, nr.Reason)
	}
	if err != nil {
		return err
	}
	_, err = s.o.Core.ApplyRefundSnapshot(ctx, r.ID, toRefundSnapshot(snap))
	return err
}

func (s *Service) failRefund(ctx context.Context, r store.Refund, reason string) error {
	_, err := s.o.Core.ApplyRefundSnapshot(ctx, r.ID, core.RefundSnapshot{Status: state.RefundFailed, FailureReason: reason})
	return err
}

// SyncRefund fetches the provider's state of a refund and applies it.
func (s *Service) SyncRefund(ctx context.Context, refundID string) (core.RefundApplyResult, error) {
	return s.syncRefund(ctx, refundID, "")
}

func (s *Service) syncRefund(ctx context.Context, refundID, providerRefundID string) (core.RefundApplyResult, error) {
	r, err := s.o.Core.GetRefundByID(ctx, refundID)
	if err != nil {
		return core.RefundApplyResult{}, err
	}
	a, err := s.o.Core.GetAttempt(ctx, r.AttemptID)
	if err != nil {
		return core.RefundApplyResult{}, err
	}
	noteAttempt(ctx, a)
	logctx.Note(ctx, "refund_id", r.ID)
	live, err := s.o.Conns.Get(ctx, a.ProviderAccountID)
	if err != nil {
		return core.RefundApplyResult{}, err
	}
	rf, ok := live.Connector.(connector.Refunder)
	if !ok {
		return core.RefundApplyResult{Refund: r}, nil
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	snap, err := rf.FetchRefund(fctx, connector.RefundRef{ProviderRef: r.ProviderRef,
		ProviderRefundID: firstNonEmpty(r.ProviderRefundID, providerRefundID), ProviderPaymentID: a.ProviderPaymentID})
	if errors.Is(err, connector.ErrNotFound) {
		return core.RefundApplyResult{Refund: r}, nil // not submitted yet
	}
	if err != nil {
		return core.RefundApplyResult{}, err
	}
	paymentMatches, err := refundPaymentIsOurs(ctx, s.o.DB, a, snap.ProviderPaymentID)
	if err != nil {
		return core.RefundApplyResult{}, err
	}
	if err := refundIsOurs(r, a, snap, paymentMatches); err != nil {
		s.o.Logger.Warn("checkout: the provider returned a refund that is not this refund's; ignored", "refund", r.ID,
			"account", a.ProviderAccountID, "provider_refund", snap.ProviderRefundID, "err", err)
		return core.RefundApplyResult{Refund: r}, err
	}
	return s.o.Core.ApplyRefundSnapshot(ctx, r.ID, toRefundSnapshot(snap))
}

// ErrNotOurs means the provider returned an object that does not match the
// Paymux object it was fetched for.
var ErrNotOurs = errors.New("checkout: the provider's object does not match ours")

// refundIsOurs checks that a refund fetched from the provider is the refund r:
// where both sides say, the payment, the receipt, the amount and the currency
// agree. A refund the provider reports with another amount is not applied
// silently: it stays pending and loud for a person to look at.
func refundIsOurs(r store.Refund, a store.Attempt, snap connector.RefundSnapshot, paymentMatches bool) error {
	switch {
	case snap.ProviderPaymentID != "" && !paymentMatches:
		return fmt.Errorf("%w: it is a refund of payment %s, ours is of %s", ErrNotOurs, snap.ProviderPaymentID, a.ProviderPaymentID)
	case snap.ProviderRef != "" && snap.ProviderRef != r.ProviderRef && r.InitiatedBy != "provider": // a provider refund carries the provider's receipt, not our token
		return fmt.Errorf("%w: its receipt is %q, ours is %q", ErrNotOurs, snap.ProviderRef, r.ProviderRef)
	case snap.Amount > 0 && snap.Amount != r.Amount:
		return fmt.Errorf("%w: the provider refunded %d, we asked for %d", ErrNotOurs, snap.Amount, r.Amount)
	case snap.Currency != "" && !strings.EqualFold(snap.Currency, r.Currency):
		return fmt.Errorf("%w: the provider refunded in %s, we asked in %s", ErrNotOurs, snap.Currency, r.Currency)
	}
	return nil
}

// ---- poller ----

const pollBatch = 200

// PollDue polls non-terminal attempts and refunds created within PollWindow
// whose next poll is due, and schedules each one's next poll on the ladder.
// Provider errors are logged and do not fail the job; the ladder retries.
func (s *Service) PollDue(ctx context.Context) error {
	now := s.o.Now().UTC()
	cutoff := now.Add(-PollWindow)
	var attempts, refunds []store.PollItem
	err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if attempts, err = store.ListDueAttempts(ctx, q, now, cutoff, CheckoutPollGrace, pollBatch); err != nil {
			return err
		}
		refunds, err = store.ListDueRefunds(ctx, q, now, cutoff, pollBatch)
		return
	})
	if err != nil {
		return err
	}
	for _, it := range attempts {
		// Poll by provider order/reference, not a payment id from an earlier
		// failed try. Providers such as Razorpay allow a customer to retry the
		// same order with a new provider payment id.
		if _, err := s.SyncAttemptLatest(ctx, it.ID); err != nil {
			s.o.Logger.Warn("poll: attempt", "attempt", it.ID, "err", err)
		}
		delay := PollDelay(it.PollCount + 1)
		if it.Checkout {
			delay = CheckoutPollDelay(it.PollCount + 1)
		}
		next := now.Add(delay)
		if err := s.o.DB.Write(ctx, func(tx store.Tx) error { return store.BumpAttemptPoll(ctx, tx, it.ID, it.PollCount+1, next) }); err != nil {
			return err
		}
	}
	for _, it := range refunds {
		if _, err := s.SyncRefund(ctx, it.ID); err != nil {
			s.o.Logger.Warn("poll: refund", "refund", it.ID, "err", err)
		}
		next := now.Add(PollDelay(it.PollCount + 1))
		if err := s.o.DB.Write(ctx, func(tx store.Tx) error { return store.BumpRefundPoll(ctx, tx, it.ID, it.PollCount+1, next) }); err != nil {
			return err
		}
	}
	return nil
}
