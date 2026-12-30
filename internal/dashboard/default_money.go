package dashboard

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
)

// defaultMoney shows payments in the default_currency setting's currency. It is
// display only: nothing it works out is stored, invoiced or booked. A nil
// *defaultMoney (the setting is off) shows nothing.
type defaultMoney struct {
	conv *fxConverter
	loc  *time.Location
}

// newDefaultMoney loads the rates the payments need.
func newDefaultMoney(ctx context.Context, q store.Querier, org string, loc *time.Location, payments ...store.Payment) (*defaultMoney, error) {
	to, err := defaultCurrency(ctx, q, org)
	if err != nil || to == "" {
		return nil, err
	}
	var rows []store.SeriesRow
	for _, p := range payments {
		if p.Currency != to {
			rows = append(rows, store.SeriesRow{Currency: p.Currency})
		}
	}
	if len(rows) == 0 {
		return nil, nil // every payment is in the default currency already
	}
	conv, err := newFXConverter(ctx, q, org, to, rows, nil)
	if err != nil {
		return nil, err
	}
	return &defaultMoney{conv: conv, loc: loc}, nil
}

// paymentRate turns one payment's amounts into the default currency: by what
// the provider said the payment was worth, else by the rate of its day.
type paymentRate struct {
	from, to         string
	fromRate, toRate string // INR per unit
	base, worth      int64  // the provider's word: base (in from) was worth this much
	Note             string // where the figure comes from
}

// of is the payment's rate; nil when it needs none (it is in the default
// currency) or has none.
func (m *defaultMoney) of(p store.Payment, attempts []store.Attempt) *paymentRate {
	if m == nil || p.Currency == m.conv.to {
		return nil
	}
	r := &paymentRate{from: p.Currency, to: m.conv.to}
	if r.to == "USD" { // the only currency providers state a worth in
		for _, a := range attempts {
			if a.PaymentID == p.ID && a.Status == string(state.AttemptCaptured) && !a.Duplicate && a.USDAmount > 0 && a.AmountReceived > 0 &&
				strings.EqualFold(a.CurrencyReceived, p.Currency) {
				r.base, r.worth = a.AmountReceived, a.USDAmount
				r.Note = "USD worth as the provider reported it for the charge. Amounts marked ≈ are worked out from it."
				return r
			}
		}
	}
	day := p.CreatedAt.In(m.loc).Format("2006-01-02")
	from, fromExact, fromOK := m.conv.rate(r.from, day)
	to, toExact, toOK := m.conv.rate(r.to, day)
	if !fromOK || !toOK {
		return nil
	}
	r.fromRate, r.toRate = from.Rate, to.Rate
	kind := "rate"
	if from.Source == marketSource || to.Source == marketSource {
		kind = "market rate"
	}
	r.Note = fmt.Sprintf("≈ %s, %s of %s", r.unit(), kind, cmp.Or(from.Date, to.Date))
	if !fromExact || !toExact {
		r.Note += " (the closest stored)"
	}
	return r
}

// unit is the rate as a person reads it: 1 EUR = 1.0898 USD.
func (r *paymentRate) unit() string {
	v := big.NewRat(1, 1)
	if n, ok := new(big.Rat).SetString(r.fromRate); ok {
		v.Mul(v, n)
	}
	if n, ok := new(big.Rat).SetString(r.toRate); ok && n.Sign() != 0 {
		v.Quo(v, n)
	}
	return fmt.Sprintf("1 %s = %s %s", r.from, v.FloatString(4), r.to)
}

// show formats an amount of the payment in the default currency, marked ≈
// unless the provider stated exactly this figure. "" when there is no rate.
func (r *paymentRate) show(minor int64) string {
	if r == nil {
		return ""
	}
	if r.base > 0 {
		if minor == r.base || minor == -r.base {
			return fmtMoney(minor/r.base*r.worth, r.to)
		}
		return "≈ " + fmtMoney(scaled(minor, r.worth, r.base), r.to)
	}
	v, err := invoice.ConvertMinor(minor, r.from, r.fromRate, r.to, r.toRate)
	if err != nil {
		return ""
	}
	return "≈ " + fmtMoney(v, r.to)
}

// scaled is n*num/den, rounded half away from zero.
func scaled(n, num, den int64) int64 {
	v := new(big.Int).Mul(big.NewInt(abs64(n)), big.NewInt(num))
	v.Mul(v, big.NewInt(2)).Add(v, big.NewInt(den)).Quo(v, big.NewInt(2*den))
	if n < 0 {
		return -v.Int64()
	}
	return v.Int64()
}

// dualAmount is an amount in the payment's currency and, when it differs, in
// the default currency.
type dualAmount struct{ Paid, Default string }
