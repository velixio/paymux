package dashboard

import (
	"net/http"
	"strings"
	"testing"

	"github.com/velixio/paymux/docs"
	"github.com/velixio/paymux/internal/apidocs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func withAPIReference(t *testing.T) envOpt {
	doc, err := apidocs.Parse(docs.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	return func(o *Options) { o.APIReference = doc.Page().Groups }
}

func TestAPIPage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, withAPIReference(t))
		shop, other := e.seedApp("shop"), e.seedApp("other")
		admin := e.roleClient("admin")
		operator := e.roleClient("operator")
		id, secret := e.seedUser("scoped@example.com", "operator", true)
		if err := db.SetUserAppAccess(ctx, id, "apps", []string{shop.ID}); err != nil {
			t.Fatal(err)
		}
		scoped := e.client()
		e.loginAs(scoped, "scoped@example.com", secret, false)

		for name, c := range map[string]*http.Client{"admin": admin, "operator": operator, "scoped": scoped} {
			body := e.pageOK(c, "/dashboard/api")
			has(t, body, "http://localhost:8080/v1", `href="/docs"`, `href="/docs/openapi.yaml"`,
				"http://localhost:8080/mcp", "/v1/payments", "pmx_live_sk_", "webhook-signature", `href="/dashboard/api"`)
			if !strings.Contains(body, shop.ID) {
				t.Errorf("%s: page lacks the app id", name)
			}
		}
		sb := e.pageOK(scoped, "/dashboard/api")
		lacks(t, sb, other.ID, "?tab=keys")
		has(t, sb, "Ask an admin", "/dashboard/webhooks")
		ab := e.pageOK(admin, "/dashboard/api")
		has(t, ab, shop.ID, other.ID, "/dashboard/apps/"+shop.ID+"?tab=keys", "/dashboard/apps/"+other.ID+"?tab=webhooks")
		lacks(t, ab, "Ask an admin")

		r, _ := e.get(e.client(), "/dashboard/api")
		if r.StatusCode != 303 || !strings.Contains(r.Header.Get("Location"), "/dashboard/login") {
			t.Errorf("signed out: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})
}
