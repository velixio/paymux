package dashboard

import (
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
			"settings/ai-connections", "tax-entities", "fx", "appearance", "users", "roles", "update"} {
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
		page := e.pageOK(admin, "/dashboard/users")
		has(t, page, "/dashboard/users/"+ops+"/apps", `name="scope"`, `name="app"`)
		lacks(t, page, "/dashboard/users/"+adminID+"/apps")

		r, body := e.post(admin, "/dashboard/users/"+ops+"/apps", url.Values{"csrf": {tok}, "scope": {"apps"}, "app": {app.ID}})
		if r.StatusCode != 303 {
			t.Fatalf("set = %d\n%s", r.StatusCode, body)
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
