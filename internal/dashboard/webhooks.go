package dashboard

import (
	"net/http"
	"sort"
	"strings"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
)

const webhooksPath = prefix + "/webhooks"

// webhookPanel is one app's webhook endpoints: the table, the add form, the
// edit forms of one endpoint and its deliveries. The app page and the Webhooks
// page (for restricted users) both render it through the "webhooks_panel"
// template.
type webhookPanel struct {
	AppID, Name, CSRF, Mode, Path string
	EditBase                      string // the link to an endpoint's edit view, ending in "endpoint="
	BackURL                       string // from an edit view back to the list
	CanEndpoints, CanReplay       bool
	ShowDeliveries                bool // the app's recent deliveries, not just those of one endpoint
	Endpoints                     []endpointRow
	EventChoices                  []eventChoice
	EndpointID                    string
	EndpointEdit                  *endpointRow
	Deliveries                    []deliveryRow
	Attempts                      []deliveryAttemptView
}

// webhookPanel loads the endpoints of app in the dashboard's mode. listURL is
// the page's own URL without an endpoint; editID selects the endpoint whose
// edit forms and attempt history are shown. With appWide the deliveries are the
// app's most recent ones across its endpoints.
func (d *Dashboard) webhookPanel(r *http.Request, s *session, app store.App, listURL, editID string, appWide bool) (*webhookPanel, error) {
	ctx := r.Context()
	mode := d.mode(r, s)
	sep := "?"
	if strings.Contains(listURL, "?") {
		sep = "&"
	}
	p := &webhookPanel{AppID: app.ID, Name: app.Name, CSRF: s.csrf(), Mode: mode, Path: listURL,
		EditBase: listURL + sep + "endpoint=", BackURL: listURL, ShowDeliveries: appWide,
		CanEndpoints: s.can(authz.WebhookManage), CanReplay: s.can(authz.WebhookReplay), EventChoices: webhookEventChoices(nil)}
	eps, err := d.o.Outbound.ListEndpoints(ctx, app.ID)
	if err != nil {
		return nil, err
	}
	var shown []outbound.Endpoint
	for _, ep := range eps {
		if ep.Mode != mode {
			continue
		}
		shown = append(shown, ep)
		p.Endpoints = append(p.Endpoints, endpointRow{ID: ep.ID, URL: ep.URL, Events: strings.Join(ep.EventTypes, ", "), Enabled: ep.Enabled, Mode: ep.Mode,
			EventChoices: webhookEventChoices(ep.EventTypes), AllEvents: len(ep.EventTypes) == 0})
		if ep.ID == editID {
			p.EndpointID = ep.ID
			c := p.Endpoints[len(p.Endpoints)-1]
			p.EndpointEdit = &c
		}
	}
	var dels []store.DeliveryListRow
	var attempts []store.DeliveryAttemptRow
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		switch {
		case p.EndpointID != "":
			var err error
			if dels, err = store.ListEndpointDeliveries(ctx, q, p.EndpointID, 50); err != nil {
				return err
			}
			attempts, err = store.ListDeliveryAttempts(ctx, q, p.EndpointID, 20)
			return err
		case appWide:
			for _, ep := range shown {
				rows, err := store.ListEndpointDeliveries(ctx, q, ep.ID, 20)
				if err != nil {
					return err
				}
				dels = append(dels, rows...)
			}
			sort.SliceStable(dels, func(i, j int) bool { return dels[i].UpdatedAt.After(dels[j].UpdatedAt) })
			if len(dels) > 20 {
				dels = dels[:20]
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, dl := range dels {
		p.Deliveries = append(p.Deliveries, deliveryRow{ID: dl.DeliveryID, EventType: dl.EventType, Endpoint: dl.EndpointURL,
			Status: dl.Status, Attempts: dl.AttemptCount, LastStatus: dl.LastStatus, LastError: dl.LastError, At: d.fmtTime(dl.UpdatedAt)})
	}
	for _, a := range attempts {
		p.Attempts = append(p.Attempts, deliveryAttemptView{ID: a.ID, DeliveryID: a.DeliveryID,
			Attempt: a.AttemptNo, Status: a.ResponseStatus, Request: a.RequestBody, Response: a.ResponseBody,
			Error: a.Error, Created: d.fmtTime(a.CreatedAt)})
	}
	return p, nil
}

// webhooksHome reports whether the session manages webhooks on the Webhooks
// page rather than on the app page: restricted users, who cannot open the app
// page, and developers, who may change webhooks but no other app setting.
func (s *session) webhooksHome() bool {
	return s.Scoped || s.can(authz.WebhookManage) && !s.can(authz.SettingsWrite)
}

// webhooksPage is the webhooks of each app the session may see, for the users
// webhooksHome picks. Everyone else manages webhooks on the app page, so they
// are sent there.
func (d *Dashboard) webhooksPage(w http.ResponseWriter, r *http.Request, s *session) {
	if !s.webhooksHome() {
		http.Redirect(w, r, prefix+"/apps", http.StatusSeeOther)
		return
	}
	d.renderWebhooks(w, r, s, http.StatusOK, "", nil)
}

func (d *Dashboard) renderWebhooks(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg string, reveal *secretReveal) {
	ctx := r.Context()
	var apps []store.App
	err := d.o.DB.Read(ctx, func(q store.Querier) error {
		org, err := store.FirstOrgID(ctx, q)
		if err != nil {
			return err
		}
		apps, err = store.ListAppsInMode(ctx, q, org, d.mode(r, s))
		return err
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "webhooks", "Webhooks")
	v.Error, v.Reveal = errMsg, reveal
	v.Path = webhooksPath // a GET page, also after a POST re-render (mode switch, Replay)
	editID := r.URL.Query().Get("endpoint")
	for _, app := range s.visibleApps(apps) {
		p, err := d.webhookPanel(r, s, app, webhooksPath+"?app="+app.ID, editID, true)
		if err != nil {
			d.fail(w, err)
			return
		}
		p.Path = webhooksPath
		v.Webhooks = append(v.Webhooks, p)
	}
	d.render(w, status, "dash_webhooks", v)
}

// endpointDone answers a finished endpoint change: the app page's webhooks tab,
// or for webhooksHome users the Webhooks page. edit is an endpoint to open.
func (d *Dashboard) endpointDone(w http.ResponseWriter, r *http.Request, s *session, app store.App, edit string) {
	if s.webhooksHome() {
		u := webhooksPath
		if edit != "" {
			u += "?app=" + app.ID + "&endpoint=" + edit
		}
		http.Redirect(w, r, u, http.StatusSeeOther)
		return
	}
	tab := "webhooks"
	if edit != "" {
		tab += "&endpoint=" + edit
	}
	d.appRedirect(w, r, app, tab)
}

// endpointPage re-renders the page an endpoint form came from, with a message
// or a one-time secret.
func (d *Dashboard) endpointPage(w http.ResponseWriter, r *http.Request, s *session, app store.App, status int, errMsg string, reveal *secretReveal) {
	if s.webhooksHome() {
		d.renderWebhooks(w, r, s, status, errMsg, reveal)
		return
	}
	d.renderApp(w, r, s, app, status, "webhooks", errMsg, reveal)
}
