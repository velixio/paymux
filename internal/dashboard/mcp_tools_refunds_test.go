package dashboard

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// seedRefundable seeds a succeeded INR payment of 9900 with a captured attempt.
func (e *env) seedRefundable(id, appID string) store.Payment {
	e.t.Helper()
	p := e.seedPayment(id, appID, "live", "succeeded", "ORD-"+id, 9900, e.clk.Now())
	e.seedAttempt(store.Attempt{ID: "att_" + id, Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
		ProviderRef: "ref_" + id, ProviderPaymentID: "pay_" + id, Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
	return p
}

func (e *env) setCaps(perRefund, daily string) {
	e.t.Helper()
	for k, v := range map[string]string{"mcp_refund_cap_per_refund": perRefund, "mcp_refund_cap_daily": daily} {
		if err := e.d.o.Settings.SetOrg(ctx, audit.System, store.DefaultOrgID, k, json.RawMessage(v)); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) paymentVersion(id string) int64 {
	e.t.Helper()
	var p store.Payment
	if err := e.db.Read(ctx, func(q store.Querier) (err error) { p, err = store.GetPayment(ctx, q, id); return }); err != nil {
		e.t.Fatal(err)
	}
	return p.Version
}

func (e *env) refundArgs(payID string, amount int64, key string) string {
	return fmt.Sprintf(`{"payment_id":%q,"expected_version":%d,"amount":%d,"reason":"customer asked","idempotency_key":%q}`,
		payID, e.paymentVersion(payID), amount, key)
}

func mcpRefundCount(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.Read(ctx, func(q store.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM refunds WHERE initiated_by = 'mcp'`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func refundEnv(t *testing.T, db *store.DB) (*env, *alertLog, store.App, string) {
	e, al := consentEnv(t, db)
	app := e.seedApp("alpha")
	_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "refunds")
	return e, al, app, tok
}

func TestMCPRefundRefusedWithoutCaps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 100, "k1"))
		if !isErr || out["error"] != "refunds_not_enabled" || !strings.Contains(fmt.Sprint(out["message"]), "INR") {
			t.Fatalf("no caps: %v", out)
		}
		// A cap in only one of the maps is not enough.
		e.setCaps(`{"INR":5000}`, `{}`)
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 100, "k1")); !isErr || out["error"] != "refunds_not_enabled" {
			t.Fatalf("one cap only: %v", out)
		}
		if mcpRefundCount(t, db) != 0 {
			t.Fatal("refund made without caps")
		}
	})
}

func TestMCPRefundOverPerRefundCap(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":5000}`, `{"INR":100000}`)
		out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 5001, "k1"))
		if !isErr || out["error"] != "over_cap" || !strings.Contains(fmt.Sprint(out["message"]), "50.00") {
			t.Fatalf("over cap: %v", out)
		}
		// Amount 0 means all refundable (9900): the cap applies to that.
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 0, "k2")); !isErr || out["error"] != "over_cap" {
			t.Fatalf("all refundable over cap: %v", out)
		}
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 5000, "k3")); isErr || out["initiated_by"] != "mcp" || out["amount"] != float64(5000) {
			t.Fatalf("at the cap: %v", out)
		}
	})
}

func TestMCPRefundDailyCap(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.seedRefundable("pay_b", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 6000, "k1")); isErr {
			t.Fatalf("first: %v", out)
		}
		out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_b", 5000, "k2"))
		if !isErr || out["error"] != "over_daily_cap" || !strings.Contains(fmt.Sprint(out["message"]), "40.00") {
			t.Fatalf("second: %v", out)
		}
		// Past the 24-hour window the first refund no longer counts.
		old := e.clk.Now().Add(-25 * time.Hour).UnixMilli()
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE refunds SET created_at = ? WHERE payment_id = 'pay_a'`, old)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_b", 5000, "k3")); isErr {
			t.Fatalf("after the window: %v", out)
		}
	})
}

func TestMCPRefundFailedDoesNotCount(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.seedRefundable("pay_b", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 6000, "k1")); isErr {
			t.Fatalf("first: %v", out)
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE refunds SET status = 'failed' WHERE payment_id = 'pay_a'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_b", 6000, "k2")); isErr {
			t.Fatalf("failed refund still counted: %v", out)
		}
	})
}

func TestMCPRefundIdempotent(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":6000}`, `{"INR":6000}`)
		args := e.refundArgs("pay_a", 6000, "same")
		first, isErr := e.mcpTool(tok, "create_refund", args)
		if isErr {
			t.Fatalf("first: %v", first)
		}
		if auditCount(t, db, "mcp.create_refund.requested") != 1 || auditCount(t, db, "mcp.create_refund") != 1 {
			t.Fatal("the refund's request and outcome are not both audited")
		}
		// The same call again (even with the version the first one read, now stale) answers the first refund.
		second, isErr := e.mcpTool(tok, "create_refund", args)
		if isErr || second["id"] != first["id"] {
			t.Fatalf("repeat: %v vs %v", second, first)
		}
		if mcpRefundCount(t, db) != 1 || auditCount(t, db, "refund.create") != 1 {
			t.Fatal("a repeated key made a second refund")
		}
		// And it did not use the cap twice: the daily cap is spent exactly once.
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 1, "other")); !isErr || out["error"] != "over_daily_cap" {
			t.Fatalf("cap spent once: %v", out)
		}
		if out, isErr := e.mcpTool(tok, "create_refund", strings.Replace(args, `"amount":6000`, `"amount":3000`, 1)); !isErr || out["error"] != "idempotency_conflict" {
			t.Fatalf("same key other amount: %v", out)
		}
	})
}

