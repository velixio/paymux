package paddle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// routes is a minimal Paddle API: one handler per "METHOD /path", recording
// each request body.
type routes struct {
	mu     sync.Mutex
	h      map[string]func(q map[string][]string, body map[string]any) (int, any)
	bodies map[string]map[string]any
	calls  []string
}

func newRoutes() *routes {
	return &routes{h: map[string]func(map[string][]string, map[string]any) (int, any){}, bodies: map[string]map[string]any{}}
}

func (rt *routes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	key := r.Method + " " + r.URL.Path
	rt.mu.Lock()
	rt.calls = append(rt.calls, key+"?"+r.URL.RawQuery)
	rt.bodies[key] = body
	h := rt.h[key]
	rt.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		write(w, 403, errBody("forbidden", "bad key"))
		return
	}
	if h == nil {
		write(w, 404, errBody("not_found", "Entity not found"))
		return
	}
	code, v := h(r.URL.Query(), body)
	write(w, code, v)
}

func connWith(t *testing.T, h http.Handler) *paddle {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c.(*paddle)
}

func dataOf(v any) map[string]any {
	return map[string]any{"data": v, "meta": map[string]any{"request_id": "r1"}}
}

const testSub = "sub_01hv8wptq8987qeep44cyrewp9"

func subEntity(status string) map[string]any {
	return map[string]any{
		"id": testSub, "status": status, "currency_code": "USD", "custom_data": map[string]any{"ref": "sub_ref_01", "sub": "subs_01"},
		"current_billing_period": map[string]any{"starts_at": "2026-10-17T12:00:00Z", "ends_at": "2026-11-17T12:00:00Z"},
		"items": []any{map[string]any{"quantity": 2, "price": map[string]any{
			"id": "pri_1", "product_id": "pro_1", "name": "Pro", "description": "Paymux subscription sub_ref_01",
			"billing_cycle": map[string]any{"interval": "month", "frequency": 1},
			"unit_price":    map[string]any{"amount": "999", "currency_code": "USD"},
		}}},
	}
}

// checkOneOnly checks that the buyer cannot change the quantity of a price sent to
// Paddle: without a range it allows 1 to 100.
func checkOneOnly(t *testing.T, price map[string]any) {
	t.Helper()
	q, _ := price["quantity"].(map[string]any)
	if q["minimum"] != float64(1) || q["maximum"] != float64(1) {
		t.Errorf("price.quantity = %v, want minimum and maximum 1", price["quantity"])
	}
}

