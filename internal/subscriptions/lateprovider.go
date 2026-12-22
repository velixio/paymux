package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// A provider can go on with a subscription that has ended here: the customer
// paid a checkout that was still open after the cancel, or a cancel never
// reached the provider. Nothing here follows it any more, so the provider would
// bill the customer every period and nobody would know. When the provider
// reports such a subscription live, or a charge of it, it is canceled there
// again, and a charge is reported to the operator. It is never refunded
// automatically and the subscription never comes back.
//
// Both are done once. The audit log is the memory of that: it is written in the
// transaction that queues the cancel, and it shows the operator what was done.
const (
	// auditLateCancel: a cancel was queued for a subscription that had ended.
	auditLateCancel = "subscription.late_cancel"
	// auditLateCharge: the operator was alerted of a charge made after the end.
	auditLateCharge = "subscription.late_charge"
	// AlertChargedAfterEnd is the kind of that alert.
	AlertChargedAfterEnd = "subscription.charged_after_end"
	// lateAuditRows bounds how far back the entries of one subscription are read.
	lateAuditRows = 200
)

// lateEntry is the after side of both audit entries.
type lateEntry struct {
	Status                 string `json:"status"`
	ProviderAccountID      string `json:"provider_account_id"`
	ProviderSubscriptionID string `json:"provider_subscription_id"`
	ProviderPaymentID      string `json:"provider_payment_id,omitempty"`
	Amount                 int64  `json:"amount,omitempty"`
	Currency               string `json:"currency,omitempty"`
	// RecordedAt is the hub's clock (unix ms), to compare with charge times.
	RecordedAt int64 `json:"recorded_at"`
}

