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

func seedAuditRows(t *testing.T, db *store.DB, e *env) {
	t.Helper()
	base := e.clk.Now()
	rows := []store.AuditRow{
		{ID: "aud_1", OrgID: store.DefaultOrgID, ActorType: "user", ActorID: "u1", Action: "setting.update", Target: "k1", After: `{"v":1}`, At: base.Add(-3 * time.Hour)},
		{ID: "aud_2", OrgID: store.DefaultOrgID, ActorType: "user", ActorID: "u1", Action: "setting.update", Target: "k2", Before: `{"v":1}`, After: `{"v":2}`, At: base.Add(-2 * time.Hour)},
		{ID: "aud_3", OrgID: store.DefaultOrgID, ActorType: "system", Action: "app.create", Target: "k1", At: base.Add(-time.Hour)},
		{ID: "aud_4", OrgID: store.DefaultOrgID, ActorType: "system", Action: "app.create", Target: "k1", At: base.Add(-time.Hour)},
		{ID: "aud_x", OrgID: "org_other", ActorType: "system", Action: "app.create", Target: "k1", At: base},
	}
	if err := db.Write(ctx, func(tx store.Tx) error {
		for _, r := range rows {
			if err := store.InsertAudit(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestListLogsNeedsScopeAndRole(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		l := logsOf(t, db)
		e, _ := consentEnv(t, db)
		e.d.o.LogDB = l
		seedLogs(t, l)
		_, noScope, _ := e.mcpGrant("a@example.com", "admin", "read")
		if out, isErr := e.mcpTool(noScope, "list_logs", ""); !isErr || out["error"] != "insufficient_scope" {
			t.Errorf("without the logs scope: %v", out)
		}
		_, operator, _ := e.mcpGrant("v@example.com", "operator", "read", "logs")
		if out, isErr := e.mcpTool(operator, "list_logs", ""); !isErr || out["error"] != "insufficient_scope" {
			t.Errorf("operator: %v", out)
		}
		_, tok, _ := e.mcpGrant("b@example.com", "admin", "read", "logs")
		out, isErr := e.mcpTool(tok, "list_logs", `{"limit":3}`)
		if isErr {
			t.Fatal(out)
		}
		if ids := rowIDs(t, out, "logs"); strings.Join(ids, ",") != "log_d,log_c,log_b" || out["next_cursor"] == "" {
			t.Fatalf("page 1: %v %v", ids, out["next_cursor"])
		}
		out, _ = e.mcpTool(tok, "list_logs", fmt.Sprintf(`{"limit":3,"cursor":%q}`, out["next_cursor"]))
		if ids := rowIDs(t, out, "logs"); strings.Join(ids, ",") != "log_a" || out["next_cursor"] != "" {
			t.Errorf("page 2: %v %v", ids, out["next_cursor"])
		}
		out, _ = e.mcpTool(tok, "list_logs", `{"level":"error"}`)
		if ids := rowIDs(t, out, "logs"); strings.Join(ids, ",") != "log_c,log_a" {
			t.Errorf("level: %v", ids)
		}
		since := logT0.Add(90 * time.Second).Format(time.RFC3339)
		out, _ = e.mcpTool(tok, "list_logs", fmt.Sprintf(`{"since":%q}`, since))
		if ids := rowIDs(t, out, "logs"); strings.Join(ids, ",") != "log_d,log_c" {
			t.Errorf("since: %v", ids)
		}
		for _, bad := range []string{`{"level":"loud"}`, `{"since":"yesterday"}`, `{"limit":0}`, `{"limit":101}`, `{"cursor":"zz"}`} {
			if out, isErr := e.mcpTool(tok, "list_logs", bad); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s: %v", bad, out)
			}
		}
	})
}

func TestLogsAreRedacted(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		l := logsOf(t, db)
		e, _ := consentEnv(t, db)
		e.d.o.LogDB = l
		e.d.o.LogRedact = func(s string) string { return strings.ReplaceAll(s, "LATE-SECRET-VALUE", "[redacted]") }
		err := l.Write(ctx, func(tx store.Tx) error {
			return store.InsertLogs(ctx, tx, []store.LogRow{{ID: "log_s", At: logT0, Level: "error", Kind: "app", Component: "c",
				Msg: "token LATE-SECRET-VALUE leaked", RequestID: "req_LATE-SECRET-VALUE", Attrs: `{"k":"LATE-SECRET-VALUE"}`}})
		})
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _ := e.mcpGrant("b@example.com", "admin", "read", "logs")
		out, isErr := e.mcpTool(tok, "list_logs", "")
		if isErr || len(rowIDs(t, out, "logs")) != 1 {
			t.Fatal(out)
		}
		if s := fmt.Sprint(out); strings.Contains(s, "LATE-SECRET-VALUE") || !strings.Contains(s, "[redacted]") {
			t.Errorf("not redacted: %s", s)
		}
	})
}

