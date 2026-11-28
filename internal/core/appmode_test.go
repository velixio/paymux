package core_test

import (
	"errors"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// legacyApp inserts an app as the migration leaves one made before apps had
// a mode: live, with twin_id NULL.
func legacyApp(t *testing.T, db *store.DB, id, slug string, at time.Time) {
	t.Helper()
	err := db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertApp(ctx, tx, store.App{ID: id, OrgID: store.DefaultOrgID, Name: slug, Slug: slug, CreatedAt: at}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE apps SET twin_id = NULL WHERE id = ?", id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSplitAppModesMovesOnlyTestRowsToANewTestApp(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		if err := db.Write(ctx, func(tx store.Tx) error { return store.SeedOrg(ctx, tx, "Paymux", now) }); err != nil {
			t.Fatal(err)
		}
		// The rows go in before the app: a legacy app held both modes, which
		// the guards refuse today (they skip an app that does not exist).
		err := db.Write(ctx, func(tx store.Tx) error {
			for _, k := range []store.APIKey{
				{ID: "key_l1", Mode: "live", Prefix: "pmx_live_sk_aaaaaaaa"}, {ID: "key_l2", Mode: "live", Prefix: "pmx_live_sk_bbbbbbbb"},
				{ID: "key_t1", Mode: "test", Prefix: "pmx_test_sk_cccccccc"},
			} {
				k.OrgID, k.AppID, k.Hash, k.CreatedAt = store.DefaultOrgID, "app_vs", k.ID, now
				if err := store.InsertAPIKey(ctx, tx, k); err != nil {
					return err
				}
			}
			for _, pa := range []store.ProviderAccount{{ID: "pa_live", Mode: "live"}, {ID: "pa_test", Mode: "test"}} {
				pa.OrgID, pa.Connector, pa.Name, pa.Status, pa.ConfigEnc, pa.CreatedAt = store.DefaultOrgID, "simulator", pa.ID, "active", []byte{1}, now
				if err := store.InsertProviderAccount(ctx, tx, pa); err != nil {
					return err
				}
				if err := store.LinkAppProviderAccount(ctx, tx, "app_vs", pa.ID); err != nil {
					return err
				}
			}
			for _, c := range []store.Customer{{ID: "cus_l", Mode: "live", ExternalRef: "u1"}, {ID: "cus_t", Mode: "test", ExternalRef: "u1"}} {
				c.OrgID, c.AppID, c.Email = store.DefaultOrgID, "app_vs", "a@example.com"
				if _, err := store.UpsertCustomer(ctx, tx, c, now); err != nil {
					return err
				}
			}
			return store.SetAppSetting(ctx, tx, "app_vs", "review_vpn", "true", now)
		})
		if err != nil {
			t.Fatal(err)
		}
		legacyApp(t, db, "app_vs", "voicestudio", now)
		liveCustomers := count(t, db, "SELECT COUNT(*) FROM customers WHERE app_id = 'app_vs' AND mode = 'live'")

		if err := core.SplitAppModes(ctx, db, now); err != nil {
			t.Fatal(err)
		}
		var live, test store.App
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			if live, err = store.GetApp(ctx, q, "app_vs"); err != nil {
				return err
			}
			test, err = store.GetApp(ctx, q, live.TwinID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if live.Mode != "live" || test.Mode != "test" || test.TwinID != live.ID || test.Slug != "voicestudio-test" || test.ID == live.ID {
			t.Fatalf("live %+v test %+v", live, test)
		}
		// Live rows stay on the live app, untouched; test rows moved.
		if n := count(t, db, "SELECT COUNT(*) FROM api_keys WHERE app_id = ? AND mode = 'live'", live.ID); n != 2 {
			t.Fatalf("live keys on the live app = %d, want 2", n)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM api_keys WHERE app_id = ? AND mode = 'test'", live.ID); n != 0 {
			t.Fatalf("test keys left on the live app = %d", n)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM api_keys WHERE app_id = ? AND mode = 'test'", test.ID); n != 1 {
			t.Fatalf("test keys on the test app = %d, want 1", n)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM customers WHERE app_id = ? AND mode = 'live'", live.ID); n != liveCustomers || n != 1 {
			t.Fatalf("live customers = %d, want %d", n, liveCustomers)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM customers WHERE app_id = ? AND mode = 'test'", test.ID); n != 1 {
			t.Fatalf("test customers on the test app = %d", n)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM app_provider_accounts WHERE app_id = ? AND provider_account_id = 'pa_live'", live.ID); n != 1 {
			t.Fatal("the live account link moved")
		}
		if n := count(t, db, "SELECT COUNT(*) FROM app_provider_accounts WHERE app_id = ? AND provider_account_id = 'pa_test'", test.ID); n != 1 {
			t.Fatal("the test account link did not move")
		}
		// Settings are copied, not moved.
		for _, id := range []string{live.ID, test.ID} {
			if n := count(t, db, "SELECT COUNT(*) FROM app_settings WHERE app_id = ? AND key = 'review_vpn'", id); n != 1 {
				t.Fatalf("app %s has %d review_vpn settings, want 1", id, n)
			}
		}

		// A second run changes nothing.
		apps := count(t, db, "SELECT COUNT(*) FROM apps")
		if err := core.SplitAppModes(ctx, db, now); err != nil {
			t.Fatal(err)
		}
		if n := count(t, db, "SELECT COUNT(*) FROM apps"); n != apps {
			t.Fatalf("a second split made apps: %d, want %d", n, apps)
		}

		// From now on the live app refuses test things, and the test app live ones.
		err = db.Write(ctx, func(tx store.Tx) error {
			return store.InsertAPIKey(ctx, tx, store.APIKey{ID: "key_x", OrgID: store.DefaultOrgID, AppID: live.ID, Mode: "test",
				Prefix: "pmx_test_sk_dddddddd", Hash: "x", CreatedAt: now})
		})
		if !errors.Is(err, store.ErrModeMismatch) {
			t.Fatalf("a test key on the live app: err = %v", err)
		}
		err = db.Write(ctx, func(tx store.Tx) error { return store.LinkAppProviderAccount(ctx, tx, test.ID, "pa_live") })
		if !errors.Is(err, store.ErrModeMismatch) {
			t.Fatalf("a live account on the test app: err = %v", err)
		}
	})
}

