package fxref

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

var ctx = context.Background()

func fixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/fbil.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rateOf(rs []Rate, cur, date string) (string, bool) {
	for _, r := range rs {
		if r.Currency == cur && r.Date == date {
			return r.INRPerUnit, true
		}
	}
	return "", false
}

func TestParseScalesPerHundred(t *testing.T) {
	rs, err := Parse(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ cur, date, want string }{
		{"USD", "2026-11-20", "92.9699"},
		{"JPY", "2026-11-20", "0.5843"},
		{"IDR", "2026-11-20", "0.00508889"},
		{"USD", "2026-11-19", "93.3461"},
	} {
		if got, ok := rateOf(rs, c.cur, c.date); !ok || got != c.want {
			t.Errorf("%s %s = %q (found %v), want %q", c.cur, c.date, got, ok, c.want)
		}
	}
	if _, err := Parse([]byte(`[{"processRunDate":"2026-11-20 00:00:00","subProdName":"INR / 1 USD","rate":"1e999"}]`)); err == nil {
		t.Error("a non-decimal rate must be rejected")
	}
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Error("garbage must be rejected")
	}
}

type world struct {
	db   *store.DB
	inv  *invoice.Service
	svc  *Service
	now  time.Time
	hits atomic.Int32
	srv  *httptest.Server
	body []byte
}

func newWorld(t *testing.T, db *store.DB, now time.Time) *world {
	t.Helper()
	w := &world{db: db, now: now, body: fixture(t)}
	err := db.Write(ctx, func(tx store.Tx) error { return store.SeedOrg(ctx, tx, "Paymux", now) })
	if err != nil {
		t.Fatal(err)
	}
	w.inv = invoice.New(invoice.Options{DB: db, Jobs: jobs.New(db, jobs.Options{}), Now: func() time.Time { return w.now }})
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.hits.Add(1)
		if r.URL.Path != "/wasdm/refrates/fetch" || r.URL.RawQuery != "authenticated=false" {
			t.Errorf("request %q: want only authenticated=false", r.URL.String())
		}
		if r.Method != http.MethodGet || r.ContentLength > 0 {
			t.Errorf("method %s, body %d bytes", r.Method, r.ContentLength)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("credentials sent: %v", r.Header)
		}
		_, _ = rw.Write(w.body)
	}))
	t.Cleanup(w.srv.Close)
	w.svc = New(Options{DB: db, Invoices: w.inv, BaseURL: w.srv.URL + "/wasdm/refrates/fetch", Client: w.srv.Client(), Clock: func() time.Time { return w.now }})
	return w
}

func get(t *testing.T, db *store.DB, cur, date string) (store.FXRate, error) {
	t.Helper()
	var r store.FXRate
	err := db.Read(ctx, func(q store.Querier) (err error) {
		r, err = store.GetFXRate(ctx, q, store.DefaultOrgID, cur, date)
		return
	})
	return r, err
}

func TestFetchNeverOverwritesManual(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newWorld(t, db, time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)) // 14:30 IST
		if err := w.inv.SetFXRate(ctx, audit.System, "USD", "2026-11-20", "90.0000", "manual"); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if r, err := get(t, db, "USD", "2026-11-20"); err != nil || r.Rate != "90.0000" || r.Source != "manual" {
			t.Errorf("manual rate: %+v %v", r, err)
		}
		if r, err := get(t, db, "USD", "2026-11-19"); err != nil || r.Rate != "93.3461" || r.Source != "fbil" {
			t.Errorf("fbil rate of the other day: %+v %v", r, err)
		}
		if r, err := get(t, db, "JPY", "2026-11-20"); err != nil || r.Rate != "0.5843" {
			t.Errorf("jpy: %+v %v", r, err)
		}
		// Not asked for: no live invoice in RUB or AED.
		if _, err := get(t, db, "RUB", "2026-11-20"); err == nil {
			t.Error("RUB stored without a live invoice")
		}
	})
}

func TestRateJobSendsNoBuyerData(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newWorld(t, db, time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC))
		if err := w.svc.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if w.hits.Load() != 1 {
			t.Errorf("requests = %d, want 1 (the handler asserts the query and headers)", w.hits.Load())
		}
	})
}

func TestJobSchedule(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		// Before 13:30 IST nothing is fetched; afterwards once per IST day.
		w := newWorld(t, db, time.Date(2026, 11, 21, 7, 0, 0, 0, time.UTC)) // 12:30 IST
		if err := w.svc.Run(ctx); err != nil || w.hits.Load() != 0 {
			t.Fatalf("before 13:30 IST: err %v, hits %d", err, w.hits.Load())
		}
		w.now = time.Date(2026, 11, 21, 8, 30, 0, 0, time.UTC) // 14:00 IST
		if err := w.svc.Run(ctx); err != nil || w.hits.Load() != 1 {
			t.Fatalf("after 13:30 IST: err %v, hits %d", err, w.hits.Load())
		}
		// The newest stored rate is 11-20, older than today (11-21): fetches again.
		if err := w.svc.Run(ctx); err != nil || w.hits.Load() != 2 {
			t.Fatalf("still behind today: err %v, hits %d", err, w.hits.Load())
		}
		// Once a rate dated today is stored, the day is done.
		w.now = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
		if err := w.svc.Run(ctx); err != nil || w.hits.Load() != 2 {
			t.Fatalf("up to date: err %v, hits %d", err, w.hits.Load())
		}
	})
}

