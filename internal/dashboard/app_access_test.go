package dashboard

import (
	"fmt"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/pkg/connector"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestScopedUserNavHidesOrgPages(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("shop")
		admin := e.roleClient("admin")
		id, secret := e.seedUser("scoped@example.com", "operator", true)
		if err := db.SetUserAppAccess(ctx, id, "apps", []string{app.ID}); err != nil {
			t.Fatal(err)
		}
		c := e.client()
		e.loginAs(c, "scoped@example.com", secret, false)
		has(t, e.pageOK(admin, "/dashboard/overview"), "/dashboard/providers")
		body := e.pageOK(c, "/dashboard/overview")
		lacks(t, body, "/dashboard/providers", "/dashboard/audit", "/dashboard/settings")
		has(t, body, "/dashboard/payments")
	})
}

func TestScopedUserOrgPagesForbidden(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("shop")
		admin := e.roleClient("admin")
		id, secret := e.seedUser("scoped@example.com", "operator", true)
		if err := db.SetUserAppAccess(ctx, id, "apps", []string{app.ID}); err != nil {
			t.Fatal(err)
		}
		c := e.client()
		e.loginAs(c, "scoped@example.com", secret, false)
		for _, p := range []string{"reconciliation", "reports", "alerts", "audit", "providers", "settings",
			"tax-entities", "fx", "appearance", "users", "roles", "update"} {
			path := "/dashboard/" + p
			if r, body := e.get(c, path); r.StatusCode != 403 {
				t.Errorf("scoped GET %s = %d, want 403\n%s", p, r.StatusCode, body)
			}
			// /update answers 404 when no updater is configured; it is still not refused.
			if r, body := e.get(admin, path); r.StatusCode != 200 && !(p == "update" && r.StatusCode == 404) {
				t.Errorf("admin GET %s = %d, want 200\n%s", p, r.StatusCode, body)
			}
		}
		tok := csrfOfPage(t, e, c)
		for _, p := range []string{"apps", "users/usr_x/role", "providers/x/hold", "settings/routing", "fx", "tax-entities", "reconciliation/run"} {
			if r, _ := e.post(c, "/dashboard/"+p, url.Values{"csrf": {tok}}); r.StatusCode != 403 {
				t.Errorf("scoped POST %s = %d, want 403", p, r.StatusCode)
			}
		}
		// Apps stay reachable for a scoped user.
		e.pageOK(c, "/dashboard/payments")
	})
}

func TestScopedUserWithNoAppsStillLoadsOverview(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedApp("shop")
		id, secret := e.seedUser("none@example.com", "operator", true)
		if err := db.SetUserAppAccess(ctx, id, "apps", nil); err != nil {
			t.Fatal(err)
		}
		c := e.client()
		e.loginAs(c, "none@example.com", secret, false)
		if r, _ := e.get(c, "/dashboard/audit"); r.StatusCode != 403 {
			t.Errorf("GET audit = %d, want 403", r.StatusCode)
		}
		e.pageOK(c, "/dashboard/overview")
	})
}

func TestAdminSetsUserApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("shop")
		other := e.seedApp("blog")
		admin := e.roleClient("admin")
		ops, _ := e.seedUser("ops@example.com", "operator", true)
		adminID := "usr_admin"
		tok := csrfOfPage(t, e, admin)
		page := e.pageOK(admin, "/dashboard/users/"+ops)
		has(t, page, "/dashboard/users/"+ops+"/apps", `name="scope"`, `name="app"`, "Save access")
		lacks(t, e.pageOK(admin, "/dashboard/users"), "/dashboard/users/"+ops+"/apps")              // the list only links to Manage
		lacks(t, e.pageOK(admin, "/dashboard/users/"+adminID), "/dashboard/users/"+adminID+"/apps") // admins always see every app

		r, body := e.post(admin, "/dashboard/users/"+ops+"/apps", url.Values{"csrf": {tok}, "scope": {"apps"}, "app": {app.ID}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/users/"+ops+"?n=apps" {
			t.Fatalf("set = %d %q\n%s", r.StatusCode, r.Header.Get("Location"), body)
		}
		u, err := db.UserByID(ctx, ops)
		if err != nil || u.AppScope != "apps" {
			t.Fatalf("scope = %q, %v", u.AppScope, err)
		}
		ids, _ := db.UserAppIDs(ctx, ops)
		if len(ids) != 1 || ids[0] != app.ID {
			t.Fatalf("apps = %v", ids)
		}
		var rows []store.AuditRow
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			rows, err = store.ListAudit(ctx, q, "org_default", "user.app_access", 10)
			return
		}); err != nil || len(rows) != 1 || rows[0].Target != ops {
			t.Fatalf("audit = %+v, %v", rows, err)
		}
		has(t, e.pageOK(admin, "/dashboard/users"), "Shop")

		// Unknown scope and unknown app are refused, state unchanged.
		if r, _ := e.post(admin, "/dashboard/users/"+ops+"/apps", url.Values{"csrf": {tok}, "scope": {"some"}}); r.StatusCode != 400 {
			t.Errorf("bad scope = %d", r.StatusCode)
		}
		if r, _ := e.post(admin, "/dashboard/users/"+ops+"/apps", url.Values{"csrf": {tok}, "scope": {"apps"}, "app": {"app_nope"}}); r.StatusCode != 400 {
			t.Errorf("unknown app = %d", r.StatusCode)
		}
		ids, _ = db.UserAppIDs(ctx, ops)
		if len(ids) != 1 || ids[0] != app.ID {
			t.Errorf("apps changed: %v", ids)
		}
		// Back to all.
		if r, _ := e.post(admin, "/dashboard/users/"+ops+"/apps", url.Values{"csrf": {tok}, "scope": {"all"}, "app": {other.ID}}); r.StatusCode != 303 {
			t.Errorf("all = %d", r.StatusCode)
		}
		if u, _ := db.UserByID(ctx, ops); u.AppScope != "all" {
			t.Errorf("scope = %q", u.AppScope)
		}

		// An admin cannot be restricted.
		r, body = e.post(admin, "/dashboard/users/"+adminID+"/apps", url.Values{"csrf": {tok}, "scope": {"apps"}, "app": {app.ID}})
		if r.StatusCode != 400 || !strings.Contains(body, "Admins always see every app.") {
			t.Errorf("admin restrict = %d\n%s", r.StatusCode, body)
		}
		if u, _ := db.UserByID(ctx, adminID); u.AppScope != "all" {
			t.Errorf("admin scope = %q", u.AppScope)
		}
	})
}

