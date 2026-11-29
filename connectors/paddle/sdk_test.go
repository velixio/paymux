package paddle

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

const testToken = "test_7d279f61a3499fed520f7cd8c08"

var tokenConfig = json.RawMessage(`{"api_key":"` + testAPIKey + `","client_token":"` + testToken + `","webhook_secret":"` + testSecret + `","sandbox":true}`)

func tokenConn(t *testing.T, rt *routes) *paddle {
	t.Helper()
	srv := httptest.NewServer(rt)
	t.Cleanup(srv.Close)
	c, err := New(tokenConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c.(*paddle)
}

func TestClientTokenConfig(t *testing.T) {
	deps := connectortest.NewDeps(nil, time.Unix(nowUnix, 0))
	if _, err := New(tokenConfig, deps); err != nil {
		t.Fatalf("token without a payment link page: %v", err)
	}
	for name, cfg := range map[string]string{
		"neither":             `{"api_key":"` + testAPIKey + `","sandbox":true}`,
		"live token, sandbox": `{"api_key":"` + testAPIKey + `","client_token":"live_abc123","sandbox":true}`,
		"test token, live":    `{"api_key":"pdl_live_apikey_x","client_token":"test_abc123"}`,
		"an API key":          `{"api_key":"` + testAPIKey + `","client_token":"test_` + "pdl_sdbx_apikey" + `","sandbox":true}`,
	} {
		if _, err := New(json.RawMessage(cfg), deps); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClientTokenCheckout(t *testing.T) {
	rt := newRoutes()
	rt.h["POST /transactions"] = func(_ map[string][]string, _ map[string]any) (int, any) {
		// Paddle answers with the default payment link; the pay page ignores it.
		return 201, dataOf(map[string]any{"id": testTxn, "checkout": map[string]any{"url": "https://paymux.example/?_ptxn=" + testTxn}})
	}
	c := tokenConn(t, rt)
	res, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{PaymentID: "pay_01", AttemptID: "att_01", ProviderRef: "pay_ref_01",
		Amount: 499, Currency: "USD", Customer: connector.Customer{Email: "buyer@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	a := res.NextAction
	if !a.Valid() || a.Kind != connector.ActionSDK || a.ScriptURL != "https://cdn.paddle.com/paddle/v2/paddle.js" || res.ProviderOrderID != testTxn {
		t.Fatalf("result = %+v", res)
	}
	o := a.Options
	if o["token"] != testToken || o["transaction_id"] != testTxn || o["environment"] != "sandbox" || o["email"] != "buyer@example.com" {
		t.Errorf("options = %v", o)
	}
	if su, _ := o["success_url"].(string); !strings.Contains(su, "/return/acc/pay_ref_01") || !strings.HasSuffix(su, "_ptxn="+testTxn) {
		t.Errorf("success_url = %q", su)
	}
	if _, ok := rt.bodies["POST /transactions"]["checkout"]; ok {
		t.Errorf("sent a checkout url: %v", rt.bodies["POST /transactions"])
	}
	if b, _ := json.Marshal(o); strings.Contains(string(b), "pdl_") {
		t.Error("an API key reached the browser options")
	}
	h := c.CheckoutHosts()
	if len(h.Redirect) != 0 || !contains(h.Script, "https://cdn.paddle.com") || !contains(h.Frame, "https://sandbox-buy.paddle.com") {
		t.Errorf("hosts = %+v", h)
	}

	t.Run("subscription checkout opens the same way", func(t *testing.T) {
		res, err := c.CreateSubscriptionCheckout(context.Background(), connector.SubscriptionRequest{ProviderRef: "sub_ref_01", Amount: 999, Currency: "USD", Interval: "month", IntervalCount: 1})
		if err != nil || res.NextAction.Kind != connector.ActionSDK || res.NextAction.Options["transaction_id"] != testTxn {
			t.Errorf("%+v %v", res, err)
		}
	})
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
