//go:build sandbox

package paddle

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// Run with: go test -tags sandbox ./connectors/paddle -run Sandbox -v
// Needs PADDLE_TEST_API_KEY (pdl_sdbx_apikey_...) and PADDLE_TEST_CHECKOUT_URL
// (a page on an approved domain that includes Paddle.js).
func sandboxConnector(t *testing.T) connector.Connector {
	t.Helper()
	cfg := config{APIKey: os.Getenv("PADDLE_TEST_API_KEY"), CheckoutURL: os.Getenv("PADDLE_TEST_CHECKOUT_URL"), Sandbox: true}
	if cfg.APIKey == "" || cfg.CheckoutURL == "" {
		t.Skip("PADDLE_TEST_API_KEY / PADDLE_TEST_CHECKOUT_URL not set")
	}
	raw, _ := json.Marshal(cfg)
	deps := connectortest.NewDeps(nil, time.Now())
	deps.HTTP = connector.NewHTTPClient(connector.HTTPOptions{Secrets: []string{cfg.APIKey}})
	c, err := New(raw, deps)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSandboxCreateCheckout(t *testing.T) {
	c := sandboxConnector(t)
	ctx := context.Background()
	ref := "sbx_" + time.Now().Format("150405")
	res, err := c.CreateCheckout(ctx, connector.CheckoutRequest{
		PaymentID: "pay_sbx", AttemptID: "att_sbx", AppID: "app_sbx", ProviderRef: ref, Amount: 500, Currency: "USD",
		Description: "Paymux sandbox check",
	})
	if err != nil || res.ProviderOrderID == "" || res.NextAction.URL == "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.NextAction.URL, "_ptxn="+res.ProviderOrderID) {
		t.Errorf("checkout URL %q does not carry _ptxn=%s", res.NextAction.URL, res.ProviderOrderID)
	}
	t.Logf("open to pay: %s", res.NextAction.URL)
	snap, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderRef: ref, ProviderOrderID: res.ProviderOrderID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("snapshot: %+v", snap)
	if err := c.(connector.Canceler).CancelCheckout(ctx, connector.PaymentRef{ProviderRef: ref, ProviderOrderID: res.ProviderOrderID}); err != nil {
		t.Errorf("cancel: %v", err)
	}
}
