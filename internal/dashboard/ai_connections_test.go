package dashboard

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

const aiPage = "/dashboard/settings/ai-connections"

// aiEnv has a client and one grant each for an operator and the admin, who are
// signed in as op and admin.
func aiEnv(t *testing.T, db *store.DB) (e *env, op, admin *http.Client) {
	t.Helper()
	e, _ = consentEnv(t, db)
	op, admin = e.roleClient("operator"), e.roleClient("admin")
	err := db.Write(ctx, func(tx store.Tx) error {
		for _, g := range []store.OAuthGrantRow{
			{ID: "ogr_op", UserID: "usr_operator", Scopes: []string{"read"}},
			{ID: "ogr_adm", UserID: "usr_admin", Scopes: []string{"read", "payments"}},
		} {
			g.OrgID, g.ClientID, g.Mode = "org_default", "ocl_1", "test"
			g.CreatedAt, g.ExpiresAt = e.clk.Now(), e.clk.Now().Add(24*time.Hour)
			if err := store.InsertOAuthGrant(ctx, tx, g); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, op, admin
}

func (e *env) aiForm(c *http.Client, path string, f url.Values) (*http.Response, string) {
	_, page := e.get(c, aiPage)
	f.Set("csrf", csrfOf(e.t, page))
	return e.post(c, path, f)
}

func TestAIConnectionsOwnOnly(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, op, _ := aiEnv(t, db)
		r, body := e.get(op, aiPage)
		if r.StatusCode != 200 || !strings.Contains(body, "ogr_op") || strings.Contains(body, "ogr_adm") {
			t.Fatalf("status %d, want only alice's grant:\n%s", r.StatusCode, body)
		}
		if !strings.Contains(body, "127.0.0.1:53682") || !strings.Contains(body, `href="/dashboard/settings/ai-connections"`) {
			t.Error("redirect host or nav link missing")
		}
	})
}

func TestAIConnectionsAdminSeesAll(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		_, body := e.get(admin, aiPage)
		for _, want := range []string{"ogr_op", "ogr_adm", "operator@example.com", "Your browser's IP: <code>127.0.0.1</code>", "MCP refund caps"} {
			if !strings.Contains(body, want) {
				t.Errorf("admin page lacks %q", want)
			}
		}
	})
}

func TestRevokeOthersAndMissingAre404(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, alice, admin := aiEnv(t, db)
		// Another user's grant and a missing one answer alike: no grant-id probing.
		for _, id := range []string{"ogr_adm", "ogr_nope"} {
			if r, _ := e.aiForm(alice, aiPage+"/"+id+"/revoke", url.Values{}); r.StatusCode != 404 {
				t.Fatalf("%s: status %d, want 404", id, r.StatusCode)
			}
		}
		r, _ := e.aiForm(alice, aiPage+"/ogr_op/revoke", url.Values{})
		if r.StatusCode != 303 {
			t.Fatalf("own revoke: status %d", r.StatusCode)
		}
		var g store.OAuthGrantRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { g, err = store.GetOAuthGrant(ctx, q, "ogr_op"); return })
		if g.RevokedAt.IsZero() || g.RevokedBy != "usr_operator" {
			t.Errorf("grant %+v", g)
		}
		if n := e.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'oauth.revoke' AND target = 'ogr_op'`); n != 1 {
			t.Errorf("audit rows %d", n)
		}
		// an admin may revoke anyone's
		if r, _ = e.aiForm(admin, aiPage+"/ogr_adm/revoke", url.Values{}); r.StatusCode != 303 {
			t.Errorf("admin revoke: status %d", r.StatusCode)
		}
	})
}

func TestIPAllowSaveAndWarn(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		r, body := e.aiForm(admin, aiPage+"/ip-allow", url.Values{"allow": {"203.0.113.0/24 office\r\n198.51.100.7\n"}})
		if r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		var rows []store.MCPIPAllowRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { rows, err = store.ListMCPIPAllow(ctx, q, "org_default"); return })
		if len(rows) != 2 || rows[0].CIDR != "198.51.100.7/32" || rows[1].CIDR != "203.0.113.0/24" || rows[1].Note != "office" {
			t.Fatalf("rows %+v", rows)
		}
		_, body = e.get(admin, aiPage)
		if !strings.Contains(body, "This browser's IP is not on the list.") || !strings.Contains(body, "203.0.113.0/24 office") {
			t.Errorf("no warning or list in page:\n%s", body)
		}
		if n := e.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'mcp.ip_allow'`); n != 1 {
			t.Errorf("audit rows %d", n)
		}
		e.aiForm(admin, aiPage+"/ip-allow", url.Values{"allow": {"127.0.0.1"}})
		if _, body = e.get(admin, aiPage); strings.Contains(body, "not on the list") {
			t.Error("warning shown for a listed IP")
		}
	})
}

