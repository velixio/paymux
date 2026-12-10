package dashboard

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
)

// The consent page: where a signed-in user approves an AI client that sent
// them here from /oauth/authorize's metadata entry (authorization_endpoint).
// The page is the dashboard's own: sign-in, 2FA, a recent sign-in and the
// agent.connect action are checked by authed and recent, and the form carries
// the dashboard CSRF token. Every authorize parameter is checked on the GET and
// again on the POST, because the POST is what mints the code.
//
// Until the client and its redirect URI are verified nothing is redirected: an
// error is a page. Once they are, the page is the only answer too (Deny is the
// one redirect with an error), so a client can never bounce a user anywhere
// but to a registered URI with a code the user approved.

const (
	consentPath    = prefix + "/oauth/authorize"
	cookieNext     = "pm_next" // where to go after sign-in: the consent URL of a signed-out visitor
	nextCookieSecs = 600
	maxStateLen    = 512
)

// authorizeKeys are the authorize request parameters the hub reads.
var authorizeKeys = []string{"response_type", "client_id", "redirect_uri", "state", "code_challenge", "code_challenge_method", "resource"}

// consentScopeDesc is the one-line description of each scope.
var consentScopeDesc = map[string]string{
	"read":     "Read payments, refunds, customers, disputes, subscriptions, invoices and apps.",
	"logs":     "Read the hub's logs, for live and test mode alike.",
	"audit":    "Read the org's audit log, for live and test mode alike; needs all apps.",
	"payments": "Approve, reject and sync payments; tag payments as fraud; block customers.",
	"refunds":  "Create refunds.",
}

type consentScope struct {
	Name, Desc string
	Checked    bool // read: always granted
}

type consentApp struct{ ID, Name, Mode string }

// consentView is the data of the consent page.
type consentView struct {
	Client    string
	Host      string
	FirstTime bool
	Scopes    []consentScope
	Mode      string
	Apps      []consentApp
	Params    []consentParam // the authorize parameters, carried into the POST
}

type consentParam struct{ Name, Value string }

// consentRequest is a verified authorize request.
type consentRequest struct {
	client      store.OAuthClientRow
	redirectURI string
	challenge   string
	state       string
	params      []consentParam
}

func (d *Dashboard) routesConsent() {
	h := d.authed(authz.AgentConnect, d.recent(d.consent))
	d.mux.HandleFunc("GET "+consentPath, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := d.currentSession(r); !ok {
			// Sign in, then come back here with the same query.
			d.setCookie(w, cookieNext, r.URL.RequestURI(), nextCookieSecs)
		}
		h(w, r)
	})
	d.mux.HandleFunc("POST "+consentPath, h)
}

// afterSignIn is where a user goes after signing in: the consent page they
// were sent from, when they were, else the overview.
func (d *Dashboard) afterSignIn(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(cookieNext)
	if err != nil {
		return prefix + "/overview"
	}
	d.clearCookie(w, cookieNext)
	next := safeNext(c.Value, "")
	if next != consentPath && !strings.HasPrefix(next, consentPath+"?") {
		return prefix + "/overview"
	}
	return next
}

func (d *Dashboard) consent(w http.ResponseWriter, r *http.Request, s *session) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	if d.o.OAuth == nil {
		http.NotFound(w, r)
		return
	}
	in := r.URL.Query()
	if r.Method == http.MethodPost {
		in = r.PostForm
	}
	req, msg := d.verifyAuthorize(r, in)
	if msg != "" {
		d.consentError(w, r, s, msg)
		return
	}
	if r.Method == http.MethodPost {
		d.consentDecide(w, r, s, req)
		return
	}
	allowed, msg := consentScopes(s)
	if msg != "" {
		d.consentError(w, r, s, msg)
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	var (
		apps   []store.App
		grants []store.OAuthGrantRow
	)
	if err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		if apps, err = store.ListApps(r.Context(), q, org); err != nil {
			return err
		}
		grants, err = store.ListOAuthGrants(r.Context(), q, org, "")
		return err
	}); err != nil {
		d.fail(w, err)
		return
	}
	cv := &consentView{Client: req.client.Name, Host: redirectHost(req.redirectURI), Mode: d.mode(r, s), Params: req.params,
		FirstTime: !slices.ContainsFunc(grants, func(g store.OAuthGrantRow) bool {
			return g.ClientID == req.client.ID && g.RevokedAt.IsZero() && d.o.Now().Before(g.ExpiresAt)
		})}
	for _, sc := range allowed {
		cv.Scopes = append(cv.Scopes, consentScope{Name: sc, Desc: consentScopeDesc[sc], Checked: sc == "read"})
	}
	for _, a := range s.visibleApps(apps) {
		cv.Apps = append(cv.Apps, consentApp{ID: a.ID, Name: a.Name, Mode: a.Mode})
	}
	// form-action 'self' makes browsers block the redirect that answers the
	// form post when it leaves the site, so this page (the one holding the
	// form) also allows the origin of the verified redirect URI.
	allowFormTarget(w.Header(), req.redirectURI)
	v := d.shell(r, s, "", "Connect "+req.client.Name+" to Paymux")
	v.Consent = cv
	d.render(w, http.StatusOK, "dash_oauth_consent", v)
}

