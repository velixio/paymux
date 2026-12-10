package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // logo validation
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/outbound/stdwebhooks"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	maxLogoBytes = 512 * 1024
	appTabKeys   = "keys"
)

var appTabs = []string{"keys", "webhooks", "branding", "providers", "domains", "tax", "settings"}

type appRow struct{ ID, Name, Slug, ReturnURL, Created string }

type keyRow struct {
	ID, Mode, Prefix, Created, LastUsed string
	Scopes, Expires                     string
	Revoked, Expired                    bool
}

type eventChoice struct {
	Name     string
	Selected bool
}

type endpointRow struct {
	EventChoices          []eventChoice
	AllEvents             bool
	ID, URL, Events, Mode string
	Enabled               bool
	Created               string
}

type deliveryAttemptView struct {
	ID, DeliveryID, Request, Response, Error, Created string
	Attempt, Status                                   int
}

type brandView struct {
	Name, Accent, ReturnURL, Currencies string
	HasLogo                             bool
}

type accountRow struct {
	ID, Name, Connector, Mode, Status, Currencies string
	Allowed                                       bool
}

type settingRow struct {
	Label, Group       string
	Key, Value, Source string // Value is the effective JSON, indented
	Overridden         bool

	// the control
	Help, Kind, Unit, Text, Display, Default string
	Pattern, Min, Max, Step, Aux             string
	Options                                  []enumOpt
	Checked                                  bool
	Locked                                   bool // admin-only setting shown to someone who may not change it
}

// settingsTable is what the shared settings partial renders: the rows, the
// URL prefix of the per-key forms, and whether the viewer may change them.
type settingsTable struct {
	Rows     []settingRow
	Base     string
	CanWrite bool
}

type appView struct {
	ID, Name, Slug, ReturnURL, Tab string
	Tabs                           []string

	Keys               []keyRow
	ScopeChoices       []string
	EventChoices       []eventChoice
	Endpoints          []endpointRow
	EndpointID         string
	EndpointEdit       *endpointRow
	EndpointDeliveries []deliveryRow
	DeliveryAttempts   []deliveryAttemptView
	Brand              brandView
	Accounts           []accountRow
	Tax                *taxProfileView
	Domains            []domainRow
	Checklist          []checklistItem

	CanKeys, CanEndpoints, CanBrand, CanProviders, CanSettings, CanReplay bool
}

// secretReveal is a secret shown exactly once, right after creation.
type secretReveal struct{ Kind, Label, Value string }

