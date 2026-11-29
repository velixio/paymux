package dashboard

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// agentReq sends one agent API request with the bearer token (none when "").
func (e *env) agentReq(method, path, token, body string) (int, map[string]any, http.Header) {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		e.t.Fatalf("%s %s: not JSON (%d): %s", method, path, resp.StatusCode, raw)
	}
	return resp.StatusCode, out, resp.Header
}

func (e *env) agentToken(email, role string, scopes ...string) (store.AgentTokenRow, string) {
	e.t.Helper()
	if _, err := e.db.UserByEmail(ctx, email); err != nil {
		e.seedUser(email, role, true)
	}
	row, tok, err := AgentTokens{DB: e.db, Now: e.clk.Now}.Create(ctx, AgentTokenInput{Email: email, Name: "laptop", Mode: "live", Scopes: scopes, Days: 30})
	if err != nil {
		e.t.Fatal(err)
	}
	return row, tok
}

func TestAgentTokenMintingRefusesBadInput(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedUser("viewer@example.com", "viewer", true)
		e.seedUser("op@example.com", "operator", true)
		a := AgentTokens{DB: db, Now: e.clk.Now}
		for name, in := range map[string]AgentTokenInput{
			"no scope":          {Email: "op@example.com", Name: "n", Mode: "live", Days: 30},
			"unknown scope":     {Email: "op@example.com", Name: "n", Mode: "live", Days: 30, Scopes: []string{"refunds"}},
			"too long":          {Email: "op@example.com", Name: "n", Mode: "live", Days: 31, Scopes: []string{"read"}},
			"no name":           {Email: "op@example.com", Mode: "live", Days: 30, Scopes: []string{"read"}},
			"bad mode":          {Email: "op@example.com", Name: "n", Mode: "prod", Days: 30, Scopes: []string{"read"}},
			"unknown user":      {Email: "nobody@example.com", Name: "n", Mode: "live", Days: 30, Scopes: []string{"read"}},
			"viewer cannot act": {Email: "viewer@example.com", Name: "n", Mode: "live", Days: 30, Scopes: []string{"payments"}},
		} {
			if _, _, err := a.Create(ctx, in); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		row, tok, err := a.Create(ctx, AgentTokenInput{Email: "viewer@example.com", Name: "n", Mode: "live", Days: 30, Scopes: []string{"read"}})
		if err != nil || !strings.HasPrefix(tok, "pmat_") || len(tok) != 37 || row.TokenHash == "" || strings.Contains(row.TokenHash, tok) {
			t.Fatalf("mint: %v %q %+v", err, tok, row)
		}
		if n := auditCount(t, db, "agent_token.create"); n != 1 {
			t.Fatalf("agent_token.create audit = %d", n)
		}
	})
}

func TestAgentAPIRefusesBadTokens(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		e.seedPayment("pay_a1", app.ID, "live", "succeeded", "ORD-1", 100, e.clk.Now())
		path := "/dashboard/agent/v1/payments"
		for name, tok := range map[string]string{"none": "", "not ours": "vsat_x", "unknown": "pmat_" + strings.Repeat("A", 32)} {
			status, body, h := e.agentReq("GET", path, tok, "")
			if status != http.StatusUnauthorized || body["error"] != "invalid_token" || !strings.HasPrefix(h.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s: %d %v", name, status, body)
			}
		}

		// A dashboard session cookie is not an agent credential.
		op := e.roleClient("operator")
		resp, err := op.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("cookie: %d", resp.StatusCode)
		}

		_, tok := e.agentToken("reader@example.com", "operator", "read")
		if status, _, _ := e.agentReq("GET", path, tok, ""); status != http.StatusOK {
			t.Fatalf("valid: %d", status)
		}
		if status, body, _ := e.agentReq("POST", path+"/pay_a1/sync", tok, `{"expected_version":1}`); status != http.StatusForbidden || body["error"] != "insufficient_scope" {
			t.Fatalf("read token wrote: %d %v", status, body)
		}

		e.clk.Add(31 * 24 * time.Hour)
		if status, _, _ := e.agentReq("GET", path, tok, ""); status != http.StatusUnauthorized {
			t.Fatalf("expired: %d", status)
		}

		_, tok2 := e.agentToken("reader@example.com", "operator", "read")
		if status, _, _ := e.agentReq("GET", path, tok2, ""); status != http.StatusOK {
			t.Fatalf("second token: %d", status)
		}
		u, _ := db.UserByEmail(ctx, "reader@example.com")
		if err := db.SetUserDisabled(ctx, u.ID, true); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.agentReq("GET", path, tok2, ""); status != http.StatusUnauthorized {
			t.Fatalf("disabled user: %d", status)
		}
	})
}

