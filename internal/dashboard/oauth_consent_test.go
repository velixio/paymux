package dashboard

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

type alertLog struct {
	mu   sync.Mutex
	kind []string
}

func (a *alertLog) Raise(_ context.Context, al notify.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kind = append(a.kind, al.Kind)
	return nil
}

const (
	consentBase     = "http://localhost:8080"
	consentRedirect = "http://127.0.0.1:53682/callback"
	consentChall    = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

// consentEnv is an env whose dashboard serves the consent page, with one
// registered client.
func consentEnv(t *testing.T, db *store.DB) (*env, *alertLog) {
	t.Helper()
	al := &alertLog{}
	e := newEnv(t, db, func(o *Options) {
		o.OAuth = &oauth.Server{DB: db, Base: consentBase, Alerts: al}
	})
	err := db.Write(ctx, func(tx store.Tx) error {
		return store.InsertOAuthClient(ctx, tx, store.OAuthClientRow{ID: "ocl_1", Name: "Claude Desktop",
			RedirectURIs: []string{consentRedirect}, CreatedAt: e.clk.Now()})
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, al
}

func authorizeQuery(over map[string]string) url.Values {
	q := url.Values{"response_type": {"code"}, "client_id": {"ocl_1"}, "redirect_uri": {consentRedirect},
		"code_challenge": {consentChall}, "code_challenge_method": {"S256"}, "resource": {consentBase + "/mcp"}, "state": {"st 1&x"}}
	for k, v := range over {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	return q
}

func (e *env) consentGet(c *http.Client, q url.Values) (*http.Response, string) {
	return e.get(c, "/dashboard/oauth/authorize?"+q.Encode())
}

func (e *env) consentPost(c *http.Client, q url.Values, extra url.Values) (*http.Response, string) {
	e.t.Helper()
	_, page := e.consentGet(c, q)
	form := url.Values{"csrf": {csrfOf(e.t, page)}}
	for k, v := range q {
		form[k] = v
	}
	for k, v := range extra {
		form[k] = v
	}
	return e.post(c, "/dashboard/oauth/authorize", form)
}

func wantErrorPage(t *testing.T, what string, r *http.Response, body string) {
	t.Helper()
	if r.StatusCode != 400 || r.Header.Get("Location") != "" || !strings.Contains(body, "Cannot connect this app") {
		t.Errorf("%s: status %d location %q, want the error page", what, r.StatusCode, r.Header.Get("Location"))
	}
}

func TestConsentRefusesUnknownClientWithoutRedirect(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		r, body := e.consentGet(c, authorizeQuery(map[string]string{"client_id": "ocl_nope"}))
		wantErrorPage(t, "unknown client", r, body)
	})
}

func TestConsentRefusesUnregisteredRedirect(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		for _, uri := range []string{"https://evil.example/cb", consentRedirect + "/", "http://127.0.0.1:1/callback"} {
			r, body := e.consentGet(c, authorizeQuery(map[string]string{"redirect_uri": uri}))
			wantErrorPage(t, uri, r, body)
		}
		r, body := e.consentGet(c, authorizeQuery(map[string]string{"redirect_uri": ""}))
		wantErrorPage(t, "no redirect", r, body)
	})
}

func TestConsentNeedsPKCEAndResource(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		for name, over := range map[string]map[string]string{
			"no challenge":   {"code_challenge": ""},
			"plain":          {"code_challenge_method": "plain"},
			"no method":      {"code_challenge_method": ""},
			"no resource":    {"resource": ""},
			"other resource": {"resource": "https://other.example/mcp"},
			"token flow":     {"response_type": "token"},
		} {
			r, body := e.consentGet(c, authorizeQuery(over))
			wantErrorPage(t, name, r, body)
		}
	})
}