func (d *Dashboard) routesApps() {
	m := d.mux
	m.HandleFunc("GET "+prefix+"/apps", d.authed(authz.SettingsRead, d.appsPage))
	m.HandleFunc("POST "+prefix+"/apps", d.authed(authz.AppCreate, d.orgWide(d.appCreate)))
	m.HandleFunc("GET "+prefix+"/apps/{id}", d.authed(authz.SettingsRead, d.appPage))
	m.HandleFunc("GET "+prefix+"/apps/{id}/logo", d.authed(authz.SettingsRead, d.logoGet))
	m.HandleFunc("POST "+prefix+"/apps/{id}/keys", d.authed(authz.APIKeyCreate, d.recent(d.keyCreate)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/keys/rotate", d.authed(authz.APIKeyCreate, d.recent(d.keyRotate)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/keys/{kid}/revoke", d.authed(authz.APIKeyCreate, d.recent(d.keyRevoke)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/endpoints", d.authed(authz.SettingsWrite, d.recent(d.endpointCreate)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/endpoints/{eid}", d.authed(authz.SettingsWrite, d.recent(d.endpointUpdate)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/endpoints/{eid}/secret", d.authed(authz.SettingsWrite, d.recent(d.endpointSecretRotate)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/endpoints/{eid}/delete", d.authed(authz.SettingsWrite, d.recent(d.endpointDelete)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/endpoints/{eid}/disable", d.authed(authz.SettingsWrite, d.recent(d.endpointDisable)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/branding", d.authed(authz.SettingsWrite, d.recent(d.brandingSave)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/providers", d.authed(authz.ProviderAccountManage, d.recent(d.providersSave)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/settings/{key}", d.authed(authz.SettingsWrite, d.recent(d.appSettingSet)))
	m.HandleFunc("POST "+prefix+"/apps/{id}/settings/{key}/reset", d.authed(authz.SettingsWrite, d.recent(d.appSettingReset)))
}

func (d *Dashboard) appsPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderApps(w, r, s, http.StatusOK, "")
}

func (d *Dashboard) renderApps(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg string) {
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
	apps = s.visibleApps(apps)
	v := d.shell(r, s, "apps", "Apps")
	v.Error = errMsg
	v.CanManage = s.can(authz.AppCreate)
	for _, a := range apps {
		v.Apps = append(v.Apps, appRow{ID: a.ID, Name: a.Name, Slug: a.Slug, ReturnURL: a.DefaultReturnURL, Created: d.fmtTime(a.CreatedAt)})
	}
	d.render(w, status, "dash_apps", v)
}

func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

func (d *Dashboard) appCreate(w http.ResponseWriter, r *http.Request, s *session) {
	orgID, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	app, err := d.o.Core.CreateApp(r.Context(), s.auditActor(), core.OrgScope{OrgID: orgID}, core.CreateAppInput{
		Name: r.PostForm.Get("name"), Slug: strings.TrimSpace(r.PostForm.Get("slug")), DefaultReturnURL: strings.TrimSpace(r.PostForm.Get("return_url")),
		Mode: d.mode(r, s)})
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/apps/"+app.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrConflict):
		d.renderApps(w, r, s, http.StatusConflict, err.Error())
	case errors.Is(err, core.ErrInvalid):
		d.renderApps(w, r, s, http.StatusBadRequest, err.Error())
	default:
		d.fail(w, err)
	}
}

// loadApp resolves {id} to an app, answering 404 itself when it is missing.
// An app of the other mode than the dashboard's is not shown: a page view
// goes to the same page of its twin (the mode switch moves between the two),
// and a change is refused, so nothing done in test mode can touch a live app.
func (d *Dashboard) loadApp(w http.ResponseWriter, r *http.Request, s *session) (store.App, bool) {
	var app store.App
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) { app, err = store.GetApp(r.Context(), q, r.PathValue("id")); return })
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(r.Context(), app.OrgID) || !s.seesApp(app.ID)) {
		http.NotFound(w, r)
		return app, false
	}
	if err != nil {
		d.fail(w, err)
		return app, false
	}
	if mode := d.mode(r, s); app.Mode != mode {
		if r.Method == http.MethodGet && app.TwinID != "" {
			u := *r.URL
			u.Path = strings.Replace(u.Path, "/apps/"+app.ID, "/apps/"+app.TwinID, 1)
			http.Redirect(w, r, u.String(), http.StatusSeeOther)
			return app, false
		}
		http.Error(w, "This is a "+app.Mode+" app and the dashboard is in "+mode+" mode. Switch modes first.", http.StatusConflict)
		return app, false
	}
	return app, true
}

func (d *Dashboard) appPage(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	tab := r.URL.Query().Get("tab")
	if !slices.Contains(appTabs, tab) {
		tab = appTabKeys
	}
	d.renderApp(w, r, s, app, http.StatusOK, tab, "", nil)
}

type brandingDoc struct {
	Name       string `json:"name,omitempty"`
	Accent     string `json:"accent,omitempty"`
	LogoBlobID string `json:"logo_blob_id,omitempty"`
}

func parseBranding(raw string) brandingDoc {
	var b brandingDoc
	_ = json.Unmarshal([]byte(raw), &b) // an unreadable document shows as empty
	return b
}

