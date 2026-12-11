package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

const (
	// JobStatusSweep is the daily job that asks a store about the
	// subscriptions whose period has ended (spec section 8).
	JobStatusSweep = "subscriptions.status_sweep"
	// StatusSweepEvery is how often it runs.
	StatusSweepEvery = 24 * time.Hour
	// statusSweepGrace is how long after its period a subscription is left to
	// the store's own notifications before the sweep asks.
	statusSweepGrace = time.Hour
)

// RegisterStatusSweep registers the daily status sweep on q. It is registered
// next to the connectors' backfill: history recovers what notifications missed,
// and the sweep catches what history missed.
func (s *Service) RegisterStatusSweep(q *jobs.Queue) error {
	q.Register(JobStatusSweep, func(ctx context.Context, _ json.RawMessage) error { return s.StatusSweep(ctx) })
	return q.AddSchedule(jobs.Schedule{Name: JobStatusSweep, Kind: JobStatusSweep, Every: StatusSweepEvery})
}

// StatusSweep asks the store about every subscription of a store-billed
// connector that is not final and whose period ended more than an hour ago, and
// applies the answer through the path a notification takes (subscriptionTruth,
// then the same status mirror). Connectors that are not store-billed are never
// touched. One account's failure, even a panic, never stops the others; it is
// logged and the next sweep tries again.
func (s *Service) StatusSweep(ctx context.Context) error {
	var accounts []store.ProviderAccount
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		accounts, err = store.ListActiveProviderAccounts(ctx, q)
		return err
	}); err != nil {
		return err
	}
	for _, pa := range accounts {
		if _, info, ok := connector.Lookup(pa.Connector); !ok || !info.StoreBilled {
			continue
		}
		if err := s.sweepAccount(ctx, pa); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Warn("subscriptions: status sweep failed", "provider_account", pa.ID, "err", err)
		}
	}
	return nil
}

func (s *Service) sweepAccount(ctx context.Context, pa store.ProviderAccount) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	var lapsed []store.Subscription
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		lapsed, err = store.ListLapsedProviderSubscriptions(ctx, q, pa.ID, s.nowUTC().Add(-statusSweepGrace))
		return err
	}); err != nil {
		return err
	}
	var first error
	for _, sub := range lapsed {
		if err := s.sweepOne(ctx, pa, sub); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Warn("subscriptions: status sweep of a subscription failed", "provider_account", pa.ID, "subscription", sub.ID, "err", err)
			if first == nil {
				first = err
			}
		}
	}
	return first
}

// sweepOne applies the store's answer for one subscription. A panic in the
// connector for this subscription does not stop the account's others.
func (s *Service) sweepOne(ctx context.Context, pa store.ProviderAccount, sub store.Subscription) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.HandleNotification(ctx, pa.ID, connector.Notification{Kind: connector.NotifySubscription,
		Subscription: &connector.SubscriptionSnapshot{ProviderSubscriptionID: sub.ProviderSubscriptionID, ProviderRef: sub.ProviderRef}})
}
