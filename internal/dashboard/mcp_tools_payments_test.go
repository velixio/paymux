package dashboard

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// seedReviewPayment seeds a payment held for a declined-cards review with a captured attempt.
func (e *env) seedReviewPayment(id, appID string, flags string) store.Payment {
	e.t.Helper()
	p := e.seedPayment(id, appID, "live", "needs_review", "ORD-"+id, 9900, e.clk.Now())
	if err := e.db.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE payments SET amount_received = 9900, flags = ? WHERE id = ?`, flags, p.ID)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	e.seedAttempt(store.Attempt{ID: "att_" + id, Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
		ProviderRef: "ref_" + id, ProviderPaymentID: "pay_" + id, Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
	return p
}

// mcpGrantApps seeds an operator whose grant has read and payments scopes
// limited to appIDs, and returns its access token.
func (e *env) mcpGrantApps(email string, appIDs ...string) string {
	e.t.Helper()
	uid, _ := e.seedUser(email, "operator", true)
	now := e.clk.Now()
	access, ah := oauth.NewToken(oauth.AccessPrefix)
	gid := "ogr_" + strings.Split(email, "@")[0]
	err := e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: gid, OrgID: store.DefaultOrgID, UserID: uid, ClientID: "ocl_1",
			Scopes: []string{"read", "payments"}, Mode: "live", AppIDs: appIDs, CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)}); err != nil {
			return err
		}
		return store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: ah, GrantID: gid, Kind: "access", ExpiresAt: now.Add(oauth.AccessTTL)})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return access
}

func TestMCPApproveVersionConflict(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedReviewPayment("pay_r", app.ID, `["declined_cards"]`)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		out, isErr := e.mcpTool(tok, "approve_payment", `{"payment_id":"pay_r","expected_version":999}`)
		if !isErr || out["error"] != "version_conflict" || !strings.Contains(fmt.Sprint(out["message"]), fmt.Sprint(p.Version)) {
			t.Fatalf("stale version: %v", out)
		}
		if auditCount(t, db, "payment.approve") != 0 || auditCount(t, db, "mcp.approve_payment.requested") != 0 {
			t.Fatal("acted on a stale version")
		}
		if out, isErr := e.mcpTool(tok, "approve_payment", `{"payment_id":"pay_r"}`); !isErr || out["error"] != "invalid_request" {
			t.Fatalf("no version: %v", out)
		}
	})
}

func TestMCPApproveFraudNeedsHuman(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedReviewPayment("pay_f", app.ID, `["declined_cards","fraud"]`)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		out, isErr := e.mcpTool(tok, "approve_payment", fmt.Sprintf(`{"payment_id":"pay_f","expected_version":%d}`, p.Version))
		if !isErr || out["error"] != "needs_human" || auditCount(t, db, "payment.approve") != 0 || auditCount(t, db, "mcp.approve_payment.requested") != 0 {
			t.Fatalf("fraud approve: %v", out)
		}
	})
}

func TestMCPApproveAudited(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedReviewPayment("pay_ok", app.ID, `["declined_cards"]`)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		out, isErr := e.mcpTool(tok, "approve_payment", fmt.Sprintf(`{"payment_id":"pay_ok","expected_version":%d}`, p.Version))
		if isErr || out["status"] != "succeeded" {
			t.Fatalf("approve: %v", out)
		}
		var req, done []store.AuditRow
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			if req, err = store.ListAudit(ctx, q, store.DefaultOrgID, "mcp.approve_payment.requested", 10); err != nil {
				return err
			}
			done, err = store.ListAudit(ctx, q, store.DefaultOrgID, "payment.approve", 10)
			return
		})
		if len(req) != 1 || len(done) != 1 {
			t.Fatalf("audit: %d requested, %d approve", len(req), len(done))
		}
		if req[0].ActorType != "user" || req[0].ActorID != "usr_op" || done[0].ActorID != "usr_op" ||
			!strings.Contains(req[0].After, `"via":"mcp"`) || !strings.Contains(req[0].After, `"grant":"ogr_op"`) || !strings.Contains(req[0].After, `"client":"ocl_1"`) {
			t.Fatalf("audit rows: %+v %+v", req[0], done[0])
		}
		if out, isErr := e.mcpTool(tok, "approve_payment", fmt.Sprintf(`{"payment_id":"pay_ok","expected_version":%v}`, out["version"])); !isErr || out["error"] != "invalid_state" {
			t.Fatalf("approved twice: %v", out)
		}
	})
}

func TestMCPMarkFraudAndBlock(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		other := e.seedApp("beta")
		e.seedCustomer("cus_a", app.ID, "live", "a@example.com")
		e.seedCustomer("cus_b", other.ID, "live", "b@example.com")
		e.seedPayment("pay_x", app.ID, "live", "succeeded", "ORD-X", 9900, e.clk.Now())
		e.seedPayment("pay_y", other.ID, "live", "succeeded", "ORD-Y", 9900, e.clk.Now())
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")

		out, isErr := e.mcpTool(tok, "mark_fraud", `{"payment_id":"pay_x"}`)
		if isErr || !strings.Contains(fmt.Sprint(out["flags"]), "fraud") || auditCount(t, db, "payment.fraud_mark") != 1 ||
			auditCount(t, db, "mcp.mark_fraud.requested") != 1 || auditCount(t, db, "mcp.mark_fraud") != 1 {
			t.Fatalf("mark_fraud: %v", out)
		}
		if out, isErr = e.mcpTool(tok, "mark_fraud", `{"payment_id":"nope"}`); !isErr || out["error"] != "not_found" {
			t.Fatalf("missing: %v", out)
		}
		if out, isErr = e.mcpTool(tok, "block_customer", `{"customer_id":"cus_a"}`); isErr || out["blocked"] != true || auditCount(t, db, "customer.block") != 1 || auditCount(t, db, "mcp.block_customer.requested") != 1 || auditCount(t, db, "mcp.block_customer") != 1 {
			t.Fatalf("block: %v", out)
		}
		// A grant limited to one app cannot reach the other app's objects: not_found, no audit.
		tok2 := e.mcpGrantApps("narrow@example.com", app.ID)
		before := auditCount(t, db, "mcp.mark_fraud.requested")
		for _, c := range [][2]string{{"mark_fraud", `{"payment_id":"pay_y"}`}, {"block_customer", `{"customer_id":"cus_b"}`}} {
			if out, isErr := e.mcpTool(tok2, c[0], c[1]); !isErr || out["error"] != "not_found" {
				t.Fatalf("%s outside apps: %v", c[0], out)
			}
		}
		if auditCount(t, db, "mcp.mark_fraud.requested") != before || auditCount(t, db, "mcp.block_customer.requested") != 1 || auditCount(t, db, "customer.block") != 1 {
			t.Fatal("acted or audited outside the grant")
		}
	})
}

func TestMCPPaymentToolsHiddenWithoutScope(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read")
		_, body, _ := e.mcpCall(tok, "", rpcList)
		if strings.Contains(body, "approve_payment") || strings.Contains(body, "block_customer") || !strings.Contains(body, "list_payments") {
			t.Fatalf("tools/list: %s", body)
		}
		_, tok2, _ := e.mcpGrant("op2@example.com", "operator", "read", "payments")
		_, body, _ = e.mcpCall(tok2, "", rpcList)
		for _, n := range []string{"approve_payment", "reject_payment", "sync_payment", "mark_fraud", "block_customer"} {
			if !strings.Contains(body, `"`+n+`"`) {
				t.Errorf("%s missing from tools/list", n)
			}
		}
	})
}

func TestMCPPaymentToolsHiddenForViewerRole(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		// A role that may connect and read payments but not cancel them.
		if err := db.CreateRole(ctx, "analyst", []string{"agent.connect", "payment.read"}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		_, tok, _ := e.mcpGrant("view@example.com", "analyst", "read", "payments")
		_, body, _ := e.mcpCall(tok, "", rpcList)
		if strings.Contains(body, "approve_payment") || strings.Contains(body, "mark_fraud") {
			t.Fatalf("viewer sees payment tools: %s", body)
		}
		if out, isErr := e.mcpTool(tok, "mark_fraud", `{"payment_id":"x"}`); !isErr || out["error"] != "insufficient_scope" {
			t.Fatalf("viewer call: %v", out)
		}
	})
}

// An AI client may add safeguards but never remove them: no tool clears a
// fraud tag or a customer block, so approve stays a person's call.
func TestMCPCannotClearFraudOrBlock(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedReviewPayment("pay_g", app.ID, `["declined_cards"]`)
		_, tok, _ := e.mcpGrant("op@example.com", "admin", "read", "payments", "refunds", "logs", "audit")
		_, body, _ := e.mcpCall(tok, "", rpcList)
		for _, n := range []string{"unmark_fraud", "unblock_customer"} {
			if strings.Contains(body, n) {
				t.Errorf("%s offered: %s", n, body)
			}
			_, raw, _ := e.mcpCall(tok, "", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"payment_id":"pay_g","customer_id":"x"}}}`, n))
			if !strings.Contains(raw, "unknown tool") {
				t.Errorf("%s call: %s", n, raw)
			}
		}
		if out, isErr := e.mcpTool(tok, "mark_fraud", `{"payment_id":"pay_g"}`); isErr {
			t.Fatalf("mark_fraud: %v", out)
		}
		now := e.getPayment("pay_g")
		out, isErr := e.mcpTool(tok, "approve_payment", fmt.Sprintf(`{"payment_id":"pay_g","expected_version":%d}`, now.Version))
		if !isErr || out["error"] != "needs_human" {
			t.Fatalf("approve after mark_fraud (was v%d): %v", p.Version, out)
		}
	})
}

