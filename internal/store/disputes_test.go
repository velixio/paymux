package store_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestCountDisputesNeedingResponse(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		seedBase(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			for i, c := range []struct{ org, status string }{
				{store.DefaultOrgID, "needs_response"}, {store.DefaultOrgID, "needs_response"}, {store.DefaultOrgID, "under_review"},
				{store.DefaultOrgID, "won"}, {"org_other", "needs_response"},
			} {
				id := "dsp_" + string(rune('a'+i))
				err := store.InsertDispute(ctx, tx, store.Dispute{ID: id, OrgID: c.org, AppID: "app_a", Mode: "live", PaymentID: "pay_" + id, AttemptID: "att_" + id,
					ProviderAccountID: "pa_x", ProviderDisputeID: "pd_" + id, Amount: 1, Currency: "INR", Status: c.status, Source: "webhook", CreatedAt: t0, UpdatedAt: t0})
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		var n, none int
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			if n, err = store.CountDisputesNeedingResponse(ctx, q, store.DefaultOrgID, nil); err != nil {
				return
			}
			none, err = store.CountDisputesNeedingResponse(ctx, q, "org_nobody", nil)
			return
		})
		if n != 2 || none != 0 {
			t.Fatalf("got %d and %d, want 2 and 0", n, none)
		}
	})
}

func TestListDisputesFiltersAppsBeforeTheLimit(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		seedBase(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			// Three of app_b's disputes are due before app_a's only one.
			for i, c := range []struct {
				app string
				due time.Duration
			}{
				{"app_b", time.Hour}, {"app_b", 2 * time.Hour}, {"app_b", 3 * time.Hour}, {"app_a", 9 * time.Hour},
			} {
				id := "dsp_" + string(rune('a'+i))
				if err := store.InsertDispute(ctx, tx, store.Dispute{ID: id, OrgID: store.DefaultOrgID, AppID: c.app, Mode: "live", PaymentID: "pay_" + id, AttemptID: "att_" + id,
					ProviderAccountID: "pa_x", ProviderDisputeID: "pd_" + id, Amount: 1, Currency: "INR", Status: "needs_response", Source: "webhook",
					DueBy: t0.Add(c.due), CreatedAt: t0, UpdatedAt: t0}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		list := func(appIDs []string, limit int) (out []string) {
			_ = db.Read(ctx, func(q store.Querier) error {
				l, err := store.ListDisputes(ctx, q, store.DefaultOrgID, false, appIDs, limit)
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range l {
					out = append(out, d.ID)
				}
				return nil
			})
			return
		}
		if got := list([]string{"app_a"}, 2); !reflect.DeepEqual(got, []string{"dsp_d"}) {
			t.Errorf("scoped to app_a with limit 2 = %v, want [dsp_d]", got)
		}
		if got := list(nil, 2); !reflect.DeepEqual(got, []string{"dsp_a", "dsp_b"}) {
			t.Errorf("unscoped with limit 2 = %v", got)
		}
	})
}