func TestIPAllowRefusesZeroPrefix(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		for _, in := range []string{"0.0.0.0/0", "::/0", "not-an-ip"} {
			r, body := e.aiForm(admin, aiPage+"/ip-allow", url.Values{"allow": {"203.0.113.1\n" + in}})
			if r.StatusCode != 400 || !strings.Contains(body, "Line 2") || !strings.Contains(body, in) {
				t.Errorf("%s: status %d", in, r.StatusCode)
			}
		}
		var rows []store.MCPIPAllowRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { rows, err = store.ListMCPIPAllow(ctx, q, "org_default"); return })
		if len(rows) != 0 {
			t.Errorf("a refused form saved %+v", rows)
		}
	})
}

func TestRefundCapsMajorUnits(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		r, body := e.aiForm(admin, aiPage+"/refund-caps", url.Values{
			"currency": {"usd", "JPY", ""}, "per_refund": {"50.00", "500", ""}, "daily": {"1,000.00", "5000", ""}})
		if r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		var per, day map[string]int64
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			if per, err = capsOf(ctx, q, "org_default", capPerRefundKey); err != nil {
				return
			}
			day, err = capsOf(ctx, q, "org_default", capDailyKey)
			return
		})
		if per["USD"] != 5000 || per["JPY"] != 500 || day["USD"] != 100000 || day["JPY"] != 5000 {
			t.Errorf("per %v daily %v", per, day)
		}
		_, body = e.get(admin, aiPage)
		if !strings.Contains(body, `value="50.00"`) || !strings.Contains(body, `value="500"`) {
			t.Error("caps not shown in major units")
		}
		for _, bad := range []url.Values{
			{"currency": {"USD"}, "per_refund": {"5"}, "daily": {""}},
			{"currency": {"XXQ"}, "per_refund": {"5"}, "daily": {"5"}},
			{"currency": {"USD"}, "per_refund": {"abc"}, "daily": {"5"}},
		} {
			if r, _ := e.aiForm(admin, aiPage+"/refund-caps", bad); r.StatusCode != 400 {
				t.Errorf("%v: status %d", bad, r.StatusCode)
			}
		}
	})
}

func TestAIConnectionsAdminFormsHiddenFromOperator(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, op, _ := aiEnv(t, db)
		_, body := e.get(op, aiPage)
		for _, no := range []string{"ip-allow", "refund-caps", "IP allowlist"} {
			if strings.Contains(body, no) {
				t.Errorf("operator sees %q", no)
			}
		}
		for _, p := range []string{"/ip-allow", "/refund-caps"} {
			if r, _ := e.aiForm(op, aiPage+p, url.Values{"allow": {"1.2.3.4"}}); r.StatusCode != 403 {
				t.Errorf("%s: status %d, want 403", p, r.StatusCode)
			}
		}
		_, gen := e.get(op, "/dashboard/settings")
		if !strings.Contains(gen, ">AI connections</a>") {
			t.Error("settings nav lacks the link")
		}
		_, gen = e.get(e.roleClient("viewer"), "/dashboard/settings")
		if strings.Contains(gen, ">AI connections</a>") {
			t.Error("a viewer sees the link")
		}
	})
}

func TestAIConnectionsHideEndedGrantsAndOtherOrgs(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		e.otherOrg()
		now := e.clk.Now()
		err := db.Write(ctx, func(tx store.Tx) error {
			for _, g := range []store.OAuthGrantRow{
				{ID: "ogr_revoked", OrgID: "org_default", RevokedAt: now.Add(-time.Hour), RevokedBy: "usr_admin", ExpiresAt: now.Add(time.Hour)},
				{ID: "ogr_expired", OrgID: "org_default", ExpiresAt: now.Add(-time.Hour)},
				{ID: "ogr_foreign", OrgID: "org_other", ExpiresAt: now.Add(time.Hour)},
			} {
				g.UserID, g.ClientID, g.Mode, g.Scopes, g.CreatedAt = "usr_admin", "ocl_1", "test", []string{"read"}, now.Add(-2*time.Hour)
				if err := store.InsertOAuthGrant(ctx, tx, g); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_, body := e.get(admin, aiPage)
		for _, gone := range []string{"ogr_revoked", "ogr_expired", "ogr_foreign"} {
			if strings.Contains(body, gone) {
				t.Errorf("page lists %s", gone)
			}
		}
		if !strings.Contains(body, "ogr_op") {
			t.Error("active grant missing")
		}
		if r, _ := e.aiForm(admin, aiPage+"/ogr_foreign/revoke", url.Values{}); r.StatusCode != 404 {
			t.Errorf("other org's grant: status %d, want 404", r.StatusCode)
		}
		if n := e.count(`SELECT COUNT(*) FROM oauth_grants WHERE id = 'ogr_foreign' AND revoked_at = 0`); n != 1 {
			t.Error("other org's grant was revoked")
		}
	})
}

func TestRefundCapsRefuseNegativeAndOverPrecision(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		for _, bad := range []url.Values{
			{"currency": {"JPY"}, "per_refund": {"-5"}, "daily": {"10"}},
			{"currency": {"JPY"}, "per_refund": {"5"}, "daily": {"-10"}},
			{"currency": {"JPY"}, "per_refund": {"5.5"}, "daily": {"10"}},
			{"currency": {"JPY"}, "per_refund": {"5"}, "daily": {"10.50"}},
			{"currency": {"USD"}, "per_refund": {"5.001"}, "daily": {"10"}},
			{"currency": {"USD"}, "per_refund": {"-0.01"}, "daily": {"10"}},
		} {
			if r, _ := e.aiForm(admin, aiPage+"/refund-caps", bad); r.StatusCode != 400 {
				t.Errorf("%v: status %d, want 400", bad, r.StatusCode)
			}
		}
		var per map[string]int64
		_ = db.Read(ctx, func(q store.Querier) (err error) { per, err = capsOf(ctx, q, "org_default", capPerRefundKey); return })
		if len(per) != 0 {
			t.Errorf("a refused form saved %v", per)
		}
	})
}