// renderApp renders one tab of the app page. reveal is a secret to show once.
func (d *Dashboard) renderApp(w http.ResponseWriter, r *http.Request, s *session, app store.App, status int, tab, errMsg string, reveal *secretReveal) {
	ctx := r.Context()
	v := d.shell(r, s, "apps", app.Name)
	v.Error = errMsg
	v.Reveal = reveal
	av := &appView{EventChoices: webhookEventChoices(nil), ID: app.ID, Name: app.Name, Slug: app.Slug, ReturnURL: app.DefaultReturnURL, Tab: tab, Tabs: appTabs,
		CanKeys: s.can(authz.APIKeyCreate), CanEndpoints: s.can(authz.SettingsWrite), CanBrand: s.can(authz.SettingsWrite),
		CanProviders: s.can(authz.ProviderAccountManage), CanSettings: s.can(authz.SettingsWrite), CanReplay: s.can(authz.WebhookReplay)}
	v.App = av

	var err error
	switch tab {
	case "keys":
		var keys []store.APIKey
		err = d.o.DB.Read(ctx, func(q store.Querier) (err error) { keys, err = store.ListAPIKeys(ctx, q, app.ID); return })
		av.ScopeChoices = authz.AllScopes
		for _, k := range keys {
			if k.Mode != d.mode(r, s) {
				continue
			}
			row := keyRow{ID: k.ID, Mode: k.Mode, Prefix: k.Prefix, Created: d.fmtTime(k.CreatedAt),
				LastUsed: d.fmtTime(k.LastUsedAt), Revoked: !k.RevokedAt.IsZero(), Scopes: "all", Expires: d.fmtTime(k.ExpiresAt),
				Expired: !k.ExpiresAt.IsZero() && !d.o.Now().Before(k.ExpiresAt)}
			if k.Scopes != nil {
				row.Scopes = strings.Join(k.Scopes, ", ")
			}
			av.Keys = append(av.Keys, row)
		}
	case "webhooks":
		var eps []outbound.Endpoint
		eps, err = d.o.Outbound.ListEndpoints(ctx, app.ID)
		for _, ep := range eps {
			if ep.Mode != d.mode(r, s) {
				continue
			}
			av.Endpoints = append(av.Endpoints, endpointRow{ID: ep.ID, URL: ep.URL, Events: strings.Join(ep.EventTypes, ", "), Enabled: ep.Enabled, Mode: ep.Mode, EventChoices: webhookEventChoices(ep.EventTypes), AllEvents: len(ep.EventTypes) == 0})
			if ep.ID == r.URL.Query().Get("endpoint") {
				av.EndpointID = ep.ID
				copy := av.Endpoints[len(av.Endpoints)-1]
				av.EndpointEdit = &copy
			}
		}
		if err == nil && av.EndpointID != "" {
			var dels []store.DeliveryListRow
			var attempts []store.DeliveryAttemptRow
			err = d.o.DB.Read(ctx, func(q store.Querier) (err error) {
				if dels, err = store.ListEndpointDeliveries(ctx, q, av.EndpointID, 50); err != nil {
					return err
				}
				attempts, err = store.ListDeliveryAttempts(ctx, q, av.EndpointID, 20)
				return err
			})
			for _, dl := range dels {
				av.EndpointDeliveries = append(av.EndpointDeliveries, deliveryRow{ID: dl.DeliveryID, EventType: dl.EventType, Endpoint: dl.EndpointURL,
					Status: dl.Status, Attempts: dl.AttemptCount, LastStatus: dl.LastStatus, LastError: dl.LastError, At: d.fmtTime(dl.UpdatedAt)})
			}
			for _, a := range attempts {
				av.DeliveryAttempts = append(av.DeliveryAttempts, deliveryAttemptView{ID: a.ID, DeliveryID: a.DeliveryID,
					Attempt: a.AttemptNo, Status: a.ResponseStatus, Request: a.RequestBody, Response: a.ResponseBody,
					Error: a.Error, Created: d.fmtTime(a.CreatedAt)})
			}
		}
	case "branding":
		var raw string
		err = d.o.DB.Read(ctx, func(q store.Querier) (err error) { raw, err = store.GetAppBranding(ctx, q, app.ID); return })
		b := parseBranding(raw)
		av.Brand = brandView{Name: b.Name, Accent: b.Accent, ReturnURL: app.DefaultReturnURL,
			Currencies: strings.Join(app.AcceptedCurrencies, ", "), HasLogo: b.LogoBlobID != ""}
	case "providers":
		var accts []store.ProviderAccountInfo
		var allowed, shown []string
		err = d.o.DB.Read(ctx, func(q store.Querier) (err error) {
			if accts, err = store.ListProviderAccounts(ctx, q, app.OrgID, d.mode(r, s)); err != nil {
				return
			}
			if allowed, err = store.ListAppProviderAccountIDs(ctx, q, app.ID); err != nil {
				return
			}
			shown, err = d.scopedAccountIDs(ctx, q, s)
			return
		})
		for _, a := range accts {
			if s.Scoped && !slices.Contains(shown, a.ID) {
				continue
			}
			av.Accounts = append(av.Accounts, accountRow{ID: a.ID, Name: a.Name, Connector: a.Connector, Mode: a.Mode, Status: a.Status,
				Currencies: strings.Join(a.Currencies, ", "), Allowed: slices.Contains(allowed, a.ID)})
		}
	case "domains":
		var ds []store.Domain
		err = d.o.DB.Read(ctx, func(q store.Querier) (err error) { ds, err = store.ListDomains(ctx, q, app.ID); return })
		av.Domains, av.Checklist = d.domainRows(ds)
	case "tax":
		av.Tax, err = d.taxProfileFor(ctx, s, app.ID)
	case "settings":
		var rows []settingRow
		rows, err = d.settingRows(ctx, app.ID, app.OrgID, settings.LevelApp)
		v.Table = &settingsTable{Rows: rows, Base: prefix + "/apps/" + app.ID + "/settings", CanWrite: s.can(authz.SettingsWrite)}
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	d.render(w, status, "dash_app", v)
}

func (d *Dashboard) appRedirect(w http.ResponseWriter, r *http.Request, app store.App, tab string) {
	http.Redirect(w, r, prefix+"/apps/"+app.ID+"?tab="+tab, http.StatusSeeOther)
}

func (d *Dashboard) keyCreate(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	mode := d.mode(r, s)
	if !postedModeMatches(r, mode) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "keys", "The requested mode does not match the dashboard mode. Switch modes before making this change.", nil)
		return
	}
	// No scope ticked means a full-access key.
	opts := core.KeyOptions{Scopes: r.PostForm["scope"], Authorize: keyAuthorizer(s)}
	token, _, err := d.o.Core.CreateAPIKeyWith(r.Context(), s.auditActor(), core.OrgScope{OrgID: app.OrgID}, app.ID, mode, opts)
	switch {
	case err == nil:
		d.renderApp(w, r, s, app, http.StatusOK, "keys", "", &secretReveal{Kind: "key", Label: "API key (" + mode + ")", Value: token})
	case errors.Is(err, errKeyPower):
		d.renderApp(w, r, s, app, http.StatusForbidden, "keys", err.Error(), nil)
	case errors.Is(err, core.ErrInvalid):
		d.renderApp(w, r, s, app, http.StatusBadRequest, "keys", err.Error(), nil)
	default:
		d.fail(w, err)
	}
}

