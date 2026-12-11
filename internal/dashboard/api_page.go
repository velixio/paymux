package dashboard

import (
	"net/http"
	"strings"

	"github.com/velixio/paymux/internal/apidocs"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/store"
)

// apiView is the data of the API page: everything needed to call the API.
type apiView struct {
	BaseURL, MCPURL string
	KeyExample      string // a placeholder, never a real key
	Apps            []appRow
	CanKeys         bool // may open the keys tab of each app
	Groups          []apidocs.Group
}

// apiPage is the "API" page, open to every signed-in user: the apps they see,
// the base URL, the reference and the essentials of authentication.
func (d *Dashboard) apiPage(w http.ResponseWriter, r *http.Request, s *session) {
	var apps []store.App
	err := d.o.DB.Read(r.Context(), func(q store.Querier) error {
		org, err := store.FirstOrgID(r.Context(), q)
		if err != nil {
			return err
		}
		apps, err = store.ListAppsInMode(r.Context(), q, org, d.mode(r, s))
		return err
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "api", "API")
	base := strings.TrimRight(d.o.BaseURL.String(), "/")
	mode := d.mode(r, s)
	av := &apiView{BaseURL: base + "/v1", MCPURL: base + "/mcp", KeyExample: "pmx_" + mode + "_sk_…",
		CanKeys: s.can(authz.APIKeyCreate) && !s.Scoped, Groups: d.o.APIReference}
	for _, a := range s.visibleApps(apps) {
		av.Apps = append(av.Apps, appRow{ID: a.ID, Name: a.Name, Slug: a.Slug})
	}
	v.API = av
	d.render(w, http.StatusOK, "dash_api", v)
}