func TestIPAllowNoteSplitsOnAnyWhitespace(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		if r, body := e.aiForm(admin, aiPage+"/ip-allow", url.Values{"allow": {"203.0.113.0/24\toffice VPN"}}); r.StatusCode != 303 {
			t.Fatalf("status %d\n%s", r.StatusCode, body)
		}
		var rows []store.MCPIPAllowRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { rows, err = store.ListMCPIPAllow(ctx, q, "org_default"); return })
		if len(rows) != 1 || rows[0].CIDR != "203.0.113.0/24" || rows[0].Note != "office VPN" {
			t.Errorf("rows %+v", rows)
		}
	})
}

func TestAIConnectionsNavNeedsAgentConnect(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, _ := aiEnv(t, db)
		if err := db.CreateRole(ctx, "settings-only", []string{"settings.read", "settings.admin"}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		_, gen := e.get(e.roleClient("settings-only"), "/dashboard/settings")
		if strings.Contains(gen, ">AI connections</a>") {
			t.Error("the link shows without agent.connect")
		}
	})
}

func TestScopedUserManagesOwnAIConnections(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e, _, admin := aiEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		c := e.scopedTo("scoped@example.com", "operator", a.ID)
		err := db.Write(ctx, func(tx store.Tx) error {
			for _, g := range []store.OAuthGrantRow{
				{ID: "ogr_mine_ab", UserID: "usr_scoped", Scopes: []string{"read"}, AppIDs: []string{a.ID, b.ID}},
				{ID: "ogr_mine_all", UserID: "usr_scoped", Scopes: []string{"read"}},
			} {
				g.OrgID, g.ClientID, g.Mode = "org_default", "ocl_1", "live"
				g.CreatedAt, g.ExpiresAt = e.clk.Now(), e.clk.Now().Add(24*time.Hour)
				if err := store.InsertOAuthGrant(ctx, tx, g); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		r, body := e.get(c, aiPage)
		if r.StatusCode != 200 {
			t.Fatalf("scoped GET = %d\n%s", r.StatusCode, body)
		}
		has(t, body, "ogr_mine_ab", "ogr_mine_all", "all my apps", a.Name)
		lacks(t, body, "ogr_op", "ogr_adm", b.Name, b.ID, "all apps", "MCP IP allowlist", "MCP refund caps", "/dashboard/users", "/dashboard/roles")
		// The account page links to it for a scoped user.
		has(t, e.pageOK(c, "/dashboard/account"), aiPage)
		// Org-wide policy stays closed.
		tok := csrfOfPage(t, e, c)
		for _, p := range []string{"/ip-allow", "/refund-caps"} {
			if r, _ := e.post(c, aiPage+p, url.Values{"csrf": {tok}}); r.StatusCode != 403 {
				t.Errorf("scoped POST %s = %d, want 403", p, r.StatusCode)
			}
		}
		// Another user's grant answers like an unknown id; their own can be revoked.
		for _, id := range []string{"ogr_adm", "ogr_op", "ogr_nope"} {
			if r, _ := e.post(c, aiPage+"/"+id+"/revoke", url.Values{"csrf": {tok}}); r.StatusCode != 404 {
				t.Errorf("revoke %s = %d, want 404", id, r.StatusCode)
			}
		}
		if r, _ := e.post(c, aiPage+"/ogr_mine_all/revoke", url.Values{"csrf": {tok}}); r.StatusCode != 303 {
			t.Errorf("own revoke = %d", r.StatusCode)
		}
		_, body = e.get(c, aiPage)
		lacks(t, body, "ogr_mine_all")
		has(t, body, "ogr_mine_ab")
		has(t, e.pageOK(admin, aiPage), "ogr_op")
	})
}