// scopedTo makes a signed-in client limited to the given apps.
func (e *env) scopedTo(email, role string, apps ...string) *http.Client {
	e.t.Helper()
	id, secret := e.seedUser(email, role, true)
	if err := e.db.SetUserAppAccess(ctx, id, "apps", apps); err != nil {
		e.t.Fatal(err)
	}
	c := e.client()
	e.loginAs(c, email, secret, false)
	return c
}

func TestScopedUserListsOnlyTheirApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		l := logsOf(t, db)
		e := newEnv(t, db, func(o *Options) { o.LogDB = l; o.PageSize = 50 })
		e.enableSubscriptions()
		a, ta := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN)
		_ = ta
		pa, st := e.disputeAccount(a, true)
		pb, stb := e.disputeAccount(b, true)
		payA, payB := e.payVia(a, 12345, "INR", intraB2C, pa.ID), e.payVia(b, 99900, "INR", intraB2C, pb.ID)
		dA := e.openDispute(st, pa, payA, "dsp_a", connector.DisputeNeedsResponse, e.clk.Now().Add(24*time.Hour))
		dB := e.openDispute(stb, pb, payB, "dsp_b", connector.DisputeNeedsResponse, e.clk.Now().Add(24*time.Hour))
		e.seedCustomer("cus_a", a.ID, "live", "ann@example.com")
		e.seedCustomer("cus_b", b.ID, "live", "bob@example.com")
		e.seedSub("sub_a", a.ID, "cus_a", "live", "active", nil)
		e.seedSub("sub_b", b.ID, "cus_b", "live", "active", nil)
		linkA, linkB := e.seedLink(a, "live", nil), e.seedLink(b, "live", nil)
		invA, invB := e.invoicesOf(payA.ID)[0], e.invoicesOf(payB.ID)[0]
		if err := l.Write(ctx, func(tx store.Tx) error {
			return store.InsertLogs(ctx, tx, []store.LogRow{
				{ID: "log_a1", At: e.clk.Now(), Level: "error", Kind: "app", Component: "x", Msg: "A broke", OrgID: store.DefaultOrgID, AppID: a.ID},
				{ID: "log_b1", At: e.clk.Now(), Level: "error", Kind: "app", Component: "x", Msg: "B broke", OrgID: store.DefaultOrgID, AppID: b.ID},
				{ID: "log_w1", At: e.clk.Now(), Level: "error", Kind: "app", Component: "x", Msg: "process wide"},
			})
		}); err != nil {
			t.Fatal(err)
		}

		// A role that may read logs, so the scoped user reaches the Logs page.
		admin := e.roleClient("admin")
		tok := e.authedCSRF(admin)
		if r, _ := e.post(admin, "/dashboard/roles", url.Values{"name": {"support"}, "action": {"payment.read", "logs.read", "settings.read"}, "csrf": {tok}}); r.StatusCode != 303 {
			t.Fatalf("create role: %d", r.StatusCode)
		}
		c := e.scopedTo("scoped@example.com", "support", a.ID)

		type page struct {
			path        string
			mine, other string
		}
		pages := []page{
			{"/dashboard/payments", "/dashboard/payments/" + payA.ID, "/dashboard/payments/" + payB.ID},
			{"/dashboard/subscriptions", "/dashboard/subscriptions/sub_a", "/dashboard/subscriptions/sub_b"},
			{"/dashboard/invoices", "/dashboard/invoices/" + invA.ID, "/dashboard/invoices/" + invB.ID},
			{"/dashboard/payment-links", linkA.ID, linkB.ID},
			{"/dashboard/disputes", "/dashboard/disputes/" + dA.ID, "/dashboard/disputes/" + dB.ID},
			{"/dashboard/logs", "log_a1", "log_b1"},
			{"/dashboard/apps", a.Name, b.Name},
		}
		for _, p := range pages {
			body := e.pageOK(c, p.path)
			has(t, body, p.mine)
			lacks(t, body, p.other)
			if p.path != "/dashboard/apps" && p.path != "/dashboard/logs" {
				// B's id as the filter shows no rows, and never falls back to all.
				if r, body := e.get(c, p.path+"?app="+b.ID); r.StatusCode == 200 {
					lacks(t, body, p.mine, p.other)
				}
			}
		}
		lacks(t, e.pageOK(c, "/dashboard/logs"), "process wide")
		has(t, e.pageOK(admin, "/dashboard/logs"), "log_a1", "log_b1", "process wide")
		has(t, e.pageOK(admin, "/dashboard/logs"), "log_a1", "log_b1", "process wide")
		// The dispute badge counts A's alone.
		has(t, e.pageOK(admin, "/dashboard/payments"), `data-count="2"`)
		body := e.pageOK(c, "/dashboard/payments")
		has(t, body, `data-count="1"`)
		lacks(t, body, `data-count="2"`)

		// Totals equal A's alone.
		_, mine := e.get(c, "/dashboard/overview/revenue.csv?range=7d")
		_, wantA := e.get(admin, "/dashboard/overview/revenue.csv?range=7d&app="+a.ID)
		_, all := e.get(admin, "/dashboard/overview/revenue.csv?range=7d")
		if mine != wantA || mine == all || !strings.Contains(mine, "123.45") || strings.Contains(mine, "999.00") {
			t.Errorf("revenue csv for the scoped user:\n%s\nwant app A's:\n%s\nall:\n%s", mine, wantA, all)
		}
		_, mine = e.get(c, "/dashboard/analytics/countries.csv?range=7d")
		_, wantA = e.get(admin, "/dashboard/analytics/countries.csv?range=7d&app="+a.ID)
		_, all = e.get(admin, "/dashboard/analytics/countries.csv?range=7d")
		if mine != wantA || mine == all {
			t.Errorf("analytics csv for the scoped user:\n%s\nwant app A's:\n%s\nall:\n%s", mine, wantA, all)
		}
		has(t, e.pageOK(c, "/dashboard/overview"), a.Name)
		lacks(t, e.pageOK(c, "/dashboard/overview"), b.Name)
		if r, _ := e.get(c, "/dashboard/analytics?app="+b.ID); r.StatusCode != 400 {
			t.Errorf("analytics for another app = %d, want 400 like an unknown app", r.StatusCode)
		}

		// A scoped user with no apps sees none of either.
		none := e.scopedTo("none@example.com", "support")
		for _, p := range pages {
			body := e.pageOK(none, p.path)
			lacks(t, body, p.mine, p.other)
		}
		lacks(t, e.pageOK(none, "/dashboard/payments"), `data-count=`)
		_, csv := e.get(none, "/dashboard/overview/revenue.csv?range=7d")
		lacks(t, csv, "123.45", "999.00")
	})
}

