package core_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func jsonMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPaymentJSONIncludesSubscriptionAndProviderPaymentID(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		now := time.Now()
		sub := store.Subscription{ID: "sub_7b", OrgID: store.DefaultOrgID, Mode: "test", AppID: e.scope.AppID, Status: "active",
			BillingMode: "merchant_triggered", ProviderAccountID: "pa_1", ProviderRef: "sref_7b", Amount: 5000, Currency: "INR",
			Interval: "month", IntervalCount: 1, AnchorAt: now, CurrentPeriodStart: now, CurrentPeriodEnd: now.AddDate(0, 1, 0),
			Version: 1, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.AddDate(0, 1, 0)}
		var p store.Payment
		var a store.Attempt
		if err := db.Write(ctx, func(tx store.Tx) (err error) {
			if err = store.InsertSubscription(ctx, tx, sub); err != nil {
				return
			}
			p, a, err = e.svc.CreateRenewalPayment(ctx, tx, core.RenewalInput{OrgID: sub.OrgID, AppID: sub.AppID, Mode: sub.Mode,
				SubscriptionID: sub.ID, Description: "renewal", Amount: sub.Amount, Currency: "INR", ProviderAccountID: "pa_1"})
			return
		}); err != nil {
			t.Fatal(err)
		}
		e.apply(a.ID, core.Snapshot{Status: state.AttemptCaptured, Amount: 5000, Currency: "INR", ProviderPaymentID: "txn_2001"})

		// The payment.succeeded event, as the webhook payload is built from it.
		ev := eventJSON(t, e, "payment.succeeded")
		if ev["subscription_id"] != "sub_7b" || ev["provider_payment_id"] != "txn_2001" {
			t.Fatalf("event = %v", ev)
		}
		// The stored payment, as the API serves it.
		got := jsonMap(t, core.ViewPayment(e.get(p.ID)))
		if got["subscription_id"] != "sub_7b" || got["provider_payment_id"] != "txn_2001" {
			t.Fatalf("payment = %v", got)
		}

		// A one-off payment has no subscription.
		one := e.payment(100)
		oa := e.attempt(one.ID)
		e.apply(oa.ID, core.Snapshot{Status: state.AttemptCaptured, Amount: 100, Currency: "INR", ProviderPaymentID: "pp_one"})
		got = jsonMap(t, core.ViewPayment(e.get(one.ID)))
		if _, ok := got["subscription_id"]; ok {
			t.Fatalf("one-off carries subscription_id: %v", got)
		}
		if got["provider_payment_id"] != "pp_one" {
			t.Fatalf("one-off = %v", got)
		}
		// Before any provider payment exists, the field is omitted.
		fresh := jsonMap(t, core.ViewPayment(e.payment(100)))
		if _, ok := fresh["provider_payment_id"]; ok {
			t.Fatalf("fresh = %v", fresh)
		}
	})
}
