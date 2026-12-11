package connectors_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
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
	msg  []string
}

func (a *backfillAlerts) Raise(_ context.Context, al notify.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kind = append(a.kind, al.Kind)
	a.msg = append(a.msg, al.Message)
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

// runSince runs a backfill and returns the start of its first window.
func (b *backfillEnv) runSince() time.Time {
	b.t.Helper()
	var n int
	b.st.Locked(func() { n = len(b.st.BackfillSince) })
	if err := b.run(); err != nil {
		b.t.Fatal(err)
	}
	var got time.Time
	b.st.Locked(func() {
		if len(b.st.BackfillSince) > n {
			got = b.st.BackfillSince[n]
		}
	})
	return got
}

// cursorAccounts lists the accounts that stored a cursor.
func (b *backfillEnv) cursorAccounts() (ids []string) {
	_ = b.db.Read(ctx, func(q store.Querier) error {
		rows, err := q.QueryContext(ctx, "SELECT provider_account_id FROM connector_kv WHERE key = 'hub:backfill_cursor'")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids
}

func (b *backfillEnv) cursor() time.Time {
	b.t.Helper()
	raw, ok, err := b.svc.KV(b.pa.ID).Get(ctx, "hub:backfill_cursor")
	if err != nil || !ok {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339, string(raw))
	return t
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
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) {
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
		if got, want := b.runSince(), start.Add(-7*24*time.Hour); !got.Equal(want) {
			t.Errorf("first run since %v, want 7 days back %v", got, want)
		}
		if got := b.cursor(); !got.Equal(start) {
			t.Errorf("cursor %v, want %v", got, start)
		}
		// A failing run leaves the cursor alone: the next one asks from the same point.
		b.clk.t = start.Add(time.Hour)
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) { return nil, errors.New("apple down") }
		if err := b.run(); err != nil {
			t.Fatalf("one account's failure is not the job's: %v", err)
		}
		if got := b.cursor(); !got.Equal(start) {
			t.Errorf("cursor moved to %v by a failed run", got)
		}
		b.clk.t = start.Add(2 * time.Hour)
		b.st.BackfillFn = nil
		if got, want := b.runSince(), start.Add(-time.Hour); !got.Equal(want) {
			t.Errorf("after a failure since %v, want last success minus 1h %v", got, want)
		}
		b.clk.t = start.Add(5 * time.Hour)
		if got, want := b.runSince(), start.Add(time.Hour); !got.Equal(want) {
			t.Errorf("after a success since %v, want %v", got, want)
		}
	})
}

func TestBackfillWindowIsSlicedAndTheCursorFollowsEachSlice(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		end := b.clk.t
		since := end.Add(-72 * time.Hour) // a 3-day window: slices of 24h
		if err := b.svc.KV(b.pa.ID).Set(ctx, "hub:backfill_cursor", []byte(since.Add(time.Hour).Format(time.RFC3339)), 0); err != nil {
			t.Fatal(err)
		}
		calls := 0
		b.st.BackfillFn = func(from, to time.Time) ([]connector.WebhookRequest, error) {
			calls++
			if to.Sub(from) > 24*time.Hour {
				t.Errorf("window %v..%v is longer than a day", from, to)
			}
			if calls == 2 {
				return nil, errors.New("too many pages")
			}
			return nil, nil
		}
		_ = b.run()
		if want := since.Add(24 * time.Hour); !b.cursor().Equal(want) {
			t.Errorf("cursor %v, want the end of the first slice %v", b.cursor(), want)
		}
		if calls != 2 {
			t.Errorf("%d calls, want the run to stop at the failed slice", calls)
		}
		// The next run resumes there and goes to the end.
		b.st.BackfillFn = nil
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if !b.cursor().Equal(end) {
			t.Errorf("cursor %v, want %v", b.cursor(), end)
		}
	})
}

func TestBackfillAlertsOncePerOutage(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		down := func(time.Time, time.Time) ([]connector.WebhookRequest, error) { return nil, errors.New("apple down") }
		b.st.BackfillFn = down
		for i := 1; i <= 5; i++ {
			_ = b.run()
			want := 0
			if i >= 3 {
				want = 1
			}
			if n := b.alerts.count("provider.backfill_failed"); n != want {
				t.Fatalf("after %d failures: %d alerts, want %d", i, n, want)
			}
		}
		// A success ends the outage; three more failures raise a second alert.
		b.st.BackfillFn = nil
		_ = b.run()
		b.st.BackfillFn = down
		for i := 0; i < 3; i++ {
			_ = b.run()
		}
		if n := b.alerts.count("provider.backfill_failed"); n != 2 {
			t.Errorf("%d alerts, want 2", n)
		}
		for _, m := range b.alerts.msg {
			if strings.ContainsAny(m, "0123456789") || strings.Contains(m, "apple down") {
				t.Errorf("alert message %q must be stable: no counts or error text", m)
			}
		}
	})
}

func TestBackfillPanicInOneAccountDoesNotEndTheSweep(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		if _, err := b.svc.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{
			Connector: b.st.Name, Name: "second", Mode: "test", Config: json.RawMessage(fakeconn.ValidConfig), AppID: "app_1"}); err != nil {
			t.Fatal(err)
		}
		first := true
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) {
			if first {
				first = false
				panic("boom")
			}
			return nil, nil
		}
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		var accounts = map[string]bool{}
		for _, id := range b.cursorAccounts() {
			accounts[id] = true
		}
		if len(accounts) != 1 {
			t.Errorf("%d accounts finished, want the one that did not panic", len(accounts))
		}
	})
}

