package dashboard

import (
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
