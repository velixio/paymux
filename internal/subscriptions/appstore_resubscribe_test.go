package subscriptions_test

import (
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

const asTxn2 = "2000000000003"

// resubscribed is the transaction of a purchase made after the subscription
// lapsed: Apple keeps the original transaction id and bills a new period.
func resubscribed() map[string]any {
	return purchase(map[string]any{"transactionId": asTxn2,
		"purchaseDate": asNow.AddDate(0, 1, 0).UnixMilli(), "expiresDate": asNow.AddDate(0, 2, 0).UnixMilli()})
}

// expire delivers EXPIRED for a subscription whose period ended at asNow.
func (w *asWorld) expire(sub store.Subscription) {
	w.t.Helper()
	ended := purchase(map[string]any{"expiresDate": asNow.UnixMilli()})
	ren := map[string]any{"autoRenewStatus": 0, "expirationIntent": 1}
	w.truth(2, ended, ren)
	if code := w.post(w.pa, asNote{typ: "EXPIRED", sub: "VOLUNTARY", uuid: "uuid-exp", tx: ended, ren: ren}); code != 200 {
		w.t.Fatalf("EXPIRED: code %d", code)
	}
	if got := w.sub(sub.ID); got.Status != "ended" {
		w.t.Fatalf("after EXPIRED: %s", got.Status)
	}
}

func TestAppStoreResubscribeAfterExpiryReactivates(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		w.expire(sub)

		w.truth(1, resubscribed(), nil)
		if code := w.post(w.pa, asNote{typ: "SUBSCRIBED", sub: "RESUBSCRIBE", uuid: "uuid-re", tx: resubscribed()}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if got.Status != "active" || !got.CurrentPeriodEnd.Equal(asNow.AddDate(0, 2, 0)) || !got.EndedAt.IsZero() || got.ProviderInfo["end_reason"] != "" {
			t.Fatalf("after resubscribe: %+v", got)
		}
		pays := w.payments(sub.ID)
		if len(pays) != 1 || pays[0].Kind != "renewal" || pays[0].Status != "succeeded" {
			t.Fatalf("payments %+v", pays)
		}
		var attempts []store.Attempt
		if err := db.Read(ctx, func(q store.Querier) (err error) { attempts, err = store.ListAttempts(ctx, q, pays[0].ID); return }); err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].ProviderPaymentID != asTxn2 {
			t.Fatalf("attempts %+v", attempts)
		}
		if w.eventCount("subscription.activated") != 1 || w.eventCount("subscription.ended") != 1 {
			t.Fatalf("events %v", w.events)
		}

		// The notification delivered again, and Apple's retry: nothing more.
		if code := w.post(w.pa, asNote{typ: "SUBSCRIBED", sub: "RESUBSCRIBE", uuid: "uuid-re2", tx: resubscribed()}); code != 200 {
			t.Fatalf("redelivery code %d", code)
		}
		if n := len(w.payments(sub.ID)); n != 1 || w.eventCount("subscription.activated") != 1 {
			t.Errorf("%d payments, events %v", n, w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestAppStoreRefundReversedReactivates(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.refundWorld(true)
		note := purchase(map[string]any{"revocationDate": asNow.UnixMilli(), "revocationReason": 0})
		if code := w.post(w.pa, asNote{typ: "REFUND", tx: note, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
			t.Fatalf("code %d", code)
		}
		if got := w.sub(sub.ID); got.Status != "ended" || got.ProviderInfo["end_reason"] != "refunded" {
			t.Fatalf("after REFUND: %s/%s", got.Status, got.ProviderInfo["end_reason"])
		}

		activated := w.eventCount("subscription.activated") // the import's
		w.truth(1, purchase(nil), nil)                      // Apple reversed the refund
		if code := w.post(w.pa, asNote{typ: "REFUND_REVERSED", uuid: "uuid-rr", tx: purchase(nil)}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if got.Status != "active" || got.ProviderInfo["end_reason"] != "" {
			t.Fatalf("after REFUND_REVERSED: %+v", got)
		}
		if w.eventCount("subscription.activated") != activated+1 {
			t.Fatalf("events %v", w.events)
		}
		// The refund record is kept as the history of what Apple did, and the
		// purchase is not booked a second time.
		pays := w.payments(sub.ID)
		if len(pays) != 1 || len(w.refundsOf(pays[0].ID)) != 1 {
			t.Fatalf("payments %+v", pays)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestAppStoreImportAfterResubscribeReturnsActive(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		w.expire(sub)

		w.truth(1, resubscribed(), nil)
		got, created, err := w.subs.Import(ctx, w.importIn(resubscribed(), asToken, "u1"))
		if err != nil || created {
			t.Fatalf("import: created=%v err=%v", created, err)
		}
		if got.ID != sub.ID || got.Status != "active" || !got.CurrentPeriodEnd.Equal(asNow.AddDate(0, 2, 0)) {
			t.Fatalf("import answered %s %s until %v", got.ID, got.Status, got.CurrentPeriodEnd)
		}
		if n := len(w.payments(sub.ID)); n != 1 || w.eventCount("subscription.activated") != 1 {
			t.Fatalf("%d payments, events %v", n, w.events)
		}
		// Importing it once more changes nothing.
		again, _, err := w.subs.Import(ctx, w.importIn(resubscribed(), asToken, "u1"))
		if err != nil || again.Status != "active" || len(w.payments(sub.ID)) != 1 {
			t.Fatalf("second import: %v %+v", err, again)
		}
	})
}

// An ended subscription of any other connector stays ended, whatever the
// provider says afterwards.
func TestEndedStaysTerminalForConnectorsThatAreNotStoreBilled(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		sub := managed(t, e)
		snap := func(status string, end time.Time, pay *connector.PaymentSnapshot) {
			t.Helper()
			err := e.notify("pa_managed", connector.Notification{Kind: connector.NotifySubscription, Payment: pay,
				Subscription: &connector.SubscriptionSnapshot{ProviderSubscriptionID: "sub_Nx5", Status: status,
					CurrentPeriodStart: t0.UnixMilli(), CurrentPeriodEnd: end.UnixMilli()}})
			if err != nil {
				t.Fatalf("%s: %v", status, err)
			}
		}
		snap("active", t0.AddDate(0, 1, 0), nil)
		snap("ended", t0.AddDate(0, 1, 0), nil)
		if got := e.sub(sub.ID); got.Status != "ended" {
			t.Fatalf("ended: %s", got.Status)
		}
		activated := len(e.eventsOf("subscription.activated"))
		snap("active", t0.AddDate(0, 3, 0), &connector.PaymentSnapshot{ProviderPaymentID: "pay_new", Status: connector.PaymentSucceeded, Amount: 49900, Currency: "INR"})
		if got := e.sub(sub.ID); got.Status != "ended" || !got.CurrentPeriodEnd.Equal(t0.AddDate(0, 1, 0)) {
			t.Errorf("revived: %+v", got)
		}
		if n := len(e.renewalPayments(sub.ID)); n != 0 || len(e.eventsOf("subscription.activated")) != activated {
			t.Errorf("%d payments, activated events %d -> %d", n, activated, len(e.eventsOf("subscription.activated")))
		}
	})
}

// A stale "active" fetched around a refund must not reopen the subscription:
// only REFUND_REVERSED may, when the period did not move.
func TestAppStoreStaleActiveTruthDoesNotReopenARefundedSubscription(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.refundWorld(true)
		note := purchase(map[string]any{"revocationDate": asNow.UnixMilli(), "revocationReason": 0})
		if code := w.post(w.pa, asNote{typ: "REFUND", tx: note, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
			t.Fatalf("code %d", code)
		}
		activated := w.eventCount("subscription.activated")

		w.truth(1, purchase(nil), nil) // Apple's API still says active, same expiry
		off := map[string]any{"autoRenewStatus": 0}
		if code := w.post(w.pa, asNote{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_DISABLED", uuid: "uuid-stale", ren: off}); code != 200 {
			t.Fatalf("code %d", code)
		}
		if got := w.sub(sub.ID); got.Status != "ended" || got.ProviderInfo["end_reason"] != "refunded" {
			t.Fatalf("a stale active truth reopened it: %s/%s", got.Status, got.ProviderInfo["end_reason"])
		}
		if w.eventCount("subscription.activated") != activated {
			t.Errorf("events %v", w.events)
		}
	})
}