// opsRole creates a custom role that may use every by-id route; it returns the admin client that made it.
func (e *env) opsRole() *http.Client {
	e.t.Helper()
	admin := e.roleClient("admin")
	tok := e.authedCSRF(admin)
	acts := []string{"payment.create", "payment.read", "payment.cancel", "refund.create", "refund.read", "dispute.manage", "webhook.replay",
		"invoice.reissue", "settings.read", "settings.write", "api_key.create", "provider_account.manage", "logs.read"}
	if r, _ := e.post(admin, "/dashboard/roles", url.Values{"name": {"ops"}, "action": acts, "csrf": {tok}}); r.StatusCode != 303 {
		e.t.Fatalf("create role: %d", r.StatusCode)
	}
	return admin
}

func countOf(t *testing.T, db *store.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }); err != nil {
		t.Fatal(err)
	}
	return n
}

// A record of an app the user may not see answers exactly like a missing one,
// on every by-id route, and is left untouched.
func TestScopedUserCannotOpenOtherAppRecords(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		l := logsOf(t, db)
		e := newEnv(t, db, func(o *Options) { o.LogDB = l; o.PageSize = 50 })
		e.enableSubscriptions()
		a, _ := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN)
		pa, st := e.disputeAccount(a, true)
		pb, stb := e.disputeAccount(b, true)
		payA, payB := e.payVia(a, 12345, "INR", intraB2C, pa.ID), e.payVia(b, 99900, "INR", intraB2C, pb.ID)
		dA := e.openDispute(st, pa, e.payVia(a, 5000, "INR", intraB2C, pa.ID), "dsp_a", connector.DisputeNeedsResponse, e.clk.Now().Add(24*time.Hour))
		dB := e.openDispute(stb, pb, e.payVia(b, 5000, "INR", intraB2C, pb.ID), "dsp_b", connector.DisputeNeedsResponse, e.clk.Now().Add(24*time.Hour))
		e.seedCustomer("cus_a", a.ID, "live", "ann@example.com")
		e.seedCustomer("cus_b", b.ID, "live", "bob@example.com")
		e.seedSub("sub_a", a.ID, "cus_a", "live", "active", nil)
		e.seedSub("sub_b", b.ID, "cus_b", "live", "active", nil)
		linkA, linkB := e.seedLink(a, "live", nil), e.seedLink(b, "live", nil)
		invA, invB := e.invoicesOf(payA.ID)[0], e.invoicesOf(payB.ID)[0]
		e.refundSucceeded(payA, 1000)
		e.refundSucceeded(payB, 1000)
		e.runJobs()
		cnA, cnB := e.creditNotesOf(payA.ID)[0], e.creditNotesOf(payB.ID)[0]
		if err := l.Write(ctx, func(tx store.Tx) error {
			return store.InsertLogs(ctx, tx, []store.LogRow{
				{ID: "log_a1", At: e.clk.Now(), Level: "error", Kind: "app", Component: "x", Msg: "A broke", OrgID: store.DefaultOrgID, AppID: a.ID},
				{ID: "log_b1", At: e.clk.Now(), Level: "error", Kind: "app", Component: "x", Msg: "B broke", OrgID: store.DefaultOrgID, AppID: b.ID},
			})
		}); err != nil {
			t.Fatal(err)
		}
		e.opsRole()
		c := e.scopedTo("scoped@example.com", "ops", a.ID)
		tok := csrfOfPage(t, e, c)
		d := "/dashboard/"

		type route struct {
			name, method string
			mine, other  string // paths for an app the user sees / may not see
			missing      string // the same route for an id that does not exist
			form         url.Values
		}
		gets := func(name, tmpl, mine, other, missing string) route {
			return route{name, "GET", d + strings.ReplaceAll(tmpl, "{id}", mine), d + strings.ReplaceAll(tmpl, "{id}", other), d + strings.ReplaceAll(tmpl, "{id}", missing), nil}
		}
		posts := func(name, tmpl, mine, other, missing string, form url.Values) route {
			r := gets(name, tmpl, mine, other, missing)
			r.method, r.form = "POST", form
			return r
		}
		routes := []route{
			gets("payment", "payments/{id}", payA.ID, payB.ID, "pay_nope"),
			gets("subscription", "subscriptions/{id}", "sub_a", "sub_b", "sub_nope"),
			gets("dispute", "disputes/{id}", dA.ID, dB.ID, "dsp_nope"),
			gets("dispute evidence", "disputes/{id}/evidence/blob_x", dA.ID, dB.ID, "dsp_nope"),
			gets("invoice", "invoices/{id}", invA.ID, invB.ID, "inv_nope"),
			gets("invoice pdf", "invoices/{id}/pdf", invA.ID, invB.ID, "inv_nope"),
			gets("invoice einvoice", "invoices/{id}/einvoice.json", invA.ID, invB.ID, "inv_nope"),
			gets("credit note", "credit-notes/{id}", cnA.ID, cnB.ID, "crn_nope"),
			gets("credit note pdf", "credit-notes/{id}/pdf", cnA.ID, cnB.ID, "crn_nope"),
			gets("credit note einvoice", "credit-notes/{id}/einvoice.json", cnA.ID, cnB.ID, "crn_nope"),
			gets("log", "logs/{id}", "log_a1", "log_b1", "log_nope"),
			gets("app", "apps/{id}", a.ID, b.ID, "app_nope"),
			gets("app logo", "apps/{id}/logo", a.ID, b.ID, "app_nope"),
			posts("payment sync", "payments/{id}/sync", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment approve", "payments/{id}/approve", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment reject", "payments/{id}/reject", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment fraud", "payments/{id}/fraud", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment allow", "payments/{id}/allow", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment customer block", "payments/{id}/customer-block", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment webhook", "payments/{id}/webhook", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment webhook replay", "payments/{id}/webhooks/replay", payA.ID, payB.ID, "pay_nope", url.Values{"event_id": {"evt_x"}}),
			posts("payment refund", "payments/{id}/refund", payA.ID, payB.ID, "pay_nope", url.Values{"amount": {"1.00"}}),
			posts("payment simulate dispute", "payments/{id}/simulate-dispute", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("payment simulate refund", "payments/{id}/simulate-refund", payA.ID, payB.ID, "pay_nope", url.Values{}),
			posts("subscription cancel", "subscriptions/{id}/cancel", "sub_a", "sub_b", "sub_nope", url.Values{"when": {"now"}}),
			posts("subscription amount", "subscriptions/{id}/amount", "sub_a", "sub_b", "sub_nope", url.Values{"amount": {"5.00"}}),
			posts("subscription link", "subscriptions/{id}/checkout-link", "sub_a", "sub_b", "sub_nope", url.Values{}),
			posts("subscription renewal", "subscriptions/{id}/simulate-renewal", "sub_a", "sub_b", "sub_nope", url.Values{}),
			posts("dispute accept", "disputes/{id}/accept", dA.ID, dB.ID, "dsp_nope", url.Values{}),
			posts("dispute evidence text", "disputes/{id}/evidence", dA.ID, dB.ID, "dsp_nope", url.Values{}),
			posts("dispute status", "disputes/{id}/status", dA.ID, dB.ID, "dsp_nope", url.Values{"status": {"won"}}),
			posts("dispute credit note", "disputes/{id}/credit-note", dA.ID, dB.ID, "dsp_nope", url.Values{}),
			posts("invoice resend", "invoices/{id}/resend", invA.ID, invB.ID, "inv_nope", url.Values{}),
			posts("invoice reissue", "invoices/{id}/reissue", invA.ID, invB.ID, "inv_nope", url.Values{"reason": {"x"}}),
			posts("invoice einvoice record", "invoices/{id}/einvoice", invA.ID, invB.ID, "inv_nope", url.Values{"irn": {"x"}}),
			posts("credit note resend", "credit-notes/{id}/resend", cnA.ID, cnB.ID, "crn_nope", url.Values{}),
			posts("payment link deactivate", "payment-links/{id}/deactivate", linkA.ID, linkB.ID, "plk_nope", url.Values{}),
			posts("endpoint create", "apps/{id}/endpoints", a.ID, b.ID, "app_nope", url.Values{"url": {"https://example.com/hook"}, "event_scope": {"all"}}),
			posts("app keys", "apps/{id}/keys", a.ID, b.ID, "app_nope", url.Values{}),
			posts("app branding", "apps/{id}/branding", a.ID, b.ID, "app_nope", url.Values{}),
			posts("app tax", "apps/{id}/tax", a.ID, b.ID, "app_nope", url.Values{}),
			posts("app domains", "apps/{id}/domains", a.ID, b.ID, "app_nope", url.Values{"domain": {"pay.example.com"}}),
		}
		do := func(rt route, path string) (int, string) {
			var r *http.Response
			var body string
			if rt.method == "GET" {
				r, body = e.get(c, path)
			} else {
				f := url.Values{"csrf": {tok}}
				for k, v := range rt.form {
					f[k] = v
				}
				r, body = e.post(c, path, f)
			}
			return r.StatusCode, body
		}

		before := func() []int {
			return []int{
				countOf(t, db, "SELECT COUNT(*) FROM refunds WHERE payment_id = ?", payB.ID),
				countOf(t, db, "SELECT COUNT(*) FROM subscriptions WHERE id = 'sub_b' AND status = 'active'"),
				countOf(t, db, "SELECT COUNT(*) FROM payment_links WHERE id = ? AND active = 1", linkB.ID),
				countOf(t, db, "SELECT COUNT(*) FROM webhook_endpoints WHERE app_id = ?", b.ID),
				countOf(t, db, "SELECT COUNT(*) FROM invoices WHERE app_id = ?", b.ID),
				countOf(t, db, "SELECT COUNT(*) FROM disputes WHERE id = ? AND status = ?", dB.ID, dB.Status),
				countOf(t, db, "SELECT COUNT(*) FROM audit_log"),
			}
		}
		want := before()

		for _, rt := range routes {
			missing, _ := do(rt, rt.missing)
			if missing != 404 {
				t.Errorf("%s: a missing id answers %d, want 404", rt.name, missing)
			}
			got, body := do(rt, rt.other)
			if got != missing {
				t.Errorf("%s: another app's record answers %d, want %d like a missing one\n%s", rt.name, got, missing, body)
			}
			// A blob or logo that was never uploaded is legitimately absent.
			if mine, _ := do(rt, rt.mine); (mine == 404 && rt.name != "dispute evidence" && rt.name != "app logo") || mine == 403 {
				t.Errorf("%s: the user's own app's record answers %d", rt.name, mine)
			}
		}
		// Only the requests for A may have written; B's rows are untouched.
		if got := before(); got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] || got[4] != want[4] || got[5] != want[5] {
			t.Errorf("app B's data changed: %v, was %v", got, want)
		}
	})
}