func TestBackfillFailedVerificationKeepsTheCursorUntilItIsFixed(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		start := b.clk.t
		if err := b.run(); err != nil { // first run: cursor at start
			t.Fatal(err)
		}
		b.clk.t = start.Add(2 * time.Hour)
		broken := true
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) {
			bad := item("evt_bad")
			if broken {
				bad.Headers = nil // fails verification
			}
			return []connector.WebhookRequest{bad, item("evt_1"), item("evt_2")}, nil
		}
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		// The others went in; the cursor did not move past the bad one.
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 1"); n != 2 {
			t.Errorf("%d verified events, want 2: a bad item must not block the others", n)
		}
		if got := b.cursor(); !got.Equal(start) {
			t.Errorf("cursor %v, want it kept at %v", got, start)
		}
		if n := b.alerts.count("provider.jws_failed"); n != 1 {
			t.Errorf("%d verification alerts, want 1", n)
		}
		// The next run (still broken) does not alert again; once fixed it ingests the item and advances.
		b.clk.t = start.Add(3 * time.Hour)
		_ = b.run()
		if n := b.alerts.count("provider.jws_failed"); n != 1 {
			t.Errorf("%d verification alerts after a second run, want still 1", n)
		}
		broken = false
		b.clk.t = start.Add(4 * time.Hour)
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 1"); n != 3 {
			t.Errorf("%d verified events, want 3 with the recovered item", n)
		}
		if got := b.cursor(); !got.Equal(b.clk.t) {
			t.Errorf("cursor %v, want %v", got, b.clk.t)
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

// An item that can never be verified would hold the cursor for up to 180 days.
// After 24 failing runs in a row it is kept as evidence, announced once, and
// the cursor moves past it.
func TestBackfillSkipsAnItemAfterTwentyFourFailingRuns(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		start := b.clk.t
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) {
			bad := item("evt_bad")
			bad.Headers = nil // never verifies
			return []connector.WebhookRequest{bad, item("evt_after")}, nil
		}
		for i := 1; i <= 23; i++ {
			b.clk.t = start.Add(time.Duration(i) * time.Hour)
			_ = b.run()
			if got := b.cursor(); !got.Equal(start) {
				t.Fatalf("run %d: cursor %v moved from %v before the item was given up", i, got, start)
			}
		}
		if n := b.alerts.count("provider.backfill_item_skipped"); n != 0 {
			t.Fatalf("%d skip alerts before the 24th failing run", n)
		}
		b.clk.t = start.Add(24 * time.Hour)
		if err := b.run(); err != nil {
			t.Fatalf("the run that gives the item up: %v", err)
		}
		if got := b.cursor(); !got.Equal(b.clk.t) {
			t.Errorf("cursor %v, want it moved to %v", got, b.clk.t)
		}
		if n := b.alerts.count("provider.backfill_item_skipped"); n != 1 {
			t.Errorf("%d skip alerts, want 1", n)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 0"); n < 1 {
			t.Errorf("%d unverified events kept as evidence", n)
		}
		if n := b.count("SELECT COUNT(*) FROM provider_events WHERE verified = 1"); n != 1 {
			t.Errorf("%d verified events, want evt_after", n)
		}

		// Read again (the window overlaps by an hour), it neither stalls nor alerts again.
		for i := 25; i <= 27; i++ {
			b.clk.t = start.Add(time.Duration(i) * time.Hour)
			if err := b.run(); err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
			if got := b.cursor(); !got.Equal(b.clk.t) {
				t.Errorf("run %d: cursor %v, want %v", i, got, b.clk.t)
			}
		}
		if n := b.alerts.count("provider.backfill_item_skipped"); n != 1 {
			t.Errorf("%d skip alerts after more runs, want 1", n)
		}
	})
}

// The count is of consecutive runs: an item that verifies in between starts over.
func TestBackfillCountsConsecutiveFailuresOfAnItem(t *testing.T) {
	each2(t, func(t *testing.T, b *backfillEnv) {
		start := b.clk.t
		if err := b.run(); err != nil {
			t.Fatal(err)
		}
		broken := true
		b.st.BackfillFn = func(time.Time, time.Time) ([]connector.WebhookRequest, error) {
			flaky := item("evt_flaky")
			if broken {
				flaky.Headers = nil
			}
			return []connector.WebhookRequest{flaky}, nil
		}
		hour := 0
		runs := func(n int, isBroken bool) {
			broken = isBroken
			for i := 0; i < n; i++ {
				hour++
				b.clk.t = start.Add(time.Duration(hour) * time.Hour)
				_ = b.run()
			}
		}
		runs(20, true)
		runs(1, false) // verifies once: the count ends
		if got := b.cursor(); !got.Equal(b.clk.t) {
			t.Fatalf("cursor %v, want %v after the item verified", got, b.clk.t)
		}
		runs(20, true)
		if n := b.alerts.count("provider.backfill_item_skipped"); n != 0 {
			t.Errorf("%d skip alerts for an item that never failed 24 runs in a row", n)
		}
	})
}
