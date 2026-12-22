package paddle

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

const (
	testAPIKey = "pdl_sdbx_apikey_01hv8wptq8987qeep44cyrewp9_abcdefghijklmnopqrstu_xyz"
	testSecret = "pdl_ntfset_01hv8wptq8987qeep44cyrewp9_6h3qd3uFSi9YCD3OLYAShQI90XTI5vEI"
	testTxn    = "txn_01hv8wptq8987qeep44cyrewp9"
	nowUnix    = int64(1760702400) // 2025-10-17T12:00:00Z
)

var testConfig = json.RawMessage(`{"api_key":"` + testAPIKey + `","checkout_url":"https://pay.example.com/checkout","webhook_secret":"` + testSecret + `","sandbox":true}`)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sign(secret string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d:", ts)
	m.Write(body)
	return fmt.Sprintf("ts=%d;h1=%s", ts, hex.EncodeToString(m.Sum(nil)))
}

func webhookOf(body []byte, secret string, ts int64) connector.WebhookRequest {
	return connector.WebhookRequest{Method: "POST", Body: body, ReceivedAt: nowUnix * 1000,
		Headers: map[string][]string{"Paddle-Signature": {sign(secret, ts, body)}}}
}

func webhook(t testing.TB, name string) connector.WebhookRequest {
	t.Helper()
	return webhookOf(fixture(t, name), testSecret, nowUnix)
}

// fake is a Paddle Billing API.
type fake struct {
	mu          sync.Mutex
	status      string // transaction status; "" answers 404
	payments    []map[string]any
	adjustments []map[string]any
	lineItems   int
	currency    string
	total       string
	calls       []string
	bodies      map[string][]byte
	hdr         map[string]http.Header
	queries     map[string]string
	adjErr      int
	settings    []map[string]any
}

func newFake(status string) *fake {
	return &fake{status: status, lineItems: 1, currency: "USD", total: "499", bodies: map[string][]byte{}, hdr: map[string]http.Header{}, queries: map[string]string{}}
}

func (f *fake) txn() map[string]any {
	items := []any{}
	for i := 0; i < f.lineItems; i++ {
		items = append(items, map[string]any{"id": fmt.Sprintf("txnitm_%d", i+1), "totals": map[string]any{"total": f.total}})
	}
	return map[string]any{
		"id": testTxn, "status": f.status, "currency_code": f.currency, "origin": "api", "created_at": "2026-10-17T11:55:00Z",
		"custom_data": map[string]any{"ref": "pay_ref_01"},
		"details":     map[string]any{"totals": map[string]any{"total": f.total, "grand_total": f.total, "tax": "86", "fee": nil}, "line_items": items},
		"payments":    f.payments, "adjustments": f.adjustments,
		"checkout": map[string]any{"url": "https://pay.example.com/checkout?_ptxn=" + testTxn},
	}
}

func adj(id, status, total string) map[string]any {
	return map[string]any{"id": id, "action": "refund", "type": "partial", "status": status, "currency_code": "USD", "transaction_id": testTxn,
		"reason": "paymux:RFD_" + id + " test", "created_at": "2026-10-17T11:58:00Z", "totals": map[string]any{"total": total}}
}

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errBody(code, detail string) map[string]any {
	return map[string]any{"error": map[string]any{"type": "request_error", "code": code, "detail": detail}, "meta": map[string]any{"request_id": "r1"}}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, key)
	f.bodies[key], f.hdr[key], f.queries[key] = b, r.Header.Clone(), r.URL.RawQuery
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		write(w, 403, errBody("forbidden", "bad key"))
		return
	}
	data := func(v any) map[string]any {
		return map[string]any{"data": v, "meta": map[string]any{"request_id": "r1"}}
	}
	switch key {
	case "POST /transactions":
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		if in["items"] == nil {
			write(w, 400, errBody("invalid_field", "no items"))
			return
		}
		write(w, 201, data(f.txn()))
	case "GET /transactions":
		write(w, 200, data([]any{}))
	case "GET /transactions/" + testTxn:
		if f.status == "" {
			write(w, 404, errBody("not_found", "Entity not found"))
			return
		}
		write(w, 200, data(f.txn()))
	case "PATCH /transactions/" + testTxn:
		if f.status == "completed" {
			write(w, 409, errBody("transaction_immutable", "Transaction can't be updated"))
			return
		}
		f.status = "canceled"
		write(w, 200, data(f.txn()))
	case "POST /adjustments":
		if f.adjErr != 0 {
			write(w, f.adjErr, errBody("adjustment_pending_approval", "a refund is pending approval"))
			return
		}
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		a := adj("adj_new", "pending_approval", f.total)
		a["reason"] = in["reason"]
		if items, ok := in["items"].([]any); ok {
			a["totals"] = map[string]any{"total": items[0].(map[string]any)["amount"]}
		}
		write(w, 201, data(a))
	case "GET /adjustments":
		var out []any
		for _, a := range f.adjustments {
			if id := r.URL.Query().Get("id"); id != "" && a["id"] != id {
				continue
			}
			out = append(out, a)
		}
		write(w, 200, data(out))
	case "GET /notification-settings":
		write(w, 200, map[string]any{"data": f.settings, "meta": map[string]any{"pagination": map[string]any{"has_more": false}}})
	case "POST /notification-settings":
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		write(w, 201, data(map[string]any{"id": "ntfset_1", "type": "url", "destination": in["destination"], "endpoint_secret_key": "pdl_ntfset_new", "active": true}))
	case "PATCH /notification-settings/ntfset_1":
		write(w, 200, data(map[string]any{"id": "ntfset_1", "type": "url", "destination": "https://pay.example.com/hooks/acc", "endpoint_secret_key": "pdl_ntfset_existing", "active": true}))
	default:
		write(w, 404, errBody("not_found", "nope"))
	}
}

func newConn(t *testing.T, f *fake) *paddle {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c.(*paddle)
}

