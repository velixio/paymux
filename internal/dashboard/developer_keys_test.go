package dashboard

import (
	"net/url"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// A developer sets up webhooks but never makes, rotates or revokes API keys.
func TestDevelopersCannotManageAPIKeys(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		dev := e.roleClient("developer")
		tok := csrfOf(t, e.pageOK(dev, "/dashboard/payments"))
		page := "/dashboard/apps/" + app.ID
		for _, path := range []string{page + "/keys", page + "/keys/rotate", page + "/keys/key_x/revoke"} {
			if r, _ := e.post(dev, path, url.Values{"mode": {"live"}, "csrf": {tok}}); r.StatusCode != 403 {
				t.Errorf("POST %s by a developer: %d", path, r.StatusCode)
			}
		}
		for _, path := range []string{page + "?tab=keys", "/dashboard/api"} {
			_, body := e.get(dev, path)
			if strings.Contains(body, "Create API key") || strings.Contains(body, "Rotate API key") || strings.Contains(body, `/keys"`) {
				t.Errorf("%s offers key management to a developer", path)
			}
		}
	})
}