func TestCreateSubscriptionCheckout(t *testing.T) {
	rt := newRoutes()
	rt.h["POST /transactions"] = func(_ map[string][]string, _ map[string]any) (int, any) {
		return 201, dataOf(map[string]any{"id": testTxn, "checkout": map[string]any{"url": "https://pay.example.com/checkout?_ptxn=" + testTxn}})
	}
	c := connWith(t, rt)
	ctx := context.Background()
	res, err := c.CreateSubscriptionCheckout(ctx, connector.SubscriptionRequest{SubscriptionID: "subs_01", ProviderRef: "sub_ref_01",
		Amount: 999, Currency: "USD", Interval: "month", IntervalCount: 3, Description: "Pro plan",
		StartAt: time.Unix(nowUnix, 0).Add(36 * time.Hour).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProviderOrderID != testTxn || res.NextAction.Kind != connector.ActionRedirect || res.NextAction.URL != "https://pay.example.com/checkout?_ptxn="+testTxn {
		t.Errorf("result = %+v", res)
	}
	in := rt.bodies["POST /transactions"]
	price := in["items"].([]any)[0].(map[string]any)["price"].(map[string]any)
	checkOneOnly(t, price)
	cycle := price["billing_cycle"].(map[string]any)
	if cycle["interval"] != "month" || cycle["frequency"] != float64(3) {
		t.Errorf("billing_cycle = %v", cycle)
	}
	if trial := price["trial_period"].(map[string]any); trial["interval"] != "day" || trial["frequency"] != float64(2) {
		t.Errorf("trial_period = %v", trial)
	}
	if up := price["unit_price"].(map[string]any); up["amount"] != "999" || up["currency_code"] != "USD" || price["tax_mode"] != "internal" {
		t.Errorf("price = %v", price)
	}
	if cd := in["custom_data"].(map[string]any); cd["ref"] != "sub_ref_01" || cd["sub"] != "subs_01" {
		t.Errorf("custom_data = %v", cd)
	}
	if co := in["checkout"].(map[string]any); co["url"] != "https://pay.example.com/checkout" || in["collection_mode"] != "automatic" {
		t.Errorf("checkout = %v", in)
	}

	t.Run("no trial without a future start", func(t *testing.T) {
		if _, err := c.CreateSubscriptionCheckout(ctx, connector.SubscriptionRequest{ProviderRef: "r", Amount: 500, Currency: "USD", Interval: "year", IntervalCount: 1}); err != nil {
			t.Fatal(err)
		}
		price := rt.bodies["POST /transactions"]["items"].([]any)[0].(map[string]any)["price"].(map[string]any)
		if _, ok := price["trial_period"]; ok {
			t.Errorf("trial set: %v", price)
		}
	})
	t.Run("refused requests", func(t *testing.T) {
		for name, req := range map[string]connector.SubscriptionRequest{
			"no ref":       {Amount: 500, Currency: "USD", Interval: "month", IntervalCount: 1},
			"zero amount":  {ProviderRef: "r", Currency: "USD", Interval: "month", IntervalCount: 1},
			"bad interval": {ProviderRef: "r", Amount: 500, Currency: "USD", Interval: "fortnight", IntervalCount: 1},
			"no count":     {ProviderRef: "r", Amount: 500, Currency: "USD", Interval: "month"},
		} {
			if _, err := c.CreateSubscriptionCheckout(ctx, req); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	})
}

func TestFetchSubscription(t *testing.T) {
	rt := newRoutes()
	status := "active"
	rt.h["GET /subscriptions/"+testSub] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity(status)) }
	c := connWith(t, rt)
	ctx := context.Background()
	if _, err := c.FetchSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: testTxn}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("before purchase: %v", err)
	}
	s, err := c.FetchSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: testSub})
	if err != nil {
		t.Fatal(err)
	}
	if s.ProviderSubscriptionID != testSub || s.ProviderRef != "sub_ref_01" || s.Status != "active" || s.Amount != 1998 || s.Currency != "USD" ||
		s.CurrentPeriodStart != time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC).UnixMilli() || s.CurrentPeriodEnd != time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC).UnixMilli() {
		t.Errorf("snapshot = %+v", s)
	}
	for raw, want := range map[string]string{"trialing": "active", "paused": "active", "past_due": "past_due", "canceled": "canceled", "new_thing": "active"} {
		status = raw
		s, err := c.FetchSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: testSub})
		if err != nil || s.Status != want || s.RawStatus != raw {
			t.Errorf("%s: %+v %v", raw, s, err)
		}
	}
}

func TestCancelSubscription(t *testing.T) {
	rt := newRoutes()
	rt.h["POST /subscriptions/"+testSub+"/cancel"] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity("canceled")) }
	c := connWith(t, rt)
	ctx := context.Background()
	for atEnd, want := range map[bool]string{true: "next_billing_period", false: "immediately"} {
		if err := c.CancelSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: testSub}, atEnd); err != nil {
			t.Fatal(err)
		}
		if got := rt.bodies["POST /subscriptions/"+testSub+"/cancel"]["effective_from"]; got != want {
			t.Errorf("atPeriodEnd=%v: effective_from = %v", atEnd, got)
		}
	}
}

