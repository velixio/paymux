package dashboard

import (
	"encoding/json"
	"strings"

	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// cardCountryView is the country that issued the card an attempt used, as the
// provider reported it or as the card's BIN says (pkg/bincountry), checked
// against the countries of the IPs that opened the checkout and the order's
// country.
type cardCountryView struct {
	Flag, Name string
	// Tone is "ok" when the card's country is one of the IP or order
	// countries, "warn" when it is none of them, "" when none is known.
	Tone string
	// Title says where the card was issued and how that compares.
	Title string
}

// cardCountry builds the view for attempt a, or nil when its card's issuing
// country is unknown. orderCountry is the payment's country ("" if none).
func cardCountry(a store.Attempt, ips []store.CheckoutIP, infos map[string]iprep.Info, orderCountry string) *cardCountryView {
	var details connector.PaymentMethodDetails
	if json.Unmarshal([]byte(a.MethodDetails), &details) != nil || details.Card == nil {
		return nil
	}
	code := strings.ToUpper(strings.TrimSpace(details.Card.Country))
	flag, name := countryFlag(code)
	if flag == "" {
		return nil
	}
	v := &cardCountryView{Flag: flag, Name: name, Title: "Card issued in " + name}
	var checks []string
	compare := func(what, other string) {
		other = strings.ToUpper(strings.TrimSpace(other))
		if other == "" {
			return
		}
		_, otherName := countryFlag(other)
		if otherName == "" {
			otherName = other
		}
		if other == code {
			v.Tone = "ok"
			checks = append(checks, "matches the "+what+" ("+otherName+")")
			return
		}
		checks = append(checks, "not the "+what+" ("+otherName+")")
	}
	seen := map[string]bool{}
	for _, c := range ips {
		if cc := strings.ToUpper(infos[c.IP].Country); cc != "" && !seen[cc] {
			seen[cc] = true
			compare("buyer IP country", cc)
		}
	}
	compare("order country", orderCountry)
	if len(checks) > 0 {
		if v.Tone == "" {
			v.Tone = "warn"
		}
		v.Title += ": " + strings.Join(checks, ", ")
	}
	return v
}