func TestListAuditFilters(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _ := consentEnv(t, db)
		seedAuditRows(t, db, e)
		_, noScope, _ := e.mcpGrant("a@example.com", "admin", "read")
		if out, isErr := e.mcpTool(noScope, "list_audit", ""); !isErr || out["error"] != "insufficient_scope" {
			t.Errorf("without the audit scope: %v", out)
		}
		_, operator, _ := e.mcpGrant("v@example.com", "operator", "read", "audit")
		if out, isErr := e.mcpTool(operator, "list_audit", ""); !isErr || out["error"] != "insufficient_scope" {
			t.Errorf("operator: %v", out)
		}
		_, tok, _ := e.mcpGrant("b@example.com", "admin", "read", "audit")
		ids := func(args string) string {
			out, isErr := e.mcpTool(tok, "list_audit", args)
			if isErr {
				t.Fatalf("%s: %v", args, out)
			}
			return strings.Join(rowIDs(t, out, "audit"), ",")
		}
		// aud_x belongs to another org; the rest are newest first, ties by id.
		if got := ids(""); !strings.HasPrefix(got, "aud_4,aud_3,aud_2,aud_1") || strings.Contains(got, "aud_x") {
			t.Errorf("all: %s", got)
		}
		if got := ids(`{"action":"setting.update"}`); got != "aud_2,aud_1" {
			t.Errorf("action: %s", got)
		}
		if got := ids(`{"action":"setting"}`); got != "" {
			t.Errorf("action is exact: %s", got)
		}
		if got := ids(`{"target":"k2"}`); got != "aud_2" {
			t.Errorf("target: %s", got)
		}
		since := e.clk.Now().Add(-150 * time.Minute).UTC().Format(time.RFC3339)
		if got := ids(fmt.Sprintf(`{"since":%q}`, since)); got != "aud_4,aud_3,aud_2" {
			t.Errorf("since: %s", got)
		}
		out, _ := e.mcpTool(tok, "list_audit", `{"limit":1}`)
		var seen []string
		for i := 0; i < 10; i++ {
			seen = append(seen, rowIDs(t, out, "audit")...)
			c, _ := out["next_cursor"].(string)
			if c == "" {
				break
			}
			out, _ = e.mcpTool(tok, "list_audit", fmt.Sprintf(`{"limit":1,"cursor":%q}`, c))
		}
		if strings.Join(seen, ",") != "aud_4,aud_3,aud_2,aud_1" {
			t.Errorf("paging: %v", seen)
		}
		out, _ = e.mcpTool(tok, "list_audit", `{"target":"k2"}`)
		row := out["audit"].([]any)[0].(map[string]any)
		if b, ok := row["before"].(map[string]any); !ok || b["v"] != float64(1) {
			t.Errorf("before is a JSON value: %v", row["before"])
		}
		for _, bad := range []string{`{"since":"x"}`, `{"limit":0}`, `{"cursor":"zz"}`} {
			if out, isErr := e.mcpTool(tok, "list_audit", bad); !isErr || out["error"] != "invalid_request" {
				t.Errorf("%s: %v", bad, out)
			}
		}
	})
}

func TestAdminToolsRespectTheConnectionsApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		l := logsOf(t, db)
		e, _ := consentEnv(t, db)
		e.d.o.LogDB = l
		mk := func(id, app, org string, m int) store.LogRow {
			return store.LogRow{ID: id, At: logT0.Add(time.Duration(m) * time.Minute), Level: "error", Kind: "app", Component: "c", Msg: id, AppID: app, OrgID: org}
		}
		if err := l.Write(ctx, func(tx store.Tx) error {
			return store.InsertLogs(ctx, tx, []store.LogRow{mk("log_a", "app_a", store.DefaultOrgID, 0), mk("log_b", "app_b", store.DefaultOrgID, 1),
				mk("log_n", "", store.DefaultOrgID, 2), mk("log_u", "", "", 3)})
		}); err != nil {
			t.Fatal(err)
		}
		scoped := e.mcpGrantAppsScopes("s@example.com", []string{"read", "logs", "audit"}, "app_a")
		out, isErr := e.mcpTool(scoped, "list_logs", "")
		if isErr || strings.Join(rowIDs(t, out, "logs"), ",") != "log_a" {
			t.Errorf("scoped logs: %v", out)
		}
		if out, isErr := e.mcpTool(scoped, "list_audit", ""); !isErr || out["error"] != "forbidden" || !strings.Contains(fmt.Sprint(out["message"]), "connect with all apps") {
			t.Errorf("scoped audit: %v", out)
		}
		_, all, _ := e.mcpGrant("al@example.com", "admin", "read", "logs")
		out, _ = e.mcpTool(all, "list_logs", "")
		if got := strings.Join(rowIDs(t, out, "logs"), ","); got != "log_u,log_n,log_b,log_a" {
			t.Errorf("all-apps logs: %s", got)
		}
	})
}

// mcpGrantAppsScopes seeds an admin whose grant has the scopes and an app list.
func (e *env) mcpGrantAppsScopes(email string, scopes []string, appIDs ...string) string {
	e.t.Helper()
	uid, _ := e.seedUser(email, "admin", true)
	now := e.clk.Now()
	access, ah := oauth.NewToken(oauth.AccessPrefix)
	gid := "ogr_" + strings.Split(email, "@")[0]
	err := e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: gid, OrgID: store.DefaultOrgID, UserID: uid, ClientID: "ocl_1",
			Scopes: scopes, Mode: "live", AppIDs: appIDs, CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)}); err != nil {
			return err
		}
		return store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: ah, GrantID: gid, Kind: "access", ExpiresAt: now.Add(oauth.AccessTTL)})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return access
}
