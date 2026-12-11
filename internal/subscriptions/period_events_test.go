package subscriptions_test

import (
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

func periodSnap(start, end time.Time) connector.SubscriptionSnapshot {
	s := connector.SubscriptionSnapshot{ProviderSubscriptionID: "sub_Nx5", Status: "active", RawStatus: "active", Amount: 49900, Currency: "INR"}
	if !start.IsZero() {
		s.CurrentPeriodStart, s.CurrentPeriodEnd = start.UnixMilli(), end.UnixMilli()
	}
	return s
}

// A provider-managed subscription's period follows the provider's, and a move
// of the period alone is saved without a subscription.updated event: a renewal
// is announced once, by subscription.renewed.
func TestProviderManagedPeriodMovesQuietly(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		sub := managed(t, e)
		p1s, p1e := t0, t0.AddDate(0, 1, 0)
		p2s, p2e := p1e, p1e.AddDate(0, 1, 0)
		note := func(id string, snap connector.SubscriptionSnapshot, pay *connector.PaymentSnapshot) {
			t.Helper()
			if err := e.notify("pa_managed", connector.Notification{Kind: connector.NotifySubscription, EventID: id, Subscription: &snap, Payment: pay}); err != nil {
				t.Fatal(err)
			}
		}
		note("n1", periodSnap(p1s, p1e), nil)
		if got := e.sub(sub.ID); got.Status != "active" || !got.CurrentPeriodEnd.Equal(p1e) {
			t.Fatalf("activated: %+v", got)
		}
		updated := len(e.eventsOf("subscription.updated"))

		// (a) only the period moved: saved, no event.
		note("n2", periodSnap(p2s, p2e), nil)
		got := e.sub(sub.ID)
		if !got.CurrentPeriodStart.Equal(p2s) || !got.CurrentPeriodEnd.Equal(p2e) {
			t.Errorf("period %v - %v, want %v - %v", got.CurrentPeriodStart, got.CurrentPeriodEnd, p2s, p2e)
		}
		if n := len(e.eventsOf("subscription.updated")); n != updated {
			t.Errorf("a period-only change emitted subscription.updated (%d)", n-updated)
		}

		// (b) a snapshot without times leaves the period alone.
		note("n3", periodSnap(time.Time{}, time.Time{}), nil)
		if got := e.sub(sub.ID); !got.CurrentPeriodStart.Equal(p2s) || !got.CurrentPeriodEnd.Equal(p2e) {
			t.Errorf("zero times changed the period: %v - %v", got.CurrentPeriodStart, got.CurrentPeriodEnd)
		}

		// (c) a renewal: one renewed, no updated.
		p3s, p3e := p2e, p2e.AddDate(0, 1, 0)
		renewed := len(e.eventsOf("subscription.renewed"))
		pay := connector.PaymentSnapshot{ProviderPaymentID: "pay_p3", SubscriptionID: "sub_Nx5", Status: connector.PaymentSucceeded,
			Amount: 49900, Currency: "INR"}
		note("n4", periodSnap(p3s, p3e), &pay)
		if got := e.sub(sub.ID); !got.CurrentPeriodEnd.Equal(p3e) || got.RenewalsDone != 1 {
			t.Errorf("after renewal: %+v", got)
		}
		if n := len(e.eventsOf("subscription.renewed")) - renewed; n != 1 {
			t.Errorf("%d subscription.renewed events", n)
		}
		if n := len(e.eventsOf("subscription.updated")); n != updated {
			t.Errorf("a renewal emitted subscription.updated (%d)", n-updated)
		}
	})
}