// Replaying a delivery of an app the user may not see answers as not found.
func TestScopedUserCannotReplayOtherAppDelivery(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		var delID string
		_ = db.Read(ctx, func(q store.Querier) error {
			rows, err := store.ListPaymentDeliveries(ctx, q, f.pay.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("deliveries %v %v", rows, err)
			}
			delID = rows[0].DeliveryID
			return nil
		})
		other := e.seedApp("beta")
		e.opsRole()
		blind := e.scopedTo("blind@example.com", "ops", other.ID)
		tok := csrfOfPage(t, e, blind)
		r, _ := e.post(blind, "/dashboard/deliveries/"+delID+"/replay", url.Values{"csrf": {tok}})
		m, _ := e.post(blind, "/dashboard/deliveries/dlv_nope/replay", url.Values{"csrf": {tok}})
		if r.StatusCode != 404 || m.StatusCode != 404 {
			t.Errorf("replay of another app's delivery = %d (%s), missing = %d, want 404", r.StatusCode, r.Header.Get("Location"), m.StatusCode)
		}
		if f.sink.count() != 1 {
			t.Errorf("the delivery was sent again: %d", f.sink.count())
		}
		own := e.scopedTo("own@example.com", "ops", f.pay.AppID)
		tok = csrfOfPage(t, e, own)
		if r, _ := e.post(own, "/dashboard/deliveries/"+delID+"/replay", url.Values{"csrf": {tok}}); r.StatusCode != 303 {
			t.Errorf("replay of the user's own delivery = %d, want 303", r.StatusCode)
		}
	})
}