func TestAgentAPIRevokedTokenAndRoleNarrowing(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		e.seedPayment("pay_a1", app.ID, "live", "succeeded", "ORD-1", 100, e.clk.Now())
		row, tok := e.agentToken("op@example.com", "operator", "payments", "read")
		if ok, err := (AgentTokens{DB: db, Now: e.clk.Now}).Revoke(ctx, row.ID); err != nil || !ok {
			t.Fatalf("revoke: %v %v", ok, err)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments", tok, ""); status != http.StatusUnauthorized {
			t.Fatalf("revoked: %d", status)
		}

		// A custom role that cannot read payments gets nothing, whatever the scopes.
		if err := db.CreateRole(ctx, "cancel-only", []string{string(authz.PaymentCancel)}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		_, tok = e.agentToken("cancel@example.com", "cancel-only", "payments")
		if status, body, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_a1/sync", tok, `{"expected_version":1}`); status != http.StatusForbidden || body["error"] != "forbidden" {
			t.Fatalf("custom role without payment.read: %d %v", status, body)
		}

		// Demoting the user takes the write away from an existing token.
		_, tok = e.agentToken("demoted@example.com", "operator", "payments")
		u, _ := db.UserByEmail(ctx, "demoted@example.com")
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE users SET role = 'viewer' WHERE id = ?`, u.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_a1/sync", tok, `{"expected_version":1}`); status != http.StatusForbidden {
			t.Fatalf("demoted user: %d", status)
		}
	})
}

func TestAgentAPIReadsAreScopedAndAudited(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		e.seedPayment("pay_live", app.ID, "live", "needs_review", "ORD-L", 9900, e.clk.Now())
		e.seedPayment("pay_test", app.ID, "test", "needs_review", "ORD-T", 9900, e.clk.Now())
		e.seedAttempt(store.Attempt{ID: "att_live", Mode: "live", PaymentID: "pay_live", ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_l", ProviderPaymentID: "pp_1", Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
		_, tok := e.agentToken("op@example.com", "operator", "read")

		status, body, _ := e.agentReq("GET", "/dashboard/agent/v1/payments?status=needs_review", tok, "")
		list, _ := body["payments"].([]any)
		if status != http.StatusOK || len(list) != 1 || list[0].(map[string]any)["id"] != "pay_live" {
			t.Fatalf("list: %d %v", status, body)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments?limit=500", tok, ""); status != http.StatusBadRequest {
			t.Fatalf("limit: %d", status)
		}
		for _, bad := range []string{"status=needs-review", "flag=Declined%25"} {
			if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments?"+bad, tok, ""); status != http.StatusBadRequest {
				t.Fatalf("%s: %d", bad, status)
			}
		}
		// A flag with an underscore matches on every database (LIKE escapes it).
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET flags = '["declined_cards"]' WHERE id = 'pay_live'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		status, body, _ = e.agentReq("GET", "/dashboard/agent/v1/payments?flag=declined_cards", tok, "")
		if list, _ := body["payments"].([]any); status != http.StatusOK || len(list) != 1 {
			t.Fatalf("flag filter: %d %v", status, body)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments/pay_test", tok, ""); status != http.StatusNotFound {
			t.Fatalf("other mode: %d", status)
		}
		status, body, _ = e.agentReq("GET", "/dashboard/agent/v1/payments/pay_live", tok, "")
		atts, _ := body["attempts"].([]any)
		if status != http.StatusOK || body["status"] != "needs_review" || len(atts) != 1 || body["version"] == nil {
			t.Fatalf("get: %d %v", status, body)
		}
		if n := auditCount(t, db, "agent.payment.read"); n != 1 {
			t.Fatalf("agent.payment.read audit = %d", n)
		}
		if n := auditCount(t, db, "agent.payment.list"); n != 2 {
			t.Fatalf("agent.payment.list audit = %d", n)
		}
	})
}

func TestAgentAPIApprovesWithTheVersionItRead(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_review", app.ID, "live", "needs_review", "ORD-REVIEW", 9900, e.clk.Now())
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET amount_received = 9900, flags = '["declined_cards"]' WHERE id = ?`, p.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		e.seedAttempt(store.Attempt{ID: "att_review", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_review", ProviderPaymentID: "pay_paid", Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
		_, tok := e.agentToken("op@example.com", "operator", "payments")
		path := "/dashboard/agent/v1/payments/" + p.ID + "/approve"

		if status, _, _ := e.agentReq("POST", path, tok, `{}`); status != http.StatusBadRequest {
			t.Fatalf("no version: %d", status)
		}
		if status, _, _ := e.agentReq("POST", path, tok, `{"expected_version":1,"amount":5}`); status != http.StatusBadRequest {
			t.Fatalf("unknown field: %d", status)
		}
		if status, _, _ := e.agentReq("POST", path, tok, `{"expected_version":1} {"expected_version":2}`); status != http.StatusBadRequest {
			t.Fatalf("trailing data: %d", status)
		}
		status, body, _ := e.agentReq("POST", path, tok, `{"expected_version":999}`)
		if status != http.StatusConflict || body["error"] != "version_conflict" {
			t.Fatalf("stale version: %d %v", status, body)
		}
		v := body["version"]
		status, body, _ = e.agentReq("POST", path, tok, `{"expected_version":`+jsonNum(v)+`}`)
		if status != http.StatusOK || body["status"] != "succeeded" {
			t.Fatalf("approve: %d %v", status, body)
		}
		if auditCount(t, db, "payment.approve") != 1 || auditCount(t, db, "agent.payment.approve") != 1 ||
			auditCount(t, db, "agent.payment.approve.requested") != 1 {
			t.Fatal("approve not audited")
		}
		status, body, _ = e.agentReq("POST", path, tok, `{"expected_version":`+jsonNum(body["version"])+`}`)
		if status != http.StatusConflict || body["error"] != "invalid_state" {
			t.Fatalf("approved twice: %d %v", status, body)
		}
	})
}