func TestMCPRefundKeyIsPerGrant(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		_, tok2, _ := e.mcpGrant("op2@example.com", "operator", "read", "refunds")
		e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		a, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 1000, "same"))
		if isErr {
			t.Fatalf("grant 1: %v", a)
		}
		b, isErr := e.mcpTool(tok2, "create_refund", e.refundArgs("pay_a", 1000, "same"))
		if isErr || b["id"] == a["id"] || mcpRefundCount(t, db) != 2 {
			t.Fatalf("grant 2: %v", b)
		}
	})
}

func TestMCPRefundVersionConflict(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		p := e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		out, isErr := e.mcpTool(tok, "create_refund", `{"payment_id":"pay_a","expected_version":999,"amount":100,"reason":"r","idempotency_key":"k"}`)
		if !isErr || out["error"] != "version_conflict" || !strings.Contains(fmt.Sprint(out["message"]), fmt.Sprint(p.Version)) {
			t.Fatalf("stale: %v", out)
		}
		if mcpRefundCount(t, db) != 0 {
			t.Fatal("refunded on a stale version")
		}
		for _, bad := range []string{`{"payment_id":"pay_a","amount":100,"reason":"r","idempotency_key":"k"}`,
			fmt.Sprintf(`{"payment_id":"pay_a","expected_version":%d,"reason":"","idempotency_key":"k"}`, p.Version),
			fmt.Sprintf(`{"payment_id":"pay_a","expected_version":%d,"reason":"r"}`, p.Version)} {
			if out, isErr := e.mcpTool(tok, "create_refund", bad); !isErr || out["error"] != "invalid_request" {
				t.Fatalf("%s: %v", bad, out)
			}
		}
	})
}

func TestMCPRefundAlert(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, al, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		args := e.refundArgs("pay_a", 1000, "k")
		for i := 0; i < 2; i++ {
			if out, isErr := e.mcpTool(tok, "create_refund", args); isErr {
				t.Fatal(out)
			}
		}
		n := 0
		for _, k := range al.kind {
			if k == "mcp.refund" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("alerts %v, want one mcp.refund (a repeat does not alert again)", al.kind)
		}
		if auditCount(t, db, "mcp.create_refund.requested") != 2 {
			t.Fatal("requests not audited")
		}
	})
}

func TestMCPRefundNeedsScope(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		_, tok, _ := e.mcpGrant("op@example.com", "operator", "read", "payments")
		out, isErr := e.mcpTool(tok, "create_refund", `{}`)
		if !isErr || out["error"] != "insufficient_scope" {
			t.Fatalf("no refunds scope: %v", out)
		}
	})
}

// Two refunds on different payments at once must not both pass the daily cap.
func TestMCPRefundDailyCapConcurrent(t *testing.T) {
	if os.Getenv("PAYMUX_TEST_POSTGRES_URL") == "" {
		t.Skip("PAYMUX_TEST_POSTGRES_URL is unset: the per-org counter lock is Postgres-only")
	}
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		if !strings.HasSuffix(t.Name(), "/postgres") {
			t.Skip("postgres only")
		}
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.seedRefundable("pay_b", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		argA, argB := e.refundArgs("pay_a", 6000, "ka"), e.refundArgs("pay_b", 6000, "kb")
		var wg sync.WaitGroup
		var mu sync.Mutex
		okN := 0
		var codes []any
		// Hold the org+currency counter lock while both calls start, so both
		// are waiting on it when it is released: the cap check must serialise them.
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.LockMCPRefundCounter(ctx, tx, store.DefaultOrgID, "INR"); err != nil {
				return err
			}
			for _, args := range []string{argA, argB} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, isErr := e.mcpTool(tok, "create_refund", args)
					mu.Lock()
					defer mu.Unlock()
					if !isErr {
						okN++
					} else {
						codes = append(codes, out["error"])
					}
				}()
			}
			time.Sleep(500 * time.Millisecond)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if okN != 1 || len(codes) != 1 || codes[0] != "over_daily_cap" || mcpRefundCount(t, db) != 1 {
			t.Fatalf("succeeded %d, errors %v, refunds %d", okN, codes, mcpRefundCount(t, db))
		}
	})
}

// A test-mode refund does not use up the live cap.
func TestMCPRefundCapIsPerMode(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, app, tok := refundEnv(t, db)
		e.seedRefundable("pay_a", app.ID)
		e.setCaps(`{"INR":10000}`, `{"INR":10000}`)
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO refunds (id, org_id, app_id, mode, payment_id, attempt_id, amount, currency, status, provider_ref, initiated_by, created_at, updated_at)
				VALUES ('ref_t', ?, ?, 'test', 'p', 'att', 9000, 'INR', 'pending', 'ref_t', 'mcp', ?, ?)`,
				store.DefaultOrgID, app.ID, e.clk.Now().UnixMilli(), e.clk.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if out, isErr := e.mcpTool(tok, "create_refund", e.refundArgs("pay_a", 6000, "k1")); isErr {
			t.Fatalf("a test-mode refund used up the live cap: %v", out)
		}
	})
}

func TestTimelineRefundByMCP(t *testing.T) {
	in := timelineData{Users: map[string]string{"usr_1": "op@example.com"}}
	if got := in.refundBy(store.Refund{InitiatedBy: "mcp", Actor: "usr_1"}); got != "via MCP (op@example.com)" {
		t.Fatalf("got %q", got)
	}
	if got := (timelineData{}).refundBy(store.Refund{InitiatedBy: "mcp"}); got != "via MCP" {
		t.Fatalf("got %q", got)
	}
}
