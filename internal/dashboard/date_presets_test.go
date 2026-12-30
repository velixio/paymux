package dashboard

import (
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestDatePresets(t *testing.T) {
	now := time.Date(2026, 10, 24, 20, 0, 0, 0, time.UTC) // 01:30 on the 25th in India
	filters := url.Values{"app": {"app_1"}, "q": {"a b"}, "from": {"2026-10-24"}, "to": {"2026-10-24"}}
	got := datePresets("/dashboard/payments", filters, now, ist)
	want := []struct{ label, from, to string }{
		{"Today", "2026-10-25", "2026-10-25"},
		{"Yesterday", "2026-10-24", "2026-10-24"},
		{"7D", "2026-10-19", "2026-10-25"},
		{"30D", "2026-09-26", "2026-10-25"},
		{"This month", "2026-10-01", "2026-10-25"},
		{"Last month", "2026-09-01", "2026-09-30"},
		{"All time", "", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("%d presets, want %d", len(got), len(want))
	}
	for i, w := range want {
		u, err := url.Parse(got[i].Href)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if got[i].Label != w.label || q.Get("from") != w.from || q.Get("to") != w.to {
			t.Errorf("%s: %s", w.label, got[i].Href)
		}
		if u.Path != "/dashboard/payments" || q.Get("app") != "app_1" || q.Get("q") != "a b" {
			t.Errorf("%s drops a filter: %s", w.label, got[i].Href)
		}
		if got[i].Current != (w.label == "Yesterday") {
			t.Errorf("%s: current %v", w.label, got[i].Current)
		}
	}
	if filters.Get("from") != "2026-10-24" {
		t.Error("the caller's filters were changed")
	}

	current := func(now time.Time, v url.Values) (on []string) {
		for _, p := range datePresets("/x", v, now, ist) {
			if p.Current {
				on = append(on, p.Label)
			}
		}
		return on
	}
	if on := current(now, url.Values{}); len(on) != 1 || on[0] != "All time" {
		t.Errorf("no dates: %v", on)
	}
	if on := current(now, url.Values{"from": {"2026-10-02"}}); len(on) != 0 {
		t.Errorf("own dates: %v", on)
	}
	// On the 1st, Today and This month are the same day; only one is marked.
	first := time.Date(2026, 10, 1, 9, 0, 0, 0, ist)
	if on := current(first, url.Values{"from": {"2026-10-01"}, "to": {"2026-10-01"}}); len(on) != 1 || on[0] != "Today" {
		t.Errorf("on the 1st: %v", on)
	}
}

func TestListPagesHaveDatePresets(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_today", a.ID, "live", "succeeded", "ORD-1", 1000, now)
		e.seedPayment("pay_yday", a.ID, "live", "succeeded", "ORD-2", 1000, now.AddDate(0, 0, -1))
		e.seedPayment("pay_ydayf", a.ID, "live", "failed", "ORD-3", 1000, now.AddDate(0, 0, -1))
		c := e.roleClient("admin")
		for _, tc := range []struct{ path, keep string }{
			{"/dashboard/payments?status=succeeded", "status=succeeded"},
			{"/dashboard/audit?action=refund.", "action=refund."},
			{"/dashboard/logs?level=error", "level=error"},
		} {
			body := e.pageOK(c, tc.path)
			has(t, body, `<nav class="range-presets"`, ">Today</a>", ">Last month</a>")
			href := html.UnescapeString(regexpFind(t, `<a href="([^"]*)"[^>]*>Yesterday</a>`, body))
			if !strings.Contains(href, tc.keep) {
				t.Errorf("%s: Yesterday drops the filter: %s", tc.path, href)
			}
			next := e.pageOK(c, href)
			regexpFind(t, `(aria-current="page")[^>]*>Yesterday</a>`, next)
			if strings.HasPrefix(tc.path, "/dashboard/payments") {
				has(t, next, `href="/dashboard/payments/pay_yday"`)
				lacks(t, next, `href="/dashboard/payments/pay_today"`, `href="/dashboard/payments/pay_ydayf"`)
			}
		}
	})
}
