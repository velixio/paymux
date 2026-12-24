package bank

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
)

func TestInfoIsManual(t *testing.T) {
	_, info, ok := connector.Lookup(Name)
	if !ok || !info.Manual || info.MerchantOfRecord || info.StoreBilled || info.TestOnly {
		t.Fatalf("info = %+v", info)
	}
	if len(info.Methods) != 1 || info.Methods[0] != "bank_transfer" || info.DisplayName != "Bank transfer" {
		t.Errorf("methods %v, name %q", info.Methods, info.DisplayName)
	}
}

func TestConfig(t *testing.T) {
	if _, err := New(json.RawMessage(`{"account_name":"Acme Notes Pvt Ltd","bank_name":"Example Bank","last4":"1234"}`), connector.Deps{}); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{``, `{}`, `{"account_name":"A","bank_name":"B","last4":"12"}`, `{"account_name":"A","bank_name":"B","last4":"12a4"}`} {
		if _, err := New(json.RawMessage(bad), connector.Deps{}); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// Nothing can be asked of a bank account: an operator records the money.
func TestProviderCallsAreUnsupported(t *testing.T) {
	c, err := New(json.RawMessage(`{"account_name":"A","bank_name":"B","last4":"1234"}`), connector.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, e1 := c.CreateCheckout(ctx, connector.CheckoutRequest{})
	_, e2 := c.HandleReturn(ctx, connector.ReturnRequest{})
	e3 := c.VerifyWebhook(ctx, connector.WebhookRequest{})
	_, e4 := c.ParseWebhook(ctx, connector.WebhookRequest{})
	_, e5 := c.FetchPayment(ctx, connector.PaymentRef{})
	for i, err := range []error{e1, e2, e3, e4, e5} {
		if !errors.Is(err, connector.ErrUnsupported) {
			t.Errorf("call %d: %v", i+1, err)
		}
	}
	if c.Info().Name != Name {
		t.Errorf("name %q", c.Info().Name)
	}
}
