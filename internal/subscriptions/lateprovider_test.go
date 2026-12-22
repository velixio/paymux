package subscriptions_test

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
	"github.com/velixio/paymux/pkg/connector"
)

// lateWorld is a hub with one provider-managed subscription whose checkout the
// customer has opened: the provider has a checkout for it (sub_prov_1) that
// stays payable until the hub cancels it there.
type lateWorld struct {
	*env
	id  string
	ref string
}

func newLateWorld(t *testing.T, db *store.DB) *lateWorld {
	t.Helper()
	e := newEnv(t, db, t0)
	e.routeTo("razorpay")
	c := e.mustCreate(func(i *subscriptions.CreateInput) { i.Method = "" })
	w := &lateWorld{env: e, id: c.Subscription.ID, ref: c.Subscription.ProviderRef}
	w.open(c)
	if got := e.sub(w.id).ProviderSubscriptionID; got != "sub_prov_1" {
		t.Fatalf("provider id = %q", got)
	}
	return w
}

func (w *lateWorld) open(c subscriptions.Created) subscriptions.Checkout {
	w.t.Helper()
	u, err := url.Parse(c.CheckoutURL)
	if err != nil {
		w.t.Fatal(err)
	}
	co, err := w.subs.OpenCheckout(ctx, c.Subscription.ID, u.Query().Get("t"))
	if err != nil {
		w.t.Fatal(err)
	}
	return co
}

func (w *lateWorld) cancel(atEnd bool) {
	w.t.Helper()
	if _, err := w.subs.Cancel(ctx, w.scope, w.id, atEnd); err != nil {
		w.t.Fatal(err)
	}
	w.runJobs()
}

// says delivers the provider's report of the subscription (psid), with a
// captured charge when payID is set, and runs what it caused.
func (w *lateWorld) says(status, psid, payID string, chargedAt time.Time) {
	w.t.Helper()
	n := connector.Notification{Kind: connector.NotifySubscription, EventID: "ev",
		Subscription: &connector.SubscriptionSnapshot{ProviderSubscriptionID: psid, ProviderRef: w.ref, Status: status, RawStatus: status}}
	if payID != "" {
		n.Payment = &connector.PaymentSnapshot{ProviderPaymentID: payID, SubscriptionID: psid, Status: connector.PaymentSucceeded,
			Amount: 49900, Currency: "INR", CreatedAt: chargedAt.UnixMilli()}
	}
	if err := w.notify("pa_managed", n); err != nil {
		w.t.Fatal(err)
	}
	w.runJobs()
}

// cancels is what the provider was asked to cancel so far.
func (w *lateWorld) cancels() string {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	return strings.Join(w.r.canceled, ",")
}

// want checks the provider cancels, the number of alerts, and that the
// subscription neither came back nor booked a payment.
func (w *lateWorld) want(step, cancels string, alerts int, status string) {
	w.t.Helper()
	if got := w.cancels(); got != cancels {
		w.t.Errorf("%s: provider cancels %q, want %q", step, got, cancels)
	}
	if got := w.alerts.all(); len(got) != alerts {
		w.t.Errorf("%s: %d alerts, want %d: %+v", step, len(got), alerts, got)
	}
	if got := w.sub(w.id); got.Status != status {
		w.t.Errorf("%s: subscription is %s, want %s", step, got.Status, status)
	}
	var refunds int
	if err := w.db.Read(ctx, func(q store.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM refunds").Scan(&refunds)
	}); err != nil {
		w.t.Fatal(err)
	}
	if refunds != 0 {
		w.t.Errorf("%s: %d refunds made on their own", step, refunds)
	}
}

func eachLate(t *testing.T, fn func(t *testing.T, w *lateWorld)) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) { fn(t, newLateWorld(t, db)) })
}