func TestRateForFollowsTheHolidayRule(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newWorld(t, db, time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))
		if err := w.svc.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			date, rate, rateDate string
			ok                   bool
		}{
			{"2026-11-20", "92.9699", "2026-11-20", true},
			{"2026-11-22", "", "", false}, // Sunday: nothing later is published yet
			{"2026-11-18", "", "", false}, // before every stored rate
		}
		for _, c := range cases {
			rate, rd, ok, err := w.svc.RateFor(ctx, "USD", c.date)
			if err != nil || rate != c.rate || rd != c.rateDate || ok != c.ok {
				t.Errorf("RateFor(%s) = %q %q %v %v", c.date, rate, rd, ok, err)
			}
		}
		if err := w.inv.SetFXRate(ctx, audit.System, "USD", "2026-11-23", "93.1000", SourceFBIL); err != nil {
			t.Fatal(err)
		}
		if rate, rd, ok, err := w.svc.RateFor(ctx, "USD", "2026-11-22"); err != nil || !ok || rate != "92.9699" || rd != "2026-11-20" {
			t.Errorf("Sunday after Monday's rate: %q %q %v %v", rate, rd, ok, err)
		}
		// More than 7 days after the last rate is a gap in the history, not a holiday.
		if err := w.inv.SetFXRate(ctx, audit.System, "USD", "2026-12-10", "94.0000", SourceFBIL); err != nil {
			t.Fatal(err)
		}
		if _, _, ok, err := w.svc.RateFor(ctx, "USD", "2026-12-05"); err != nil || ok {
			t.Errorf("12-05 resolved from 11-23: %v %v", ok, err)
		}
	})
}

func TestFetchSkipsRatesAlreadyStored(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newWorld(t, db, time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC))
		count := func() int {
			var rows []store.AuditRow
			if err := db.Read(ctx, func(q store.Querier) (err error) {
				rows, err = store.ListAudit(ctx, q, store.DefaultOrgID, "fx_rate.set", 1000)
				return
			}); err != nil {
				t.Fatal(err)
			}
			return len(rows)
		}
		if err := w.svc.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		first := count()
		if first == 0 {
			t.Fatal("nothing stored")
		}
		if err := w.svc.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != first {
			t.Errorf("audit entries %d after a repeat, want %d", got, first)
		}
	})
}

func TestParseSkipsUnknownProducts(t *testing.T) {
	body := `[{"processRunDate":"2026-11-20 00:00:00","subProdName":"SDR basket","rate":1.5},
		{"processRunDate":"2026-11-20 00:00:00","subProdName":"INR / 1 USD","rate":92.9699}]`
	rs, err := Parse([]byte(body))
	if err != nil || len(rs) != 1 || rs[0].Currency != "USD" {
		t.Fatalf("%v %v", rs, err)
	}
	if _, err := Parse([]byte(`[{"processRunDate":"2026-11-20 00:00:00","subProdName":"SDR basket","rate":1.5}]`)); err == nil {
		t.Error("a response with no usable row must be an error")
	}
	if _, err := Parse([]byte(`[]`)); err == nil {
		t.Error("an empty response must be an error")
	}
}

func TestImportCSV(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newWorld(t, db, time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC))
		if err := w.inv.SetFXRate(ctx, audit.System, "USD", "2026-10-02", "88.0000", "manual"); err != nil {
			t.Fatal(err)
		}
		csv := "date,currency,rate\n2026-10-01,USD,88.1000\n2026-10-02,USD,88.2000\n2026-10-01,JPY,0.5900\n"
		res, err := w.svc.ImportCSV(ctx, []byte(csv))
		if err != nil {
			t.Fatal(err)
		}
		if res.Stored != 2 || res.KeptManual != 1 {
			t.Errorf("result %+v", res)
		}
		if r, _ := get(t, db, "USD", "2026-10-01"); r.Rate != "88.1000" || r.Source != "fbil" {
			t.Errorf("imported: %+v", r)
		}
		for _, bad := range []string{"date,currency,rate\n2026-10-01,USD\n", "date,currency,rate\n01/10/2026,USD,88\n",
			"date,currency,rate\n2026-10-01,USD,abc\n", "date,currency,rate\n2026-10-01,INR,1\n", "x,y,z\n"} {
			if _, err := w.svc.ImportCSV(ctx, []byte(bad)); err == nil {
				t.Errorf("accepted %q", bad)
			}
		}
	})
}
