package subscriptions_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

func providerUpdates(t *testing.T, db *store.DB) []store.AuditRow {
	t.Helper()
	var rows []store.AuditRow
	if err := db.Read(ctx, func(q store.Querier) (err error) {
		rows, err = store.ListAudit(ctx, q, store.DefaultOrgID, "subscription.provider_update", 50)
		return
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestAppStoreStatusChangeIsAudited(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()

		// A change that is not a status change is not audited.
		off := map[string]any{"autoRenewStatus": 0}
		w.truth(1, nil, off)
		w.post(w.pa, asNote{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_DISABLED", ren: off})
		if rows := providerUpdates(t, db); len(rows) != 0 {
			t.Fatalf("%d audit rows for a change of auto-renew: %+v", len(rows), rows)
		}

		w.expire(sub)
		rows := providerUpdates(t, db)
		if len(rows) != 1 {
			t.Fatalf("%d provider_update audit rows, want 1: %+v", len(rows), rows)
		}
		r := rows[0]
		if r.ActorType != "system" || r.ActorID != "provider:"+w.pa || r.Target != sub.ID {
			t.Errorf("actor %s:%s target %s", r.ActorType, r.ActorID, r.Target)
		}
		var before, after map[string]any
		if err := json.Unmarshal([]byte(r.Before), &before); err != nil {
			t.Fatalf("before %q: %v", r.Before, err)
		}
		if err := json.Unmarshal([]byte(r.After), &after); err != nil {
			t.Fatalf("after %q: %v", r.After, err)
		}
		if before["status"] != "active" || after["status"] != "ended" || after["connector"] != "appstore" || after["end_reason"] != "voluntary" {
			t.Errorf("before %v after %v", before, after)
		}
		// Neither the account token nor anything signed is in the entry.
		if all := r.Before + r.After; strings.Contains(all, asToken) || strings.Contains(strings.ToLower(all), "token") || strings.Contains(all, "eyJ") {
			t.Errorf("entry leaks %s", all)
		}

		// The resubscribe is a status change too; a repeat of it is not.
		w.truth(1, resubscribed(), nil)
		w.post(w.pa, asNote{typ: "SUBSCRIBED", sub: "RESUBSCRIBE", uuid: "uuid-re", tx: resubscribed()})
		w.post(w.pa, asNote{typ: "SUBSCRIBED", sub: "RESUBSCRIBE", uuid: "uuid-re2", tx: resubscribed()})
		rows = providerUpdates(t, db)
		if len(rows) != 2 || !strings.Contains(rows[0].After, `"active"`) || !strings.Contains(rows[0].Before, `"ended"`) {
			t.Fatalf("after the resubscribe: %+v", rows)
		}
	})
}

// Only store-billed connectors are audited this way.
func TestStatusChangeOfOtherConnectorsIsNotAuditedAsProviderUpdate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		sub := managed(t, e)
		for _, status := range []string{"active", "past_due"} {
			if err := e.notify("pa_managed", connector.Notification{Kind: connector.NotifySubscription,
				Subscription: &connector.SubscriptionSnapshot{ProviderSubscriptionID: "sub_Nx5", Status: status,
					CurrentPeriodStart: t0.UnixMilli(), CurrentPeriodEnd: t0.AddDate(0, 1, 0).UnixMilli()}}); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.sub(sub.ID); got.Status != "past_due" {
			t.Fatalf("status %s", got.Status)
		}
		if rows := providerUpdates(t, db); len(rows) != 0 {
			t.Errorf("%d audit rows: %+v", len(rows), rows)
		}
	})
}
