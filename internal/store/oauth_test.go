package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

var oauthNow = time.UnixMilli(1_800_000_000_000).UTC()

// seedOAuth inserts a user, an approved client and a grant, and returns the
// grant id.
func seedOAuth(t *testing.T, db *store.DB) string {
	t.Helper()
	if err := db.InsertUser(ctx, store.UserRow{ID: "usr_1", Email: "a@example.com", PasswordHash: "h", TOTPLastStep: -1, Role: "admin", CreatedAt: oauthNow}); err != nil {
		t.Fatal(err)
	}
	err := db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertOAuthClient(ctx, tx, store.OAuthClientRow{ID: "cl_1", Name: "Claude", RedirectURIs: []string{"https://x.example/cb"}, CreatedIP: "1.2.3.4", CreatedAt: oauthNow}); err != nil {
			return err
		}
		if err := store.ApproveOAuthClient(ctx, tx, "cl_1", oauthNow); err != nil {
			return err
		}
		return store.InsertOAuthGrant(ctx, tx, store.OAuthGrantRow{ID: "gr_1", OrgID: "org_1", UserID: "usr_1", ClientID: "cl_1",
			Scopes: []string{"payments:read"}, AppIDs: []string{"app_1"}, Mode: "test", CreatedAt: oauthNow, ExpiresAt: oauthNow.Add(time.Hour)})
	})
	if err != nil {
		t.Fatal(err)
	}
	return "gr_1"
}