func TestScopedUserMCPSeesOnlyTheirApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_a", a.ID, "live", "succeeded", "A", 100, now)
		e.seedPayment("pay_b", b.ID, "live", "succeeded", "B", 100, now)
		_, tok, _ := e.mcpGrant("scoped@example.com", "operator", "read") // a grant over all apps
		var uid string
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, `SELECT user_id FROM oauth_grants WHERE id = ?`, "ogr_scoped").Scan(&uid)
		}); err != nil {
			t.Fatal(err)
		}
		list := func() []string {
			out, isErr := e.mcpTool(tok, "list_payments", "")
			if isErr {
				t.Fatalf("list_payments: %v", out)
			}
			return rowIDs(t, out, "payments")
		}
		if got := list(); len(got) != 2 {
			t.Fatalf("unscoped list = %v", got)
		}
		if err := db.SetUserAppAccess(ctx, uid, "apps", []string{a.ID}); err != nil {
			t.Fatal(err)
		}
		if got := list(); len(got) != 1 || got[0] != "pay_a" {
			t.Fatalf("scoped list = %v", got)
		}
		if out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_b"}`); !isErr || out["error"] != "not_found" {
			t.Errorf("get_payment pay_b = %v", out)
		}
		if err := db.SetUserAppAccess(ctx, uid, "apps", nil); err != nil {
			t.Fatal(err)
		}
		if got := list(); len(got) != 0 {
			t.Fatalf("no-apps list = %v", got)
		}
		if out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_a"}`); !isErr || out["error"] != "not_found" {
			t.Errorf("get_payment pay_a = %v", out)
		}
	})
}

func TestScopedUserConsentOffersOnlyTheirApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		c := e.scopedTo("scoped@example.com", "operator", a.ID)
		_, page := e.consentGet(c, authorizeQuery(nil))
		has(t, page, "Alpha")
		if strings.Contains(page, "Beta") || strings.Contains(page, b.ID) {
			t.Errorf("consent page offers an app the user cannot see:\n%s", page)
		}
		r, body := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"read"}, "mode": {"live"}, "apps": {"some"}, "app": {b.ID}})
		wantErrorPage(t, "other app", r, body)
		r, _ = e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"read"}, "mode": {"live"}, "apps": {"some"}, "app": {a.ID}})
		if r.StatusCode != 303 {
			t.Errorf("own app = %d", r.StatusCode)
		}
	})
}

func TestScopedMCPRefundCapDoesNotRevealOtherApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		e.seedRefundable("pay_a", a.ID)
		e.seedRefundable("pay_b", b.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		_, full, _ := e.mcpGrant("full@example.com", "operator", "read", "refunds")
		_, tok, _ := e.mcpGrant("scoped@example.com", "operator", "read", "refunds")
		var uid string
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, `SELECT user_id FROM oauth_grants WHERE id = ?`, "ogr_scoped").Scan(&uid)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetUserAppAccess(ctx, uid, "apps", []string{a.ID}); err != nil {
			t.Fatal(err)
		}
		if out, isErr := e.mcpTool(full, "create_refund", e.refundArgs("pay_b", 6000, "k1")); isErr {
			t.Fatalf("refund on B: %v", out)
		}
		out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 5000, "k2"))
		msg := fmt.Sprint(out["message"])
		if !isErr || out["error"] != "over_daily_cap" || strings.Contains(msg, "40.00") || strings.Contains(msg, "left") {
			t.Fatalf("scoped caller: %v", out)
		}
		out, isErr = e.mcpTool(full, "create_refund", e.refundArgs("pay_a", 5000, "k3"))
		if !isErr || !strings.Contains(fmt.Sprint(out["message"]), "40.00") {
			t.Fatalf("unscoped caller keeps the figure: %v", out)
		}
	})
}

// An org-wide tax entity linked to another app must not be named or listed to
// a limited user, in any page.
func TestScopedUserDoesNotSeeOtherAppsTaxEntities(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.opsRole()
		gB := gstin(t, "29AAPFU0939F1Z")
		if _, err := e.inv.AddTaxEntity(ctx, audit.System, invoice.TaxEntityInput{LegalName: "Secret Legal Beta", TradeName: "Secret Trade Beta", GSTIN: gB,
			Address: "2 MG Road, Bengaluru 560001", LUTNumber: "AD290226000002B", LUTFrom: e.clk.Now().AddDate(-1, 0, 0),
			LUTTo: e.clk.Now().AddDate(0, 0, 5), SignatoryName: "B. Signatory", SupportEmail: "b@example.com"}); err != nil {
			t.Fatal(err)
		}
		a, entA := e.taxApp("alpha", supplierGSTIN)
		b, entB := e.taxApp("beta", gB)
		c := e.scopedTo("scoped@example.com", "ops", a.ID)
		e.setMode(c, "live")
		e.setMode(admin, "live")
		secrets := []string{"Secret Trade Beta", "Secret Legal Beta", gB, "AD290226000002B", entB.ID}

		has(t, e.pageOK(admin, "/dashboard/overview"), "AD290226000002B")
		lacks(t, e.pageOK(c, "/dashboard/overview"), secrets...)
		inv := e.pageOK(c, "/dashboard/invoices")
		lacks(t, inv, secrets...)
		has(t, inv, entA.ID)
		lacks(t, e.pageOK(c, "/dashboard/apps/"+a.ID+"?tab=tax"), secrets...)
		has(t, e.pageOK(c, "/dashboard/apps/"+a.ID+"?tab=tax"), entA.ID)
		has(t, e.pageOK(admin, "/dashboard/apps/"+a.ID+"?tab=tax"), entB.ID)

		// Assigning the app to an entity the user cannot see fails like an unknown one.
		tok := csrfOf(t, e.pageOK(c, "/dashboard/apps/"+a.ID+"?tab=tax"))
		form := func(ent string) url.Values {
			return url.Values{"csrf": {tok}, "tax_entity_id": {ent}, "gst_rate": {"18"}, "sac_code": {"998315"}, "issue_invoices": {"on"}}
		}
		r, body := e.post(c, "/dashboard/apps/"+a.ID+"/tax", form(entB.ID))
		if r.StatusCode != 400 {
			t.Fatalf("assign to hidden entity = %d, want 400", r.StatusCode)
		}
		lacks(t, body, secrets[:4]...)
		var got string
		_ = db.Read(ctx, func(q store.Querier) error {
			p, err := store.GetAppTaxProfile(ctx, q, a.ID)
			got = p.TaxEntityID
			return err
		})
		if got != entA.ID {
			t.Errorf("app entity = %s, want %s", got, entA.ID)
		}
		if r, _ := e.post(c, "/dashboard/apps/"+a.ID+"/tax", form(entA.ID)); r.StatusCode != 303 {
			t.Errorf("save own entity = %d, want 303", r.StatusCode)
		}
		_ = b
	})
}

