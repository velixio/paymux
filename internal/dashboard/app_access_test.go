package dashboard

import (
	"net/url"
	"strings"
	"testing"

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