func TestOAuthClientAndGrantRoundTrip(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		err := db.Read(ctx, func(q store.Querier) error {
			c, err := store.GetOAuthClient(ctx, q, "cl_1")
			if err != nil || c.Name != "Claude" || len(c.RedirectURIs) != 1 || !c.ApprovedAt.Equal(oauthNow) || !c.CreatedAt.Equal(oauthNow) {
				t.Errorf("client: %+v %v", c, err)
			}
			if _, err := store.GetOAuthClient(ctx, q, "nope"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("unknown client: %v", err)
			}
			g, err := store.GetOAuthGrant(ctx, q, gid)
			if err != nil || g.Mode != "test" || g.Scopes[0] != "payments:read" || g.AppIDs[0] != "app_1" || !g.RevokedAt.IsZero() || !g.LastUsedAt.IsZero() {
				t.Errorf("grant: %+v %v", g, err)
			}
			if l, err := store.ListOAuthGrants(ctx, q, "org_1", ""); err != nil || len(l) != 1 {
				t.Errorf("list org: %v %v", l, err)
			}
			if l, err := store.ListOAuthGrants(ctx, q, "org_1", "usr_other"); err != nil || len(l) != 0 {
				t.Errorf("list other user: %v %v", l, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = db.Write(ctx, func(tx store.Tx) error {
			return store.TouchOAuthGrant(ctx, tx, gid, oauthNow.Add(time.Minute), "9.9.9.9")
		})
		if err != nil {
			t.Fatal(err)
		}
		g, _ := getGrant(t, db, gid)
		if g.LastUsedIP != "9.9.9.9" || !g.LastUsedAt.Equal(oauthNow.Add(time.Minute)) {
			t.Fatalf("touch: %+v", g)
		}
	})
}

func getGrant(t *testing.T, db *store.DB, id string) (g store.OAuthGrantRow, err error) {
	t.Helper()
	err = db.Read(ctx, func(q store.Querier) (e error) {
		g, e = store.GetOAuthGrant(ctx, q, id)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	return g, err
}

func TestOAuthCodeIsSingleUse(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertOAuthCode(ctx, tx, store.OAuthCodeRow{Hash: "h1", GrantID: gid, RedirectURI: "https://x.example/cb", CodeChallenge: "ch", ExpiresAt: oauthNow.Add(time.Minute)}); err != nil {
				return err
			}
			c, err := store.UseOAuthCode(ctx, tx, "h1", oauthNow)
			if err != nil || c.GrantID != gid || c.CodeChallenge != "ch" || c.RedirectURI != "https://x.example/cb" || !c.UsedAt.Equal(oauthNow) {
				t.Errorf("first use: %+v %v", c, err)
			}
			if _, err := store.UseOAuthCode(ctx, tx, "h1", oauthNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("second use: %v", err)
			}
			if _, err := store.UseOAuthCode(ctx, tx, "unknown", oauthNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("unknown: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestRefreshTokenReuse(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: "r1", GrantID: gid, Kind: "refresh", ExpiresAt: oauthNow.Add(time.Hour)}); err != nil {
				return err
			}
			if err := store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: "a1", GrantID: gid, Kind: "access", ParentHash: "r1", ExpiresAt: oauthNow.Add(time.Hour)}); err != nil {
				return err
			}
			row, reused, err := store.UseRefreshToken(ctx, tx, "r1", oauthNow)
			if err != nil || reused || row.GrantID != gid {
				t.Errorf("first: %+v %v %v", row, reused, err)
			}
			if _, reused, err := store.UseRefreshToken(ctx, tx, "r1", oauthNow); err != nil || !reused {
				t.Errorf("second: reused=%v err=%v", reused, err)
			}
			if _, _, err := store.UseRefreshToken(ctx, tx, "a1", oauthNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("access token as refresh: %v", err)
			}
			if _, _, err := store.UseRefreshToken(ctx, tx, "nope", oauthNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("unknown: %v", err)
			}
			a, err := store.OAuthTokenByHash(ctx, tx, "a1")
			if err != nil || a.Kind != "access" || a.ParentHash != "r1" {
				t.Errorf("by hash: %+v %v", a, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestRevokeGrantOnce(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			if ok, err := store.RevokeOAuthGrant(ctx, tx, gid, "usr_1", oauthNow); err != nil || !ok {
				t.Errorf("first: %v %v", ok, err)
			}
			if ok, err := store.RevokeOAuthGrant(ctx, tx, gid, "usr_1", oauthNow); err != nil || ok {
				t.Errorf("second: %v %v", ok, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if g, _ := getGrant(t, db, gid); g.RevokedBy != "usr_1" || !g.RevokedAt.Equal(oauthNow) {
			t.Fatalf("grant: %+v", g)
		}
	})
}

func TestDisablingAUserRevokesItsGrants(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		// The dashboard disables a user with SetUserDisabled then DeleteUserSessions.
		if err := db.SetUserDisabled(ctx, "usr_1", true); err != nil {
			t.Fatal(err)
		}
		if err := db.DeleteUserSessions(ctx, "usr_1"); err != nil {
			t.Fatal(err)
		}
		if g, _ := getGrant(t, db, gid); g.RevokedAt.IsZero() {
			t.Fatalf("grant not revoked: %+v", g)
		}
	})
}

func TestMCPIPAllowReplace(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		put := func(org string, rows ...store.MCPIPAllowRow) {
			if err := db.Write(ctx, func(tx store.Tx) error { return store.ReplaceMCPIPAllow(ctx, tx, org, rows) }); err != nil {
				t.Fatal(err)
			}
		}
		put("o1", store.MCPIPAllowRow{CIDR: "10.0.0.0/8", Note: "vpn", CreatedBy: "u", CreatedAt: oauthNow}, store.MCPIPAllowRow{CIDR: "1.2.3.4/32", CreatedAt: oauthNow})
		put("o2", store.MCPIPAllowRow{CIDR: "5.5.5.5/32", CreatedAt: oauthNow})
		put("o1", store.MCPIPAllowRow{CIDR: "10.0.0.0/8", Note: "vpn2", CreatedAt: oauthNow})
		var got []store.MCPIPAllowRow
		_ = db.Read(ctx, func(q store.Querier) (err error) { got, err = store.ListMCPIPAllow(ctx, q, "o1"); return })
		if len(got) != 1 || got[0].Note != "vpn2" {
			t.Fatalf("o1: %+v", got)
		}
	})
}

func TestMCPRefundSum(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		ins := func(id, status, by string, amount int64, created time.Time) {
			t.Helper()
			err := db.Write(ctx, func(tx store.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO refunds (id, org_id, app_id, mode, payment_id, attempt_id, amount, currency, status, provider_ref, initiated_by, created_at, updated_at)
					VALUES (?, 'org_1', 'a', 'test', 'p', 'att', ?, 'INR', ?, ?, ?, ?, ?)`, id, amount, status, "ref_"+id, by, created.UnixMilli(), created.UnixMilli())
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		ins("r1", "pending", "mcp", 100, oauthNow)
		ins("r2", "succeeded", "mcp", 20, oauthNow)
		ins("r3", "failed", "mcp", 5000, oauthNow)
		ins("r4", "succeeded", "dashboard", 7000, oauthNow)
		ins("r5", "succeeded", "mcp", 90000, oauthNow.Add(-48*time.Hour))
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.LockMCPRefundCounter(ctx, tx, "org_1", "INR"); err != nil {
				return err
			}
			if err := store.LockMCPRefundCounter(ctx, tx, "org_1", "INR"); err != nil { // idempotent
				return err
			}
			sum, err := store.SumMCPRefunds(ctx, tx, "org_1", "test", "INR", oauthNow.Add(-24*time.Hour))
			if err != nil || sum != 120 {
				t.Errorf("sum = %d, %v; want 120", sum, err)
			}
			if sum, err := store.SumMCPRefunds(ctx, tx, "org_1", "test", "USD", oauthNow.Add(-24*time.Hour)); err != nil || sum != 0 {
				t.Errorf("empty sum = %d, %v", sum, err)
			}
			if sum, err := store.SumMCPRefunds(ctx, tx, "org_1", "live", "INR", oauthNow.Add(-24*time.Hour)); err != nil || sum != 0 {
				t.Errorf("other mode sum = %d, %v; want 0", sum, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestDeleteExpiredOAuth(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		gid := seedOAuth(t, db)
		now := oauthNow.Add(48 * time.Hour)
		err := db.Write(ctx, func(tx store.Tx) error {
			for _, c := range []store.OAuthClientRow{
				{ID: "cl_old", Name: "old", CreatedAt: now.Add(-25 * time.Hour)},
				{ID: "cl_new", Name: "new", CreatedAt: now.Add(-time.Hour)},
			} {
				if err := store.InsertOAuthClient(ctx, tx, c); err != nil {
					return err
				}
			}
			if err := store.InsertOAuthCode(ctx, tx, store.OAuthCodeRow{Hash: "c_old", GrantID: gid, ExpiresAt: now.Add(-time.Minute)}); err != nil {
				return err
			}
			if err := store.InsertOAuthCode(ctx, tx, store.OAuthCodeRow{Hash: "c_live", GrantID: gid, ExpiresAt: now.Add(time.Minute)}); err != nil {
				return err
			}
			for _, tk := range []store.OAuthTokenRow{
				{Hash: "a_old", GrantID: gid, Kind: "access", ExpiresAt: now.Add(-time.Minute)},
				{Hash: "r_old", GrantID: gid, Kind: "refresh", ExpiresAt: now.Add(-time.Minute)},
				{Hash: "a_live", GrantID: gid, Kind: "access", ExpiresAt: now.Add(time.Hour)},
			} {
				if err := store.InsertOAuthToken(ctx, tx, tk); err != nil {
					return err
				}
			}
			n, err := store.DeleteExpiredOAuth(ctx, tx, now)
			if err != nil || n != 4 {
				t.Errorf("deleted %d, %v; want 4", n, err)
			}
			if _, err := store.OAuthTokenByHash(ctx, tx, "a_live"); err != nil {
				t.Errorf("live token: %v", err)
			}
			if _, err := store.OAuthTokenByHash(ctx, tx, "a_old"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("old token: %v", err)
			}
			if _, err := store.GetOAuthClient(ctx, tx, "cl_old"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("old client: %v", err)
			}
			if _, err := store.GetOAuthClient(ctx, tx, "cl_new"); err != nil {
				t.Errorf("new client: %v", err)
			}
			if _, err := store.GetOAuthClient(ctx, tx, "cl_1"); err != nil {
				t.Errorf("approved client with a grant: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