// Until the customer pays, the subscription's only id is its checkout
// transaction: canceling must close that, or the customer can still pay it and
// Paddle bills them every period.
func TestCancelSubscriptionBeforeItExists(t *testing.T) {
	ctx := context.Background()
	ref := connector.SubscriptionRef{ProviderSubscriptionID: testTxn}
	api := func(status string) *txnAPI {
		a := newTxnAPI(status)
		a.txn["custom_data"] = map[string]any{"ref": "sub_ref_01", "sub": "subs_01"}
		a.h[cancelSub] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity("canceled")) }
		return a
	}

	t.Run("an unpaid checkout is canceled, once", func(t *testing.T) {
		for _, atEnd := range []bool{false, true} {
			a := api("ready")
			c := connWith(t, a)
			for range 2 {
				if err := c.CancelSubscription(ctx, ref, atEnd); err != nil {
					t.Fatal(err)
				}
			}
			if a.txn["status"] != "canceled" || a.count(patchTxn) != 1 || a.count(cancelSub) != 0 {
				t.Errorf("status %v, calls %v", a.txn["status"], a.calls)
			}
		}
	})
	t.Run("a paid checkout: its subscription is canceled", func(t *testing.T) {
		for atEnd, want := range map[bool]string{true: "next_billing_period", false: "immediately"} {
			a := api("completed")
			a.txn["subscription_id"] = testSub
			if err := connWith(t, a).CancelSubscription(ctx, ref, atEnd); err != nil {
				t.Fatal(err)
			}
			if a.bodies[cancelSub]["effective_from"] != want || a.count(patchTxn) != 0 {
				t.Errorf("atPeriodEnd=%v: body %v, calls %v", atEnd, a.bodies[cancelSub], a.calls)
			}
		}
	})
	t.Run("paid, but Paddle has not made the subscription yet", func(t *testing.T) {
		a := api("ready")
		a.beforePatch = func() { a.txn["status"] = "paid" } // the customer pays as we cancel
		c := connWith(t, a)
		for range 2 {
			if err := c.CancelSubscription(ctx, ref, false); !errors.Is(err, connector.ErrTemporary) {
				t.Fatalf("err = %v, want a temporary error so the job tries again", err)
			}
		}
		a.txn["status"], a.txn["subscription_id"] = "completed", testSub
		if err := c.CancelSubscription(ctx, ref, false); err != nil || a.count(cancelSub) != 1 {
			t.Errorf("the retry: %v, calls %v", err, a.calls)
		}
	})
	t.Run("a refusal of an open checkout is reported", func(t *testing.T) {
		a := api("ready")
		a.patchFails = 400
		if err := connWith(t, a).CancelSubscription(ctx, ref, false); !errors.Is(err, connector.ErrRejected) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a transaction Paddle does not know", func(t *testing.T) {
		if err := connWith(t, newRoutes()).CancelSubscription(ctx, ref, false); !errors.Is(err, connector.ErrNotFound) {
			t.Errorf("err = %v", err)
		}
		if err := connWith(t, newRoutes()).CancelSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: "x"}, false); !errors.Is(err, connector.ErrNotFound) {
			t.Errorf("a foreign id: %v", err)
		}
	})
}

// Paddle refuses to cancel a canceled subscription. That is what was asked for;
// any other refusal is an error.
func TestCancelSubscriptionAgain(t *testing.T) {
	status := "canceled"
	rt := newRoutes()
	rt.h[cancelSub] = func(map[string][]string, map[string]any) (int, any) {
		return 400, errBody("subscription_is_canceled_action_invalid", "the subscription is canceled")
	}
	rt.h[getSub] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity(status)) }
	c := connWith(t, rt)
	ref := connector.SubscriptionRef{ProviderSubscriptionID: testSub}
	if err := c.CancelSubscription(context.Background(), ref, false); err != nil {
		t.Errorf("already canceled: %v", err)
	}
	status = "active"
	if err := c.CancelSubscription(context.Background(), ref, false); !errors.Is(err, connector.ErrRejected) {
		t.Errorf("a live subscription: %v", err)
	}
}