// verifyAuthorize checks the authorize parameters. On failure it returns the
// message for the error page.
func (d *Dashboard) verifyAuthorize(r *http.Request, in url.Values) (consentRequest, string) {
	const bad = "This connection request is not valid. Start again from the app."
	// RFC 6749 section 3.1: an authorize parameter may not repeat. Only these
	// are checked: the consent form's own scopes and app fields repeat by design.
	for _, k := range authorizeKeys {
		if len(in[k]) > 1 {
			return consentRequest{}, bad
		}
	}
	var client store.OAuthClientRow
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		client, err = store.GetOAuthClient(r.Context(), q, in.Get("client_id"))
		return
	})
	if errors.Is(err, store.ErrNotFound) {
		return consentRequest{}, "This app is not registered with Paymux. Start again from the app."
	}
	if err != nil {
		d.o.Logger.Error("dashboard: oauth client", "err", err)
		return consentRequest{}, "Paymux could not check this request. Try again."
	}
	uri := in.Get("redirect_uri")
	if uri == "" || !slices.Contains(client.RedirectURIs, uri) || oauth.ValidateRedirectURI(uri) != nil {
		return consentRequest{}, "The address this app asked to return to is not one it registered."
	}
	base := strings.TrimRight(d.o.OAuth.Base, "/")
	challenge, state := in.Get("code_challenge"), in.Get("state")
	switch {
	case in.Get("response_type") != "code",
		!validChallenge(challenge),
		in.Get("code_challenge_method") != "S256",
		in.Get("resource") != base+"/mcp",
		len(state) > maxStateLen:
		return consentRequest{}, bad
	}
	req := consentRequest{client: client, redirectURI: uri, challenge: challenge, state: state}
	for _, k := range []string{"response_type", "client_id", "redirect_uri", "code_challenge", "code_challenge_method", "resource", "state"} {
		if k == "state" && state == "" {
			continue
		}
		req.params = append(req.params, consentParam{k, in.Get(k)})
	}
	return req, ""
}

// consentScopes are the scopes the user's role allows, in the standard order.
func consentScopes(s *session) ([]string, string) {
	var out []string
	for _, sc := range oauth.Scopes {
		if slices.ContainsFunc(oauth.ScopeActions[sc], func(a authz.Action) bool { return !s.can(a) }) {
			continue
		}
		out = append(out, sc)
	}
	if !slices.Contains(out, "read") {
		return nil, "Your role cannot read payments, so it cannot connect an AI client."
	}
	return out, ""
}

