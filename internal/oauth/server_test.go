package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

var (
	ctx   = context.Background()
	t0    = time.UnixMilli(1_800_000_000_000).UTC()
	verif = strings.Repeat("v", 50)
	redir = "https://x.example/cb"
)

type alertRec struct {
	mu   sync.Mutex
	kind []string
}

func (a *alertRec) Raise(_ context.Context, al notify.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kind = append(a.kind, al.Kind)
	return nil
}

type env struct {
	t      *testing.T
	db     *store.DB
	s      *Server
	mux    *http.ServeMux
	alerts *alertRec
	now    time.Time
	active bool
	org    string
}

func newEnv(t *testing.T, db *store.DB) *env {
	t.Helper()
	e := &env{t: t, db: db, alerts: &alertRec{}, now: t0, active: true}
	if err := db.Write(ctx, func(tx store.Tx) error { return store.SeedOrg(ctx, tx, "Paymux", t0) }); err != nil {
		t.Fatal(err)
	}
	var err error
	if e.org, err = db.FirstOrgID(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertUser(ctx, store.UserRow{ID: "usr_1", Email: "a@example.com", PasswordHash: "h", TOTPLastStep: -1, Role: "admin", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthClient(ctx, tx, store.OAuthClientRow{ID: "cl_1", Name: "C", RedirectURIs: []string{redir}, CreatedAt: t0}); err != nil {
			return err
		}
		if err := store.ApproveOAuthClient(ctx, tx, "cl_1", t0); err != nil {
			return err
		}
		return store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: "gr_1", OrgID: e.org, UserID: "usr_1", ClientID: "cl_1",
			Scopes: []string{"read"}, Mode: "test", CreatedAt: t0, ExpiresAt: t0.Add(GrantMax)})
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s = &Server{DB: db, Base: "https://h", Now: func() time.Time { return e.now }, Alerts: e.alerts, Logger: slog.New(slog.DiscardHandler),
		UserActive: func(context.Context, string) (bool, error) { return e.active, nil }}
	e.mux = http.NewServeMux()
	e.s.Routes(e.mux)
	return e
}

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *env) code() string {
	e.t.Helper()
	var raw string
	err := e.db.Write(ctx, func(tx store.Tx) (err error) {
		raw, err = e.s.IssueCode(ctx, tx, "gr_1", redir, challenge(verif))
		return
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return raw
}

func (e *env) post(path string, form url.Values, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if remote != "" {
		req.RemoteAddr = remote
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w
}

func (e *env) exchange(code, resource string) *httptest.ResponseRecorder {
	return e.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verif},
		"redirect_uri": {redir}, "client_id": {"cl_1"}, "resource": {resource}}, "")
}

func (e *env) refresh(tok string) *httptest.ResponseRecorder {
	return e.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {"cl_1"}}, "")
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

func wantErr(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || decode(t, w)["error"] != code {
		t.Errorf("got %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", w.Header().Get("Cache-Control"))
	}
}

func (e *env) grantRevoked() bool {
	var g store.OAuthGrantRow
	if err := e.db.Read(ctx, func(q store.Querier) (err error) { g, err = store.GetOAuthGrant(ctx, q, "gr_1"); return }); err != nil {
		e.t.Fatal(err)
	}
	return !g.RevokedAt.IsZero()
}

func TestRegisterPublicClient(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		reg := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(body))
			req.RemoteAddr = "198.51.100.7:1234"
			w := httptest.NewRecorder()
			e.mux.ServeHTTP(w, req)
			return w
		}
		w := reg(`{"client_name":"Claude","redirect_uris":["https://x.example/cb"],"token_endpoint_auth_method":"none"}`)
		id, _ := decode(t, w)["client_id"].(string)
		if w.Code != 201 || id == "" {
			t.Fatalf("register: %d %s", w.Code, w.Body.String())
		}
		var c store.OAuthClientRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { c, err = store.GetOAuthClient(ctx, q, id); return })
		if c.Name != "Claude" || !c.ApprovedAt.IsZero() || c.CreatedIP != "198.51.100.7" {
			t.Errorf("stored client %+v", c)
		}
		if w := reg(`{"redirect_uris":["https://x.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`); w.Code != 400 {
			t.Errorf("secret auth: %d", w.Code)
		}
		w = reg(`{"redirect_uris":["http://evil.example/cb"]}`)
		if w.Code != 400 || decode(t, w)["error"] != "invalid_redirect_uri" {
			t.Errorf("bad redirect: %d %s", w.Code, w.Body.String())
		}
		// 3 attempts so far (refused ones count); 17 more make 20, the 21st is refused.
		for i := 3; i < 20; i++ {
			if w := reg(`{"redirect_uris":["https://x.example/cb"]}`); w.Code != 201 {
				t.Fatalf("registration %d: %d", i+1, w.Code)
			}
		}
		if w := reg(`{"redirect_uris":["https://x.example/cb"]}`); w.Code != 429 {
			t.Errorf("21st: %d", w.Code)
		}
		e.now = e.now.Add(time.Hour + time.Second)
		if w := reg(`{"redirect_uris":["https://x.example/cb"]}`); w.Code != 201 {
			t.Errorf("after the window: %d", w.Code)
		}
	})
}

