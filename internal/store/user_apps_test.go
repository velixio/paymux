package store_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestUserAppAccess(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		now := time.UnixMilli(1_800_000_000_000).UTC()
		err := db.Write(ctx, func(tx store.Tx) error {
			for _, id := range []string{"app_a1", "app_a2"} {
				if err := store.InsertApp(ctx, tx, store.App{ID: id, OrgID: store.DefaultOrgID, Name: id, Slug: id, Mode: "test", CreatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.InsertUser(ctx, store.UserRow{ID: "usr_1", Email: "a@example.com", PasswordHash: "h", TOTPLastStep: -1, Role: "viewer", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		check := func(scope string, ids []string) {
			t.Helper()
			u, err := db.UserByID(ctx, "usr_1")
			if err != nil || u.AppScope != scope {
				t.Fatalf("scope = %q, %v; want %q", u.AppScope, err, scope)
			}
			got, err := db.UserAppIDs(ctx, "usr_1")
			if err != nil || len(got) != len(ids) || (len(ids) > 0 && !reflect.DeepEqual(got, ids)) {
				t.Fatalf("ids = %v, %v; want %v", got, err, ids)
			}
		}
		check("all", nil)

		if err := db.SetUserAppAccess(ctx, "usr_1", "apps", []string{"app_a2", "app_a1"}); err != nil {
			t.Fatal(err)
		}
		check("apps", []string{"app_a1", "app_a2"})

		if err := db.SetUserAppAccess(ctx, "usr_1", "apps", nil); err != nil {
			t.Fatal(err)
		}
		check("apps", nil) // an empty list means nothing, never all

		if err := db.SetUserAppAccess(ctx, "usr_1", "bogus", nil); err == nil {
			t.Fatal("bogus scope accepted")
		}
		check("apps", nil)

		if err := db.SetUserAppAccess(ctx, "usr_1", "apps", []string{"app_a1"}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetUserAppAccess(ctx, "usr_1", "all", []string{"app_a1"}); err != nil {
			t.Fatal(err)
		}
		check("all", nil)

		if err := db.SetUserAppAccess(ctx, "usr_1", "apps", []string{"app_a1"}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetUserRole(ctx, "usr_1", "admin"); err != nil {
			t.Fatal(err)
		}
		check("all", nil)

		if err := db.SetUserAppAccess(ctx, "usr_1", "apps", []string{"app_a2"}); err != nil {
			t.Fatal(err)
		}
		if err := db.InsertSession(ctx, store.SessionRow{ID: "ses_1", UserID: "usr_1", TokenHash: "th", CSRFKey: []byte{1}, CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		_, u, err := db.SessionByTokenHash(ctx, "th")
		if err != nil || u.AppScope != "apps" {
			t.Fatalf("session user scope = %q, %v", u.AppScope, err)
		}
	})
}