func (d *Dashboard) consentDecide(w http.ResponseWriter, r *http.Request, s *session, req consentRequest) {
	back := func(q url.Values) {
		u, _ := url.Parse(req.redirectURI)
		vals := u.Query()
		for k, vs := range q {
			vals[k] = vs
		}
		if req.state != "" {
			vals.Set("state", req.state)
		}
		u.RawQuery = vals.Encode()
		http.Redirect(w, r, u.String(), http.StatusSeeOther)
	}
	if r.PostForm.Get("decision") != "allow" {
		back(url.Values{"error": {"access_denied"}})
		return
	}
	allowed, msg := consentScopes(s)
	if msg != "" {
		d.consentError(w, r, s, msg)
		return
	}
	scopes, err := oauth.ParseScopes(strings.Join(r.PostForm["scopes"], " "))
	if err != nil {
		d.consentError(w, r, s, "That includes a permission Paymux does not offer.")
		return
	}
	for _, sc := range scopes {
		if !slices.Contains(allowed, sc) {
			d.consentError(w, r, s, "Your role may not grant the "+sc+" permission.")
			return
		}
	}
	mode := r.PostForm.Get("mode")
	if mode != "live" && mode != "test" {
		d.consentError(w, r, s, "Choose live or test.")
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	var appIDs []string // empty: all apps, including new ones
	if r.PostForm.Get("apps") == "some" {
		var apps []store.App
		if err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
			apps, err = store.ListApps(r.Context(), q, org)
			return
		}); err != nil {
			d.fail(w, err)
			return
		}
		for _, id := range r.PostForm["app"] {
			i := slices.IndexFunc(apps, func(a store.App) bool { return a.ID == id })
			if i < 0 || apps[i].Mode != mode || !s.seesApp(id) {
				d.consentError(w, r, s, "Choose apps of the "+mode+" mode.")
				return
			}
			if !slices.Contains(appIDs, id) {
				appIDs = append(appIDs, id)
			}
		}
		if len(appIDs) == 0 {
			d.consentError(w, r, s, "Choose at least one app, or all apps.")
			return
		}
	}
	now := d.o.Now()
	grant := store.OAuthGrantRow{ID: ids.New("ogr"), OrgID: org, UserID: s.User.ID, ClientID: req.client.ID, Mode: mode,
		Scopes: scopes, AppIDs: appIDs, CreatedAt: now, ExpiresAt: now.Add(oauth.GrantMax)}
	var code string
	err = d.o.DB.Write(r.Context(), func(tx store.Tx) error {
		if err := store.InsertOAuthGrant(r.Context(), tx, grant); err != nil {
			return err
		}
		if err := store.ApproveOAuthClient(r.Context(), tx, req.client.ID, now); err != nil {
			return err
		}
		if code, err = d.o.OAuth.IssueCode(r.Context(), tx, grant.ID, req.redirectURI, req.challenge); err != nil {
			return err
		}
		return audit.Record(r.Context(), tx, audit.Entry{OrgID: org, Actor: s.auditActor(), Action: "oauth.grant", Target: grant.ID,
			After: map[string]any{"client": req.client.ID, "scopes": scopes, "mode": mode, "apps": appIDs}, IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	if al := d.o.OAuth.Alerts; al != nil {
		if err := al.Raise(r.Context(), notify.Alert{Severity: notify.SeverityInfo, Kind: "mcp.connected",
			Message: s.User.Email + " connected " + req.client.Name + " over MCP (" + mode + ", " + strings.Join(scopes, ", ") + ")",
			Refs:    map[string]string{"grant": grant.ID, "client": req.client.ID}}); err != nil {
			d.o.Logger.Warn("dashboard: raise mcp.connected", "err", err)
		}
	}
	back(url.Values{"code": {code}})
}

func (d *Dashboard) consentError(w http.ResponseWriter, r *http.Request, s *session, msg string) {
	v := d.shell(r, s, "", "Cannot connect this app")
	v.Error = msg
	d.render(w, http.StatusBadRequest, "dash_oauth_error", v)
}

// redirectHost is the host (with port) the user is sent back to.
func redirectHost(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return u.Host
}

// allowFormTarget adds the origin of uri to the response's form-action.
func allowFormTarget(h http.Header, uri string) {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" || !oauth.StrictAuthority(u.Host) {
		return
	}
	csp := h.Get("Content-Security-Policy")
	h.Set("Content-Security-Policy", strings.Replace(csp, "form-action 'self'", "form-action 'self' "+u.Scheme+"://"+u.Host, 1))
}

// UserCanConnect reports whether the user exists, is enabled and holds a role
// with agent.connect, resolving roles through the dashboard's own cache.
func (d *Dashboard) UserCanConnect(ctx context.Context, userID string) (bool, error) {
	u, err := d.o.DB.UserByID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || u.Disabled {
		return false, err
	}
	actor := authz.Actor{Kind: authz.KindUser, ID: u.ID, Role: authz.Role(u.Role)}
	return authz.CanWith(d.roles, actor, authz.AgentConnect, authz.Resource{}), nil
}

// validChallenge is an S256 challenge: 43 characters of base64url.
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	for _, r := range c {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
