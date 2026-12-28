package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/vpncheck"
)

func TestVPNCheckSettings(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		answer := func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"security":{"vpn":false},"location":{"country_code":"US"}}`))
		}
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
		t.Cleanup(api.Close)
		e := newEnv(t, db, func(o *Options) {
			o.VPNCheck = vpncheck.New(vpncheck.Options{DB: o.DB, Box: o.Box, Notify: o.Outbound, BaseURL: api.URL + "/", Client: api.Client(), Now: o.Now})
		})
		const path = "/dashboard/settings/vpn-check"
		admin, viewer := e.roleClient("admin"), e.roleClient("viewer")
		body := e.pageOK(admin, path)
		has(t, body, "Off: no API key", "The Alerts page only.", `href="/dashboard/settings/vpn-check" class="active"`, `value="1000"`)
		lacks(t, body, "Test key")
		lacks(t, e.pageOK(viewer, path), "<form method=\"post\" action=\""+path)
		tok := csrfOf(t, body)

		r, out := e.post(admin, path, url.Values{"csrf": {tok}, "enabled": {"1"}, "daily_limit": {"1000"}})
		if r.StatusCode != 400 {
			t.Fatalf("on without a key: %d", r.StatusCode)
		}
		has(t, out, "enter an API key before turning the VPN check on")
		if r, out = e.post(admin, path, url.Values{"csrf": {tok}, "enabled": {"1"}, "daily_limit": {"10000"}, "api_key": {"vpn-secret-1"}}); r.StatusCode != 303 {
			t.Fatalf("save: %d\n%s", r.StatusCode, out)
		}
		body = e.pageOK(admin, path)
		has(t, body, "<dd>On</dd>", "0 of 10,000 used, 10,000 left", "Set — leave blank to keep", "Test key")
		lacks(t, body, "vpn-secret-1")

		if r, _ = e.post(admin, path+"/test", url.Values{"csrf": {tok}}); r.StatusCode != 303 || r.Header.Get("Location") != path+"?vpn_test=ok" {
			t.Fatalf("test: %d %q", r.StatusCode, r.Header.Get("Location"))
		}
		has(t, e.pageOK(admin, path+"?vpn_test=ok"), "The key works.", "1 of 10,000 used, 9,999 left")
		answer = func(w http.ResponseWriter) { http.Error(w, `{"message":"Invalid API key."}`, http.StatusForbidden) }
		if r, out = e.post(admin, path+"/test", url.Values{"csrf": {tok}}); r.StatusCode != 400 {
			t.Fatalf("refused key: %d", r.StatusCode)
		}
		has(t, out, "vpnapi.io refused the API key", "Last problem")
		if r, _ = e.post(viewer, path, url.Values{"csrf": {csrfOf(t, e.pageOK(viewer, "/dashboard/account"))}, "daily_limit": {"5"}}); r.StatusCode != 403 {
			t.Fatalf("viewer saved: %d", r.StatusCode)
		}
		var aud []store.AuditRow
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			aud, err = store.ListAudit(ctx, q, store.DefaultOrgID, "vpn_check.update", 10)
			return
		}); err != nil || len(aud) != 1 {
			t.Fatalf("audit %+v %v", aud, err)
		}
	})
}