// errKeyPower: the key would carry power the person issuing it does not have.
var errKeyPower = errors.New("an API key cannot carry power your role does not have")

// keyAuthorizer refuses a key whose scopes need an action the session lacks:
// payouts need payout.create, refunds refund.create, payments payment.create. A
// full-access key (no scope ticked) needs the payment and refund actions.
func keyAuthorizer(s *session) func([]string) error {
	return func(scopes []string) error {
		for _, a := range authz.ActionsForScopes(scopes) {
			if !s.can(a) {
				return fmt.Errorf("%w (%s)", errKeyPower, a)
			}
		}
		return nil
	}
}

// keyRotate makes a new key and gives the live keys of that mode an expiry
// (grace_hours, default 24): both work until then.
func (d *Dashboard) keyRotate(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	mode := d.mode(r, s)
	if !postedModeMatches(r, mode) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "keys", "The requested mode does not match the dashboard mode. Switch modes before making this change.", nil)
		return
	}
	hours := 24
	if v := strings.TrimSpace(r.PostForm.Get("grace_hours")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 24*90 {
			d.renderApp(w, r, s, app, http.StatusBadRequest, "keys", "The grace period is a whole number of hours, 1 to 2160.", nil)
			return
		}
		hours = n
	}
	// With no scope ticked the new key takes the scopes of the one it replaces.
	token, _, expiring, err := d.o.Core.RotateAPIKey(r.Context(), s.auditActor(), core.OrgScope{OrgID: app.OrgID}, app.ID,
		mode, time.Duration(hours)*time.Hour, core.KeyOptions{Scopes: r.PostForm["scope"], Authorize: keyAuthorizer(s)})
	switch {
	case errors.Is(err, errKeyPower):
		d.renderApp(w, r, s, app, http.StatusForbidden, "keys", err.Error(), nil)
	case err == nil:
		label := "New API key (" + mode + "); " + strconv.Itoa(len(expiring)) + " previous key(s) stop working in " + strconv.Itoa(hours) + " h"
		d.renderApp(w, r, s, app, http.StatusOK, "keys", "", &secretReveal{Kind: "key", Label: label, Value: token})
	case errors.Is(err, core.ErrInvalid):
		d.renderApp(w, r, s, app, http.StatusBadRequest, "keys", err.Error(), nil)
	default:
		d.fail(w, err)
	}
}