func TestUpdateSubscriptionAmount(t *testing.T) {
	rt := newRoutes()
	rt.h["GET /subscriptions/"+testSub] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity("active")) }
	rt.h["PATCH /subscriptions/"+testSub] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(subEntity("active")) }
	c := connWith(t, rt)
	if err := c.UpdateSubscriptionAmount(context.Background(), connector.SubscriptionRef{ProviderSubscriptionID: testSub}, 1499); err != nil {
		t.Fatal(err)
	}
	in := rt.bodies["PATCH /subscriptions/"+testSub]
	if in["proration_billing_mode"] != "do_not_bill" {
		t.Errorf("proration = %v", in["proration_billing_mode"])
	}
	item := in["items"].([]any)[0].(map[string]any)
	price := item["price"].(map[string]any)
	checkOneOnly(t, price)
	cycle := price["billing_cycle"].(map[string]any)
	if item["quantity"] != float64(1) || price["product_id"] != "pro_1" || price["unit_price"].(map[string]any)["amount"] != "1499" ||
		cycle["interval"] != "month" || cycle["frequency"] != float64(1) || price["tax_mode"] != "internal" {
		t.Errorf("items = %v", in["items"])
	}
	if err := c.UpdateSubscriptionAmount(context.Background(), connector.SubscriptionRef{ProviderSubscriptionID: testSub}, 0); err == nil {
		t.Error("accepted a zero amount")
	}
}

func TestSubscriptionWebhooks(t *testing.T) {
	c := newConn(t, newFake(""))
	parse := func(et, data string) []connector.Notification {
		t.Helper()
		body := `{"event_id":"evt_1","event_type":"` + et + `","occurred_at":"2026-10-17T11:59:30Z","data":` + data + `}`
		ns, err := c.ParseWebhook(context.Background(), connector.WebhookRequest{Body: []byte(body)})
		if err != nil {
			t.Fatalf("%s: %v", et, err)
		}
		if err := connectortest.CheckNotifications(ns); err != nil {
			t.Fatalf("%s: %v", et, err)
		}
		return ns
	}
	first := `{"id":"txn_1","status":"paid","currency_code":"USD","custom_data":{"ref":"sub_ref_01","sub":"subs_01"},"details":{"totals":{"grand_total":"999"}}}`
	if ns := parse("transaction.paid", first); len(ns) != 0 {
		t.Errorf("paid before the subscription exists: %+v", ns)
	}
	completed := `{"id":"txn_1","status":"completed","subscription_id":"` + testSub + `","currency_code":"USD","custom_data":{"ref":"sub_ref_01","sub":"subs_01"},"details":{"totals":{"grand_total":"999"}}}`
	ns := parse("transaction.completed", completed)
	if len(ns) != 1 || ns[0].Kind != connector.NotifySubscription || ns[0].Subscription.ProviderSubscriptionID != testSub ||
		ns[0].Subscription.ProviderRef != "sub_ref_01" || ns[0].Subscription.Status != "active" || ns[0].Payment.Status != connector.PaymentSucceeded {
		t.Fatalf("first payment: %+v", ns)
	}
	pastDue := `{"id":"txn_2","status":"past_due","subscription_id":"` + testSub + `","currency_code":"USD","details":{"totals":{"grand_total":"999"}}}`
	if ns := parse("transaction.past_due", pastDue); len(ns) != 1 || ns[0].Subscription.Status != "past_due" || ns[0].Payment.Status != connector.PaymentFailed {
		t.Errorf("failed renewal: %+v", ns)
	}
	b, _ := json.Marshal(subEntity("canceled"))
	if ns := parse("subscription.canceled", string(b)); len(ns) != 1 || ns[0].Subscription.Status != "canceled" || ns[0].Subscription.ProviderRef != "sub_ref_01" {
		t.Errorf("canceled: %+v", ns)
	}
	if _, err := c.ParseWebhook(context.Background(), connector.WebhookRequest{Body: []byte(`{"event_id":"e","event_type":"subscription.updated","data":{"status":"active"}}`)}); err == nil {
		t.Error("accepted a subscription without an id")
	}
}
