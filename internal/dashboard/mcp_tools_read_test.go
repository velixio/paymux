package dashboard

import (
	"encoding/json"
	"fmt"
	"github.com/velixio/paymux/internal/mcp"
	"net/http"
	"strings"
	"testing"
	"time"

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

func TestReadToolsPageTheOtherLists(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		app := e.seedApp("alpha")
		now := e.clk.Now()
		e.seedPayment("pay_1", app.ID, "live", "succeeded", "1", 100, now)
		err := db.Write(ctx, func(tx store.Tx) error {
			for i, id := range []string{"ref_1", "ref_2", "ref_3"} {
				at := now.Add(time.Duration(i) * time.Minute)
				if err := store.InsertRefund(ctx, tx, store.Refund{ID: id, OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", PaymentID: "pay_1",
					AttemptID: "att_x", Amount: 10, Currency: "INR", Status: "succeeded", ProviderRef: "r_" + id, InitiatedBy: "api", CreatedAt: at, UpdatedAt: at}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tok := e.mcpGrantIn("op@example.com", "live")
		first, _ := e.mcpTool(tok, "list_refunds", `{"limit":2}`)
		next, _ := first["next_cursor"].(string)
		if got := rowIDs(t, first, "refunds"); len(got) != 2 || got[0] != "ref_3" || next == "" {
			t.Fatalf("refunds page 1 %v", got)
		}
		second, _ := e.mcpTool(tok, "list_refunds", `{"limit":2,"cursor":"`+next+`"}`)
		if got := rowIDs(t, second, "refunds"); len(got) != 1 || got[0] != "ref_1" {
			t.Fatalf("refunds page 2 %v", got)
		}
		if out, isErr := e.mcpTool(tok, "get_refund", `{"id":"ref_2"}`); isErr || out["id"] != "ref_2" {
			t.Errorf("get_refund %v", out)
		}
		for _, name := range []string{"list_customers", "list_disputes", "list_subscriptions", "list_invoices"} {
			if out, isErr := e.mcpTool(tok, name, ""); isErr || out["next_cursor"] != "" {
				t.Errorf("%s = %v", name, out)
			}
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

func TestEveryReadToolHasSchema(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		tok := e.mcpGrantIn("op@example.com", "live")
		n := 0
		for _, tool := range e.d.mcpTools() {
			if tool.Name == "whoami" {
				continue
			}
			n++
			var s struct {
				Type                 string
				AdditionalProperties *bool
				Properties           map[string]any
				Required             []string
			}
			if err := json.Unmarshal(tool.Input, &s); err != nil || s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties || s.Properties == nil {
				t.Errorf("%s: schema %s", tool.Name, tool.Input)
			}
			if tool.Scope != "read" || tool.Action == "" || tool.Mutates {
				t.Errorf("%s: scope %q action %q mutates %v", tool.Name, tool.Scope, tool.Action, tool.Mutates)
			}
			args := `{"nonsense":1}`
			for _, r := range s.Required {
				args = `{"` + r + `":"x","nonsense":1}`
			}
			if out, isErr := e.mcpTool(tok, tool.Name, args); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s with an unknown argument = %v", tool.Name, out)
			}
		}
		if n != 14 {
			t.Errorf("%d read tools, want 14", n)
		}
	})
}