// lateEntries reads sub's audit entries of one action, newest first.
func lateEntries(ctx context.Context, q store.Queryer, sub store.Subscription, action string) ([]lateEntry, error) {
	rows, err := store.PageAudit(ctx, q, store.AuditPage{OrgID: sub.OrgID, Action: action, Target: sub.ID}, lateAuditRows)
	if err != nil {
		return nil, err
	}
	out := make([]lateEntry, 0, len(rows))
	for _, r := range rows {
		var e lateEntry
		if err := json.Unmarshal([]byte(r.After), &e); err != nil {
			return nil, fmt.Errorf("subscriptions: audit entry %s: %w", r.ID, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Service) recordLate(ctx context.Context, tx store.Tx, sub store.Subscription, action string, e lateEntry) error {
	e.Status, e.ProviderAccountID, e.ProviderSubscriptionID = sub.Status, sub.ProviderAccountID, sub.ProviderSubscriptionID
	e.RecordedAt = s.nowUTC().UnixMilli()
	return audit.Record(ctx, tx, audit.Entry{OrgID: sub.OrgID, Actor: audit.System, Action: action, Target: sub.ID, After: e})
}

// hubEnds is whether an ended subscription is the hub's to stop at the
// provider. A store-billed one is not: the store runs it, the hub cannot cancel
// it, and it may come back (see reactivates).
func (s *Service) hubEnds(ctx context.Context, q store.Queryer, sub store.Subscription) (bool, error) {
	if sub.BillingMode != string(connector.ProviderManaged) {
		return false, nil
	}
	pa, err := store.GetProviderAccount(ctx, q, sub.ProviderAccountID)
	if err != nil {
		return false, mapNotFound(err, "provider account")
	}
	_, info, ok := connector.Lookup(pa.Connector)
	return !ok || !info.StoreBilled, nil
}

// stopLive handles the provider's report of a subscription that ended here: a
// live one that will go on billing is canceled at the provider.
func (s *Service) stopLive(ctx context.Context, tx store.Tx, sub *store.Subscription, snap connector.SubscriptionSnapshot) error {
	if snap.Status != "active" && snap.Status != "past_due" {
		return nil
	}
	if snap.CancelAtPeriodEnd != nil && *snap.CancelAtPeriodEnd {
		return nil // it stops by itself
	}
	if ours, err := s.hubEnds(ctx, tx, *sub); err != nil || !ours {
		return err
	}
	return s.cancelAgain(ctx, tx, sub, 0)
}

// cancelAgain queues a cancel at the provider of a subscription that ended
// here, unless one is on its way already or was queued before at or after since
// (unix ms; 0 is ever). Asking at every report would never end with a provider
// that keeps answering "active" to a cancel.
func (s *Service) cancelAgain(ctx context.Context, tx store.Tx, sub *store.Subscription, since int64) error {
	if sub.ProviderSubscriptionID == "" {
		return nil
	}
	if waiting, err := store.HasActiveJob(ctx, tx, providerCancelKey(sub.ID, false)); err != nil || waiting {
		return err
	}
	done, err := lateEntries(ctx, tx, *sub, auditLateCancel)
	if err != nil {
		return err
	}
	for _, e := range done {
		if e.ProviderSubscriptionID == sub.ProviderSubscriptionID && e.RecordedAt >= since {
			return nil
		}
	}
	s.log.Warn("subscriptions: the provider still runs a subscription that ended here; it is canceled there",
		"subscription", sub.ID, "status", sub.Status, "provider_subscription_id", sub.ProviderSubscriptionID)
	if err := s.enqueueProviderCancel(ctx, tx, sub, false); err != nil {
		return err
	}
	return s.recordLate(ctx, tx, *sub, auditLateCancel, lateEntry{})
}

// lateCharge handles a captured charge (as the provider answers for it) of a
// subscription that has ended here. One made while the subscription ran, whose
// webhook is late, is nothing unusual. Any other is canceled at the provider
// and reported, once per charge.
func (s *Service) lateCharge(ctx context.Context, subID string, ps connector.PaymentSnapshot) error {
	var sub store.Subscription
	report := false
	err := s.db.Write(ctx, func(tx store.Tx) error {
		report = false
		var err error
		if sub, err = s.lockSub(ctx, tx, subID); err != nil {
			return err
		}
		if ours, err := s.hubEnds(ctx, tx, sub); err != nil || !ours {
			return err
		}
		if late, err := chargedAfterEnd(ctx, tx, sub, ps); err != nil || !late {
			return err
		}
		if err := s.cancelAgain(ctx, tx, &sub, ps.CreatedAt); err != nil {
			return err
		}
		told, err := lateEntries(ctx, tx, sub, auditLateCharge)
		if err != nil {
			return err
		}
		for _, e := range told {
			if e.ProviderPaymentID == ps.ProviderPaymentID {
				return nil
			}
		}
		report = true
		return nil
	})
	if err != nil || !report {
		return err
	}
	// Raised before it is recorded as raised: a crash between the two repeats
	// the alert (which joins the open one) rather than losing it.
	if s.alerts != nil {
		amount := "an amount the provider does not state"
		if ps.Amount > 0 {
			amount = fmt.Sprintf("%d %s", ps.Amount, ps.Currency)
		}
		if err := s.alerts.Raise(ctx, notify.Alert{Severity: notify.SeverityCritical, Kind: AlertChargedAfterEnd,
			Message: fmt.Sprintf("The provider charged %s (payment %s) for subscription %s, which is %s in Paymux. The charge is not booked and the customer may need a refund: check it in the provider's dashboard. Paymux has asked the provider to cancel the subscription; check there that it did.",
				amount, ps.ProviderPaymentID, sub.ID, sub.Status),
			Refs: map[string]string{"subscription": sub.ID, "provider_payment": ps.ProviderPaymentID,
				"provider_account": sub.ProviderAccountID, "app": sub.AppID}}); err != nil {
			s.log.Warn("subscriptions: alert not delivered", "kind", AlertChargedAfterEnd, "subscription", sub.ID, "err", err)
		}
	}
	return s.db.Write(ctx, func(tx store.Tx) error {
		return s.recordLate(ctx, tx, sub, auditLateCharge, lateEntry{ProviderPaymentID: ps.ProviderPaymentID, Amount: ps.Amount, Currency: ps.Currency})
	})
}

// chargedAfterEnd is whether a charge of an ended subscription bought nothing:
// it was made after the end (or the provider does not say when), or the
// subscription never started.
func chargedAfterEnd(ctx context.Context, q store.Queryer, sub store.Subscription, ps connector.PaymentSnapshot) (bool, error) {
	end := sub.CanceledAt
	switch state.SubscriptionStatus(sub.Status) {
	case state.SubIncompleteExpired:
		return true, nil
	case state.SubEnded:
		end = sub.EndedAt
	}
	if ps.CreatedAt == 0 || time.UnixMilli(ps.CreatedAt).After(end) {
		return true, nil
	}
	// CancelBy audits the status it canceled from.
	r, ok, err := store.LatestAuditFor(ctx, q, sub.OrgID, sub.ID, "subscription.cancel")
	if err != nil || !ok {
		return false, err
	}
	var before struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(r.Before), &before); err != nil {
		return false, fmt.Errorf("subscriptions: audit entry %s: %w", r.ID, err)
	}
	return before.Status == string(state.SubIncomplete), nil
}
