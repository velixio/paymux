package dashboard

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestScopedUserHasWebhooksPageNotApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.opsRole()
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		epA, _, err := e.out.CreateEndpoint(ctx, outbound.CreateEndpointInput{AppID: a.ID, URL: "https://a.example.com/hook", Mode: "live"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.out.CreateEndpoint(ctx, outbound.CreateEndpointInput{AppID: b.ID, URL: "https://b.example.com/hook", Mode: "live"}); err != nil {
			t.Fatal(err)
		}
		// A delivery for A's endpoint, so the page has a Replay form.
		if err := db.Write(ctx, func(tx store.Tx) error {
			return e.out.Emit(ctx, tx, events.Event{OrgID: store.DefaultOrgID, AppID: a.ID, Mode: "live", Type: "payment.succeeded",
				ObjectType: "payment", ObjectID: "pay_x", ObjectVersion: 1, Data: map[string]any{"id": "pay_x"}})
		}); err != nil {
			t.Fatal(err)
		}
		c := e.scopedTo("scoped@example.com", "ops", a.ID)
		e.setMode(c, "live")

		nav := e.pageOK(c, "/dashboard/overview")
		has(t, nav, `href="/dashboard/webhooks"`)
		lacks(t, nav, `href="/dashboard/apps"`, "Connections")

		page := e.pageOK(c, "/dashboard/webhooks")
		has(t, page, "Alpha", "https://a.example.com/hook", "Add endpoint", "/dashboard/apps/"+a.ID+"/endpoints")
		lacks(t, page, "Beta", "https://b.example.com/hook", b.ID)

		for _, p := range []string{"/dashboard/apps", "/dashboard/apps/" + a.ID, "/dashboard/apps/" + a.ID + "?tab=webhooks", "/dashboard/apps/" + a.ID + "/logo"} {
			if r, _ := e.get(c, p); r.StatusCode != 403 {
				t.Errorf("scoped GET %s = %d, want 403", p, r.StatusCode)
			}
		}
		tok := csrfOf(t, page)
		for _, p := range []string{"keys", "keys/rotate", "keys/key_x/revoke", "branding", "providers", "settings/x", "settings/x/reset", "domains", "tax"} {
			if r, _ := e.post(c, "/dashboard/apps/"+a.ID+"/"+p, url.Values{"csrf": {tok}}); r.StatusCode != 403 {
				t.Errorf("scoped POST %s = %d, want 403", p, r.StatusCode)
			}
		}

		// Create: the secret is shown once, on the Webhooks page.
		r, body := e.post(c, "/dashboard/apps/"+a.ID+"/endpoints", url.Values{"csrf": {tok}, "url": {"https://a.example.com/new"}, "event_scope": {"all"}})
		if r.StatusCode != 200 {
			t.Fatalf("create = %d\n%s", r.StatusCode, body)
		}
		has(t, body, "Signing secret for https://a.example.com/new", "revealed-secret", `data-once`, "Webhooks", `name="next" value="/dashboard/webhooks"`)
		lacks(t, body, `name="next" value="/dashboard/apps/`)
		lacks(t, body, "Beta")
		if got := countOf(t, db, "SELECT COUNT(*) FROM webhook_endpoints WHERE app_id = ? AND url = ?", a.ID, "https://a.example.com/new"); got != 1 {
			t.Errorf("created endpoints = %d, want 1", got)
		}
		lacks(t, e.pageOK(c, "/dashboard/webhooks"), "revealed-secret")

		// Another app's id answers like an unknown one and writes nothing.
		r1, _ := e.post(c, "/dashboard/apps/"+b.ID+"/endpoints", url.Values{"csrf": {tok}, "url": {"https://evil.example.com"}, "event_scope": {"all"}})
		r2, _ := e.post(c, "/dashboard/apps/app_nope/endpoints", url.Values{"csrf": {tok}, "url": {"https://evil.example.com"}, "event_scope": {"all"}})
		if r1.StatusCode != 404 || r2.StatusCode != 404 {
			t.Errorf("create on B = %d, on unknown = %d, want 404 both", r1.StatusCode, r2.StatusCode)
		}

		// Update, rotate, disable, delete work and come back to the Webhooks page.
		base := "/dashboard/apps/" + a.ID + "/endpoints/" + epA.ID
		r, _ = e.post(c, base, url.Values{"csrf": {tok}, "url": {"https://a.example.com/renamed"}, "event_scope": {"all"}, "enabled": {"1"}})
		if r.StatusCode != 303 || !strings.HasPrefix(r.Header.Get("Location"), "/dashboard/webhooks") {
			t.Errorf("update = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		has(t, e.pageOK(c, "/dashboard/webhooks"), "https://a.example.com/renamed")
		r, body = e.post(c, base+"/secret", url.Values{"csrf": {tok}})
		if r.StatusCode != 200 {
			t.Fatalf("rotate = %d", r.StatusCode)
		}
		has(t, body, "New signing secret for https://a.example.com/renamed", "revealed-secret")
		r, _ = e.post(c, base+"/disable", url.Values{"csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/webhooks" {
			t.Errorf("disable = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		if got := countOf(t, db, "SELECT COUNT(*) FROM webhook_endpoints WHERE id = ? AND enabled = 0", epA.ID); got != 1 {
			t.Errorf("endpoint still enabled")
		}
		r, _ = e.post(c, base+"/delete", url.Values{"csrf": {tok}, "confirm": {"delete"}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/webhooks" {
			t.Errorf("delete = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		lacks(t, e.pageOK(c, "/dashboard/webhooks"), "https://a.example.com/renamed")
	})
}

func TestScopedUserWithNoAppsSeesWebhooksEmptyState(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedApp("alpha")
		c := e.scopedTo("none@example.com", "operator")
		has(t, e.pageOK(c, "/dashboard/webhooks"), "You have no apps yet. Ask an admin for access.")
	})
}

func TestUnscopedUsersKeepAppPageAndGetNoWebhooksPage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a := e.seedApp("alpha")
		ep, _, err := e.out.CreateEndpoint(ctx, outbound.CreateEndpointInput{AppID: a.ID, URL: "https://a.example.com/hook", Mode: "live"})
		if err != nil {
			t.Fatal(err)
		}
		admin := e.opsRole()
		_, secret := e.seedUser("op@example.com", "ops", true)
		op := e.client()
		e.loginAs(op, "op@example.com", secret, false)
		for name, c := range map[string]*http.Client{"admin": admin, "operator": op} {
			e.setMode(c, "live")
			nav := e.pageOK(c, "/dashboard/overview")
			has(t, nav, `href="/dashboard/apps"`)
			lacks(t, nav, `href="/dashboard/webhooks"`)
			if r, _ := e.get(c, "/dashboard/webhooks"); r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/apps" {
				t.Errorf("%s GET webhooks = %d %s, want 303 /dashboard/apps", name, r.StatusCode, r.Header.Get("Location"))
			}
			has(t, e.pageOK(c, "/dashboard/apps/"+a.ID+"?tab=webhooks"), "https://a.example.com/hook", "Add endpoint")
		}
		// The app page's own forms still answer as before.
		tok := csrfOf(t, e.pageOK(admin, "/dashboard/apps/"+a.ID+"?tab=webhooks"))
		r, _ := e.post(admin, "/dashboard/apps/"+a.ID+"/endpoints/"+ep.ID+"/disable", url.Values{"csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/apps/"+a.ID+"?tab=webhooks" {
			t.Errorf("admin disable = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		r, body := e.post(admin, "/dashboard/apps/"+a.ID+"/endpoints", url.Values{"csrf": {tok}, "url": {"https://a.example.com/new"}, "event_scope": {"all"}})
		if r.StatusCode != 200 {
			t.Fatalf("admin create = %d", r.StatusCode)
		}
		has(t, body, "Signing secret for https://a.example.com/new", "whsec_", `href="/dashboard/apps"`)
	})
}