func (e *env) getPayment(id string) store.Payment {
	e.t.Helper()
	var p store.Payment
	if err := e.db.Read(ctx, func(q store.Querier) (err error) { p, err = store.GetPayment(ctx, q, id); return }); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func TestMCPRejectSyncAndInvalidState(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		syncer := &paymentSyncStub{}
		e, _ := consentEnv(t, db)
		e.d.o.PaymentSync = syncer
		app := e.seedApp("alpha")
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")

		// approve of a payment that is not held for review
		ok := e.seedPayment("pay_done", app.ID, "live", "succeeded", "ORD-D", 9900, e.clk.Now())
		out, isErr := e.mcpTool(tok, "approve_payment", fmt.Sprintf(`{"payment_id":"pay_done","expected_version":%d}`, ok.Version))
		if !isErr || out["error"] != "invalid_state" {
			t.Fatalf("approve of a succeeded payment: %v", out)
		}

		// sync
		sp := e.seedPayment("pay_sync", app.ID, "live", "failed", "ORD-S", 11800, e.clk.Now())
		e.seedAttempt(store.Attempt{ID: "att_sync", Mode: "live", PaymentID: sp.ID, ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_sync", ProviderOrderID: "order_sync", ProviderPaymentID: "pay_failed", Status: "failed"})
		out, isErr = e.mcpTool(tok, "sync_payment", fmt.Sprintf(`{"payment_id":"pay_sync","expected_version":%d}`, sp.Version))
		if isErr || len(syncer.called()) != 1 || auditCount(t, db, "mcp.sync_payment") != 1 || auditCount(t, db, "mcp.sync_payment.requested") != 1 {
			t.Fatalf("sync: %v %v", out, syncer.called())
		}

		// reject: a held payment with an authorized, uncaptured card
		// (no attempt on record, so core has no provider hold to void)
		rp := e.seedPayment("pay_rej", app.ID, "live", "needs_review", "ORD-R", 9900, e.clk.Now())
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET flags = '["held"]' WHERE id = ?`, rp.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		out, isErr = e.mcpTool(tok, "reject_payment", fmt.Sprintf(`{"payment_id":"pay_rej","expected_version":%d}`, rp.Version))
		if isErr || out["status"] != "canceled" || auditCount(t, db, "mcp.reject_payment") != 1 || auditCount(t, db, "mcp.reject_payment.requested") != 1 {
			t.Fatalf("reject: %v", out)
		}
	})
}

// Every tool declares a strict object schema, a scope and an action that fit
// what it does, and refuses unknown arguments.
func TestEveryMCPToolHasSchema(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "admin", "read", "payments", "refunds", "logs", "audit")
		for _, tool := range e.d.mcpTools() {
			if tool.Name == "whoami" {
				continue
			}
			var s struct {
				Type                 string
				AdditionalProperties *bool
				Properties           map[string]any
				Required             []string
			}
			if err := json.Unmarshal(tool.Input, &s); err != nil || s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties || s.Properties == nil {
				t.Errorf("%s: schema %s", tool.Name, tool.Input)
			}
			if tool.Action == "" {
				t.Errorf("%s: no action", tool.Name)
			}
			if tool.Mutates && tool.Scope == "read" {
				t.Errorf("%s mutates but has scope read", tool.Name)
			}
			if tool.Scope == "read" && tool.Mutates {
				t.Errorf("%s: read tool mutates", tool.Name)
			}
			if tool.Scope == paymentsScope && (tool.Action != authz.PaymentCancel || !tool.Mutates) {
				t.Errorf("%s: payment tool action %q mutates %v", tool.Name, tool.Action, tool.Mutates)
			}
			if tool.Name == "create_refund" && tool.Action != authz.RefundCreate {
				t.Errorf("create_refund action %q", tool.Action)
			}
			args := `{"nonsense":1}`
			for _, r := range s.Required {
				args = strings.Replace(args, `{`, `{"`+r+`":"x",`, 1)
			}
			if out, isErr := e.mcpTool(tok, tool.Name, args); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s with an unknown argument = %v", tool.Name, out)
			}
		}
	})
}

func TestMCPApproveRejectUnknownAndOutOfGrantAreNotFound(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		e.seedReviewPayment("pay_b", b.ID, `["declined_cards"]`)
		tok := e.mcpGrantApps("narrow@example.com", a.ID)
		for _, tool := range []string{"approve_payment", "reject_payment"} {
			for _, id := range []string{"pay_missing", "pay_b"} {
				out, isErr := e.mcpTool(tok, tool, `{"payment_id":"`+id+`","expected_version":1}`)
				if !isErr || out["error"] != "not_found" {
					t.Errorf("%s %s = %v", tool, id, out)
				}
			}
		}
		if n := auditCount(t, db, "mcp.approve_payment.requested") + auditCount(t, db, "mcp.reject_payment.requested"); n != 0 {
			t.Errorf("%d requested rows for refused calls", n)
		}
	})
}

// If the request cannot be audited, nothing is done.
func TestMCPApproveRejectDoNothingWhenAuditFails(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedReviewPayment("pay_a", app.ID, `["declined_cards"]`)
		h := e.seedPayment("pay_h", app.ID, "live", "needs_review", "ORD-H", 9900, e.clk.Now())
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET flags = '["held"]' WHERE id = ?`, h.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		rename := func(from, to string) {
			if err := db.Write(ctx, func(tx store.Tx) error {
				_, err := tx.ExecContext(ctx, `ALTER TABLE `+from+` RENAME TO `+to)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		rename("audit_log", "audit_log_off") // every audit write now fails
		defer rename("audit_log_off", "audit_log")
		for tool, pay := range map[string]store.Payment{"approve_payment": p, "reject_payment": h} {
			out, isErr := e.mcpTool(tok, tool, fmt.Sprintf(`{"payment_id":%q,"expected_version":%d}`, pay.ID, pay.Version))
			if !isErr || out["error"] != "audit_unavailable" {
				t.Errorf("%s = %v", tool, out)
			}
			var now store.Payment
			_ = db.Read(ctx, func(q store.Querier) (err error) { now, err = store.GetPayment(ctx, q, pay.ID); return })
			if now.Status != "needs_review" || now.Version != pay.Version {
				t.Errorf("%s acted: status %s version %d", tool, now.Status, now.Version)
			}
		}
	})
}
