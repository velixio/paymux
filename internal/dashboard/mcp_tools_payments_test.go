package dashboard

import (
	"fmt"
	"strings"
	"testing"
	"time"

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
		if isErr || !strings.Contains(fmt.Sprint(out["flags"]), "fraud") || auditCount(t, db, "payment.fraud_mark") != 1 || auditCount(t, db, "mcp.mark_fraud.requested") != 1 {
			t.Fatalf("mark_fraud: %v", out)
		}
		out, isErr = e.mcpTool(tok, "unmark_fraud", `{"payment_id":"pay_x"}`)
		if isErr || strings.Contains(fmt.Sprint(out["flags"]), "fraud") || auditCount(t, db, "payment.fraud_unmark") != 1 {
			t.Fatalf("unmark_fraud: %v", out)
		}
		if out, isErr = e.mcpTool(tok, "mark_fraud", `{"payment_id":"nope"}`); !isErr || out["error"] != "not_found" {
			t.Fatalf("missing: %v", out)
		}
		if out, isErr = e.mcpTool(tok, "block_customer", `{"customer_id":"cus_a"}`); isErr || out["blocked"] != true || auditCount(t, db, "customer.block") != 1 || auditCount(t, db, "mcp.block_customer.requested") != 1 {
			t.Fatalf("block: %v", out)
		}
		if out, isErr = e.mcpTool(tok, "unblock_customer", `{"customer_id":"cus_a"}`); isErr || out["blocked"] != false || auditCount(t, db, "customer.unblock") != 1 {
			t.Fatalf("unblock: %v", out)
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
		for _, n := range []string{"approve_payment", "reject_payment", "sync_payment", "mark_fraud", "unmark_fraud", "block_customer", "unblock_customer"} {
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
