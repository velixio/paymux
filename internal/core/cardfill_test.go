package core

import (
	"encoding/json"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
)

func TestWithCardFilled(t *testing.T) {
	fresh := connector.PaymentMethodDetails{Card: &connector.CardDetails{Network: "visa", Last4: "4242", Country: "US"}}
	card := func(raw string) *connector.CardDetails {
		var d connector.PaymentMethodDetails
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		return d.Card
	}
	// A wallet payment that kept no card gets the whole card.
	for _, stored := range []string{"", "{}"} {
		raw, changed := withCardFilled(stored, fresh)
		if c := card(raw); !changed || c == nil || c.Last4 != "4242" || c.Country != "US" {
			t.Fatalf("stored %q: %s, %v", stored, raw, changed)
		}
	}
	// A card without its country gets the country only.
	raw, changed := withCardFilled(`{"card":{"last4":"1111","network":"mastercard"}}`, fresh)
	if c := card(raw); !changed || c.Last4 != "1111" || c.Network != "mastercard" || c.Country != "US" {
		t.Fatalf("country fill: %s, %v", raw, changed)
	}
	// Nothing changes when the card has a country, the details are another
	// instrument's, or fresh has no card.
	for _, tc := range []struct {
		stored string
		fresh  connector.PaymentMethodDetails
	}{
		{`{"card":{"last4":"1111","country":"IN"}}`, fresh},
		{`{"bank":"HDFC"}`, fresh},
		{`{}`, connector.PaymentMethodDetails{}},
		{`not json`, fresh},
	} {
		if raw, changed := withCardFilled(tc.stored, tc.fresh); changed || raw != tc.stored {
			t.Fatalf("stored %q changed to %s", tc.stored, raw)
		}
	}
}
