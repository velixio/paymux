package whop

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// Whop offers WeChat Pay to buyers in China on a checkout priced in CNY.
func TestCheckoutInCNY(t *testing.T) {
	if !slices.Contains(info.Currencies, "CNY") {
		t.Error("the connector does not accept CNY")
	}
	f := newFake("")
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateCheckout(context.Background(), connector.CheckoutRequest{PaymentID: "p", AttemptID: "a", AppID: "x",
		ProviderRef: "R1", Amount: 70550, Currency: "CNY"}); err != nil {
		t.Fatal(err)
	}
	body := f.bodies["POST /api/v1/checkout_configurations"]
	var sent struct {
		Variant struct {
			Currency string      `json:"currency"`
			Price    json.Number `json:"initial_price"`
		} `json:"variant"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	if p, _ := sent.Variant.Price.Float64(); sent.Variant.Currency != "cny" || p != 705.5 {
		t.Errorf("sent %s", body)
	}
}

// A wallet payment is recorded under its own method, with no card.
func TestWeChatPaySnapshot(t *testing.T) {
	s, err := decodePayment(t, `{"id":"pay_1","status":"paid","total":"705.50","currency":"cny","payment_method_type":"wechat_pay"}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Status != connector.PaymentSucceeded || s.Amount != 70550 || s.Currency != "CNY" || s.Method != "wechat_pay" || s.MethodDetails.Card != nil {
		t.Errorf("snapshot %+v", s)
	}
}