func (d *Dashboard) keyRevoke(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	kid := r.PathValue("kid")
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	revoked := false
	err = d.o.DB.Write(r.Context(), func(tx store.Tx) error {
		var err error
		if revoked, err = store.RevokeAPIKey(r.Context(), tx, app.ID, kid, d.o.Now()); err != nil || !revoked {
			return err
		}
		return audit.Record(r.Context(), tx, audit.Entry{OrgID: org, Actor: s.auditActor(), Action: "api_key.revoke", Target: kid,
			After: map[string]string{"app_id": app.ID}, IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	if !revoked {
		http.NotFound(w, r)
		return
	}
	d.appRedirect(w, r, app, "keys")
}

func (d *Dashboard) endpointCreate(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	mode := d.mode(r, s)
	if !postedModeMatches(r, mode) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "The requested mode does not match the dashboard mode. Switch modes before making this change.", nil)
		return
	}
	raw := strings.TrimSpace(r.PostForm.Get("url"))
	if !validHTTPURL(raw) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "The endpoint URL must be an absolute http(s) URL.", nil)
		return
	}
	types := endpointFormEvents(r)
	if r.PostForm.Get("event_scope") == "selected" && len(types) == 0 {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "Select at least one event or choose All events.", nil)
		return
	}
	ep, secret, err := d.o.Outbound.CreateEndpoint(r.Context(), outbound.CreateEndpointInput{OrgID: app.OrgID, AppID: app.ID, URL: raw, EventTypes: types, Mode: mode,
		Secret: strings.TrimSpace(r.PostForm.Get("signing_secret"))})
	if errors.Is(err, stdwebhooks.ErrInvalidSecret) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", invalidSecretMessage, nil)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "webhook_endpoint.create", ep.ID, nil, map[string]any{"app_id": app.ID, "url": ep.URL, "event_types": ep.EventTypes, "mode": ep.Mode}); err != nil {
		d.fail(w, err)
		return
	}
	d.renderApp(w, r, s, app, http.StatusOK, "webhooks", "", &secretReveal{Kind: "webhook", Label: "Signing secret for " + ep.URL, Value: secret})
}

func postedModeMatches(r *http.Request, current string) bool {
	posted := strings.TrimSpace(r.PostForm.Get("mode"))
	return posted == "" || posted == current
}

func (d *Dashboard) endpointDisable(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	eid := r.PathValue("eid")
	ep, err := d.o.DB.GetEndpoint(r.Context(), eid)
	if errors.Is(err, store.ErrNotFound) || err == nil && (ep.AppID != app.ID || ep.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err == nil {
		err = d.o.Outbound.DisableEndpoint(r.Context(), eid)
	}
	if err == nil {
		err = d.record(r.Context(), r, s, "webhook_endpoint.disable", eid, map[string]any{"enabled": true}, map[string]any{"enabled": false})
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "webhooks")
}

const invalidSecretMessage = "The signing secret must be whsec_ followed by base64 of 24 to 64 bytes. Leave it blank to generate one."

func endpointEventTypes(raw string) []string {
	var types []string
	for _, typ := range strings.Split(raw, ",") {
		if typ = strings.TrimSpace(typ); typ != "" && !slices.Contains(types, typ) {
			types = append(types, typ)
		}
	}
	return types
}

func (d *Dashboard) endpointUpdate(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	eid := r.PathValue("eid")
	ep, err := d.o.DB.GetEndpoint(r.Context(), eid)
	if errors.Is(err, store.ErrNotFound) || err == nil && (ep.AppID != app.ID || ep.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	raw := strings.TrimSpace(r.PostForm.Get("url"))
	if !validHTTPURL(raw) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "The endpoint URL must be an absolute http(s) URL.", nil)
		return
	}
	types, enabled := endpointFormEvents(r), r.PostForm.Get("enabled") != ""
	if r.PostForm.Get("event_scope") == "selected" && len(types) == 0 {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "Select at least one event or choose All events.", nil)
		return
	}
	if err := d.o.Outbound.UpdateEndpoint(r.Context(), eid, outbound.EndpointUpdate{URL: &raw, EventTypes: &types, Enabled: &enabled}); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "webhook_endpoint.update", eid,
		map[string]any{"url": ep.URL, "event_types": ep.EventTypes, "enabled": ep.Enabled},
		map[string]any{"url": raw, "event_types": types, "enabled": enabled}); err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "webhooks&endpoint="+eid)
}

