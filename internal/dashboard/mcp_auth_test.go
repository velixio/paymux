package dashboard

import (
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// mcpGrant seeds a user, a grant and a live access token (and a refresh token).
func (e *env) mcpGrant(email, role string, scopes ...string) (grantID, access, refresh string) {
	e.t.Helper()
	uid, _ := e.seedUser(email, role, true)
	now := e.clk.Now()
	grantID = "ogr_" + strings.Split(email, "@")[0]
	access, ah := oauth.NewToken(oauth.AccessPrefix)
	refresh, rh := oauth.NewToken(oauth.RefreshPrefix)
	err := e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: grantID, OrgID: store.DefaultOrgID, UserID: uid, ClientID: "ocl_1",
			Scopes: scopes, Mode: "live", CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)}); err != nil {
			return err
		}
		if err := store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: ah, GrantID: grantID, Kind: "access", ExpiresAt: now.Add(oauth.AccessTTL)}); err != nil {
			return err
		}
		return store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: rh, GrantID: grantID, Kind: "refresh", ExpiresAt: now.Add(oauth.RefreshIdle)})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return grantID, access, refresh
}

// mcpCall posts one JSON-RPC request to /mcp with the bearer token.
func (e *env) mcpCall(token, xff, body string) (int, string, http.Header) {
	e.t.Helper()
	req, err := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), resp.Header
}

const (
	rpcList   = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	rpcWhoami = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`
)

// whoami returns the actions the call reports.
func (e *env) whoamiActions(token string) []string {
	e.t.Helper()
	status, body, _ := e.mcpCall(token, "", rpcWhoami)
	if status != http.StatusOK {
		e.t.Fatalf("whoami: %d %s", status, body)
	}
	var rsp struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &rsp); err != nil || len(rsp.Result.Content) == 0 {
		e.t.Fatalf("whoami body %s", body)
	}
	var who struct{ Actions []string }
	if err := json.Unmarshal([]byte(strings.TrimPrefix(rsp.Result.Content[0].Text, mcp.UntrustedNote)), &who); err != nil {
		e.t.Fatalf("whoami text %q: %v", rsp.Result.Content[0].Text, err)
	}
	return who.Actions
}

func TestMCPNoTokenGets401WithMetadata(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		want := `Bearer resource_metadata="` + consentBase + `/.well-known/oauth-protected-resource"`
		for name, tok := range map[string]string{"none": "", "wrong prefix": "pmat_abc", "unknown": "pmoa_unknown"} {
			status, _, h := e.mcpCall(tok, "", rpcList)
			if status != http.StatusUnauthorized || h.Get("WWW-Authenticate") != want {
				t.Errorf("%s: %d %q", name, status, h.Get("WWW-Authenticate"))
			}
		}
	})
}

func TestMCPAcceptsAGoodToken(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, ref := e.mcpGrant("op@example.com", "operator", "read")
		if status, body, _ := e.mcpCall(tok, "", rpcList); status != http.StatusOK || !strings.Contains(body, `"whoami"`) {
			t.Fatalf("access token: %d %s", status, body)
		}
		// A refresh token is not a bearer credential.
		if status, _, _ := e.mcpCall(ref, "", rpcList); status != http.StatusUnauthorized {
			t.Errorf("refresh token as bearer: %d", status)
		}
		// Neither is an expired access token.
		e.clk.Add(oauth.AccessTTL + time.Second)
		if status, _, _ := e.mcpCall(tok, "", rpcList); status != http.StatusUnauthorized {
			t.Errorf("expired token: %d", status)
		}
	})
}

func TestMCPRoleDowngradeTakesEffectAtOnce(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		if acts := e.whoamiActions(tok); !contains(acts, "payment.cancel") {
			t.Fatalf("operator actions %v", acts)
		}
		if err := db.CreateRole(ctx, "analyst", []string{"agent.connect", "payment.read"}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.SetUserRole(ctx, "usr_op", "analyst"); err != nil {
			t.Fatal(err)
		}
		e.clk.Add(rolesTTL + time.Second)
		acts := e.whoamiActions(tok)
		if contains(acts, "payment.cancel") || !contains(acts, string(authz.PaymentRead)) {
			t.Fatalf("analyst actions %v", acts)
		}
	})
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestMCPDisabledUserRefused(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		if err := db.SetUserDisabled(ctx, "usr_op", true); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.mcpCall(tok, "", rpcList); status != http.StatusUnauthorized {
			t.Fatalf("disabled: %d", status)
		}
	})
}

func TestMCPLosingAgentConnectRefused(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		if err := db.SetUserRole(ctx, "usr_op", "viewer"); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.mcpCall(tok, "", rpcList); status != http.StatusUnauthorized {
			t.Fatalf("viewer: %d", status)
		}
	})
}

func TestMCPRevokedGrantRefused(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		gid, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		err := db.Write(ctx, func(tx store.Tx) error {
			_, err := store.RevokeOAuthGrant(ctx, tx, gid, "usr_op", e.clk.Now())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.mcpCall(tok, "", rpcList); status != http.StatusUnauthorized {
			t.Fatalf("revoked: %d", status)
		}
	})
}

func TestMCPGrantPastExpiryRefused(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		// Make the token outlive the grant.
		err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET expires_at = ? WHERE kind = 'access'`, e.clk.Now().Add(400*24*time.Hour).UnixMilli())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		e.clk.Add(91 * 24 * time.Hour)
		if status, _, _ := e.mcpCall(tok, "", rpcList); status != http.StatusUnauthorized {
			t.Fatalf("grant past expiry: %d", status)
		}
	})
}

