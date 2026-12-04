package dashboard

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// tokenPost posts a form to /oauth/token and decodes the JSON answer.
func (e *env) tokenPost(form url.Values) (int, map[string]any) {
	e.t.Helper()
	resp, err := http.PostForm(e.srv.URL+"/oauth/token", form)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) getJSON(path string) map[string]any {
	e.t.Helper()
	resp, err := http.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
		e.t.Fatalf("GET %s: %d", path, resp.StatusCode)
	}
	return out
}

// TestMCPEndToEnd connects an AI client the way Claude Code does: discovery,
// dynamic registration, consent with PKCE, code exchange, tool calls, refresh.
func TestMCPEndToEnd(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db) // serves /mcp, the metadata and the OAuth endpoints
		const redirect = "http://127.0.0.1:53682/callback"

		// 1. No token: 401 pointing at the resource metadata.
		status, _, hdr := e.mcpCall("", "", rpcList)
		if status != 401 || !strings.Contains(hdr.Get("WWW-Authenticate"), "resource_metadata=") {
			t.Fatalf("no token: %d %q", status, hdr.Get("WWW-Authenticate"))
		}

		// 2. Both metadata documents.
		pr := e.getJSON("/.well-known/oauth-protected-resource")
		if pr["resource"] != consentBase+"/mcp" {
			t.Errorf("protected resource: %v", pr)
		}
		as := e.getJSON("/.well-known/oauth-authorization-server")
		if as["token_endpoint"] != consentBase+"/oauth/token" || as["registration_endpoint"] == nil {
			t.Errorf("authorization server: %v", as)
		}

		// 3. Register a client.
		reg, err := http.Post(e.srv.URL+"/oauth/register", "application/json",
			strings.NewReader(`{"client_name":"Claude Code","redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`))
		if err != nil {
			t.Fatal(err)
		}
		var client struct {
			ClientID string `json:"client_id"`
		}
		_ = json.NewDecoder(reg.Body).Decode(&client)
		reg.Body.Close()
		if reg.StatusCode != 201 || client.ClientID == "" {
			t.Fatalf("register: %d", reg.StatusCode)
		}

		// 4. A signed-in operator approves it, with PKCE.
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		verifier := base64.RawURLEncoding.EncodeToString(raw)
		sum := sha256.Sum256([]byte(verifier))
		q := authorizeQuery(map[string]string{"client_id": client.ClientID, "redirect_uri": redirect,
			"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:])})
		r, body := e.consentPost(e.roleClient("admin"), q, url.Values{"decision": {"allow"}, "scopes": {"payments"}, "mode": {"live"}, "apps": {"all"}})
		if r.StatusCode != 303 {
			t.Fatalf("consent: %d\n%s", r.StatusCode, body)
		}
		loc, _ := url.Parse(r.Header.Get("Location"))
		code := loc.Query().Get("code")
		if code == "" {
			t.Fatalf("no code in %q", loc)
		}

		// 5. Exchange the code.
		tokenForm := func(extra url.Values) url.Values {
			f := url.Values{"client_id": {client.ClientID}, "resource": {consentBase + "/mcp"}}
			for k, v := range extra {
				f[k] = v
			}
			return f
		}
		st, tok := e.tokenPost(tokenForm(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirect}}))
		access, _ := tok["access_token"].(string)
		refresh, _ := tok["refresh_token"].(string)
		if st != 200 || access == "" || refresh == "" {
			t.Fatalf("code exchange: %d %v", st, tok)
		}

		// 6. initialize, tools/list, tools/call.
		if st, body, _ := e.mcpCall(access, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`); st != 200 || !strings.Contains(body, `"result"`) {
			t.Fatalf("initialize: %d %s", st, body)
		}
		st2, body, _ := e.mcpCall(access, "", rpcList)
		if st2 != 200 || !strings.Contains(body, `"list_payments"`) || !strings.Contains(body, `"approve_payment"`) {
			t.Fatalf("tools/list: %d %s", st2, body)
		}
		st2, body, _ = e.mcpCall(access, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_payments","arguments":{}}}`)
		if st2 != 200 || !strings.Contains(body, `"result"`) || strings.Contains(body, `"isError":true`) || !strings.Contains(body, strings.TrimSpace(strings.Split(mcp.UntrustedNote, "\n")[0])) {
			t.Fatalf("list_payments: %d %s", st2, body)
		}

		// 7. Refresh: the old access token lives on until expiry; the new one works.
		st, tok2 := e.tokenPost(tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}))
		access2, _ := tok2["access_token"].(string)
		refresh2, _ := tok2["refresh_token"].(string)
		if st != 200 || access2 == "" || refresh2 == "" || refresh2 == refresh {
			t.Fatalf("refresh: %d %v", st, tok2)
		}
		for name, a := range map[string]string{"old": access, "new": access2} {
			if st, body, _ := e.mcpCall(a, "", rpcList); st != 200 {
				t.Errorf("%s access token after refresh: %d %s", name, st, body)
			}
		}
		// The rotated refresh token is dead; replaying it ends the grant.
		if st, tok := e.tokenPost(tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})); st != 400 || tok["error"] != "invalid_grant" {
			t.Errorf("old refresh token: %d %v", st, tok)
		}
		if st, _, _ := e.mcpCall(access2, "", rpcList); st != 401 {
			t.Errorf("access token after refresh reuse: %d, want 401", st)
		}
	})
}