func TestCreateAppMakesASeparateLiveAndTestApp(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		if err := db.Write(ctx, func(tx store.Tx) error { return store.SeedOrg(ctx, tx, "Paymux", now) }); err != nil {
			t.Fatal(err)
		}
		svc := core.NewService(core.Options{DB: db, Now: func() time.Time { return now }})
		sc := core.OrgScope{OrgID: store.DefaultOrgID}
		live, err := svc.CreateApp(ctx, audit.System, sc, core.CreateAppInput{Name: "Shop", Slug: "shop"})
		if err != nil {
			t.Fatal(err)
		}
		if live.Mode != "live" || live.TwinID == "" {
			t.Fatalf("live = %+v", live)
		}
		test, err := svc.AppByID(ctx, sc, live.TwinID)
		if err != nil {
			t.Fatal(err)
		}
		if test.Mode != "test" || test.TwinID != live.ID || test.Slug != "shop-test" {
			t.Fatalf("test = %+v", test)
		}
		if _, _, err := svc.CreateAPIKey(ctx, audit.System, sc, live.ID, "test"); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("a test key for the live app: err = %v", err)
		}
		if _, _, err := svc.CreateAPIKey(ctx, audit.System, sc, test.ID, "test"); err != nil {
			t.Fatal(err)
		}
		got, err := svc.CreateApp(ctx, audit.System, sc, core.CreateAppInput{Name: "Two", Slug: "two", Mode: "test"})
		if err != nil || got.Mode != "test" || got.Slug != "two-test" {
			t.Fatalf("CreateApp in test mode = %+v, %v", got, err)
		}
	})
}

func TestTestSlugFitsTheSlugLimit(t *testing.T) {
	long := "abcdefghijabcdefghijabcdefghijabcdefghij" // 40
	if got := core.TestSlug(long); len(got) > 40 || got[len(got)-5:] != "-test" {
		t.Fatalf("TestSlug(%q) = %q", long, got)
	}
	if got := core.TestSlug("shop"); got != "shop-test" {
		t.Fatalf("TestSlug(shop) = %q", got)
	}
}