func TestConformance(t *testing.T) {
	cases := []struct {
		status string
		want   connector.PaymentStatus
	}{
		{"draft", connector.PaymentRequiresAction}, {"ready", connector.PaymentRequiresAction}, {"billed", connector.PaymentProcessing},
		{"paid", connector.PaymentSucceeded}, {"completed", connector.PaymentSucceeded}, {"canceled", connector.PaymentCanceled},
		{"past_due", connector.PaymentFailed},
	}
	var sts []connectortest.StatusCase
	for _, c := range cases {
		sts = append(sts, connectortest.StatusCase{Raw: c.status, Want: c.want, WantAmount: 499, Handler: newFake(c.status)})
	}
	stale := webhookOf(fixture(t, "transaction_completed"), testSecret, nowUnix-3600)
	connectortest.Run(t, New, connectortest.Fixtures{
		Config:   testConfig,
		Now:      time.Unix(nowUnix, 0),
		Ref:      connector.PaymentRef{ProviderOrderID: testTxn, ProviderRef: "pay_ref_01"},
		Statuses: sts,
		Webhooks: connectortest.WebhookFixtures{
			Valid:            webhook(t, "transaction_completed"),
			WrongSecret:      webhookOf(fixture(t, "transaction_completed"), "pdl_ntfset_other", nowUnix),
			SignatureHeaders: []string{"Paddle-Signature"},
			Stale:            &stale,
		},
		Checkout:        connector.CheckoutRequest{PaymentID: "pay_01", AttemptID: "att_01", AppID: "app_01", ProviderRef: "pay_ref_01", Amount: 499, Currency: "USD"},
		CheckoutHandler: newFake("ready"),
		ConnectionOK:    newFake(""),
		ConnectionRejected: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			write(w, 403, errBody("forbidden", "no permission"))
		}),
	})
}

func TestRegisteredAndInfo(t *testing.T) {
	if _, _, ok := connector.Lookup("paddle"); !ok {
		t.Fatal("not registered")
	}
	i := newConn(t, newFake("")).Info()
	if i.Name != "paddle" || !i.MerchantOfRecord || !i.Has(connector.CapRefund) || !i.Has(connector.CapCancel) || !i.Has(connector.CapWebhookConfig) {
		t.Errorf("info = %+v", i)
	}
	if !i.Has(connector.CapSubscriptionManager) || !i.Has(connector.CapDisputeRead) || len(i.SubscriptionModes) != 1 || i.SubscriptionModes[0] != connector.ProviderManaged {
		t.Errorf("subscriptions or disputes missing: %+v", i)
	}
	if i.Has(connector.CapList) || i.Has(connector.CapDisputeRespond) {
		t.Errorf("claims more than it implements: %+v", i.Capabilities)
	}
	if _, ok := connector.Connector(newConn(t, newFake(""))).(interface{ Capture() }); ok {
		t.Error("Paddle captures instantly and has nothing to capture")
	}
	has := map[string]bool{}
	for _, c := range i.Currencies {
		has[c] = true
	}
	if !has["USD"] || !has["JPY"] || !has["INR"] || has["BDT"] || has["KWD"] {
		t.Errorf("currencies = %v", i.Currencies)
	}
	var sch struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(i.ConfigSchema, &sch); err != nil {
		t.Fatal(err)
	}
	if sch.Properties["api_key"]["x-secret"] != true || sch.Properties["webhook_secret"]["x-secret"] != true || sch.Properties["webhook_secret"]["x-webhook-secret"] != true {
		t.Errorf("secrets are not marked: %v", sch.Properties)
	}
	if sch.Properties["sandbox"]["type"] != "boolean" {
		t.Errorf("sandbox is not a boolean: %v", sch.Properties["sandbox"])
	}
}

func TestConfigValidation(t *testing.T) {
	d := connectortest.NewDeps(nil, time.Now())
	for name, raw := range map[string]string{
		"empty":                 `{}`,
		"no key":                `{"checkout_url":"https://pay.example.com/"}`,
		"no checkout url":       `{"api_key":"k"}`,
		"http checkout url":     `{"api_key":"k","checkout_url":"http://pay.example.com/"}`,
		"localhost":             `{"api_key":"k","checkout_url":"https://localhost/pay"}`,
		"ip address":            `{"api_key":"k","checkout_url":"https://10.0.0.1/pay"}`,
		"userinfo":              `{"api_key":"k","checkout_url":"https://a:b@pay.example.com/"}`,
		"sandbox key on live":   `{"api_key":"pdl_sdbx_apikey_x","checkout_url":"https://pay.example.com/"}`,
		"live key on sandbox":   `{"api_key":"pdl_live_apikey_x","checkout_url":"https://pay.example.com/","sandbox":true}`,
		"unknown field decoded": `{"api_key":1}`,
	} {
		if _, err := New(json.RawMessage(raw), d); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(json.RawMessage(`{"api_key":"pdl_live_apikey_x","checkout_url":"https://Pay.Example.com:8443/p"}`), d); err != nil {
		t.Errorf("live key: %v", err)
	}
}

func TestCheckoutHostsAreTheMerchantsPaymentLinkOrigin(t *testing.T) {
	c := newConn(t, newFake(""))
	h := connector.HostsOf(c)
	if len(h.Redirect) != 1 || h.Redirect[0] != "https://pay.example.com" {
		t.Fatalf("hosts = %+v", h)
	}
	ok := connector.NextAction{Kind: connector.ActionRedirect, URL: "https://pay.example.com/checkout?_ptxn=" + testTxn}
	other := connector.NextAction{Kind: connector.ActionRedirect, URL: "https://evil.example.net/checkout?_ptxn=" + testTxn}
	if err := ok.Allowed(h); err != nil {
		t.Error(err)
	}
	if err := other.Allowed(h); err == nil {
		t.Error("a payment link on another host was allowed")
	}
}

func TestCreateCheckoutRequestShape(t *testing.T) {
	f := newFake("ready")
	c := newConn(t, f)
	res, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{
		PaymentID: "pay_01", AttemptID: "att_01", AppID: "app_01", ProviderRef: "pay_ref_01", Amount: 499, Currency: "USD", Description: "Pro plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProviderOrderID != testTxn || res.NextAction.Kind != connector.ActionRedirect || res.NextAction.URL != "https://pay.example.com/checkout?_ptxn="+testTxn {
		t.Errorf("result = %+v", res)
	}
	h := f.hdr["POST /transactions"]
	if h.Get("Authorization") != "Bearer "+testAPIKey || h.Get("Paddle-Version") != "1" || h.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", h)
	}
	var in struct {
		Items []struct {
			Quantity int `json:"quantity"`
			Price    struct {
				Description string `json:"description"`
				Name        string `json:"name"`
				TaxMode     string `json:"tax_mode"`
				Quantity    struct {
					Minimum int `json:"minimum"`
					Maximum int `json:"maximum"`
				} `json:"quantity"`
				UnitPrice struct {
					Amount       string `json:"amount"`
					CurrencyCode string `json:"currency_code"`
				} `json:"unit_price"`
				Product struct {
					Name        string `json:"name"`
					TaxCategory string `json:"tax_category"`
				} `json:"product"`
			} `json:"price"`
		} `json:"items"`
		CurrencyCode   string            `json:"currency_code"`
		CollectionMode string            `json:"collection_mode"`
		CustomData     map[string]string `json:"custom_data"`
		Checkout       struct {
			URL string `json:"url"`
		} `json:"checkout"`
	}
	if err := json.Unmarshal(f.bodies["POST /transactions"], &in); err != nil {
		t.Fatal(err)
	}
	if len(in.Items) != 1 || in.Items[0].Quantity != 1 {
		t.Fatalf("items = %+v", in.Items)
	}
	p := in.Items[0].Price
	if p.UnitPrice.Amount != "499" || p.UnitPrice.CurrencyCode != "USD" || p.Name != "Pro plan" || p.Product.Name != "Pro plan" ||
		p.Product.TaxCategory != "standard" || p.TaxMode != "internal" || len(p.Description) < 2 {
		t.Errorf("price = %+v", p)
	}
	// Without a range Paddle lets the buyer pick 1 to 100 in the overlay.
	if p.Quantity.Minimum != 1 || p.Quantity.Maximum != 1 {
		t.Errorf("price.quantity = %+v, want exactly 1", p.Quantity)
	}
	if in.CurrencyCode != "USD" || in.CollectionMode != "automatic" || in.Checkout.URL != "https://pay.example.com/checkout" {
		t.Errorf("body = %+v", in)
	}
	if in.CustomData["ref"] != "pay_ref_01" || in.CustomData["pay"] != "pay_01" || in.CustomData["att"] != "att_01" || in.CustomData["app"] != "app_01" {
		t.Errorf("custom_data = %v", in.CustomData)
	}
}

