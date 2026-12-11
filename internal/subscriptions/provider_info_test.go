package subscriptions_test

import (
	"maps"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
	"github.com/velixio/paymux/pkg/connector"
)

func TestProviderDetailsAndCancelAtPeriodEndAreApplied(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		sub := managed(t, e)
		push := func(snap connector.SubscriptionSnapshot) {
			t.Helper()
			snap.ProviderSubscriptionID = "sub_Nx5"
			snap.Status, snap.RawStatus = "active", "active"
			if err := e.notify("pa_managed", connector.Notification{Subscription: &snap}); err != nil {
				t.Fatal(err)
			}
		}
		yes, no := true, false
		details := map[string]string{"auto_renew": "false", "grace_until": "1765000000000"}

		push(connector.SubscriptionSnapshot{}) // activates
		if got := e.sub(sub.ID); got.Status != "active" || got.CancelAtPeriodEnd || len(got.ProviderInfo) != 0 {
			t.Fatalf("activated: %+v", got)
		}

		push(connector.SubscriptionSnapshot{CancelAtPeriodEnd: &yes, Details: details})
		got := e.sub(sub.ID)
		if !got.CancelAtPeriodEnd || !maps.Equal(got.ProviderInfo, details) {
			t.Fatalf("applied: cancel=%v info=%v", got.CancelAtPeriodEnd, got.ProviderInfo)
		}
		if n := len(e.eventsOf("subscription.updated")); n != 1 {
			t.Fatalf("updated events = %d", n)
		}
		if v := subscriptions.ViewSubscription(got); !maps.Equal(v.ProviderInfo, details) || !v.CancelAtPeriodEnd {
			t.Fatalf("view = %+v", v)
		}

		// The same snapshot again changes nothing.
		push(connector.SubscriptionSnapshot{CancelAtPeriodEnd: &yes, Details: details})
		if n := len(e.eventsOf("subscription.updated")); n != 1 {
			t.Fatalf("repeat emitted: updated events = %d", n)
		}

		// Nil leaves both unchanged.
		push(connector.SubscriptionSnapshot{})
		if got := e.sub(sub.ID); !got.CancelAtPeriodEnd || !maps.Equal(got.ProviderInfo, details) {
			t.Fatalf("nil changed state: %+v", got)
		}

		push(connector.SubscriptionSnapshot{CancelAtPeriodEnd: &no, Details: map[string]string{"auto_renew": "true"}})
		got = e.sub(sub.ID)
		if got.CancelAtPeriodEnd || !maps.Equal(got.ProviderInfo, map[string]string{"auto_renew": "true"}) {
			t.Fatalf("cleared: cancel=%v info=%v", got.CancelAtPeriodEnd, got.ProviderInfo)
		}
		if n := len(e.eventsOf("subscription.updated")); n != 2 {
			t.Fatalf("updated events = %d", n)
		}
	})
}
