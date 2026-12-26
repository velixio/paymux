package subscriptions_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
	"github.com/velixio/paymux/pkg/connector"
)

// The sweep asks the store about a subscription whose period ended long ago and
// applies the answer the way a notification does.
func TestAppStoreStatusSweepAppliesTheStoresAnswer(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE subscriptions SET current_period_end = ? WHERE id = ?`, asNow.Add(-2*time.Hour).UnixMilli(), sub.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		expired := map[string]any{"autoRenewStatus": 0, "expirationIntent": 1, "expiresDate": asNow.Add(-2 * time.Hour).UnixMilli()}
		w.truth(2, map[string]any{"expiresDate": asNow.Add(-2 * time.Hour).UnixMilli()}, expired)

		if err := w.subs.RegisterStatusSweep(w.q); err != nil {
			t.Fatal(err)
		}
		if err := w.subs.StatusSweep(ctx); err != nil {
			t.Fatal(err)
		}
		if got := w.sub(sub.ID); got.Status != "active" {
			t.Fatalf("the sweep asked the store itself instead of queueing: %s", got.Status)
		}
		w.runJobs()
		got := w.sub(sub.ID)
		if got.Status != "ended" || w.eventCount("subscription.ended") != 1 {
			t.Fatalf("after the sweep: %s, events %v", got.Status, w.events)
		}
		if n := len(providerUpdates(t, db)); n != 1 {
			t.Errorf("%d provider_update audit rows", n)
		}
		// Nothing left to sweep.
		if err := w.subs.StatusSweep(ctx); err != nil {
			t.Fatal(err)
		}
		w.runJobs()
		if w.eventCount("subscription.ended") != 1 {
			t.Errorf("second sweep: events %v", w.events)
		}
	})
}

type sweepConn struct {
	storeBilledConn
	mu       *sync.Mutex
	asked    *[]string
	panicFor string
}

func (c sweepConn) FetchSubscription(_ context.Context, ref connector.SubscriptionRef) (connector.SubscriptionSnapshot, error) {
	c.mu.Lock()
	*c.asked = append(*c.asked, ref.ProviderSubscriptionID)
	c.mu.Unlock()
	if ref.ProviderSubscriptionID == c.panicFor {
		panic("the store's client blew up")
	}
	return connector.SubscriptionSnapshot{ProviderSubscriptionID: ref.ProviderSubscriptionID, Status: "ended", RawStatus: "EXPIRED"}, nil
}

func TestStatusSweepSelectsIsolatesAndSparesOtherConnectors(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		const name = "sweep-test"
		if _, _, ok := connector.Lookup(name); !ok {
			connector.Register(name, func(json.RawMessage, connector.Deps) (connector.Connector, error) {
				return nil, errors.New("not built")
			},
				storeBilledConn{managedConn: managedConn{base{name: name, modes: managedMod, r: e.r}}}.Info())
		}
		var mu sync.Mutex
		var asked, built []string
		conn := func(panicFor string) sweepConn {
			return sweepConn{storeBilledConn{managedConn: managedConn{base{name: name, modes: managedMod, r: e.r}}}, &mu, &asked, panicFor}
		}
		emitter := events.EmitterFunc(func(context.Context, store.Tx, events.Event) error { return nil })
		subs := subscriptions.New(subscriptions.Options{DB: db, Core: e.core, Settings: e.set, Jobs: e.q, BaseURL: "https://pay.example.com",
			Mailer: e.mailer, CSRFKey: []byte("0123456789abcdef0123456789abcdef"), Now: e.clock, Alerts: e.alerts, Emitter: emitter,
			Connectors: subscriptions.ConnectorsFunc(func(_ context.Context, id string) (connector.Connector, error) {
				mu.Lock()
				built = append(built, id)
				mu.Unlock()
				switch id {
				case "pa_sw1":
					return conn("ps_boom"), nil
				case "pa_sw2":
					return conn(""), nil
				}
				return nil, errors.New("no connector for " + id)
			})})

		overdue := t0.Add(-3 * time.Hour)
		add := func(account, provID, status string, periodEnd time.Time) string {
			t.Helper()
			sub := store.Subscription{ID: ids.New("sub"), OrgID: store.DefaultOrgID, Mode: e.scope.Mode, AppID: e.scope.AppID, Status: status,
				BillingMode: "provider_managed", ProviderRef: ids.ProviderRef(), ProviderAccountID: account, ProviderSubscriptionID: provID, Amount: 999, Currency: "USD",
				Interval: "month", IntervalCount: 1, AnchorAt: periodEnd.AddDate(0, -1, 0), CurrentPeriodStart: periodEnd.AddDate(0, -1, 0),
				CurrentPeriodEnd: periodEnd, Version: 1, CreatedAt: t0, UpdatedAt: t0, ExpiresAt: t0.AddDate(1, 0, 0)}
			err := db.Write(ctx, func(tx store.Tx) error {
				cid, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: ids.New("cus"), OrgID: store.DefaultOrgID, AppID: e.scope.AppID,
					Mode: e.scope.Mode, ExternalRef: "u_" + provID, Email: "a@example.com"}, t0)
				if err != nil {
					return err
				}
				sub.CustomerID = cid
				return store.InsertSubscription(ctx, tx, sub)
			})
			if err != nil {
				t.Fatal(err)
			}
			return sub.ID
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			for _, id := range []string{"pa_sw1", "pa_sw2"} {
				if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: e.scope.Mode,
					Connector: name, Name: id, Status: "active", CreatedAt: t0}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		boom := add("pa_sw1", "ps_boom", "active", overdue)
		good := add("pa_sw2", "ps_good", "active", overdue)
		pastDue := add("pa_sw2", "ps_pastdue", "past_due", overdue)
		recent := add("pa_sw2", "ps_recent", "active", t0.Add(-30*time.Minute))
		ended := add("pa_sw2", "ps_ended", "ended", overdue)
		canceled := add("pa_sw2", "ps_canceled", "canceled", overdue)
		other := add("pa_managed", "ps_other", "active", overdue) // razorpay: not store-billed

		if err := subs.RegisterStatusSweep(e.q); err != nil {
			t.Fatal(err)
		}
		if err := subs.StatusSweep(ctx); err != nil {
			t.Fatal(err)
		}
		if len(asked) != 0 {
			t.Fatalf("the sweep asked the store itself: %v", asked)
		}
		e.setNow(t0.Add(time.Minute)) // the checks are spread over time; let them all fall due
		for i := 0; i < 20; i++ {     // a panicking job fails alone; the others complete
			if n, err := e.q.RunOnce(ctx); err != nil {
				t.Fatal(err)
			} else if n == 0 {
				break
			}
		}
		status := func(id string) string { return e.sub(id).Status }
		if status(good) != "ended" || status(pastDue) != "ended" {
			t.Errorf("overdue subscriptions: %s, %s; want both ended", status(good), status(pastDue))
		}
		if status(boom) != "active" {
			t.Errorf("the one that panicked: %s", status(boom))
		}
		for id, want := range map[string]string{recent: "active", ended: "ended", canceled: "canceled", other: "active"} {
			if status(id) != want {
				t.Errorf("%s is %s, want %s", id, status(id), want)
			}
		}
		slices.Sort(asked)
		if want := []string{"ps_boom", "ps_good", "ps_pastdue"}; !slices.Equal(asked, want) {
			t.Errorf("the store was asked about %v, want %v", asked, want)
		}
		if slices.Contains(built, "pa_managed") {
			t.Errorf("a connector that is not store-billed was touched: %v", built)
		}
	})
}

// The sweep must not outlive the job lease, or a second worker takes it.
func TestStatusSweepTimeoutIsUnderTheJobLease(t *testing.T) {
	if subscriptions.StatusSweepTimeout >= jobs.DefaultLease {
		t.Fatalf("sweep timeout %v is not under the job lease %v", subscriptions.StatusSweepTimeout, jobs.DefaultLease)
	}
}

func TestStatusSweepIsScheduledDaily(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		if err := e.subs.RegisterStatusSweep(e.q); err != nil {
			t.Fatal(err)
		}
		if err := e.q.AddSchedule(jobs.Schedule{Name: subscriptions.JobStatusSweep, Kind: subscriptions.JobStatusSweep, Every: time.Hour}); err == nil {
			t.Error("no schedule named " + subscriptions.JobStatusSweep)
		}
		if subscriptions.StatusSweepEvery != 24*time.Hour {
			t.Errorf("every %v", subscriptions.StatusSweepEvery)
		}
	})
}

// The checks get spread run_at values, so a webhook job queued just after the
// sweep is claimed before nearly all of them.
func TestStatusSweepJobsInterleaveWithOtherJobs(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		const name = "sweep-test"
		if _, _, ok := connector.Lookup(name); !ok {
			connector.Register(name, func(json.RawMessage, connector.Deps) (connector.Connector, error) {
				return nil, errors.New("not built")
			},
				storeBilledConn{managedConn: managedConn{base{name: name, modes: managedMod, r: e.r}}}.Info())
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_sw1", OrgID: store.DefaultOrgID, Mode: e.scope.Mode,
				Connector: name, Name: "pa_sw1", Status: "active", CreatedAt: t0})
		}); err != nil {
			t.Fatal(err)
		}
		const n = 40
		for i := 0; i < n; i++ {
			end := t0.Add(-3 * time.Hour)
			sub := store.Subscription{ID: ids.New("sub"), OrgID: store.DefaultOrgID, Mode: e.scope.Mode, AppID: e.scope.AppID, Status: "active",
				BillingMode: "provider_managed", ProviderRef: ids.ProviderRef(), ProviderAccountID: "pa_sw1", ProviderSubscriptionID: fmt.Sprintf("ps_%d", i),
				Amount: 999, Currency: "USD", Interval: "month", IntervalCount: 1, AnchorAt: end, CurrentPeriodStart: end.AddDate(0, -1, 0),
				CurrentPeriodEnd: end, Version: 1, CreatedAt: t0, UpdatedAt: t0, ExpiresAt: t0.AddDate(1, 0, 0)}
			if err := db.Write(ctx, func(tx store.Tx) error {
				cid, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: ids.New("cus"), OrgID: store.DefaultOrgID, AppID: e.scope.AppID,
					Mode: e.scope.Mode, ExternalRef: fmt.Sprintf("u_%d", i), Email: "a@example.com"}, t0)
				if err != nil {
					return err
				}
				sub.CustomerID = cid
				return store.InsertSubscription(ctx, tx, sub)
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.subs.RegisterStatusSweep(e.q); err != nil {
			t.Fatal(err)
		}
		if err := e.subs.StatusSweep(ctx); err != nil {
			t.Fatal(err)
		}
		// A webhook job queued just after the sweep (the clock has not moved).
		var hooks int
		e.q.Register("test.webhook", func(context.Context, json.RawMessage) error { hooks++; return nil })
		if err := db.Write(ctx, func(tx store.Tx) error {
			return e.q.Enqueue(ctx, tx, jobs.Job{Kind: "test.webhook", Payload: map[string]string{}})
		}); err != nil {
			t.Fatal(err)
		}
		var due, last int
		if err := db.Read(ctx, func(q store.Querier) error {
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE kind = ? AND run_at <= ?`, subscriptions.JobStatusSweepOne, t0.UnixMilli()).Scan(&due); err != nil {
				return err
			}
			return q.QueryRowContext(ctx, `SELECT COUNT(DISTINCT run_at) FROM jobs WHERE kind = ?`, subscriptions.JobStatusSweepOne).Scan(&last)
		}); err != nil {
			t.Fatal(err)
		}
		if due > 1 || last != n {
			t.Fatalf("%d of the %d checks are due now, %d distinct run_at values; want at most 1 due and %d distinct", due, n, last, n)
		}
		if _, err := e.q.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if hooks != 1 {
			t.Errorf("the webhook job did not run in the first claim")
		}
		var maxRun int64
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, `SELECT MAX(run_at) FROM jobs WHERE kind = ?`, subscriptions.JobStatusSweepOne).Scan(&maxRun)
		}); err != nil {
			t.Fatal(err)
		}
		if got := time.UnixMilli(maxRun).Sub(t0); got > subscriptions.StatusSweepWindow {
			t.Errorf("the checks are spread over %v, more than %v", got, subscriptions.StatusSweepWindow)
		}
	})
}
