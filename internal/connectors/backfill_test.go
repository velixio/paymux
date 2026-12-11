package connectors_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/inbound"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

type backfillAlerts struct {
	mu   sync.Mutex
	kind []string
}

func (a *backfillAlerts) Raise(_ context.Context, al notify.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kind = append(a.kind, al.Kind)
	return nil
}

func (a *backfillAlerts) count(kind string) (n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range a.kind {
		if k == kind {
			n++
		}
	}
	return n
}

type backfillEnv struct {
	*env
	st     *fakeconn.State
	pa     store.ProviderAccount
	alerts *backfillAlerts
	hooks  *inbound.Handler
}

func newBackfillEnv(t *testing.T, db *store.DB) *backfillEnv {
	e := newEnv(t, db)
	b := &backfillEnv{env: e, st: fakeconn.RegisterBackfill("bf"), alerts: &backfillAlerts{}}
	pa, err := e.svc.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{
		Connector: b.st.Name, Name: "main", Mode: "test", Config: json.RawMessage(fakeconn.ValidConfig), AppID: "app_1"})
	if err != nil {
		t.Fatal(err)
	}
	b.pa = pa
	e.svc.SetAlerter(b.alerts)
	q := jobs.New(db, jobs.Options{Logger: slog.New(slog.DiscardHandler)})
	b.hooks = inbound.New(inbound.Options{DB: db, Queue: q, Verifiers: e.svc.Verifiers(), Logger: slog.New(slog.DiscardHandler), Now: e.clk.Now})
	return b
}

// item is a delivery the fake provider's history returns.
func item(id string) connector.WebhookRequest {
	return connector.WebhookRequest{Method: "POST", Headers: map[string][]string{"X-Fake-Sig": {"ok"}},
		Body: []byte(fmt.Sprintf(`[{"kind":"payment","event_id":%q,"event_type":"x"}]`, id))}
}

func each2(t *testing.T, fn func(t *testing.T, b *backfillEnv)) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) { fn(t, newBackfillEnv(t, db)) })
}

var liveHeader = http.Header{"X-Fake-Sig": {"ok"}}

func (b *backfillEnv) run() error { return b.svc.BackfillEvents(ctx, b.hooks) }

func (b *backfillEnv) count(query string) (n int) {
	b.t.Helper()
	if err := b.db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query).Scan(&n) }); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func (b *backfillEnv) lastSince() time.Time {
	b.st.Locked(func() {})
	return b.st.BackfillSince[len(b.st.BackfillSince)-1]
}

func TestBackfillDedupesAgainstLiveDelivery(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		// evt_1 arrives live first.
		live := item("evt_1")
		v, err := b.svc.Verifiers()(ctx, b.pa.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.hooks.Ingest(ctx, b.pa.ID, v, liveHeader, live.Body); err != nil {
			t.Fatal(err)
		}
		b.st.BackfillFn = func(time.Time) ([]connector.WebhookRequest, error) {
			return []connector.WebhookRequest{item("evt_1"), item("evt_2")}, nil
		}
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events"); n != 2 {
			t.Errorf("%d provider events, want 2", n)
		}
		if n := b.count("SELECT COUNT(*) FROM jobs WHERE kind = '" + inbound.JobProcess + "'"); n != 2 {
			t.Errorf("%d process jobs, want 2: each event is processed once", n)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 1"); n != 2 {
			t.Errorf("%d verified events, want 2", n)
		}
		// A second run re-reads the overlap and adds nothing.
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events"); n != 2 {
			t.Errorf("%d provider events after a rerun, want 2", n)
		}
	})
}

func TestBackfillCursorAdvancesOnlyOnSuccess(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		start := b.clk.t
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if got, want := b.lastSince(), start.Add(-7*24*time.Hour); !got.Equal(want) {
			t.Errorf("first run since %v, want 7 days back %v", got, want)
		}
		// A failing run leaves the cursor alone: the next one asks from the same point.
		b.clk.t = start.Add(time.Hour)
		b.st.BackfillFn = func(time.Time) ([]connector.WebhookRequest, error) { return nil, errors.New("apple down") }
		if err := b.run(); err != nil {
			t.Fatalf("one account's failure is not the job's: %v", err)
		}
		b.clk.t = start.Add(2 * time.Hour)
		b.st.BackfillFn = nil
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if got, want := b.lastSince(), start.Add(-time.Hour); !got.Equal(want) {
			t.Errorf("after a failure since %v, want last success minus 1h %v", got, want)
		}
		// A success moves it.
		b.clk.t = start.Add(5 * time.Hour)
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if got, want := b.lastSince(), start.Add(2*time.Hour-time.Hour); !got.Equal(want) {
			t.Errorf("after a success since %v, want %v", got, want)
		}
	})
}

func TestBackfillAlertsAfterThreeFailures(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		b.st.BackfillFn = func(time.Time) ([]connector.WebhookRequest, error) { return nil, errors.New("apple down") }
		for i := 1; i <= 3; i++ {
			_ = b.run()
			want := 0
			if i == 3 {
				want = 1
			}
			if n := b.alerts.count("provider.backfill_failed"); n != want {
				t.Fatalf("after %d failures: %d alerts, want %d", i, n, want)
			}
		}
		// A success resets the count: two more failures do not alert again.
		b.st.BackfillFn = nil
		_ = b.run()
		b.st.BackfillFn = func(time.Time) ([]connector.WebhookRequest, error) { return nil, errors.New("apple down") }
		_ = b.run()
		_ = b.run()
		if n := b.alerts.count("provider.backfill_failed"); n != 1 {
			t.Errorf("%d alerts, want still 1", n)
		}
	})
}

func TestBackfillOneBadItemDoesNotBlockTheOthers(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		bad := item("evt_bad")
		bad.Headers = nil // fails verification
		b.st.BackfillFn = func(time.Time) ([]connector.WebhookRequest, error) {
			return []connector.WebhookRequest{bad, item("evt_1"), item("evt_2")}, nil
		}
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 1"); n != 2 {
			t.Errorf("%d verified events, want 2", n)
		}
		if n := b.count("SELECT COUNT(*) FROM jobs WHERE kind = '" + inbound.JobProcess + "'"); n != 2 {
			t.Errorf("%d process jobs, want 2", n)
		}
		if n := b.alerts.count("provider.jws_failed"); n != 1 {
			t.Errorf("%d verification alerts, want 1", n)
		}
		if n := b.alerts.count("provider.backfill_failed"); n != 0 {
			t.Errorf("a bad item is not a failed run: %d alerts", n)
		}
	})
}

func TestBackfillSkipsConnectorsWithoutIt(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.create(fakeconn.ValidConfig)
		if err := e.svc.BackfillEvents(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if n := func() (n int) {
			_ = e.db.Read(ctx, func(q store.Querier) error {
				return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM connector_kv").Scan(&n)
			})
			return
		}(); n != 0 {
			t.Errorf("%d kv rows written for a connector that cannot backfill", n)
		}
	})
}
