package vpncheck_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/outbound/telegramtest"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/vpncheck"
)

var ctx = context.Background()

const buyer = "203.0.113.24"

type country struct{}

func (country) Lookup(context.Context, string) (iprep.Info, error) {
	return iprep.Info{Country: "IN"}, nil
}

type mailbox struct {
	mu   sync.Mutex
	sent []notify.Message
}

func (m *mailbox) Send(_ context.Context, msg notify.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	return nil
}

type alerts struct{ raised []notify.Alert }

func (a *alerts) Raise(_ context.Context, al notify.Alert) error {
	a.raised = append(a.raised, al)
	return nil
}

type env struct {
	*testing.T
	db     *store.DB
	svc    *vpncheck.Service
	q      *jobs.Queue
	mail   *mailbox
	tg     *telegramtest.Fake
	alerts *alerts
	now    time.Time
	mu     sync.Mutex
	close  func() // takes vpnapi.io down
	status int    // what vpnapi.io answers
	body   string // "" is a VPN
	key    string // the key it last saw
	calls  int
}

func newEnv(t *testing.T, db *store.DB, envKey string, fallback iprep.Looker) *env {
	t.Helper()
	e := &env{T: t, db: db, mail: &mailbox{}, tg: telegramtest.New(), alerts: &alerts{}, now: time.Date(2027, 1, 15, 22, 0, 0, 0, time.UTC), status: 200}
	if _, err := core.Bootstrap(ctx, db, settings.New(db)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls++
		e.key = r.URL.Query().Get("key")
		w.WriteHeader(e.status)
		if e.body == "" {
			e.body = `{"security":{"vpn":true},"location":{"country_code":"US"}}`
		}
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(srv.Close)
	e.close = srv.Close
	box, err := secrets.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	clock, log := func() time.Time { return e.now }, slog.New(slog.DiscardHandler)
	e.q = jobs.New(db, jobs.Options{Clock: clock, Logger: log})
	out := outbound.New(outbound.Options{DB: db, Queue: e.q, Box: box, Mailer: e.mail, Now: clock, Logger: log, NotificationClient: &http.Client{Transport: e.tg}})
	out.Register()
	if err := out.SaveNotificationConfig(ctx, store.DefaultOrgID, "live", outbound.NotificationConfig{Email: "ops@example.com", EmailEnabled: true,
		TelegramChatID: "-100123", TelegramEnabled: true}, "123456:ABC_def"); err != nil {
		t.Fatal(err)
	}
	e.svc = vpncheck.New(vpncheck.Options{DB: db, Box: box, EnvKey: envKey, Fallback: fallback, Notify: out, Alerts: e.alerts,
		BaseURL: srv.URL + "/", Client: srv.Client(), Now: clock, Logger: log})
	return e
}

func (e *env) save(on bool, key string, limit int) {
	e.Helper()
	if err := e.svc.Save(ctx, audit.System, on, key, limit); err != nil {
		e.Fatal(err)
	}
}

func (e *env) look() (iprep.Info, error) { return e.svc.Lookup(ctx, buyer) }

func (e *env) state() vpncheck.Status {
	e.Helper()
	st, err := e.svc.Status(ctx)
	if err != nil {
		e.Fatal(err)
	}
	return st
}

// warned runs the queued notices and checks how many went to each channel.
func (e *env) warned(want int, text string) {
	e.Helper()
	if _, err := e.q.RunOnce(ctx); err != nil {
		e.Fatal(err)
	}
	tg := e.tg.Sent()
	if len(tg) != want || len(e.mail.sent) != want || len(e.alerts.raised) != want {
		e.Fatalf("%d Telegram, %d email, %d alerts, want %d", len(tg), len(e.mail.sent), len(e.alerts.raised), want)
	}
	if want > 0 && (!strings.Contains(tg[want-1].Text, text) || !strings.Contains(e.mail.sent[want-1].Text, text)) {
		e.Fatalf("warning %q, want %q", tg[want-1].Text, text)
	}
}

func each(t *testing.T, envKey string, fallback iprep.Looker, f func(e *env)) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) { f(newEnv(t, db, envKey, fallback)) })
}

func TestTheEnvironmentKeyWorksUntilOneIsSaved(t *testing.T) {
	each(t, "env-key", country{}, func(e *env) {
		if info, err := e.look(); err != nil || !info.VPN || !info.VPNChecked || e.key != "env-key" {
			e.Fatalf("%+v %v key %q", info, err, e.key)
		}
		e.save(true, "saved-key", 5000)
		if st := e.state(); st.Used != 0 || st.Left != 5000 || !st.KeySaved {
			e.Fatalf("another key has its own count: %+v", st)
		}
		if _, err := e.look(); err != nil || e.key != "saved-key" {
			e.Fatalf("%v key %q", err, e.key)
		}
		e.save(true, "", 5000) // blank keeps it
		if _, err := e.look(); err != nil || e.key != "saved-key" || e.state().Used != 2 {
			e.Fatalf("%v key %q %+v", err, e.key, e.state())
		}
		var c store.VPNCheck
		if err := e.db.Read(ctx, func(q store.Querier) (err error) { c, err = store.GetVPNCheck(ctx, q, store.DefaultOrgID); return }); err != nil ||
			len(c.APIKeyEnc) == 0 || strings.Contains(string(c.APIKeyEnc), "saved-key") {
			e.Fatalf("the key is not encrypted: %v", err)
		}
	})
}