func (d *Dashboard) endpointSecretRotate(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	eid := r.PathValue("eid")
	ep, err := d.o.DB.GetEndpoint(r.Context(), eid)
	if errors.Is(err, store.ErrNotFound) || err == nil && (ep.AppID != app.ID || ep.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	secret, action, after := strings.TrimSpace(r.PostForm.Get("signing_secret")), "webhook_endpoint.secret_set", map[string]any{"set": true}
	if secret == "" {
		secret, err = d.o.Outbound.RotateEndpointSecret(r.Context(), eid)
		action, after = "webhook_endpoint.secret_rotate", map[string]any{"rotated": true}
	} else {
		err = d.o.Outbound.SetEndpointSecret(r.Context(), eid, secret)
	}
	if errors.Is(err, stdwebhooks.ErrInvalidSecret) {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", invalidSecretMessage, nil)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, action, eid, nil, after); err != nil {
		d.fail(w, err)
		return
	}
	d.renderApp(w, r, s, app, http.StatusOK, "webhooks", "", &secretReveal{Kind: "webhook", Label: "New signing secret for " + ep.URL, Value: secret})
}

var accentRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// sniffLogo returns the content type of a PNG or JPEG logo, verifying that the
// bytes really decode as such an image.
func sniffLogo(data []byte) (string, error) {
	ct := http.DetectContentType(data)
	if ct != "image/png" && ct != "image/jpeg" {
		return "", errors.New("the logo must be a PNG or JPEG image")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width == 0 || cfg.Height == 0 || "image/"+format != ct {
		return "", errors.New("the logo must be a PNG or JPEG image")
	}
	return ct, nil
}

func (d *Dashboard) brandingSave(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	ctx := r.Context()
	reject := func(msg string) { d.renderApp(w, r, s, app, http.StatusBadRequest, "branding", msg, nil) }
	name := strings.TrimSpace(r.PostForm.Get("display_name"))
	accent := strings.TrimSpace(r.PostForm.Get("accent"))
	ret := strings.TrimSpace(r.PostForm.Get("return_url"))
	currencies := upperList(r.PostForm.Get("accepted_currencies"))
	for _, currency := range currencies {
		if !currencyRE.MatchString(currency) {
			reject("Accepted currencies must be 3-letter ISO codes such as INR, USD or EUR.")
			return
		}
		if _, err := money.Exponent(currency); err != nil {
			reject(currency + " is not a supported ISO-4217 currency code.")
			return
		}
	}
	switch {
	case len([]rune(name)) > 100:
		reject("The display name can be at most 100 characters.")
		return
	case accent != "" && !accentRE.MatchString(accent):
		reject("The accent colour must look like #1a2b3c.")
		return
	case ret != "" && !validHTTPURL(ret):
		reject("The default return URL must be an absolute http(s) URL.")
		return
	}

	var rawBefore string
	if err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { rawBefore, err = store.GetAppBranding(ctx, q, app.ID); return }); err != nil {
		d.fail(w, err)
		return
	}
	before := parseBranding(rawBefore)
	after := brandingDoc{Name: name, Accent: accent, LogoBlobID: before.LogoBlobID}
	if r.PostForm.Get("remove_logo") != "" {
		after.LogoBlobID = ""
	}

	var blob *store.Blob
	if r.MultipartForm != nil {
		if fhs := r.MultipartForm.File["logo"]; len(fhs) > 0 && fhs[0].Filename != "" {
			if fhs[0].Size > maxLogoBytes {
				reject("The logo must be 512 KB or smaller.")
				return
			}
			f, err := fhs[0].Open()
			if err != nil {
				d.fail(w, err)
				return
			}
			data, err := io.ReadAll(io.LimitReader(f, maxLogoBytes+1))
			f.Close()
			if err != nil {
				d.fail(w, err)
				return
			}
			if len(data) > maxLogoBytes {
				reject("The logo must be 512 KB or smaller.")
				return
			}
			ct, err := sniffLogo(data)
			if err != nil {
				reject(err.Error())
				return
			}
			blob = &store.Blob{ID: ids.New("blob"), OrgID: app.OrgID, Kind: "logo", ContentType: ct, Data: data, CreatedAt: d.o.Now()}
			after.LogoBlobID = blob.ID
		}
	}
	doc, _ := json.Marshal(after)
	err := d.o.DB.Write(ctx, func(tx store.Tx) error {
		if blob != nil {
			if err := store.InsertBlob(ctx, tx, *blob); err != nil {
				return err
			}
		}
		if err := store.SetAppBranding(ctx, tx, app.ID, string(doc), d.o.Now()); err != nil {
			return err
		}
		if err := store.SetAppReturnURL(ctx, tx, app.ID, ret, d.o.Now()); err != nil {
			return err
		}
		if err := store.SetAppAcceptedCurrencies(ctx, tx, app.ID, currencies, d.o.Now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: s.auditActor(), Action: "app.update", Target: app.ID,
			Before: map[string]any{"branding": before, "default_return_url": app.DefaultReturnURL, "accepted_currencies": app.AcceptedCurrencies},
			After:  map[string]any{"branding": after, "default_return_url": ret, "accepted_currencies": currencies}, IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "branding")
}

func (d *Dashboard) logoGet(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	var blob store.Blob
	err := d.o.DB.Read(r.Context(), func(q store.Querier) error {
		raw, err := store.GetAppBranding(r.Context(), q, app.ID)
		if err != nil {
			return err
		}
		id := parseBranding(raw).LogoBlobID
		if id == "" {
			return store.ErrNotFound
		}
		blob, err = store.GetBlob(r.Context(), q, id)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", blob.ContentType)
	w.Header().Set("Content-Length", fmt.Sprint(len(blob.Data)))
	_, _ = w.Write(blob.Data)
}

func (d *Dashboard) providersSave(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	ctx := r.Context()
	want := r.PostForm["account"]
	var accts []store.ProviderAccountInfo
	var before, shown []string
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if accts, err = store.ListProviderAccounts(ctx, q, app.OrgID, ""); err != nil {
			return
		}
		if before, err = store.ListAppProviderAccountIDs(ctx, q, app.ID); err != nil {
			return
		}
		shown, err = d.scopedAccountIDs(ctx, q, s)
		return
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	mode := d.mode(r, s)
	known, accountMode := map[string]bool{}, map[string]string{}
	for _, a := range accts {
		accountMode[a.ID] = a.Mode
		if a.Mode == mode && (!s.Scoped || slices.Contains(shown, a.ID)) {
			known[a.ID] = true
		}
	}
	for _, id := range want {
		if !known[id] {
			d.renderApp(w, r, s, app, http.StatusBadRequest, "providers", "Unknown provider account "+id+".", nil)
			return
		}
	}
	// The form only shows the current mode. Keep links for the other mode so
	// editing test accounts cannot silently change live routing, or vice versa.
	for _, id := range before {
		if accountMode[id] != "" && accountMode[id] != mode {
			want = append(want, id)
		}
	}
	slices.Sort(want)
	want = slices.Compact(want)
	err = d.o.DB.Write(ctx, func(tx store.Tx) error {
		if err := store.SetAppProviderAccounts(ctx, tx, app.ID, want); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: s.auditActor(), Action: "app.providers.update", Target: app.ID,
			Before: map[string]any{"provider_accounts": before}, After: map[string]any{"provider_accounts": want}, IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "providers")
}

// settingRows lists every setting settable at level with its effective value
// and where it comes from. appID empty means the org page.
func (d *Dashboard) settingRows(ctx context.Context, appID, orgID string, level settings.Level) ([]settingRow, error) {
	var rows []settingRow
	for _, def := range settings.Defs() {
		if def.Levels&level == 0 {
			continue
		}
		var val settings.Value
		var err error
		if appID != "" {
			val, err = d.o.Settings.Resolve(ctx, appID, def.Key)
		} else {
			val, err = d.o.Settings.ResolveOrg(ctx, orgID, def.Key)
		}
		if err != nil {
			return nil, err
		}
		row := describe(def, val)
		if def.Key == "time_zone" && row.Text == "server" {
			row.Aux = d.o.Location.String()
		}
		rows = append(rows, row)
	}
	sortSettingRows(rows)
	return rows, nil
}

// settingErr maps settings errors to a message for the form; ok is false for
// errors that are not the operator's doing.
func settingErr(err error) (string, bool) {
	if errors.Is(err, settings.ErrInvalid) || errors.Is(err, settings.ErrUnknownKey) || errors.Is(err, settings.ErrWrongLevel) {
		return err.Error(), true
	}
	return "", false
}

func (d *Dashboard) appSettingSet(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	err := d.o.Settings.SetApp(r.Context(), s.auditActor(), app.OrgID, app.ID, r.PathValue("key"), settingJSON(r.PathValue("key"), r.PostForm["value"]))
	if msg, bad := settingErr(err); bad {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "settings", msg, nil)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "settings")
}

func (d *Dashboard) appSettingReset(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	err := d.o.Settings.ResetApp(r.Context(), s.auditActor(), app.OrgID, app.ID, r.PathValue("key"))
	if msg, bad := settingErr(err); bad {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "settings", msg, nil)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "settings")
}

func (d *Dashboard) endpointDelete(w http.ResponseWriter, r *http.Request, s *session) {
	app, ok := d.loadApp(w, r, s)
	if !ok {
		return
	}
	if r.PostForm.Get("confirm") != "delete" {
		d.renderApp(w, r, s, app, http.StatusBadRequest, "webhooks", "Confirm deletion before deleting the webhook.", nil)
		return
	}
	eid := r.PathValue("eid")
	ep, err := d.o.DB.GetEndpoint(r.Context(), eid)
	if errors.Is(err, store.ErrNotFound) || err == nil && (ep.AppID != app.ID || ep.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err == nil {
		err = d.o.Outbound.DeleteEndpoint(r.Context(), eid)
	}
	if err == nil {
		err = d.record(r.Context(), r, s, "webhook_endpoint.delete", eid, map[string]any{"url": ep.URL, "enabled": ep.Enabled}, map[string]any{"deleted": true})
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	d.appRedirect(w, r, app, "webhooks")
}

// endpointFormEvents also accepts older comma-separated forms.
func endpointFormEvents(r *http.Request) []string {
	if r.PostForm.Get("event_scope") == "all" {
		return nil
	}
	return endpointEventTypes(strings.Join(r.PostForm["events"], ","))
}

func webhookEventChoices(selected []string) []eventChoice {
	names := []string{
		"payment.created", "payment.requires_action", "payment.processing", "payment.succeeded", "payment.failed", "payment.canceled", "payment.expired", "payment.needs_review", "payment.duplicate_refunded",
		"refund.created", "refund.succeeded", "refund.failed",
		"dispute.opened", "dispute.updated", "dispute.won", "dispute.lost",
		"subscription.created", "subscription.activated", "subscription.renewed", "subscription.renewal_upcoming", "subscription.past_due", "subscription.canceled", "subscription.ended", "subscription.incomplete_expired", "subscription.updated", "subscription.reauthorization_required",
		"mandate.created", "mandate.activated", "mandate.revoked", "mandate.expired", "mandate.failed",
		"invoice.issued", "credit_note.issued", "payment_link.created", "payment_link.deactivated",
		"payout.created", "payout.processing", "payout.succeeded", "payout.failed", "payout.reversed", "payout.needs_review",
	}
	// Keep custom or legacy subscriptions selectable when editing.
	for _, name := range selected {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	out := make([]eventChoice, 0, len(names))
	for _, name := range names {
		out = append(out, eventChoice{Name: name, Selected: slices.Contains(selected, name)})
	}
	return out
}

// scopedAccountIDs lists the provider accounts a limited user may see: those
// already linked to an app they can see. Other accounts belong to other apps.
func (d *Dashboard) scopedAccountIDs(ctx context.Context, q store.Querier, s *session) ([]string, error) {
	var out []string
	if !s.Scoped {
		return out, nil
	}
	for _, id := range s.Apps {
		ids, err := store.ListAppProviderAccountIDs(ctx, q, id)
		if err != nil {
			return nil, err
		}
		out = append(out, ids...)
	}
	return out, nil
}
