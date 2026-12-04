package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// mcpGrantIn seeds an admin user with a grant of the given mode and apps.
func (e *env) mcpGrantIn(email, mode string, appIDs ...string) string {
	e.t.Helper()
	uid, _ := e.seedUser(email, "admin", true)
	now := e.clk.Now()
	gid := "ogr_" + strings.Split(email, "@")[0]
	access, ah := oauth.NewToken(oauth.AccessPrefix)
	err := e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: gid, OrgID: store.DefaultOrgID, UserID: uid, ClientID: "ocl_1",
			Scopes: []string{"read"}, Mode: mode, AppIDs: appIDs, CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)}); err != nil {
			return err
		}
		return store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: ah, GrantID: gid, Kind: "access", ExpiresAt: now.Add(oauth.AccessTTL)})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return access
}

// mcpTool calls a tool and returns its decoded JSON and whether it was an error.
func (e *env) mcpTool(token, name, args string) (map[string]any, bool) {
	e.t.Helper()
	if args == "" {
		args = "{}"
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
	status, raw, _ := e.mcpCall(token, "", body)
	if status != http.StatusOK {
		e.t.Fatalf("%s: %d %s", name, status, raw)
	}
	var rsp struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool `json:"isError"`
		}
		Error any
	}
	if err := json.Unmarshal([]byte(raw), &rsp); err != nil || len(rsp.Result.Content) == 0 {
		e.t.Fatalf("%s: body %s", name, raw)
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(rsp.Result.Content[0].Text, mcp.UntrustedNote)), &out); err != nil {
		e.t.Fatalf("%s: text %q", name, rsp.Result.Content[0].Text)
	}
	return out, rsp.Result.IsError
}

func rowIDs(t *testing.T, m map[string]any, key string) []string {
	t.Helper()
	list, _ := m[key].([]any)
	out := []string{}
	for _, v := range list {
		out = append(out, v.(map[string]any)["id"].(string))
	}
	return out
}

func TestReadToolsRespectModeAndApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		live := e.seedApp("gamma")
		a := e.seedTestApp("alpha")
		b := e.seedTestApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_a", a.ID, "test", "succeeded", "A", 100, now)
		e.seedPayment("pay_live", live.ID, "live", "succeeded", "L", 100, now)
		e.seedPayment("pay_b", b.ID, "test", "succeeded", "B", 100, now)
		tok := e.mcpGrantIn("op@example.com", "test", a.ID)

		out, isErr := e.mcpTool(tok, "list_payments", "")
		if got := rowIDs(t, out, "payments"); isErr || len(got) != 1 || got[0] != "pay_a" {
			t.Fatalf("list_payments = %v %v", got, out)
		}
		for _, id := range []string{"pay_live", "pay_b", "pay_missing"} {
			out, isErr := e.mcpTool(tok, "get_payment", `{"id":"`+id+`"}`)
			if !isErr || out["error"] != "not_found" {
				t.Errorf("get_payment %s = %v", id, out)
			}
		}
		if out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_a"}`); isErr || out["id"] != "pay_a" {
			t.Errorf("get_payment pay_a = %v", out)
		}
		out, _ = e.mcpTool(tok, "list_apps", "")
		if got := rowIDs(t, out, "apps"); len(got) != 1 || got[0] != a.ID {
			t.Errorf("list_apps = %v", got)
		}
		// A grant over every app of the mode sees both test apps.
		all := e.mcpGrantIn("all@example.com", "test")
		out, _ = e.mcpTool(all, "list_payments", "")
		if got := rowIDs(t, out, "payments"); len(got) != 2 {
			t.Errorf("all apps list = %v", got)
		}
	})
}

func TestListPaymentsCursor(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_1", app.ID, "live", "succeeded", "1", 100, now.Add(-3*time.Minute))
		e.seedPayment("pay_2", app.ID, "live", "succeeded", "2", 100, now.Add(-2*time.Minute))
		e.seedPayment("pay_3", app.ID, "live", "succeeded", "3", 100, now.Add(-time.Minute))
		tok := e.mcpGrantIn("op@example.com", "live")

		first, _ := e.mcpTool(tok, "list_payments", `{"limit":2}`)
		got := rowIDs(t, first, "payments")
		next, _ := first["next_cursor"].(string)
		if len(got) != 2 || got[0] != "pay_3" || got[1] != "pay_2" || next == "" {
			t.Fatalf("first page %v %q", got, next)
		}
		second, _ := e.mcpTool(tok, "list_payments", `{"limit":2,"cursor":"`+next+`"}`)
		if got := rowIDs(t, second, "payments"); len(got) != 1 || got[0] != "pay_1" || second["next_cursor"] != "" {
			t.Fatalf("second page %v %v", got, second["next_cursor"])
		}
		for _, bad := range []string{`{"limit":0}`, `{"limit":101}`, `{"cursor":"!!"}`} {
			if out, isErr := e.mcpTool(tok, "list_payments", bad); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s = %v", bad, out)
			}
		}
	})
}