func TestConsentShowsRedirectHostAndRoleScopes(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		if err := db.CreateRole(ctx, "reader", []string{"agent.connect", "payment.read"}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		e.d.roles.Invalidate()
		c := e.roleClient("reader")
		r, body := e.consentGet(c, authorizeQuery(nil))
		if r.StatusCode != 200 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		if !strings.Contains(body, "<strong>127.0.0.1:53682</strong>") {
			t.Errorf("the redirect host is not in bold:\n%s", body)
		}
		if !strings.Contains(body, `value="read"`) {
			t.Error("read is not offered")
		}
		for _, sc := range []string{"payments", "refunds", "logs", "audit"} {
			if strings.Contains(body, `name="scopes" value="`+sc+`"`) {
				t.Errorf("scope %s offered to a role that cannot use it", sc)
			}
		}
		if !strings.Contains(body, "First time this app connects") {
			t.Error("first connection not said")
		}
		if !strings.Contains(r.Header.Get("Content-Security-Policy"), "form-action 'self' http://127.0.0.1:53682;") ||
			!strings.Contains(r.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") || r.Header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("headers: %q", r.Header.Get("Content-Security-Policy"))
		}
	})
}

func TestConsentAllow(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, al := consentEnv(t, db)
		c := e.roleClient("admin")
		r, body := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"payments"}, "mode": {"test"}, "apps": {"all"}})
		if r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		loc, err := url.Parse(r.Header.Get("Location"))
		if err != nil || loc.Scheme+"://"+loc.Host+loc.Path != consentRedirect {
			t.Fatalf("location %q", r.Header.Get("Location"))
		}
		if !strings.HasPrefix(loc.Query().Get("code"), "pmoc_") || loc.Query().Get("state") != "st 1&x" {
			t.Errorf("query %v", loc.Query())
		}
		var grants []store.OAuthGrantRow
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			grants, err = store.ListOAuthGrants(ctx, q, "org_default", "")
			return
		}); err != nil || len(grants) != 1 {
			t.Fatalf("grants %v %v", grants, err)
		}
		g := grants[0]
		if strings.Join(g.Scopes, ",") != "read,payments" || g.Mode != "test" || len(g.AppIDs) != 0 || g.UserID != "usr_admin" ||
			g.ClientID != "ocl_1" || !g.ExpiresAt.Equal(e.clk.Now().Add(oauth.GrantMax)) {
			t.Errorf("grant %+v", g)
		}
		var cl store.OAuthClientRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { cl, err = store.GetOAuthClient(ctx, q, "ocl_1"); return })
		if cl.ApprovedAt.IsZero() {
			t.Error("client not approved")
		}
		if n := e.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'oauth.grant' AND actor_id = 'usr_admin' AND target = ?`, g.ID); n != 1 {
			t.Errorf("audit rows: %d", n)
		}
		if len(al.kind) != 1 || al.kind[0] != "mcp.connected" {
			t.Errorf("alerts %v", al.kind)
		}
		// The next visit is no longer the first.
		_, page := e.consentGet(c, authorizeQuery(nil))
		if strings.Contains(page, "First time this app connects") {
			t.Error("still the first time")
		}
	})
}

// consentGrant returns the only grant of the org.
func consentGrant(t *testing.T, db *store.DB) store.OAuthGrantRow {
	t.Helper()
	var grants []store.OAuthGrantRow
	if err := db.Read(ctx, func(q store.Querier) (err error) {
		grants, err = store.ListOAuthGrants(ctx, q, "org_default", "")
		return
	}); err != nil || len(grants) != 1 {
		t.Fatalf("grants %v %v", grants, err)
	}
	return grants[0]
}

func TestConsentAllowSeveralScopes(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		r, body := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"payments", "refunds"}, "mode": {"live"}, "apps": {"all"}})
		if r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		if got := strings.Join(consentGrant(t, db).Scopes, ","); got != "read,payments,refunds" {
			t.Errorf("scopes %q", got)
		}
	})
}

func TestConsentAllowSeveralApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedTestApp("alpha"), e.seedTestApp("beta")
		c := e.roleClient("admin")
		r, body := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"payments"}, "mode": {"test"}, "apps": {"some"}, "app": {a.ID, b.ID}})
		if r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		g := consentGrant(t, db)
		if len(g.AppIDs) != 2 || !slices.Contains(g.AppIDs, a.ID) || !slices.Contains(g.AppIDs, b.ID) {
			t.Errorf("apps %v", g.AppIDs)
		}
	})
}

func TestConsentPostRefusesRepeatedAuthorizeParams(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		for _, k := range []string{"client_id", "redirect_uri", "state", "resource", "code_challenge", "response_type"} {
			q := authorizeQuery(nil)
			_, page := e.consentGet(c, q)
			form := url.Values{"csrf": {csrfOf(t, page)}, "decision": {"allow"}, "scopes": {"payments"}, "mode": {"live"}, "apps": {"all"}}
			for kk, v := range q {
				form[kk] = v
			}
			form.Add(k, q.Get(k))
			r, body := e.post(c, "/dashboard/oauth/authorize", form)
			wantErrorPage(t, "repeated "+k, r, body)
		}
	})
}

func TestConsentDeny(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, al := consentEnv(t, db)
		c := e.roleClient("admin")
		r, _ := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"deny"}, "scopes": {"payments"}, "mode": {"test"}})
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != 303 || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "st 1&x" || loc.Query().Get("code") != "" {
			t.Fatalf("status %d location %q", r.StatusCode, r.Header.Get("Location"))
		}
		if n := e.count(`SELECT COUNT(*) FROM oauth_grants`); n != 0 {
			t.Errorf("%d grants", n)
		}
		if len(al.kind) != 0 {
			t.Errorf("alerts %v", al.kind)
		}
	})
}

func TestConsentForbiddenWithoutAgentConnect(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("viewer")
		r, _ := e.consentGet(c, authorizeQuery(nil))
		if r.StatusCode != 403 || r.Header.Get("Location") != "" {
			t.Errorf("get: %d", r.StatusCode)
		}
		form := authorizeQuery(nil)
		form.Set("csrf", e.authedCSRF(c))
		form.Set("decision", "allow")
		r, _ = e.post(c, "/dashboard/oauth/authorize", form)
		if r.StatusCode != 403 || r.Header.Get("Location") != "" {
			t.Errorf("post: %d", r.StatusCode)
		}
	})
}

func TestConsentRejectsScopeAboveRole(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		if err := db.CreateRole(ctx, "reader", []string{"agent.connect", "payment.read"}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		e.d.roles.Invalidate()
		c := e.roleClient("reader")
		r, body := e.consentPost(c, authorizeQuery(nil), url.Values{"decision": {"allow"}, "scopes": {"refunds"}, "mode": {"live"}})
		if r.StatusCode != 400 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		if n := e.count(`SELECT COUNT(*) FROM oauth_grants`); n != 0 {
			t.Errorf("%d grants", n)
		}
	})
}

func TestConsentPostRevalidatesAuthorizeParams(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		_, page := e.consentGet(c, authorizeQuery(nil))
		r, body := e.post(c, "/dashboard/oauth/authorize", url.Values{"csrf": {csrfOf(t, page)}, "decision": {"allow"}, "mode": {"live"},
			"client_id": {"ocl_1"}, "redirect_uri": {"https://evil.example/cb"}, "response_type": {"code"}, "code_challenge": {consentChall},
			"code_challenge_method": {"S256"}, "resource": {consentBase + "/mcp"}})
		wantErrorPage(t, "post with other redirect", r, body)
	})
}

func TestConsentSignedOutReturnsAfterSignIn(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, secret := e.seedUser("alice@example.com", "admin", true)
		c := e.client()
		q := authorizeQuery(nil)
		r, _ := e.consentGet(c, q)
		if r.StatusCode != 303 || !strings.HasSuffix(r.Header.Get("Location"), "/dashboard/login") {
			t.Fatalf("signed out: %d %q", r.StatusCode, r.Header.Get("Location"))
		}
		r = e.login(c, "alice@example.com", secret)
		r, _ = e.get(c, r.Header.Get("Location"))
		if got, want := r.Header.Get("Location"), "/dashboard/oauth/authorize?"+q.Encode(); got != want {
			t.Errorf("after sign-in: %q, want %q", got, want)
		}
	})
}

func TestConsentPostNeedsCSRF(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		for _, tok := range []string{"", "bogus"} {
			form := authorizeQuery(nil)
			form.Set("decision", "allow")
			form.Set("mode", "live")
			if tok != "" {
				form.Set("csrf", tok)
			}
			r, _ := e.post(c, "/dashboard/oauth/authorize", form)
			if r.StatusCode != 403 || r.Header.Get("Location") != "" {
				t.Errorf("csrf %q: status %d", tok, r.StatusCode)
			}
		}
		if n := e.count(`SELECT COUNT(*) FROM oauth_grants`); n != 0 {
			t.Errorf("%d grants", n)
		}
	})
}

func TestConsentNextCookieOnlyReturnsToConsent(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, secret := e.seedUser("alice@example.com", "admin", true)
		c := e.client()
		e.login(c, "alice@example.com", secret)
		for _, next := range []string{"/dashboard/users", "//evil.example", "https://evil.example/x", "/dashboard/oauth/authorizex"} {
			u, _ := url.Parse(e.srv.URL + "/dashboard/")
			c.Jar.SetCookies(u, []*http.Cookie{{Name: "pm_next", Value: next, Path: "/dashboard"}})
			r, _ := e.get(c, "/dashboard/")
			if got := r.Header.Get("Location"); got != "/dashboard/overview" {
				t.Errorf("pm_next %q: landed on %q", next, got)
			}
		}
	})
}

func TestConsentRefusesBadAuthorizeParams(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		for name, q := range map[string]url.Values{
			"long state":      authorizeQuery(map[string]string{"state": strings.Repeat("a", 513)}),
			"short challenge": authorizeQuery(map[string]string{"code_challenge": consentChall[:42]}),
			"long challenge":  authorizeQuery(map[string]string{"code_challenge": consentChall + "a"}),
			"bad challenge":   authorizeQuery(map[string]string{"code_challenge": consentChall[:42] + "+"}),
		} {
			r, body := e.consentGet(c, q)
			wantErrorPage(t, name, r, body)
		}
		for _, k := range []string{"client_id", "redirect_uri", "state", "resource", "code_challenge", "response_type"} {
			q := authorizeQuery(nil)
			q.Add(k, q.Get(k))
			r, body := e.consentGet(c, q)
			wantErrorPage(t, "repeated "+k, r, body)
		}
		if n := strings.Count(e.pageOKConsent(c), `value="read" checked disabled`); n != 1 {
			t.Errorf("read checkbox not checked+disabled")
		}
	})
}

func (e *env) pageOKConsent(c *http.Client) string {
	_, body := e.consentGet(c, authorizeQuery(nil))
	return body
}

func TestConsentFirstTimeIgnoresRevokedAndExpiredGrants(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		c := e.roleClient("admin")
		now := e.clk.Now()
		g := store.OAuthGrantRow{ID: "ogr_old", OrgID: "org_default", UserID: "usr_admin", ClientID: "ocl_1", Mode: "live",
			Scopes: []string{"read"}, CreatedAt: now, ExpiresAt: now.Add(-1), RevokedAt: time.Time{}}
		put := func(g store.OAuthGrantRow) {
			if err := db.Write(ctx, func(tx store.Tx) error { return store.InsertOAuthGrant(ctx, tx, g) }); err != nil {
				t.Fatal(err)
			}
		}
		put(g) // expired
		g.ID, g.ExpiresAt, g.RevokedAt = "ogr_rev", now.Add(time.Hour), now
		put(g) // revoked
		if _, body := e.consentGet(c, authorizeQuery(nil)); !strings.Contains(body, "First time this app connects") {
			t.Error("revoked and expired grants counted as a previous connection")
		}
		g.ID, g.RevokedAt = "ogr_live", time.Time{}
		put(g)
		if _, body := e.consentGet(c, authorizeQuery(nil)); strings.Contains(body, "First time this app connects") {
			t.Error("an active grant was ignored")
		}
	})
}

func TestAllowFormTargetRefusesOddHosts(t *testing.T) {
	for _, uri := range []string{"https://x.com;script-src/cb", "https://x.com,y/cb", "http://%6cocalhost/cb", "https://X.com/cb"} {
		h := http.Header{"Content-Security-Policy": {"form-action 'self'; base-uri 'none'"}}
		allowFormTarget(h, uri)
		if got := h.Get("Content-Security-Policy"); got != "form-action 'self'; base-uri 'none'" {
			t.Errorf("%s: %q", uri, got)
		}
	}
}
