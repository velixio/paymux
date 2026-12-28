package web

import (
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/velixio/paymux/pkg/connector/money"
)

// Choice is one option of a select.
type Choice struct {
	Value, Label string
	Selected     bool
}

// commonCurrencies lead the list, in this order.
var commonCurrencies = []string{"INR", "USD", "EUR", "GBP", "AED", "AUD", "CAD", "SGD"}

// currencyChoices lists every currency, the common ones first. selected is one
// code or a comma-separated list. A stored code that is not known stays
// selectable, so saving a form does not change it.
func currencyChoices(selected string) []Choice {
	on := strings.FieldsFunc(strings.ToUpper(selected), func(r rune) bool { return r == ',' || r == ' ' })
	all := slices.Clone(commonCurrencies)
	for _, c := range append(money.Currencies(), on...) {
		if !slices.Contains(all, c) {
			all = append(all, c)
		}
	}
	out := make([]Choice, len(all))
	for i, c := range all {
		out[i] = Choice{Value: c, Label: c, Selected: slices.Contains(on, c)}
	}
	return out
}

var allCountries = sync.OnceValue(func() []Choice {
	var out []Choice
	names := display.English.Regions()
	for a := 'A'; a <= 'Z'; a++ {
		for b := 'A'; b <= 'Z'; b++ {
			code := string([]rune{a, b})
			r, err := language.ParseRegion(code)
			// Canonicalize drops retired codes such as SU and DD.
			if err != nil || !r.IsCountry() || r.Canonicalize().String() != code || code == "ZZ" {
				continue
			}
			if n := names.Name(r); n != "" && n != code {
				out = append(out, Choice{Value: code, Label: n})
			}
		}
	}
	slices.SortFunc(out, func(a, b Choice) int { return strings.Compare(a.Label, b.Label) })
	return out
})

// countryChoices lists the countries by English name.
func countryChoices(selected string) []Choice {
	out := slices.Clone(allCountries())
	for i := range out {
		out[i].Selected = strings.EqualFold(out[i].Value, selected)
	}
	return out
}