// TestReadToolsTenancyAcrossEveryList seeds, for each object kind, three rows the
// grant may see, one of another mode and one of a non-granted app. Lists page
// over exactly the three; gets of the other two answer not_found.
func TestReadToolsTenancyAcrossEveryList(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		live, _ := e.taxApp("gamma", supplierGSTIN)
		a, b := e.seedTestApp("alpha"), e.seedTestApp("beta")
		now := e.clk.Now()
		base := e.invoicesOf(e.pay(live, 118000, "INR", intraB2C).ID)[0]
		e.runJobs()
		base = e.invoicesOf(base.PaymentID)[0]
		e.seedPayment("pay_1", a.ID, "test", "succeeded", "1", 100, now)

		type kind struct {
			list, key, get string
			seed           func(id, appID, mode string, i int)
		}
		write := func(f func(tx store.Tx) error) {
			t.Helper()
			if err := db.Write(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		kinds := []kind{
			{"list_refunds", "refunds", "get_refund", func(id, appID, mode string, i int) {
				at := now.Add(time.Duration(i) * time.Minute)
				write(func(tx store.Tx) error {
					return store.InsertRefund(ctx, tx, store.Refund{ID: id, OrgID: store.DefaultOrgID, AppID: appID, Mode: mode, PaymentID: "pay_1",
						AttemptID: "att_x", Amount: 10, Currency: "INR", Status: "succeeded", ProviderRef: "r_" + id, InitiatedBy: "api", CreatedAt: at, UpdatedAt: at})
				})
			}},
			{"list_customers", "customers", "get_customer", func(id, appID, mode string, i int) {
				write(func(tx store.Tx) error {
					_, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: id, OrgID: store.DefaultOrgID, AppID: appID, Mode: mode, Name: id, Email: id + "@example.com"},
						now.Add(time.Duration(i)*time.Minute))
					return err
				})
			}},
			{"list_disputes", "disputes", "get_dispute", func(id, appID, mode string, i int) {
				at := now.Add(time.Duration(i) * time.Minute)
				write(func(tx store.Tx) error {
					return store.InsertDispute(ctx, tx, store.Dispute{ID: id, OrgID: store.DefaultOrgID, AppID: appID, Mode: mode, PaymentID: "pay_1", AttemptID: "att_x",
						ProviderAccountID: "pa_x", ProviderDisputeID: "pd_" + id, Amount: 1, Currency: "INR", Status: "needs_response", Source: "webhook", Evidence: "{}",
						CreatedAt: at, UpdatedAt: at})
				})
			}},
			{"list_subscriptions", "subscriptions", "get_subscription", func(id, appID, mode string, i int) {
				e.seedSub(id, appID, "cus_x", mode, "active", func(s *store.Subscription) { s.CreatedAt = now.Add(time.Duration(i) * time.Minute) })
			}},
			{"list_invoices", "invoices", "get_invoice", func(id, appID, mode string, i int) {
				write(func(tx store.Tx) error {
					inv := base
					inv.ID, inv.AppID, inv.Mode, inv.Number = id, appID, mode, "INV/T/"+id
					inv.PaymentID, inv.AttemptID, inv.AccessTokenHash = "pay_"+id, "att_"+id, "h"+id
					return store.InsertInvoice(ctx, tx, inv)
				})
			}},
		}
		for _, k := range kinds {
			p := strings.TrimSuffix(k.key, "s")
			for i := 1; i <= 3; i++ {
				k.seed(fmt.Sprintf("%s_ok%d", p, i), a.ID, "test", i)
			}
			k.seed(p+"_livemode", live.ID, "live", 4)
			k.seed(p+"_otherapp", b.ID, "test", 5)
		}
		tok := e.mcpGrantIn("op@example.com", "test", a.ID)
		for _, k := range kinds {
			p := strings.TrimSuffix(k.key, "s")
			first, isErr := e.mcpTool(tok, k.list, `{"limit":2}`)
			next, _ := first["next_cursor"].(string)
			got := rowIDs(t, first, k.key)
			if isErr || len(got) != 2 || next == "" {
				t.Fatalf("%s page 1 = %v %q %v", k.list, got, next, first)
			}
			second, _ := e.mcpTool(tok, k.list, `{"limit":2,"cursor":"`+next+`"}`)
			got = append(got, rowIDs(t, second, k.key)...)
			slices.Sort(got)
			want := []string{p + "_ok1", p + "_ok2", p + "_ok3"}
			if !slices.Equal(got, want) || second["next_cursor"] != "" {
				t.Errorf("%s paged = %v, want %v", k.list, got, want)
			}
			for _, id := range []string{p + "_livemode", p + "_otherapp", p + "_missing"} {
				if out, isErr := e.mcpTool(tok, k.get, `{"id":"`+id+`"}`); !isErr || out["error"] != "not_found" {
					t.Errorf("%s %s = %v", k.get, id, out)
				}
			}
			if out, isErr := e.mcpTool(tok, k.get, `{"id":"`+p+`_ok1"}`); isErr || out["id"] != p+"_ok1" {
				t.Errorf("%s ok = %v", k.get, out)
			}
		}
	})
}