// The credit-note cutoff list names refunds; a limited user gets only theirs.
func TestScopedUserCutoffFlagListsOnlyTheirRefunds(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a, _ := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN) // the same entity
		payA, payB := e.pay(a, 118000, "INR", intraB2C), e.pay(b, 118000, "INR", intraB2C)
		var ids []string
		for _, p := range []struct {
			app store.App
			pay store.Payment
		}{{a, payA}, {b, payB}} {
			r, err := e.core.CreateRefund(ctx, core.CreateRefundInput{Scope: core.Scope{AppID: p.app.ID, Mode: "live"}, Actor: audit.System, InitiatedBy: "api", PaymentID: p.pay.ID, Amount: 1000})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, r.ID)
			if err := db.Write(ctx, func(tx store.Tx) error {
				return store.AddRefundFlag(ctx, tx, r.ID, invoice.FlagCutoffPassed, e.clk.Now())
			}); err != nil {
				t.Fatal(err)
			}
		}
		c := e.scopedTo("scoped@example.com", "viewer", a.ID)
		e.setMode(c, "live")
		body := e.pageOK(c, "/dashboard/invoices?flag=credit_note_cutoff_passed")
		has(t, body, ids[0], payA.ID)
		lacks(t, body, ids[1], payB.ID)
	})
}

// The providers tab lists only accounts linked to the user's apps, and the
// save refuses to link any other account.
func TestScopedUserSeesOnlyProviderAccountsOfTheirApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.opsRole()
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		mk := func(id, name string) {
			if err := db.Write(ctx, func(tx store.Tx) error {
				return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: "fake",
					Name: name, Status: "active", CreatedAt: e.clk.Now()})
			}); err != nil {
				t.Fatal(err)
			}
		}
		mk("pa_mine", "Mine account")
		mk("pa_theirs", "Secret theirs account")
		mk("pa_free", "Secret unlinked account")
		link := func(app store.App, id string) {
			if err := db.Write(ctx, func(tx store.Tx) error { return store.SetAppProviderAccounts(ctx, tx, app.ID, []string{id}) }); err != nil {
				t.Fatal(err)
			}
		}
		link(a, "pa_mine")
		link(b, "pa_theirs")
		e.setMode(admin, "live")
		has(t, e.pageOK(admin, "/dashboard/apps/"+a.ID+"?tab=providers"), "Secret theirs account", "Secret unlinked account")
		c := e.scopedTo("scoped@example.com", "ops", a.ID)
		e.setMode(c, "live")
		page := e.pageOK(c, "/dashboard/apps/"+a.ID+"?tab=providers")
		has(t, page, "Mine account")
		lacks(t, page, "Secret theirs account", "Secret unlinked account", "pa_theirs", "pa_free")

		tok := csrfOf(t, page)
		for _, id := range []string{"pa_theirs", "pa_free"} {
			r, _ := e.post(c, "/dashboard/apps/"+a.ID+"/providers", url.Values{"csrf": {tok}, "account": {"pa_mine", id}})
			if r.StatusCode != 400 {
				t.Errorf("link %s = %d, want 400", id, r.StatusCode)
			}
		}
		if got := countOf(t, db, "SELECT COUNT(*) FROM app_provider_accounts WHERE app_id = ?", a.ID); got != 1 {
			t.Errorf("links of app = %d, want 1", got)
		}
		if r, _ := e.post(c, "/dashboard/apps/"+a.ID+"/providers", url.Values{"csrf": {tok}, "account": {"pa_mine"}}); r.StatusCode != 303 {
			t.Errorf("save own = %d, want 303", r.StatusCode)
		}
	})
}

// A grant over [A, B] of a user later limited to [B] reaches only B.
func TestMCPGrantIsBoundByUsersCurrentApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_a", a.ID, "live", "succeeded", "A", 100, now)
		e.seedPayment("pay_b", b.ID, "live", "succeeded", "B", 100, now)
		tok := e.mcpGrantIn("scoped@example.com", "live", a.ID, b.ID)
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE users SET role = 'operator' WHERE id = 'usr_scoped'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		list := func() []string {
			out, isErr := e.mcpTool(tok, "list_payments", "")
			if isErr {
				t.Fatalf("list_payments: %v", out)
			}
			return rowIDs(t, out, "payments")
		}
		if got := list(); len(got) != 2 {
			t.Fatalf("unscoped list = %v", got)
		}
		if err := db.SetUserAppAccess(ctx, "usr_scoped", "apps", []string{b.ID}); err != nil {
			t.Fatal(err)
		}
		if got := list(); len(got) != 1 || got[0] != "pay_b" {
			t.Fatalf("grant [A,B] ∩ user [B] = %v, want [pay_b]", got)
		}
		if out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_a"}`); !isErr || out["error"] != "not_found" {
			t.Errorf("get_payment pay_a = %v", out)
		}
	})
}

func TestScopedUserAllTimeStartsAtTheirFirstActivity(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a, _ := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN)
		pa, _ := e.disputeAccount(a, true)
		pb, _ := e.disputeAccount(b, true)
		// B's first activity is about a year older than A's.
		e.payVia(b, 99900, "INR", intraB2C, pb.ID)
		e.clk.Add(400 * 24 * time.Hour)
		e.payVia(a, 12345, "INR", intraB2C, pa.ID)
		admin := e.roleClient("admin")
		c := e.scopedTo("scoped@example.com", "operator", a.ID)
		ist := time.FixedZone("IST", 19800)
		wantFrom := e.clk.Now().In(ist).Format("2006-01-02")
		orgFrom := e.clk.Now().AddDate(0, 0, -400).In(ist).Format("2006-01-02")
		for _, path := range []string{"/dashboard/analytics?range=all", "/dashboard/overview?range=all"} {
			has(t, e.pageOK(admin, path), orgFrom)
			body := e.pageOK(c, path)
			has(t, body, wantFrom)
			lacks(t, body, orgFrom)
		}
		// The revenue series starts at A's first month, not B's.
		_, mine := e.get(c, "/dashboard/overview/revenue.csv?range=all")
		_, all := e.get(admin, "/dashboard/overview/revenue.csv?range=all")
		start := func(csv string) string { return strings.SplitN(strings.SplitN(csv, "\n", 3)[1], ",", 2)[0] }
		if start(mine) == start(all) {
			t.Errorf("scoped all-time revenue starts at the org's first activity %s", start(all))
		}
	})
}

