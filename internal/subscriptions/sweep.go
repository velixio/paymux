package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

const (
	// JobStatusSweep is the daily job that finds the subscriptions whose period
	// has ended (spec section 8) and queues one JobStatusSweepOne for each.
	JobStatusSweep = "subscriptions.status_sweep"
	// JobStatusSweepOne asks the store about one subscription.
	JobStatusSweepOne = "subscriptions.status_sweep_one"
	// StatusSweepEvery is how often the sweep runs.
	StatusSweepEvery = 24 * time.Hour
	// StatusSweepTimeout bounds each sweep job (the listing, or one store call
	// and its apply). It is well under the job lease (jobs.DefaultLease), and
	// because the store is asked one subscription per job, the queue serves
	// other connectors' jobs in between.
	StatusSweepTimeout = time.Minute
	// StatusSweepSpacing is the gap between two queued checks, and
	// StatusSweepWindow the most the checks are spread over (the spacing shrinks
	// to fit a long list). Jobs are claimed oldest run_at first, so spread run_at
	// values let the webhook jobs queued meanwhile interleave: a newer job waits
	// behind at most the checks already due, which is about one claim's worth.
	StatusSweepSpacing = 2 * time.Second
	StatusSweepWindow  = time.Hour
	// statusSweepGrace is how long after its period a subscription is left to
	// the store's own notifications before the sweep asks.
	statusSweepGrace = time.Hour
)

// RegisterStatusSweep registers the daily status sweep on q. It is registered
// next to the connectors' backfill: history recovers what notifications missed,
// and the sweep catches what history missed.
func (s *Service) RegisterStatusSweep(q *jobs.Queue) error {
	q.Register(JobStatusSweep, func(ctx context.Context, _ json.RawMessage) error { return s.StatusSweep(ctx) })
	q.Register(JobStatusSweepOne, s.handleStatusSweepOne)
	return q.AddSchedule(jobs.Schedule{Name: JobStatusSweep, Kind: JobStatusSweep, Every: StatusSweepEvery})
}

// StatusSweep queues a check for every subscription of a store-billed
// connector that is not final and whose period ended more than an hour ago. The
// store is not asked here: each check is a job of its own (deduplicated per
// subscription and day), so a long list never holds the queue, a rate-limited
// store backs the jobs off, and a failure of one never stops the others.
// Connectors that are not store-billed are never touched.
func (s *Service) StatusSweep(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, StatusSweepTimeout)
	defer cancel()
	var accounts []store.ProviderAccount
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		accounts, err = store.ListActiveProviderAccounts(ctx, q)
		return err
	}); err != nil {
		return err
	}
	day := s.nowUTC().Format("2006-01-02")
	for _, pa := range accounts {
		if _, info, ok := connector.Lookup(pa.Connector); !ok || !info.StoreBilled {
			continue
		}
		if err := s.queueSweep(ctx, pa, day); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Warn("subscriptions: status sweep failed", "provider_account", pa.ID, "err", err)
		}
	}
	return nil
}

func (s *Service) queueSweep(ctx context.Context, pa store.ProviderAccount, day string) error {
	var lapsed []store.Subscription
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		lapsed, err = store.ListLapsedProviderSubscriptions(ctx, q, pa.ID, s.nowUTC().Add(-statusSweepGrace))
		return err
	}); err != nil {
		return err
	}
	if len(lapsed) == 0 {
		return nil
	}
	spacing := StatusSweepSpacing
	if max := StatusSweepWindow / time.Duration(len(lapsed)); max < spacing {
		spacing = max
	}
	start := s.nowUTC()
	return s.db.Write(ctx, func(tx store.Tx) error {
		for i, sub := range lapsed {
			if err := s.jobs.Enqueue(ctx, tx, jobs.Job{Kind: JobStatusSweepOne, Payload: map[string]string{"subscription_id": sub.ID},
				RunAt: start.Add(time.Duration(i) * spacing), DedupeKey: "sweep:" + sub.ID + ":" + day}); err != nil {
				return err
			}
		}
		return nil
	})
}

// handleStatusSweepOne asks the store about one subscription and applies its
// answer through the path a notification takes (subscriptionTruth, then the
// same status mirror). A panic is its failure. A rate-limited or unavailable
// store is an error, so the queue retries the job later with backoff.
func (s *Service) handleStatusSweepOne(ctx context.Context, raw json.RawMessage) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	var p struct {
		SubscriptionID string `json:"subscription_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, StatusSweepTimeout)
	defer cancel()
	var sub store.Subscription
	if err := s.db.Read(ctx, func(q store.Querier) (err error) { sub, err = store.GetSubscription(ctx, q, p.SubscriptionID); return }); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	var pa store.ProviderAccount
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		pa, err = store.GetProviderAccount(ctx, q, sub.ProviderAccountID)
		return
	}); err != nil {
		return err
	}
	if _, info, ok := connector.Lookup(pa.Connector); !ok || !info.StoreBilled || pa.Status != "active" {
		return nil // never touch another connector
	}
	if terminal(sub.Status) || sub.ProviderSubscriptionID == "" || sub.CurrentPeriodEnd.After(s.nowUTC().Add(-statusSweepGrace)) {
		return nil // settled since it was queued
	}
	return s.HandleNotification(ctx, pa.ID, connector.Notification{Kind: connector.NotifySubscription,
		Subscription: &connector.SubscriptionSnapshot{ProviderSubscriptionID: sub.ProviderSubscriptionID, ProviderRef: sub.ProviderRef}})
}