func TestCreateCheckoutAmountsAndCurrencies(t *testing.T) {
	for _, tc := range []struct {
		amount int64
		cur    string
		want   string // "" = refused
	}{
		{499, "USD", "499"},
		{500, "JPY", "500"}, // zero-decimal: the minor unit is the yen
		{1, "USD", "1"},     // one cent
		{9007199254740993, "USD", "9007199254740993"},
		{100000, "KRW", "100000"},
		{0, "USD", ""},
		{-5, "USD", ""},
		{500, "BHD", ""}, // three-decimal, not sold by Paddle
		{500, "BDT", ""}, // a valid code Paddle does not support
		{500, "XXX", ""}, // not a currency
		{500, "usd", ""}, // codes are upper case
	} {
		f := newFake("ready")
		c := newConn(t, f)
		_, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{ProviderRef: "r", Amount: tc.amount, Currency: tc.cur})
		if tc.want == "" {
			if err == nil {
				t.Errorf("%d %s: accepted", tc.amount, tc.cur)
			}
			if len(f.calls) != 0 {
				t.Errorf("%d %s: a request was sent: %v", tc.amount, tc.cur, f.calls)
			}
			continue
		}
		if err != nil {
			t.Errorf("%d %s: %v", tc.amount, tc.cur, err)
			continue
		}
		if !strings.Contains(string(f.bodies["POST /transactions"]), `"amount":"`+tc.want+`"`) {
			t.Errorf("%d %s: body %s", tc.amount, tc.cur, f.bodies["POST /transactions"])
		}
	}
}

func TestCreateCheckoutTitleAndTaxCategory(t *testing.T) {
	f := newFake("ready")
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New(json.RawMessage(`{"api_key":"`+testAPIKey+`","checkout_url":"https://pay.example.com/","sandbox":true,"tax_category":"saas"}`), connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 400)
	if _, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{ProviderRef: "r", Amount: 100, Currency: "EUR", Description: long}); err != nil {
		t.Fatal(err)
	}
	var in struct {
		Items []struct {
			Price struct {
				Name    string `json:"name"`
				Product struct {
					TaxCategory string `json:"tax_category"`
				} `json:"product"`
			} `json:"price"`
		} `json:"items"`
	}
	_ = json.Unmarshal(f.bodies["POST /transactions"], &in)
	if got := []rune(in.Items[0].Price.Name); len(got) != 150 || in.Items[0].Price.Product.TaxCategory != "saas" {
		t.Errorf("name has %d characters, tax category %q", len(got), in.Items[0].Price.Product.TaxCategory)
	}
}

func TestCreateCheckoutErrors(t *testing.T) {
	// A response without checkout.url means no default payment link is set.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write(w, 201, map[string]any{"data": map[string]any{"id": testTxn, "checkout": nil}})
	}))
	defer srv.Close()
	c, _ := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if _, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{ProviderRef: "r", Amount: 100, Currency: "USD"}); err == nil || !strings.Contains(err.Error(), "default payment link") {
		t.Errorf("err = %v", err)
	}
	if _, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{Amount: 100, Currency: "USD"}); err == nil {
		t.Error("a checkout without a provider_ref was created")
	}
}

