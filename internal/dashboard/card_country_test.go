package dashboard

import (
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/store"
)

func TestCardCountryComparesTheIPAndOrderCountries(t *testing.T) {
	card := store.Attempt{MethodDetails: `{"card":{"network":"visa","last4":"1234","country":"ar"}}`}
	ips := []store.CheckoutIP{{IP: "1.1.1.1"}, {IP: "2.2.2.2"}}
	for _, tc := range []struct {
		name    string
		infos   map[string]iprep.Info
		order   string
		tone    string
		inTitle []string
	}{
		{"nothing to compare", nil, "", "", []string{"Card issued in Argentina"}},
		{"IP matches", map[string]iprep.Info{"1.1.1.1": {Country: "US"}, "2.2.2.2": {Country: "AR"}}, "", "ok",
			[]string{"not the buyer IP country (United States)", "matches the buyer IP country (Argentina)"}},
		{"order matches", nil, "AR", "ok", []string{"matches the order country (Argentina)"}},
		{"nothing matches", map[string]iprep.Info{"1.1.1.1": {Country: "BR"}}, "US", "warn",
			[]string{"not the buyer IP country (Brazil)", "not the order country (United States)"}},
	} {
		v := cardCountry(card, ips, tc.infos, tc.order)
		if v == nil || v.Name != "Argentina" || v.Flag != "🇦🇷" || v.Tone != tc.tone {
			t.Fatalf("%s: %+v", tc.name, v)
		}
		for _, want := range tc.inTitle {
			if !strings.Contains(v.Title, want) {
				t.Errorf("%s: title %q lacks %q", tc.name, v.Title, want)
			}
		}
	}
	for _, details := range []string{"", `{"card":{"last4":"1234"}}`, `{"upi":{}}`, `{"card":{"country":"XYZ"}}`} {
		if v := cardCountry(store.Attempt{MethodDetails: details}, ips, nil, "AR"); v != nil {
			t.Errorf("%q: %+v, want nil", details, v)
		}
	}
}