func TestCodeExchange(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		code := e.code()
		w := e.exchange(code, "https://h/mcp")
		m := decode(t, w)
		at, _ := m["access_token"].(string)
		rt, _ := m["refresh_token"].(string)
		if w.Code != 200 || !strings.HasPrefix(at, AccessPrefix) || !strings.HasPrefix(rt, RefreshPrefix) ||
			m["token_type"] != "Bearer" || m["expires_in"] != float64(3600) || m["scope"] != "read" {
			t.Fatalf("exchange: %d %s", w.Code, w.Body.String())
		}
		_ = db.Read(ctx, func(q store.Querier) error {
			a, err := store.OAuthTokenByHash(ctx, q, auth.HashToken(at))
			if err != nil || a.Kind != "access" || a.GrantID != "gr_1" || !a.ExpiresAt.Equal(t0.Add(AccessTTL)) {
				t.Errorf("access row %+v %v", a, err)
			}
			r, err := store.OAuthTokenByHash(ctx, q, auth.HashToken(rt))
			if err != nil || r.Kind != "refresh" || !r.ExpiresAt.Equal(t0.Add(RefreshIdle)) {
				t.Errorf("refresh row %+v %v", r, err)
			}
			return nil
		})
		wantErr(t, e.exchange(code, "https://h/mcp"), 400, "invalid_grant")

		bad := e.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {e.code()},
			"code_verifier": {strings.Repeat("w", 50)}, "redirect_uri": {redir}, "client_id": {"cl_1"}, "resource": {"https://h/mcp"}}, "")
		wantErr(t, bad, 400, "invalid_grant")
		wantErr(t, e.exchange(e.code(), "https://h/other"), 400, "invalid_target")
		wantErr(t, e.exchange(e.code(), ""), 400, "invalid_request")
		wrongRedirect := e.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {e.code()},
			"code_verifier": {verif}, "redirect_uri": {"https://x.example/other"}, "client_id": {"cl_1"}, "resource": {"https://h/mcp"}}, "")
		wantErr(t, wrongRedirect, 400, "invalid_grant")
		old := e.code()
		e.now = e.now.Add(CodeTTL + time.Second)
		wantErr(t, e.exchange(old, "https://h/mcp"), 400, "invalid_grant")
		wantErr(t, e.post("/oauth/token", url.Values{"grant_type": {"password"}}, ""), 400, "unsupported_grant_type")
	})
}

func TestRefreshRotation(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		first := decode(t, e.exchange(e.code(), "https://h/mcp"))
		old := first["refresh_token"].(string)
		w := e.refresh(old)
		next := decode(t, w)
		if w.Code != 200 || next["refresh_token"] == old || next["scope"] != "read" {
			t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
		}
		_ = db.Read(ctx, func(q store.Querier) error {
			r, err := store.OAuthTokenByHash(ctx, q, auth.HashToken(next["refresh_token"].(string)))
			if err != nil || r.ParentHash != auth.HashToken(old) {
				t.Errorf("parent hash %+v %v", r, err)
			}
			return nil
		})
		wantErr(t, e.refresh(old), 400, "invalid_grant")
		if !e.grantRevoked() {
			t.Error("grant not revoked after reuse")
		}
		if len(e.alerts.kind) != 1 || e.alerts.kind[0] != "mcp.refresh_reused" {
			t.Errorf("alerts %v", e.alerts.kind)
		}
		// the newest pair is dead with the grant
		wantErr(t, e.refresh(next["refresh_token"].(string)), 400, "invalid_grant")
	})
}

func TestRefreshRules(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		rt := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		w := e.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"cl_1"}, "resource": {"https://h/other"}}, "")
		wantErr(t, w, 400, "invalid_target")
		e.now = e.now.Add(RefreshIdle + time.Second)
		wantErr(t, e.refresh(rt), 400, "invalid_grant")
		wantErr(t, e.refresh("pmor_unknown"), 400, "invalid_grant")
	})
}