func TestMCPRefreshReuseRevokesFreshAccessToken(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, _, ref := e.mcpGrant("op@example.com", "operator", "read")
		refresh := func(rt string) (int, map[string]any) {
			resp, err := http.PostForm(e.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"ocl_1"}})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var m map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&m)
			return resp.StatusCode, m
		}
		status, m := refresh(ref)
		if status != http.StatusOK {
			t.Fatalf("first refresh: %d %v", status, m)
		}
		fresh := m["access_token"].(string)
		if s, _, _ := e.mcpCall(fresh, "", rpcList); s != http.StatusOK {
			t.Fatalf("fresh access token before reuse: %d", s)
		}
		if status, _ := refresh(ref); status != http.StatusBadRequest {
			t.Fatalf("reuse: %d", status)
		}
		if s, _, _ := e.mcpCall(fresh, "", rpcList); s != http.StatusUnauthorized {
			t.Fatalf("access token after refresh reuse: %d", s)
		}
	})
}

func TestMCPIPAllowlistBehindProxy(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) {
			o.OAuth = &oauth.Server{DB: db, Base: consentBase}
			o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		})
		err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertOAuthClient(ctx, tx, store.OAuthClientRow{ID: "ocl_1", Name: "Claude", RedirectURIs: []string{consentRedirect}, CreatedAt: e.clk.Now()})
		})
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		err = db.Write(ctx, func(tx store.Tx) error {
			return store.ReplaceMCPIPAllow(ctx, tx, store.DefaultOrgID, []store.MCPIPAllowRow{{CIDR: "10.0.0.0/8", CreatedAt: e.clk.Now()}})
		})
		if err != nil {
			t.Fatal(err)
		}
		if s, _, _ := e.mcpCall(tok, "10.1.2.3", rpcList); s != http.StatusOK {
			t.Errorf("allowed ip: %d", s)
		}
		if s, _, _ := e.mcpCall(tok, "203.0.113.9", rpcList); s != http.StatusForbidden {
			t.Errorf("refused ip: %d", s)
		}
		req, _ := http.NewRequest("GET", e.srv.URL+"/dashboard/login", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("dashboard login from a refused ip: %d", resp.StatusCode)
		}
	})
}