func TestOffAsksOnlyForTheCountry(t *testing.T) {
	each(t, "env-key", country{}, func(e *env) {
		e.save(false, "", 1000)
		if info, err := e.look(); err != nil || info.Country != "IN" || info.VPNChecked || e.calls != 0 {
			e.Fatalf("%+v %v, %d calls", info, err, e.calls)
		}
		if vpn, known := e.svc.LookupState(ctx); vpn || !known {
			e.Fatalf("state %v %v", vpn, known)
		}
		if err := e.svc.Test(ctx); err != nil || e.calls != 1 {
			e.Fatalf("a key can be tried while off: %v", err)
		}
	})
	each(t, "", nil, func(e *env) {
		if vpn, known := e.svc.LookupState(ctx); vpn || known {
			e.Fatalf("nothing set: %v %v", vpn, known)
		}
		for _, bad := range []struct {
			key   string
			limit int
		}{{"", 1000}, {"a b", 1000}, {"k", 0}} {
			if err := e.svc.Save(ctx, audit.System, true, bad.key, bad.limit); err == nil {
				e.Errorf("saved %+v", bad)
			}
		}
	})
}

func TestWarnsWhenTheLimitIsNear(t *testing.T) {
	each(t, "env-key", nil, func(e *env) {
		e.save(true, "", 10)
		for range 9 {
			_, _ = e.look()
		}
		e.warned(0, "") // exactly 10% left
		_, _ = e.look()
		e.warned(1, "used 10 of its 10")
		_, _ = e.look()
		e.warned(1, "used 10 of its 10") // once a day
		if st := e.state(); st.Left != 0 || st.Used != 11 {
			e.Fatalf("%+v", st)
		}
		e.now = e.now.Add(3 * time.Hour) // past 00:00 UTC
		if st := e.state(); st.Used != 0 || st.Left != 10 {
			e.Fatalf("a new day: %+v", st)
		}
	})
}

func TestWarnsOfARefusedKeyTheLimitAndAnOutage(t *testing.T) {
	each(t, "env-key", country{}, func(e *env) {
		e.status, e.body = 403, `{"message": "Invalid API key."}`
		for range 2 {
			if info, err := e.look(); err != nil || info.Country != "IN" || info.VPNChecked {
				e.Fatalf("fallback: %+v %v", info, err)
			}
		}
		e.warned(1, "refused the API key")
		if st := e.state(); st.Used != 0 || !strings.Contains(st.LastError, "Invalid API key") {
			e.Fatalf("%+v", st)
		}
		e.status, e.body = 429, `{"message":"limit"}`
		_, _ = e.look()
		e.warned(2, "daily lookup limit is reached")
		if st := e.state(); !st.LimitReached || st.Left != 0 {
			e.Fatalf("%+v", st)
		}
		e.status, e.body = 200, ""
		_, _ = e.look()
		if st := e.state(); st.LimitReached || st.LastError != "" || st.Used != 1 {
			e.Fatalf("working again: %+v", st)
		}
		e.status, e.body = 502, "down"
		_, _ = e.look()
		_, _ = e.look()
		e.warned(2, "daily lookup limit is reached")
		_, _ = e.look()
		e.warned(3, "last 3 VPN lookups failed")
	})
}

func TestLookupsAtOnceAreAllCounted(t *testing.T) {
	each(t, "env-key", nil, func(e *env) {
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				_, _ = e.svc.Lookup(ctx, buyer)
			})
		}
		wg.Wait()
		if st := e.state(); st.Used != 12 {
			e.Fatalf("counted %d of 12", st.Used)
		}
	})
}

func TestAnOutageNeverShowsTheKey(t *testing.T) {
	each(t, "env-secret-key", nil, func(e *env) {
		e.close()
		for range 3 {
			if _, err := e.look(); err == nil || strings.Contains(err.Error(), "secret-key") {
				e.Fatalf("error %v", err)
			}
		}
		e.warned(1, "last 3 VPN lookups failed")
		for _, text := range []string{e.state().LastError, e.tg.Sent()[0].Text, e.mail.sent[0].Text, e.alerts.raised[0].Message} {
			if text == "" || strings.Contains(text, "secret-key") {
				e.Errorf("shown: %q", text)
			}
		}
	})
}

func TestTheEnvironmentKeyIsSavedOnlyWhenNothingWasSetUp(t *testing.T) {
	each(t, "env-key", nil, func(e *env) {
		_, _ = e.look() // counted before the import, with the same key
		for i, want := range []bool{true, false} {
			if saved, err := e.svc.ImportEnvKey(ctx); err != nil || saved != want {
				e.Fatalf("import %d: %v %v", i, saved, err)
			}
		}
		if st := e.state(); !st.On || !st.KeySaved || st.Used != 1 || st.DailyLimit != 1000 {
			e.Fatalf("%+v", st)
		}
		if _, err := e.look(); err != nil || e.key != "env-key" {
			e.Fatalf("%v key %q", err, e.key)
		}
		e.save(true, "own-key", 5000)
		if saved, err := e.svc.ImportEnvKey(ctx); err != nil || saved {
			e.Fatalf("replaced a saved key: %v %v", saved, err)
		}
		if _, err := e.look(); err != nil || e.key != "own-key" {
			e.Fatalf("%v key %q", err, e.key)
		}
	})
	each(t, "env-key", nil, func(e *env) {
		e.save(false, "", 1000)
		if saved, err := e.svc.ImportEnvKey(ctx); err != nil || saved || e.state().On {
			e.Fatalf("turned on what was saved as off: %v %v", saved, err)
		}
	})
	each(t, "", nil, func(e *env) {
		if saved, err := e.svc.ImportEnvKey(ctx); err != nil || saved {
			e.Fatalf("nothing to import: %v %v", saved, err)
		}
	})
}