func TestRefreshRefusedForInactiveUser(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		rt := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		e.active = false
		wantErr(t, e.refresh(rt), 400, "invalid_grant")
	})
}

func TestRevoke(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		rt := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		if w := e.post("/oauth/revoke", url.Values{"token": {"pmor_nope"}}, ""); w.Code != 200 || e.grantRevoked() {
			t.Errorf("unknown token: %d revoked=%v", w.Code, e.grantRevoked())
		}
		if w := e.post("/oauth/revoke", url.Values{"token": {rt}}, ""); w.Code != 200 || !e.grantRevoked() {
			t.Errorf("revoke: %d revoked=%v", w.Code, e.grantRevoked())
		}
	})
}

func TestIPAllowlist(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		form := url.Values{"grant_type": {"password"}} // reaches the grant_type switch when allowed
		if w := e.post("/oauth/token", form, "203.0.113.5:1"); w.Code != 400 {
			t.Errorf("empty list: %d", w.Code)
		}
		err := db.Write(ctx, func(tx store.Tx) error {
			return store.ReplaceMCPIPAllow(ctx, tx, e.org, []store.MCPIPAllowRow{{CIDR: "10.0.0.0/8", CreatedAt: t0}})
		})
		if err != nil {
			t.Fatal(err)
		}
		w := e.post("/oauth/token", form, "203.0.113.5:1")
		if w.Code != 403 || decode(t, w)["error"] != "ip_not_allowed" {
			t.Errorf("outside: %d %s", w.Code, w.Body.String())
		}
		if w := e.post("/oauth/token", form, "[::ffff:10.1.2.3]:1"); w.Code != 400 {
			t.Errorf("mapped inside: %d", w.Code)
		}
		if w := e.post("/oauth/revoke", url.Values{"token": {"x"}}, "203.0.113.5:1"); w.Code != 403 {
			t.Errorf("revoke outside: %d", w.Code)
		}
		if w := e.post("/oauth/register", url.Values{}, "203.0.113.5:1"); w.Code != 403 {
			t.Errorf("register outside: %d", w.Code)
		}
	})
}

func TestAllowEntries(t *testing.T) {
	if _, err := ParseAllowEntry("0.0.0.0/0"); err == nil {
		t.Error("/0 accepted")
	}
	if _, err := ParseAllowEntry("::/0"); err == nil {
		t.Error("::/0 accepted")
	}
	if p, err := ParseAllowEntry("192.0.2.1"); err != nil || p != netip.MustParsePrefix("192.0.2.1/32") {
		t.Errorf("single v4: %v %v", p, err)
	}
	if p, err := ParseAllowEntry("2001:db8::1"); err != nil || p.Bits() != 128 {
		t.Errorf("single v6: %v %v", p, err)
	}
	if _, err := ParseAllowEntry("nope"); err == nil {
		t.Error("garbage accepted")
	}
	if !AllowedIP(nil, "1.2.3.4") || AllowedIP([]store.MCPIPAllowRow{{CIDR: "10.0.0.0/8"}}, "bad") {
		t.Error("empty list or unparsable ip")
	}
}