// A cursor naming a payment the caller may not see is refused like a missing one.
func TestListPaymentsCursorMustBeVisible(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		live := e.seedApp("gamma")
		a, b := e.seedTestApp("alpha"), e.seedTestApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_a", a.ID, "test", "succeeded", "A", 100, now)
		e.seedPayment("pay_live", live.ID, "live", "succeeded", "L", 100, now)
		e.seedPayment("pay_b", b.ID, "test", "succeeded", "B", 100, now)
		tok := e.mcpGrantIn("op@example.com", "test", a.ID)
		for _, id := range []string{"pay_live", "pay_b", "pay_missing"} {
			cursor := encodeCursor(now, id)
			out, isErr := e.mcpTool(tok, "list_payments", `{"cursor":"`+cursor+`"}`)
			if !isErr || out["error"] != "invalid_request" || out["message"] != "bad cursor" {
				t.Errorf("cursor %s = %v", id, out)
			}
		}
	})
}

// A grant that lists an app twice must not double count.
func TestAnalyticsDoesNotDoubleCountRepeatedApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_1", app.ID, "live", "succeeded", "1", 500, now)
		e.seedLedger(ledRow{kind: "charge", amt: 500, cur: "INR", pay: "pay_1", at: now})
		tok := e.mcpGrantIn("op@example.com", "live", app.ID, app.ID)
		day := now.Format("2006-01-02")
		out, isErr := e.mcpTool(tok, "get_analytics", `{"from":"`+day+`","to":"`+day+`"}`)
		cur, _ := out["currencies"].([]any)
		if isErr || len(cur) != 1 {
			t.Fatalf("analytics = %v", out)
		}
		row := cur[0].(map[string]any)
		if row["gross"] != float64(500) || row["payments_created"] != float64(1) {
			t.Errorf("row = %v", row)
		}
	})
}

func TestGetPaymentHasAttemptsAndTimeline(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_1", app.ID, "live", "succeeded", "ORD", 9900, now)
		e.seedAttempt(store.Attempt{ID: "att_1", Mode: "live", PaymentID: "pay_1", ProviderAccountID: "pa_rzp", ProviderRef: "ref",
			ProviderPaymentID: "pp_1", Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
		err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertRefund(ctx, tx, store.Refund{ID: "ref_1", OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", PaymentID: "pay_1",
				AttemptID: "att_1", Amount: 10, Currency: "INR", Status: "succeeded", ProviderRef: "r", InitiatedBy: "api", CreatedAt: now.Add(time.Minute), UpdatedAt: now})
		})
		if err != nil {
			t.Fatal(err)
		}
		tok := e.mcpGrantIn("op@example.com", "live")
		out, isErr := e.mcpTool(tok, "get_payment", `{"id":"pay_1"}`)
		atts, _ := out["attempts"].([]any)
		tl, _ := out["timeline"].([]any)
		refs, _ := out["refunds"].([]any)
		if isErr || len(atts) != 1 || len(refs) != 1 || len(tl) < 3 || out["status"] != "succeeded" {
			t.Fatalf("get_payment = %v", out)
		}
		if tries, ok := atts[0].(map[string]any)["tries"]; !ok {
			t.Errorf("attempt has no tries: %v", atts[0])
		} else if _, ok := tries.([]any); !ok {
			t.Errorf("tries = %v", tries)
		}
	})
}