func TestAgentAPISyncsFromTheProvider(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		syncer := &paymentSyncStub{}
		e := newEnv(t, db, func(o *Options) { o.PaymentSync = syncer })
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_sync", app.ID, "live", "failed", "ORD-SYNC", 11800, e.clk.Now())
		e.seedPayment("pay_none", app.ID, "live", "created", "ORD-NONE", 11800, e.clk.Now())
		e.seedAttempt(store.Attempt{ID: "att_sync", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_sync", ProviderOrderID: "order_sync", ProviderPaymentID: "pay_failed", Status: "failed"})
		_, tok := e.agentToken("op@example.com", "operator", "payments")

		status, body, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_sync/sync", tok, `{"expected_version":`+jsonNum(float64(p.Version))+`}`)
		if status != http.StatusOK || len(syncer.called()) != 1 || auditCount(t, db, "agent.payment.sync") != 1 {
			t.Fatalf("sync: %d %v %v", status, body, syncer.called())
		}
		if status, body, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_none/sync", tok, `{"expected_version":1}`); status != http.StatusConflict {
			t.Fatalf("no attempt: %d %v", status, body)
		}
		syncer.mu.Lock()
		syncer.err = errors.New("provider down")
		syncer.mu.Unlock()
		if status, _, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_sync/sync", tok, `{"expected_version":`+jsonNum(float64(p.Version))+`}`); status != http.StatusBadGateway {
			t.Fatalf("provider down: %d", status)
		}
	})
}

func jsonNum(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestAgentAPILeavesFraudToAPerson(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_fraud", app.ID, "live", "needs_review", "ORD-F", 9900, e.clk.Now())
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET amount_received = 9900, flags = '["declined_cards","fraud"]' WHERE id = ?`, p.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, tok := e.agentToken("op@example.com", "operator", "payments")
		status, body, _ := e.agentReq("POST", "/dashboard/agent/v1/payments/pay_fraud/approve", tok, `{"expected_version":`+jsonNum(float64(p.Version))+`}`)
		if status != http.StatusConflict || body["error"] != "needs_human" || auditCount(t, db, "payment.approve") != 0 {
			t.Fatalf("fraud approve: %d %v", status, body)
		}
	})
}

func TestSigningOutEverywhereRevokesAgentTokens(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		_, tok := e.agentToken("op@example.com", "operator", "read")
		_, other := e.agentToken("other@example.com", "operator", "read")
		u, _ := db.UserByEmail(ctx, "op@example.com")
		if err := db.DeleteUserSessions(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments", tok, ""); status != http.StatusUnauthorized {
			t.Fatalf("after sign-out everywhere: %d", status)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments", other, ""); status != http.StatusOK {
			t.Fatalf("another user's token: %d", status)
		}
		_, tok = e.agentToken("op@example.com", "operator", "read")
		if _, err := db.DeleteUserSessionsExcept(ctx, u.ID, "ses_none"); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments", tok, ""); status != http.StatusUnauthorized {
			t.Fatalf("after sign-out of other sessions: %d", status)
		}
	})
}

func TestAgentAPIRateLimitsAToken(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		_, tok := e.agentToken("op@example.com", "operator", "read")
		for i := 0; i < agentRequestsPerMinute; i++ {
			if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments/pay_none", tok, ""); status != http.StatusNotFound {
				t.Fatalf("request %d: %d", i, status)
			}
		}
		status, _, h := e.agentReq("GET", "/dashboard/agent/v1/payments/pay_none", tok, "")
		if status != http.StatusTooManyRequests || h.Get("Retry-After") == "" {
			t.Fatalf("over the limit: %d", status)
		}
		e.clk.Add(time.Minute)
		if status, _, _ := e.agentReq("GET", "/dashboard/agent/v1/payments/pay_none", tok, ""); status != http.StatusNotFound {
			t.Fatalf("after a minute: %d", status)
		}
	})
}