func TestMetadataDocuments(t *testing.T) {
	s := &Server{Base: "https://h"}
	mux := http.NewServeMux()
	s.Routes(mux)
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		if w.Code != 200 || decode(t, w)["resource"] != "https://h/mcp" {
			t.Errorf("%s: %d %s", p, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	if w.Code != 200 || decode(t, w)["token_endpoint"] != "https://h/oauth/token" {
		t.Errorf("as metadata: %d %s", w.Code, w.Body.String())
	}
}

func TestRegisterLimitsPerNetworkAndGlobal(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		reg := func(remote string) int {
			req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(`{"redirect_uris":["https://x.example/cb"]}`))
			req.RemoteAddr = remote
			w := httptest.NewRecorder()
			e.mux.ServeHTTP(w, req)
			return w.Code
		}
		for i := 0; i < 20; i++ {
			if c := reg("[2001:db8:1:2::1]:1"); c != 201 {
				t.Fatalf("v6 registration %d: %d", i, c)
			}
		}
		if c := reg("[2001:db8:1:2:ffff::9]:1"); c != 429 {
			t.Errorf("same /64: %d", c)
		}
		if c := reg("[2001:db8:1:3::1]:1"); c != 201 {
			t.Errorf("other /64: %d", c)
		}
		// 21 used so far; fill the global ceiling from distinct addresses.
		for i := 0; i < registerGlobal-21; i++ {
			if c := reg("10.1." + itoa(i/250) + "." + itoa(i%250+1) + ":1"); c != 201 {
				t.Fatalf("global fill %d: %d", i, c)
			}
		}
		if c := reg("192.0.2.1:1"); c != 429 {
			t.Errorf("past the global ceiling: %d", c)
		}
		e.now = e.now.Add(time.Hour + time.Second)
		if c := reg("192.0.2.1:1"); c != 201 {
			t.Errorf("after the window: %d", c)
		}
		e.s.mu.Lock()
		n := len(e.s.regTimes)
		e.s.mu.Unlock()
		if n != 1 {
			t.Errorf("idle entries kept: %d", n)
		}
	})
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestTokenEdgeCases(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		other := e.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {e.code()},
			"code_verifier": {verif}, "redirect_uri": {redir}, "client_id": {"cl_other"}, "resource": {"https://h/mcp"}}, "")
		wantErr(t, other, 400, "invalid_grant")

		e.active = false
		wantErr(t, e.exchange(e.code(), "https://h/mcp"), 400, "invalid_grant")
		e.active = true

		big := e.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {strings.Repeat("a", 100<<10)}}, "")
		if big.Code != 400 && big.Code != 413 {
			t.Errorf("oversized body: %d", big.Code)
		}

		// a replayed code revokes the grant it made
		code := e.code()
		if w := e.exchange(code, "https://h/mcp"); w.Code != 200 {
			t.Fatalf("exchange: %d", w.Code)
		}
		if e.grantRevoked() {
			t.Fatal("revoked too early")
		}
		wantErr(t, e.exchange(code, "https://h/mcp"), 400, "invalid_grant")
		if !e.grantRevoked() {
			t.Error("code replay did not revoke the grant")
		}
	})
}

func TestRefreshReuseWithWrongClientStillRevokes(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		old := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		if w := e.refresh(old); w.Code != 200 {
			t.Fatalf("refresh: %d", w.Code)
		}
		w := e.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old}, "client_id": {"cl_other"}}, "")
		wantErr(t, w, 400, "invalid_grant")
		if !e.grantRevoked() || len(e.alerts.kind) != 1 {
			t.Errorf("revoked=%v alerts=%v", e.grantRevoked(), e.alerts.kind)
		}
	})
}

func TestRegisterRejectsTooManyRedirectURIs(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		uris := make([]string, 11)
		for i := range uris {
			uris[i] = "https://x.example/cb" + strconv.Itoa(i)
		}
		b, _ := json.Marshal(map[string]any{"redirect_uris": uris})
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, httptest.NewRequest("POST", "/oauth/register", strings.NewReader(string(b))))
		if w.Code != 400 || decode(t, w)["error"] != "invalid_redirect_uri" {
			t.Errorf("11 uris: %d %s", w.Code, w.Body.String())
		}
	})
}

func TestRefreshReuseWithWrongResourceStillRevokes(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		old := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		if w := e.refresh(old); w.Code != 200 {
			t.Fatalf("refresh: %d", w.Code)
		}
		w := e.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old}, "client_id": {"cl_1"}, "resource": {"https://h/other"}}, "")
		wantErr(t, w, 400, "invalid_grant")
		if !e.grantRevoked() || len(e.alerts.kind) != 1 {
			t.Errorf("revoked=%v alerts=%v", e.grantRevoked(), e.alerts.kind)
		}
	})
}

func TestRefreshWithBadResourceDoesNotSpendTheToken(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		tok := decode(t, e.exchange(e.code(), "https://h/mcp"))["refresh_token"].(string)
		w := e.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {"cl_1"}, "resource": {"https://h/other"}}, "")
		wantErr(t, w, 400, "invalid_target")
		if w := e.refresh(tok); w.Code != 200 {
			t.Errorf("token was spent by the refused request: %d", w.Code)
		}
	})
}

func TestCodeReplayRaisesAnAlert(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		code := e.code()
		if w := e.exchange(code, "https://h/mcp"); w.Code != 200 {
			t.Fatalf("exchange: %d", w.Code)
		}
		wantErr(t, e.exchange(code, "https://h/mcp"), 400, "invalid_grant")
		if !e.grantRevoked() || len(e.alerts.kind) != 1 || e.alerts.kind[0] != "mcp.code_reused" {
			t.Errorf("revoked=%v alerts=%v", e.grantRevoked(), e.alerts.kind)
		}
	})
}