// Access to an app covers its test/live twin; another app's twin stays hidden.
func TestScopedUserSeesTheTwinOfTheirApp(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		var twinA, twinB store.App
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			if twinA, err = store.GetApp(ctx, q, a.TwinID); err != nil {
				return err
			}
			twinB, err = store.GetApp(ctx, q, b.TwinID)
			return
		}); err != nil {
			t.Fatal(err)
		}
		now := e.clk.Now()
		e.seedPayment("pay_ta", twinA.ID, "test", "succeeded", "TA", 100, now)
		e.seedPayment("pay_tb", twinB.ID, "test", "succeeded", "TB", 100, now)
		e.seedPayment("pay_la", a.ID, "live", "succeeded", "LA", 100, now)
		c := e.scopedTo("scoped@example.com", "operator", a.ID) // the live app only
		e.setMode(c, "test")
		body := e.pageOK(c, "/dashboard/payments")
		has(t, body, "/dashboard/payments/pay_ta")
		lacks(t, body, "/dashboard/payments/pay_tb")
		e.pageOK(c, "/dashboard/payments/pay_ta")
		if r, _ := e.get(c, "/dashboard/payments/pay_tb"); r.StatusCode != 404 {
			t.Errorf("twin of another app's payment = %d, want 404", r.StatusCode)
		}
		has(t, e.pageOK(c, "/dashboard/apps"), twinA.Name)
		e.setMode(c, "live")
		has(t, e.pageOK(c, "/dashboard/payments"), "/dashboard/payments/pay_la")
	})
}

func TestScopedUserMCPCoversTheTwinOfTheirApp(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_ta", a.TwinID, "test", "succeeded", "TA", 100, now)
		e.seedPayment("pay_tb", b.TwinID, "test", "succeeded", "TB", 100, now)
		tok := e.mcpGrantIn("scoped@example.com", "test")
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE users SET role = 'operator' WHERE id = 'usr_scoped'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetUserAppAccess(ctx, "usr_scoped", "apps", []string{a.ID}); err != nil {
			t.Fatal(err)
		}
		out, isErr := e.mcpTool(tok, "list_payments", "")
		if isErr {
			t.Fatalf("list_payments: %v", out)
		}
		if got := rowIDs(t, out, "payments"); len(got) != 1 || got[0] != "pay_ta" {
			t.Fatalf("test-mode list for a user granted live A = %v, want [pay_ta]", got)
		}
		if out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_tb"}`); !isErr || out["error"] != "not_found" {
			t.Errorf("get_payment pay_tb = %v", out)
		}
	})
}

func TestUsersPageNamesALiveTestPairOnce(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a := e.seedApp("alpha")
		e.scopedTo("scoped@example.com", "operator", a.ID, a.TwinID)
		body := e.pageOK(e.roleClient("admin"), "/dashboard/users")
		if n := strings.Count(body, "Alpha, Alpha"); n != 0 {
			t.Errorf("pair listed twice in:\n%s", body)
		}
		has(t, body, "Alpha")
	})
}

func TestUserManagePage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedApp("shop")
		admin := e.roleClient("admin")
		ops, _ := e.seedUser("ops@example.com", "operator", true)
		body := e.pageOK(admin, "/dashboard/users/"+ops)
		has(t, body, "ops@example.com", "Save role", "Save access", "Sign out everywhere", "Danger zone", "Disable user", "Shop")
		if r, _ := e.get(admin, "/dashboard/users/usr_nope"); r.StatusCode != 404 {
			t.Errorf("unknown user = %d", r.StatusCode)
		}
		tok := csrfOfPage(t, e, admin)
		for path, form := range map[string]url.Values{
			"role":            {"role": {"viewer"}},
			"disable":         {"action": {"disable"}},
			"sessions/revoke": {},
		} {
			form.Set("csrf", tok)
			r, _ := e.post(admin, "/dashboard/users/"+ops+"/"+path, form)
			if loc := r.Header.Get("Location"); r.StatusCode != 303 || !strings.HasPrefix(loc, "/dashboard/users/"+ops+"?n=") {
				t.Errorf("%s: %d -> %q", path, r.StatusCode, loc)
			}
		}
		// A failed post shows the error on the user's page.
		r, body := e.post(admin, "/dashboard/users/"+ops+"/role", url.Values{"csrf": {tok}, "role": {"nonesuch"}})
		if r.StatusCode != 400 {
			t.Fatalf("bad role = %d", r.StatusCode)
		}
		has(t, body, "Unknown role.", "Save role")
		// Your own page is read-only.
		lacks(t, e.pageOK(admin, "/dashboard/users/usr_admin"), "Save role", "Disable user")
		// A scoped user cannot open it.
		a := e.seedApp("scoped")
		sc := e.scopedTo("sc@example.com", "operator", a.ID, a.TwinID)
		if r, _ := e.get(sc, "/dashboard/users/"+ops); r.StatusCode != 403 {
			t.Errorf("scoped = %d", r.StatusCode)
		}
	})
}