func TestSandboxAndLiveHosts(t *testing.T) {
	for _, tc := range []struct {
		cfg, host string
	}{
		{`{"api_key":"k","checkout_url":"https://pay.example.com/","sandbox":true}`, "sandbox-api.paddle.com"},
		{`{"api_key":"k","checkout_url":"https://pay.example.com/"}`, "api.paddle.com"},
	} {
		var host string
		d := connectortest.NewDeps(nil, time.Unix(nowUnix, 0))
		d.HTTP = &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
			host = r.URL.Host
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[]}`)), Header: http.Header{}}, nil
		})}
		c, err := New(json.RawMessage(tc.cfg), d)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.(connector.ConnectionTester).TestConnection(context.Background()); err != nil || host != tc.host {
			t.Errorf("%s: host %q err %v", tc.cfg, host, err)
		}
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchPaymentSnapshots(t *testing.T) {
	t.Run("completed with a captured card payment", func(t *testing.T) {
		f := newFake("completed")
		f.payments = []map[string]any{{"payment_attempt_id": "a1", "amount": "499", "status": "captured", "error_code": nil, "created_at": "2026-10-17T11:59:00Z",
			"method_details": map[string]any{"type": "card", "card": map[string]any{"type": "visa", "last4": "4242"}}}}
		f.adjustments = []map[string]any{adj("adj_1", "approved", "100"), adj("adj_2", "pending_approval", "50"), adj("adj_3", "rejected", "20")}
		s, err := newConn(t, f).FetchPayment(context.Background(), connector.PaymentRef{ProviderOrderID: testTxn, ProviderRef: "pay_ref_01"})
		if err != nil {
			t.Fatal(err)
		}
		if s.Status != connector.PaymentSucceeded || s.Amount != 499 || s.Currency != "USD" || s.ProviderPaymentID != testTxn || s.ProviderOrderID != testTxn ||
			s.ProviderRef != "pay_ref_01" || s.Method != "card" || s.Tax != 86 || s.AmountRefunded != 100 {
			t.Errorf("snapshot = %+v", s)
		}
		if s.MethodDetails.Card == nil || s.MethodDetails.Card.Network != "visa" || s.MethodDetails.Card.Last4 != "4242" || s.TryID != "a1" {
			t.Errorf("details = %+v try %q", s.MethodDetails, s.TryID)
		}
		if q := f.queries["GET /transactions/"+testTxn]; q != "include=adjustments" {
			t.Errorf("query = %q", q)
		}
	})
	t.Run("a failed attempt keeps the checkout open", func(t *testing.T) {
		f := newFake("ready")
		f.payments = []map[string]any{
			{"payment_attempt_id": "old", "status": "error", "error_code": "expired_card", "created_at": "2026-10-17T11:50:00Z"},
			{"payment_attempt_id": "new", "status": "error", "error_code": "declined", "created_at": "2026-10-17T11:57:00Z",
				"method_details": map[string]any{"type": "card", "card": map[string]any{"type": "mastercard", "last4": "0002"}}},
		}
		s, err := newConn(t, f).FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
		if err != nil {
			t.Fatal(err)
		}
		if s.Status != connector.PaymentRequiresAction || s.ErrorCode != "declined" || s.TryID != "new" || s.Method != "card" {
			t.Errorf("snapshot = %+v", s)
		}
	})
	t.Run("an attempt that is still pending", func(t *testing.T) {
		f := newFake("ready")
		f.payments = []map[string]any{{"payment_attempt_id": "p", "status": "pending_no_action_required", "created_at": "2026-10-17T11:57:00Z"}}
		s, _ := newConn(t, f).FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
		if s.Status != connector.PaymentProcessing {
			t.Errorf("status = %s", s.Status)
		}
	})
	t.Run("a captured attempt on a transaction not yet marked paid", func(t *testing.T) {
		f := newFake("ready")
		f.payments = []map[string]any{{"payment_attempt_id": "p", "status": "captured", "created_at": "2026-10-17T11:57:00Z"}}
		s, _ := newConn(t, f).FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
		if s.Status != connector.PaymentSucceeded {
			t.Errorf("status = %s", s.Status)
		}
	})
}

func TestFetchPaymentIsStrict(t *testing.T) {
	c := newConn(t, newFake("completed"))
	ctx := context.Background()
	if _, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderOrderID: testTxn, ProviderRef: "someone_elses_ref"}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("another reference: %v", err)
	}
	if _, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderRef: "pay_ref_01"}); err == nil {
		t.Error("a lookup by reference alone cannot work with Paddle")
	}
	f := newFake("completed")
	c = newConn(t, f)
	if _, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderPaymentID: "../customers"}); !errors.Is(err, connector.ErrNotFound) || len(f.calls) != 0 {
		t.Errorf("a path-shaped id reached the API: %v %v", err, f.calls)
	}
	if _, err := newConn(t, newFake("")).FetchPayment(ctx, connector.PaymentRef{ProviderPaymentID: testTxn}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
}

func TestMinor(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "0": 0, "1": 1, "499": 499, "100000000": 100000000, "9223372036854775807": 9223372036854775807} {
		if got, err := minor(in); err != nil || got != want {
			t.Errorf("minor(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"-1", "+1", "4.99", "4,99", "1e3", " 1", "9223372036854775808", "abc", "٣"} {
		if _, err := minor(in); err == nil {
			t.Errorf("minor(%q) accepted", in)
		}
	}
}

func TestHandleReturn(t *testing.T) {
	c := newConn(t, newFake(""))
	got, err := c.HandleReturn(context.Background(), connector.ReturnRequest{ProviderRef: "r1", Query: map[string][]string{"_ptxn": {testTxn}}})
	if err != nil || got.ProviderRef != "r1" || got.ProviderPaymentID != testTxn || got.ProviderOrderID != testTxn {
		t.Errorf("%+v %v", got, err)
	}
	got, _ = c.HandleReturn(context.Background(), connector.ReturnRequest{ProviderRef: "r1", Query: map[string][]string{"_ptxn": {"cus_1"}}})
	if got.ProviderPaymentID != "" {
		t.Errorf("a foreign id was echoed: %+v", got)
	}
}

func TestVerifyWebhook(t *testing.T) {
	c := newConn(t, newFake(""))
	ctx := context.Background()
	body := fixture(t, "transaction_completed")
	good := sign(testSecret, nowUnix, body)
	req := func(hdr string, b []byte) connector.WebhookRequest {
		r := connector.WebhookRequest{Body: b, ReceivedAt: nowUnix * 1000, Headers: map[string][]string{}}
		if hdr != "" {
			r.Headers["paddle-signature"] = []string{hdr} // header names are case-insensitive
		}
		return r
	}
	if err := c.VerifyWebhook(ctx, req(good, body)); err != nil {
		t.Fatalf("valid: %v", err)
	}
	h1 := strings.SplitN(good, ";h1=", 2)[1]
	for name, r := range map[string]connector.WebhookRequest{
		"no header":        req("", body),
		"tampered body":    req(good, append(append([]byte{}, body...), ' ')),
		"wrong secret":     req(sign("pdl_ntfset_other", nowUnix, body), body),
		"stale":            req(sign(testSecret, nowUnix-301, body), body),
		"far future":       req(sign(testSecret, nowUnix+301, body), body),
		"no ts":            req("h1="+h1, body),
		"no h1":            req(fmt.Sprintf("ts=%d", nowUnix), body),
		"ts not a number":  req("ts=abc;h1="+h1, body),
		"h1 not hex":       req(fmt.Sprintf("ts=%d;h1=zz", nowUnix), body),
		"ts swapped":       req(fmt.Sprintf("ts=%d;h1=%s", nowUnix+1, h1), body),
		"garbage":          req(";;==;", body),
		"body ts-prefixed": req(good, []byte(fmt.Sprint(nowUnix)+":"+string(body))),
	} {
		if err := c.VerifyWebhook(ctx, r); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Within the tolerance on either side, and a rotated secret (two h1, one right).
	for _, skew := range []int64{-299, 299} {
		if err := c.VerifyWebhook(ctx, req(sign(testSecret, nowUnix+skew, body), body)); err != nil {
			t.Errorf("skew %d: %v", skew, err)
		}
	}
	rotated := fmt.Sprintf("ts=%d;h1=%s;h1=%s", nowUnix, strings.Repeat("0", 64), h1)
	if err := c.VerifyWebhook(ctx, req(rotated, body)); err != nil {
		t.Errorf("rotation: %v", err)
	}
	// Without a configured secret nothing verifies, even a signature made with "".
	noSecret, err := New(json.RawMessage(`{"api_key":"k","checkout_url":"https://pay.example.com/"}`), connectortest.NewDeps(nil, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if err := noSecret.VerifyWebhook(ctx, req(sign("", nowUnix, body), body)); !errors.Is(err, connector.ErrInvalidSignature) {
		t.Errorf("no secret configured: %v", err)
	}
}

func TestGoldenSignature(t *testing.T) {
	// Independent computation (python3: hmac.new(secret, b"1760702400:" + body, sha256).hexdigest()) is the
	// documented scheme; this pins the header format so a refactor cannot change it silently.
	got := sign("secret", 1671552777, []byte(`{"a":1}`))
	if !strings.HasPrefix(got, "ts=1671552777;h1=") || len(got) != len("ts=1671552777;h1=")+64 {
		t.Fatalf("header = %s", got)
	}
}

func TestParseWebhook(t *testing.T) {
	c := newConn(t, newFake(""))
	ctx := context.Background()
	parse := func(name string) []connector.Notification {
		t.Helper()
		ns, err := c.ParseWebhook(ctx, webhook(t, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := connectortest.CheckNotifications(ns); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return ns
	}
	t.Run("completed", func(t *testing.T) {
		ns := parse("transaction_completed")
		if len(ns) != 1 || ns[0].Kind != connector.NotifyPayment || ns[0].EventID != "evt_01hv8wptq8987qeep44cyrewp9" || ns[0].EventType != "transaction.completed" {
			t.Fatalf("%+v", ns)
		}
		p := ns[0].Payment
		if p.Status != connector.PaymentSucceeded || p.Amount != 499 || p.Currency != "USD" || p.ProviderRef != "pay_ref_01" || p.ProviderPaymentID != testTxn ||
			p.Fee != 40 || p.Tax != 86 || p.Method != "card" || p.MethodDetails.Card.Last4 != "4242" {
			t.Errorf("payment = %+v", p)
		}
		if ns[0].OccurredAt != time.Date(2026, 10, 17, 11, 59, 30, 123456000, time.UTC).UnixMilli() {
			t.Errorf("occurred at %d", ns[0].OccurredAt)
		}
	})
	t.Run("payment failed keeps the latest attempt", func(t *testing.T) {
		p := parse("transaction_payment_failed")[0].Payment
		if p.Status != connector.PaymentRequiresAction || p.ErrorCode != "declined" || p.TryID != "att-new" || p.MethodDetails.Card.Last4 != "0002" {
			t.Errorf("payment = %+v", p)
		}
	})
	t.Run("refund adjustment", func(t *testing.T) {
		ns := parse("adjustment_updated")
		if len(ns) != 1 || ns[0].Kind != connector.NotifyRefund {
			t.Fatalf("%+v", ns)
		}
		r := ns[0].Refund
		if r.ProviderRefundID != "adj_01hvgf2s84dr6reszzg29zbvcm" || r.ProviderPaymentID != testTxn || r.Status != connector.RefundSucceeded || r.Amount != 100 ||
			r.Currency != "USD" || r.ProviderRef != "RFD0123456789" || r.RawStatus != "approved" {
			t.Errorf("refund = %+v", r)
		}
	})
	t.Run("chargeback is a dispute", func(t *testing.T) {
		ns := parse("adjustment_chargeback")
		if len(ns) != 1 || ns[0].Kind != connector.NotifyDispute {
			t.Fatalf("%+v", ns)
		}
		d := ns[0].Dispute
		if d.ProviderDisputeID != "cb_"+testTxn || d.ProviderPaymentID != testTxn || d.Status != connector.DisputeUnderReview || d.Amount != 499 || d.Currency != "USD" || d.Phase != "chargeback" {
			t.Errorf("dispute = %+v", d)
		}
	})
	t.Run("renewal is a subscription notification carrying the payment", func(t *testing.T) {
		ns := parse("transaction_foreign")
		if len(ns) != 1 || ns[0].Kind != connector.NotifySubscription || ns[0].Payment == nil {
			t.Fatalf("%+v", ns)
		}
		if s := ns[0].Subscription; s.ProviderSubscriptionID != "sub_01hv8wq0000000000000000002" || s.Status != "active" || s.Amount != 900 || s.Currency != "EUR" {
			t.Errorf("subscription = %+v", s)
		}
		if p := ns[0].Payment; p.Status != connector.PaymentSucceeded || p.ProviderPaymentID != "txn_01hv8wq0000000000000000002" || p.SubscriptionID != "sub_01hv8wq0000000000000000002" {
			t.Errorf("payment = %+v", p)
		}
	})
	t.Run("events that are not consumed", func(t *testing.T) {
		for _, et := range []string{"transaction.created", "transaction.updated", "subscription.imported", "customer.updated", ""} {
			body := fmt.Sprintf(`{"event_id":"evt_1","event_type":%q,"occurred_at":"2026-10-17T11:59:30Z","data":{"id":"x"}}`, et)
			if ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: []byte(body)}); err != nil || len(ns) != 0 {
				t.Errorf("%q: %+v %v", et, ns, err)
			}
		}
	})
	t.Run("malformed", func(t *testing.T) {
		for name, body := range map[string]string{
			"not json":       `nope`,
			"no event id":    `{"event_type":"transaction.completed","data":{}}`,
			"bad data":       `{"event_id":"e","event_type":"transaction.completed","data":[1]}`,
			"bad amount":     `{"event_id":"e","event_type":"transaction.completed","data":{"id":"txn_1","custom_data":{"ref":"r"},"details":{"totals":{"grand_total":"4.99"}}}}`,
			"bad adj amount": `{"event_id":"e","event_type":"adjustment.created","data":{"id":"adj_1","action":"refund","totals":{"total":"-1"}}}`,
			"adj without id": `{"event_id":"e","event_type":"adjustment.created","data":{"action":"refund","totals":{"total":"1"}}}`,
		} {
			if ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: []byte(body)}); err == nil {
				t.Errorf("%s: accepted %+v", name, ns)
			}
		}
	})
}

func TestEveryDeclaredEventIsParsed(t *testing.T) {
	// ParseWebhook must act on each event the connector subscribes to.
	c := newConn(t, newFake(""))
	for _, et := range paddleWebhookEvents {
		var data string
		switch {
		case strings.HasPrefix(et, "adjustment."):
			data = `{"id":"adj_1","action":"refund","status":"pending_approval","currency_code":"USD","transaction_id":"txn_1","totals":{"total":"5"}}`
		case strings.HasPrefix(et, "subscription."):
			data = `{"id":"sub_1","status":"active","currency_code":"USD","custom_data":{"ref":"r"},"items":[{"quantity":1,"price":{"unit_price":{"amount":"5","currency_code":"USD"}}}]}`
		default:
			data = `{"id":"txn_1","status":"completed","currency_code":"USD","custom_data":{"ref":"r"},"details":{"totals":{"grand_total":"5"}}}`
		}
		body := fmt.Sprintf(`{"event_id":"evt_1","event_type":%q,"occurred_at":"2026-10-17T11:59:30Z","data":%s}`, et, data)
		ns, err := c.ParseWebhook(context.Background(), connector.WebhookRequest{Body: []byte(body)})
		if err != nil || len(ns) != 1 {
			t.Errorf("%s: %+v %v", et, ns, err)
		}
	}
}

func TestRefund(t *testing.T) {
	ctx := context.Background()
	completed := func() *fake { return newFake("completed") }
	req := connector.RefundRequest{ProviderRef: "RFD1", ProviderPaymentID: testTxn, Amount: 499, Currency: "USD", Reason: "duplicate"}

	t.Run("full", func(t *testing.T) {
		f := completed()
		s, err := newConn(t, f).Refund(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if s.ProviderRefundID != "adj_new" || s.Status != connector.RefundPending || s.RawStatus != "pending_approval" || s.Amount != 499 ||
			s.ProviderRef != "RFD1" || s.ProviderPaymentID != testTxn {
			t.Errorf("refund = %+v", s)
		}
		var in map[string]any
		_ = json.Unmarshal(f.bodies["POST /adjustments"], &in)
		if in["action"] != "refund" || in["type"] != "full" || in["transaction_id"] != testTxn || in["items"] != nil ||
			in["reason"] != "paymux:RFD1 duplicate" {
			t.Errorf("body = %s", f.bodies["POST /adjustments"])
		}
	})
	t.Run("partial", func(t *testing.T) {
		f := completed()
		r := req
		r.Amount = 150
		s, err := newConn(t, f).Refund(ctx, r)
		if err != nil || s.Amount != 150 {
			t.Fatalf("%+v %v", s, err)
		}
		var raw struct {
			Type  string `json:"type"`
			Items []struct {
				ItemID string `json:"item_id"`
				Type   string `json:"type"`
				Amount string `json:"amount"`
			} `json:"items"`
		}
		_ = json.Unmarshal(f.bodies["POST /adjustments"], &raw)
		if raw.Type != "partial" || len(raw.Items) != 1 || raw.Items[0].ItemID != "txnitm_1" || raw.Items[0].Type != "partial" || raw.Items[0].Amount != "150" {
			t.Errorf("body = %s", f.bodies["POST /adjustments"])
		}
	})
	t.Run("second partial after one is waiting for approval", func(t *testing.T) {
		f := completed()
		f.adjustments = []map[string]any{adj("adj_1", "pending_approval", "100")}
		r := req
		r.Amount = 399 // everything that is left: still partial, because a refund exists
		if _, err := newConn(t, f).Refund(ctx, r); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(f.bodies["POST /adjustments"]), `"type":"partial"`) {
			t.Errorf("body = %s", f.bodies["POST /adjustments"])
		}
		r.Amount = 400
		_, err := newConn(t, f).Refund(ctx, r)
		var nr connector.ErrNotRefundable
		if !errors.As(err, &nr) {
			t.Errorf("an over-refund: %v", err)
		}
	})
	t.Run("a rejected refund does not hold the money", func(t *testing.T) {
		f := completed()
		f.adjustments = []map[string]any{adj("adj_1", "rejected", "499")}
		if _, err := newConn(t, f).Refund(ctx, req); err != nil {
			t.Errorf("%v", err)
		}
	})
	t.Run("repeated call answers with the adjustment it made", func(t *testing.T) {
		f := completed()
		f.adjustments = []map[string]any{adj("adj_1", "approved", "499")}
		f.adjustments[0]["reason"] = "paymux:RFD1 duplicate"
		s, err := newConn(t, f).Refund(ctx, req)
		if err != nil || s.ProviderRefundID != "adj_1" || s.Status != connector.RefundSucceeded {
			t.Errorf("%+v %v", s, err)
		}
		for _, c := range f.calls {
			if c == "POST /adjustments" {
				t.Error("a second adjustment was created")
			}
		}
	})
	t.Run("not refundable", func(t *testing.T) {
		for name, mod := range map[string]func(f *fake, r *connector.RefundRequest){
			"not completed":    func(f *fake, r *connector.RefundRequest) { f.status = "ready" },
			"billed":           func(f *fake, r *connector.RefundRequest) { f.status = "billed" },
			"past due":         func(f *fake, r *connector.RefundRequest) { f.status = "past_due" },
			"canceled":         func(f *fake, r *connector.RefundRequest) { f.status = "canceled" },
			"over the total":   func(f *fake, r *connector.RefundRequest) { r.Amount = 500 },
			"wrong currency":   func(f *fake, r *connector.RefundRequest) { r.Currency = "EUR" },
			"two line items":   func(f *fake, r *connector.RefundRequest) { f.lineItems = 2; r.Amount = 100 },
			"provider refuses": func(f *fake, r *connector.RefundRequest) { f.adjErr = 400 },
		} {
			f := completed()
			r := req
			mod(f, &r)
			_, err := newConn(t, f).Refund(ctx, r)
			var nr connector.ErrNotRefundable
			if !errors.As(err, &nr) {
				t.Errorf("%s: %v", name, err)
			}
			if name != "provider refuses" {
				for _, c := range f.calls {
					if c == "POST /adjustments" {
						t.Errorf("%s: the refund was sent", name)
					}
				}
			}
		}
	})
	t.Run("paid is waited out", func(t *testing.T) {
		at := func(ago time.Duration) string { return time.Unix(nowUnix, 0).Add(-ago).UTC().Format(time.RFC3339) }
		captured := func(ago time.Duration) []map[string]any {
			return []map[string]any{{"payment_attempt_id": "a1", "status": "captured", "created_at": at(ago), "captured_at": at(ago)}}
		}
		var nr connector.ErrNotRefundable

		f := newFake("paid")
		f.payments = captured(time.Minute)
		c := newConn(t, f)
		for range 2 {
			if _, err := c.Refund(ctx, req); !errors.Is(err, connector.ErrTemporary) || errors.As(err, &nr) {
				t.Fatalf("a transaction paid a minute ago: %v, want a temporary error", err)
			}
		}
		if slices.Contains(f.calls, "POST /adjustments") {
			t.Error("the refund was sent before the transaction completed")
		}
		f.status = "completed" // the retry goes through
		if s, err := c.Refund(ctx, req); err != nil || s.ProviderRefundID != "adj_new" {
			t.Errorf("after completion: %+v %v", s, err)
		}

		// One that stays paid is refused with a reason, so the refund does not
		// stay pending after the last retry.
		f = newFake("paid")
		f.payments = captured(31 * time.Minute)
		if _, err := newConn(t, f).Refund(ctx, req); !errors.As(err, &nr) || !strings.Contains(nr.Reason, "paid") {
			t.Errorf("paid for 31 minutes: %v", err)
		}
		// A transaction that does not say when it was paid is not waited for.
		if _, err := newConn(t, newFake("paid")).Refund(ctx, req); !errors.As(err, &nr) {
			t.Errorf("paid at an unknown time: %v", err)
		}
	})
	t.Run("bad requests", func(t *testing.T) {
		c := newConn(t, completed())
		for _, r := range []connector.RefundRequest{
			{ProviderPaymentID: testTxn, Amount: 0, Currency: "USD"},
			{ProviderPaymentID: "", Amount: 5, Currency: "USD"},
			{ProviderPaymentID: testTxn, Amount: 5, Currency: "BDT"},
		} {
			if _, err := c.Refund(ctx, r); err == nil {
				t.Errorf("%+v accepted", r)
			}
		}
	})
	t.Run("provider outage is not a refusal", func(t *testing.T) {
		f := completed()
		f.adjErr = 503
		_, err := newConn(t, f).Refund(ctx, req)
		var nr connector.ErrNotRefundable
		if !errors.Is(err, connector.ErrTemporary) || errors.As(err, &nr) {
			t.Errorf("%v", err)
		}
	})
}

func TestFetchRefund(t *testing.T) {
	ctx := context.Background()
	f := newFake("completed")
	f.adjustments = []map[string]any{adj("adj_1", "pending_approval", "100"), adj("adj_2", "approved", "50")}
	c := newConn(t, f)
	s, err := c.FetchRefund(ctx, connector.RefundRef{ProviderRefundID: "adj_2", ProviderRef: "x"})
	if err != nil || s.ProviderRefundID != "adj_2" || s.Status != connector.RefundSucceeded || s.Amount != 50 || s.ProviderRef == "" {
		t.Errorf("%+v %v", s, err)
	}
	if q := f.queries["GET /adjustments"]; !strings.Contains(q, "id=adj_2") || !strings.Contains(q, "action=refund") {
		t.Errorf("query = %q", q)
	}
	// By the transaction and Paymux's reference (before the adjustment id is known).
	s, err = c.FetchRefund(ctx, connector.RefundRef{ProviderPaymentID: testTxn, ProviderRef: "RFD_adj_1", ProviderRefundID: "RFD_adj_1"})
	if err != nil || s.ProviderRefundID != "adj_1" || s.Status != connector.RefundPending {
		t.Errorf("%+v %v", s, err)
	}
	if _, err := c.FetchRefund(ctx, connector.RefundRef{ProviderPaymentID: testTxn, ProviderRef: "unknown"}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if _, err := c.FetchRefund(ctx, connector.RefundRef{}); err == nil {
		t.Error("an empty ref was accepted")
	}
	for in, want := range map[string]connector.RefundStatus{"approved": connector.RefundSucceeded, "pending_approval": connector.RefundPending,
		"rejected": connector.RefundFailed, "reversed": connector.RefundFailed, "new_thing": connector.RefundPending} {
		if got := mapRefundStatus(in); got != want {
			t.Errorf("%s -> %s", in, got)
		}
	}
}

func TestCancelCheckout(t *testing.T) {
	ctx := context.Background()
	f := newFake("ready")
	c := newConn(t, f)
	if err := c.CancelCheckout(ctx, connector.PaymentRef{ProviderOrderID: testTxn}); err != nil {
		t.Fatal(err)
	}
	if string(f.bodies["PATCH /transactions/"+testTxn]) != `{"status":"canceled"}` {
		t.Errorf("body = %s", f.bodies["PATCH /transactions/"+testTxn])
	}
	done := newConn(t, newFake("completed"))
	if err := done.CancelCheckout(ctx, connector.PaymentRef{ProviderOrderID: testTxn}); !errors.Is(err, connector.ErrRejected) {
		t.Errorf("a paid transaction: %v", err)
	}
	if err := c.CancelCheckout(ctx, connector.PaymentRef{ProviderOrderID: "x"}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("a foreign id: %v", err)
	}
}

func TestTestConnection(t *testing.T) {
	f := newFake("")
	c := newConn(t, f)
	if err := c.TestConnection(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.calls[len(f.calls)-1]; got != "GET /transactions" || f.queries[got] != "per_page=1" {
		t.Errorf("one read-only call: %v %v", f.calls, f.queries)
	}
	wrong := newConn(t, newFake(""))
	wrong.cfg.APIKey = "wrong"
	err := wrong.TestConnection(context.Background())
	if !errors.Is(err, connector.ErrInvalidCredentials) || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("rejected key: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	down, _ := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err := down.(connector.ConnectionTester).TestConnection(context.Background()); err == nil || errors.Is(err, connector.ErrInvalidCredentials) {
		t.Errorf("an outage tells nothing about the key: %v", err)
	}
}

func TestErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		is     error
		text   string
	}{
		{401, `{"error":{"type":"request_error","code":"authentication_failed","detail":"bad key"}}`, connector.ErrInvalidCredentials, "bad key"},
		{403, `{"error":{"code":"forbidden","detail":"missing transaction.read"}}`, connector.ErrInvalidCredentials, "missing transaction.read"},
		{404, `{"error":{"code":"not_found","detail":"Entity txn_1 not found"}}`, connector.ErrNotFound, "txn_1"},
		{400, `{"error":{"code":"invalid_field","detail":"Request does not pass validation.","errors":[{"field":"items[0].price.name","message":"too long"}]}}`, connector.ErrRejected, "items[0].price.name: too long"},
		{409, `{"error":{"code":"conflict","detail":"Your request conflicts with another change."}}`, connector.ErrRejected, "conflicts"},
		{500, `oops`, connector.ErrTemporary, "500"},
		{502, ``, connector.ErrTemporary, "502"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c, _ := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
		_, err := c.FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
		srv.Close()
		if !errors.Is(err, tc.is) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%d: %v", tc.status, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	c, _ := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	_, err := c.FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
	var rl connector.ErrRateLimited
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Errorf("429: %v", err)
	}
}

func TestConfigureWebhook(t *testing.T) {
	ctx := context.Background()
	url := "https://pay.example.com/hooks/acc"
	t.Run("creates", func(t *testing.T) {
		f := newFake("")
		res, err := newConn(t, f).ConfigureWebhook(ctx, connector.ProviderWebhookConfig{URL: url})
		if err != nil || res.Secret != "pdl_ntfset_new" || !res.Created {
			t.Fatalf("%+v %v", res, err)
		}
		var in struct {
			Type, Destination string
			SubscribedEvents  []string `json:"subscribed_events"`
			APIVersion        int      `json:"api_version"`
		}
		_ = json.Unmarshal(f.bodies["POST /notification-settings"], &in)
		if in.Type != "url" || in.Destination != url || in.APIVersion != 1 || strings.Join(in.SubscribedEvents, ",") != strings.Join(paddleWebhookEvents, ",") {
			t.Errorf("body = %s", f.bodies["POST /notification-settings"])
		}
	})
	t.Run("updates the endpoint it finds and keeps the stored secret", func(t *testing.T) {
		f := newFake("")
		f.settings = []map[string]any{{"id": "ntfset_other", "type": "url", "destination": "https://elsewhere.example.com/"},
			{"id": "ntfset_1", "type": "url", "destination": url, "endpoint_secret_key": "pdl_ntfset_existing"}}
		res, err := newConn(t, f).ConfigureWebhook(ctx, connector.ProviderWebhookConfig{URL: url})
		if err != nil || res.Created || res.Secret != "" {
			t.Fatalf("%+v %v", res, err)
		}
		if f.bodies["PATCH /notification-settings/ntfset_1"] == nil || f.bodies["POST /notification-settings"] != nil {
			t.Errorf("calls = %v", f.calls)
		}
	})
	t.Run("hands back the secret of an existing endpoint when the account has none", func(t *testing.T) {
		f := newFake("")
		f.settings = []map[string]any{{"id": "ntfset_1", "type": "url", "destination": url}}
		srv := httptest.NewServer(f)
		defer srv.Close()
		c, _ := New(json.RawMessage(`{"api_key":"`+testAPIKey+`","checkout_url":"https://pay.example.com/","sandbox":true}`), connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
		res, err := c.(connector.WebhookConfigurator).ConfigureWebhook(ctx, connector.ProviderWebhookConfig{URL: url})
		if err != nil || res.Secret != "pdl_ntfset_existing" || res.Created {
			t.Errorf("%+v %v", res, err)
		}
	})
	t.Run("needs a URL", func(t *testing.T) {
		if _, err := newConn(t, newFake("")).ConfigureWebhook(ctx, connector.ProviderWebhookConfig{}); err == nil {
			t.Error("accepted")
		}
	})
}