func TestAnalyticsRangeCap(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_1", app.ID, "live", "succeeded", "1", 500, now)
		e.seedPayment("pay_2", app.ID, "live", "failed", "2", 700, now)
		tok := e.mcpGrantIn("op@example.com", "live")

		out, isErr := e.mcpTool(tok, "get_analytics", `{"from":"2025-01-01","to":"2026-01-02"}`) // 367 days
		if !isErr || out["error"] != "invalid_request" {
			t.Fatalf("367 days = %v", out)
		}
		day := now.Format("2006-01-02")
		out, isErr = e.mcpTool(tok, "get_analytics", `{"from":"`+day+`","to":"`+now.AddDate(0, 0, 1).Format("2006-01-02")+`"}`)
		cur, _ := out["currencies"].([]any)
		if isErr || len(cur) != 1 {
			t.Fatalf("one day = %v", out)
		}
		row := cur[0].(map[string]any)
		if row["currency"] != "INR" || row["payments_created"] != float64(2) || row["payments_paid"] != float64(1) || row["payments_failed"] != float64(1) {
			t.Errorf("row = %v", row)
		}
		for _, bad := range []string{`{"from":"2025-02-01","to":"2025-01-01"}`, `{"from":"x","to":"2025-01-01"}`, `{"from":"2025-01-01"}`} {
			if out, isErr := e.mcpTool(tok, "get_analytics", bad); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s = %v", bad, out)
			}
		}
	})
}

func TestListPaymentsFilters(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedTestApp("alpha"), e.seedTestApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_old", a.ID, "test", "succeeded", "1", 100, now.Add(-72*time.Hour))
		e.seedPayment("pay_mid", a.ID, "test", "succeeded", "2", 100, now.Add(-48*time.Hour))
		e.seedPayment("pay_new", b.ID, "test", "succeeded", "3", 100, now.Add(-time.Hour))
		e.seedCustomer("cus_1", a.ID, "test", "c1@example.com")
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE payments SET customer_id = 'cus_1' WHERE id = 'pay_mid'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		tok := e.mcpGrantIn("both@example.com", "test", a.ID, b.ID)
		narrow := e.mcpGrantIn("narrow@example.com", "test", a.ID)
		ids := func(tok, args string) string {
			out, isErr := e.mcpTool(tok, "list_payments", args)
			if isErr {
				t.Fatalf("%s: %v", args, out)
			}
			return strings.Join(rowIDs(t, out, "payments"), ",")
		}
		if got := ids(tok, `{"app_id":"`+b.ID+`"}`); got != "pay_new" {
			t.Errorf("app filter: %s", got)
		}
		if got := ids(tok, `{"customer_id":"cus_1"}`); got != "pay_mid" {
			t.Errorf("customer filter: %s", got)
		}
		from, to := now.Add(-60*time.Hour).Format(time.RFC3339), now.Add(-24*time.Hour).Format(time.RFC3339)
		if got := ids(tok, `{"created_from":"`+from+`","created_to":"`+to+`"}`); got != "pay_mid" {
			t.Errorf("date range: %s", got)
		}
		if got := ids(tok, `{"created_from":"`+from+`"}`); got != "pay_new,pay_mid" {
			t.Errorf("from only: %s", got)
		}
		// An app outside the grant is refused, not an empty list.
		for _, args := range []string{`{"app_id":"` + b.ID + `"}`, `{"created_from":"yesterday"}`, `{"created_to":"2026-12-01"}`} {
			if out, isErr := e.mcpTool(narrow, "list_payments", args); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s = %v", args, out)
			}
		}
	})
}

// Money totals of a narrower grant leave out the other apps' ledger rows and payments.
func TestAnalyticsExcludesNonGrantedApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		now := e.clk.Now()
		e.seedPayment("pay_a", a.ID, "live", "succeeded", "A", 500, now)
		e.seedPayment("pay_b", b.ID, "live", "succeeded", "B", 7000, now)
		e.seedLedger(ledRow{kind: "charge", amt: 500, cur: "INR", pay: "pay_a", at: now},
			ledRow{kind: "charge", amt: 7000, cur: "INR", pay: "pay_b", at: now})
		day := now.Format("2006-01-02")
		args := `{"from":"` + day + `","to":"` + day + `"}`
		narrow, _ := e.mcpTool(e.mcpGrantIn("narrow@example.com", "live", a.ID), "get_analytics", args)
		all, _ := e.mcpTool(e.mcpGrantIn("all@example.com", "live"), "get_analytics", args)
		row := func(out map[string]any) map[string]any {
			cur, _ := out["currencies"].([]any)
			if len(cur) != 1 {
				t.Fatalf("analytics = %v", out)
			}
			return cur[0].(map[string]any)
		}
		if r := row(narrow); r["gross"] != float64(500) || r["payments_created"] != float64(1) {
			t.Errorf("narrow grant sees %v", r)
		}
		if r := row(all); r["gross"] != float64(7500) || r["payments_created"] != float64(2) {
			t.Errorf("all-apps grant sees %v", r)
		}
	})
}