// The customer pays a checkout after the subscription was canceled. The
// provider makes a live subscription and bills it every period: it is canceled
// there, once, and the operator hears of the charge, once.
func TestChargeAfterCancelIsStoppedAndReported(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.cancel(false)
		w.want("canceled", "sub_prov_1:false", 0, "canceled")

		w.setNow(t0.Add(time.Hour))
		for range 3 { // the event, its redelivery, and another event about the same charge
			w.says("active", "sub_live", "pay_late", t0.Add(time.Hour))
		}
		w.want("paid after the cancel", "sub_prov_1:false,sub_live:false", 1, "canceled")
		if t.Failed() {
			return
		}
		al := w.alerts.all()[0]
		if al.Kind != "subscription.charged_after_end" || al.Severity != "critical" || al.Refs["subscription"] != w.id ||
			al.Refs["provider_payment"] != "pay_late" || al.Refs["app"] != "app_1" || !strings.Contains(al.Message, "49900 INR") ||
			!strings.Contains(al.Message, "refund") {
			t.Errorf("alert = %+v", al)
		}
		if n := len(w.renewalPayments(w.id)); n != 0 {
			t.Errorf("%d payments booked", n)
		}

		// It charges again all the same (the cancel did not hold): a new charge
		// is a new cancel and a new alert.
		w.setNow(t0.AddDate(0, 1, 0))
		for range 2 {
			w.says("active", "sub_live", "pay_late_2", t0.AddDate(0, 1, 0))
		}
		w.says("active", "sub_live", "pay_late", t0.Add(time.Hour)) // the first one, replayed
		w.want("charged again", "sub_prov_1:false,sub_live:false,sub_live:false", 2, "canceled")
	})
}

// A setup that was not finished in 24 hours is canceled at the provider too,
// and a charge that slipped through has bought nothing, whenever it was made.
func TestChargeOfAnExpiredSetup(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.advanceTo(t0.Add(subscriptions.IncompleteTTL))
		w.want("expired", "sub_prov_1:false", 0, "incomplete_expired")
		w.says("active", "sub_live", "pay_late", t0.Add(subscriptions.IncompleteTTL-time.Second))
		w.want("paid just before", "sub_prov_1:false,sub_live:false", 1, "incomplete_expired")
	})
}

// Canceled before it ever started, while the customer was paying: the charge is
// older than the cancel, but it bought nothing.
func TestChargeJustBeforeTheCancelOfASetup(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.setNow(t0.Add(time.Minute))
		w.cancel(false)
		w.says("canceled", "sub_live", "pay_1", t0.Add(50*time.Second))
		if n := len(w.alerts.all()); n != 1 {
			t.Errorf("%d alerts, want 1", n)
		}
	})
}

// A renewal charged while the subscription ran, whose webhook comes after the
// cancel, is nothing unusual.
func TestLateWebhookOfAChargeMadeBeforeTheCancel(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.says("active", "sub_live", "pay_1", t0)
		w.setNow(t0.Add(time.Hour))
		w.cancel(false)
		w.want("canceled", "sub_live:false", 0, "canceled")
		w.says("canceled", "sub_live", "pay_2", t0.Add(time.Hour-time.Second))
		w.says("canceled", "sub_live", "pay_1", t0) // and one already booked, replayed
		w.want("late webhooks", "sub_live:false", 0, "canceled")
		if n := len(w.renewalPayments(w.id)); n != 1 {
			t.Errorf("%d payments", n)
		}
	})
}

// While the cancel is still on its way to the provider, the provider rightly
// says the subscription is live.
func TestLiveReportWhileTheCancelIsPending(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.says("active", "sub_live", "pay_1", t0)
		w.r.cancelErrs = []error{connector.ErrTemporary}
		w.cancel(false) // fails once and waits for its next try
		w.says("active", "sub_live", "", time.Time{})
		w.want("pending", "sub_live:false", 0, "canceled")
		w.advanceTo(t0.Add(time.Minute))
		w.want("retried", "sub_live:false,sub_live:false", 0, "canceled")
	})
}