func TestMCPRateLimit(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		for i := 0; i < mcpRequestsPerMinute; i++ {
			if s, _, _ := e.mcpCall(tok, "", rpcList); s != http.StatusOK {
				t.Fatalf("call %d: %d", i+1, s)
			}
		}
		s, _, h := e.mcpCall(tok, "", rpcList)
		if s != http.StatusTooManyRequests || h.Get("Retry-After") != "60" {
			t.Fatalf("121st call: %d %q", s, h.Get("Retry-After"))
		}
	})
}

func TestMCPTouchesGrantOncePerMinute(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		gid, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		used := func() time.Time {
			var g store.OAuthGrantRow
			_ = db.Read(ctx, func(q store.Querier) (err error) { g, err = store.GetOAuthGrant(ctx, q, gid); return })
			return g.LastUsedAt
		}
		e.mcpCall(tok, "", rpcList)
		first := used()
		if first.IsZero() {
			t.Fatal("first call did not touch the grant")
		}
		e.clk.Add(30 * time.Second)
		e.mcpCall(tok, "", rpcList)
		if !used().Equal(first) {
			t.Error("touched again inside a minute")
		}
		e.clk.Add(31 * time.Second)
		e.mcpCall(tok, "", rpcList)
		if used().Equal(first) {
			t.Error("not touched after a minute")
		}
	})
}

func TestMCPToolsDeclareScopeAndAction(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		seen := map[string]bool{}
		for _, tl := range e.d.mcpTools() {
			if seen[tl.Name] {
				t.Errorf("duplicate tool %s", tl.Name)
			}
			seen[tl.Name] = true
			if !contains(oauth.Scopes, tl.Scope) {
				t.Errorf("%s: scope %q", tl.Name, tl.Scope)
			}
			if tl.Action == "" || !authz.ValidAction(tl.Action) {
				t.Errorf("%s: action %q", tl.Name, tl.Action)
			}
		}
	})
}

func TestMCPIPAllowlistMatchesMappedIPv6(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) {
			o.OAuth = &oauth.Server{DB: db, Base: consentBase}
			o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		})
		err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertOAuthClient(ctx, tx, store.OAuthClientRow{ID: "ocl_1", Name: "Claude", RedirectURIs: []string{consentRedirect}, CreatedAt: e.clk.Now()})
		})
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		err = db.Write(ctx, func(tx store.Tx) error {
			return store.ReplaceMCPIPAllow(ctx, tx, store.DefaultOrgID, []store.MCPIPAllowRow{{CIDR: "10.0.0.0/8", CreatedAt: e.clk.Now()}})
		})
		if err != nil {
			t.Fatal(err)
		}
		if s, _, _ := e.mcpCall(tok, "::ffff:10.1.2.3", rpcList); s != http.StatusOK {
			t.Errorf("mapped allowed ip: %d", s)
		}
		if s, _, _ := e.mcpCall(tok, "::ffff:203.0.113.9", rpcList); s != http.StatusForbidden {
			t.Errorf("mapped refused ip: %d", s)
		}
	})
}

func TestMCPUnauthenticatedCallsAreLimitedPerNetwork(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		for i := 0; i < mcpAnonPerMinute; i++ {
			if s, _, _ := e.mcpCall("pmoa_nope", "", rpcList); s != http.StatusUnauthorized {
				t.Fatalf("call %d: %d", i+1, s)
			}
		}
		if s, _, h := e.mcpCall("pmoa_nope", "", rpcList); s != http.StatusTooManyRequests || h.Get("Retry-After") != "60" {
			t.Fatalf("over the limit: %d", s)
		}
	})
}

func TestMCPBearerSchemeIsCaseInsensitive(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader(rpcList))
		req.Header.Set("Authorization", "bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("lowercase scheme: %d", resp.StatusCode)
		}
	})
}