// A provider that goes on saying "active" without charging is asked to cancel
// once more, not at every event, and nobody is alerted. One that will stop at
// the period end by itself is left alone.
func TestLiveReportWithoutACharge(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.says("active", "sub_live", "pay_1", t0)
		w.cancel(false)
		stops := true
		if err := w.notify("pa_managed", connector.Notification{Kind: connector.NotifySubscription, Subscription: &connector.SubscriptionSnapshot{
			ProviderSubscriptionID: "sub_live", Status: "active", CancelAtPeriodEnd: &stops}}); err != nil {
			t.Fatal(err)
		}
		w.runJobs()
		w.want("stops by itself", "sub_live:false", 0, "canceled")
		for _, status := range []string{"active", "past_due", "active"} {
			w.says(status, "sub_live", "", time.Time{})
		}
		w.want("still live", "sub_live:false,sub_live:false", 0, "canceled")
	})
}

// Cancel at period end keeps the subscription running until the provider ends it.
func TestCancelAtPeriodEndIsNotALateCharge(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.says("active", "sub_live", "pay_1", t0)
		w.cancel(true)
		w.says("active", "sub_live", "pay_2", t0.Add(time.Minute)) // a charge under way
		w.want("until the period ends", "sub_live:true", 0, "active")
		if n := len(w.renewalPayments(w.id)); n != 2 {
			t.Errorf("%d payments, want both booked", n)
		}
		w.setNow(t0.AddDate(0, 1, 0))
		w.says("canceled", "sub_live", "", time.Time{})
		if got := w.sub(w.id); got.Status != "canceled" || len(w.alerts.all()) != 0 {
			t.Errorf("status %s, alerts %+v", got.Status, w.alerts.all())
		}
	})
}

// A subscription canceled while the provider was still making its checkout: the
// checkout is closed there and the customer is not sent to it.
func TestCancelWhileTheCheckoutIsBeingMade(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		e.routeTo("razorpay")
		c := e.mustCreate(func(i *subscriptions.CreateInput) { i.Method = "" })
		w := &lateWorld{env: e, id: c.Subscription.ID, ref: c.Subscription.ProviderRef}
		e.r.onSubCreate = func() {
			if _, err := e.subs.Cancel(context.Background(), e.scope, w.id, false); err != nil {
				t.Error(err)
			}
		}
		if co := w.open(c); co.Kind != subscriptions.CheckoutClosed {
			t.Errorf("checkout is %q, want closed", co.Kind)
		}
		e.runJobs()
		w.want("canceled meanwhile", "sub_prov_1:false", 0, "canceled")
	})
}

// The store runs an App Store subscription and may bring it back: the hub never
// cancels it there or reports its charges.
func TestAppStoreSubscriptionIsNeverStoppedByTheHub(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.refundWorld(true)
		note := purchase(map[string]any{"revocationDate": asNow.UnixMilli(), "revocationReason": 0})
		if code := w.post(w.pa, asNote{typ: "REFUND", tx: note, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
			t.Fatalf("code %d", code)
		}
		w.truth(1, purchase(nil), nil) // Apple still says active
		for _, uuid := range []string{"uuid-l1", "uuid-l2"} {
			if code := w.post(w.pa, asNote{typ: "DID_RENEW", uuid: uuid, tx: purchase(nil)}); code != 200 {
				t.Fatalf("code %d", code)
			}
		}
		if got := w.sub(sub.ID); got.Status != "ended" {
			t.Fatalf("status %s", got.Status)
		}
		if n := w.count("SELECT COUNT(*) FROM audit_log WHERE action IN ('subscription.late_cancel', 'subscription.late_charge')"); n != 0 {
			t.Errorf("%d late entries for a store subscription", n)
		}
	})
}

// Both decisions are in the audit log, under the subscription.
func TestLateChargeIsAudited(t *testing.T) {
	eachLate(t, func(t *testing.T, w *lateWorld) {
		w.cancel(false)
		w.setNow(t0.Add(time.Hour))
		w.says("active", "sub_live", "pay_late", t0.Add(time.Hour))
		var got []string
		if err := w.db.Read(ctx, func(q store.Querier) error {
			rows, err := store.PageAudit(ctx, q, store.AuditPage{OrgID: store.DefaultOrgID, Target: w.id}, 10)
			for _, r := range rows {
				got = append(got, r.Action)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"subscription.late_cancel", "subscription.late_charge"} {
			if !slices.Contains(got, want) {
				t.Errorf("audit %v lacks %s", got, want)
			}
		}
	})
}
