package invoice

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector/money"
)

// parseRate parses a positive decimal rate such as "83.2500".
func parseRate(s string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 || len(s) > 20 {
		return nil, invalid("%q is not a positive decimal rate", s)
	}
	return r, nil
}

// ToINR converts minor units of currency to paise at rate (INR per unit),
// rounding half up.
func ToINR(minor int64, currency, rate string) (int64, error) {
	if currency == "INR" {
		return minor, nil
	}
	exp, err := money.Exponent(currency)
	if err != nil {
		return 0, err
	}
	r, err := parseRate(rate)
	if err != nil {
		return 0, err
	}
	// paise = minor / 10^exp * rate * 100
	v := new(big.Rat).Mul(new(big.Rat).SetInt64(minor), r)
	v.Mul(v, big.NewRat(100, 1))
	v.Quo(v, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)))
	// round half up for non-negative values
	n := new(big.Int).Mul(v.Num(), big.NewInt(2))
	n.Add(n, v.Denom())
	n.Quo(n, new(big.Int).Mul(v.Denom(), big.NewInt(2)))
	if !n.IsInt64() {
		return 0, fmt.Errorf("invoice: INR value out of range")
	}
	return n.Int64(), nil
}

// ConvertMinor converts minor units between two currencies through INR, the
// base of the stored rates. fromRate and toRate are INR per 1 unit; INR itself
// needs no rate. The result rounds half away from zero.
func ConvertMinor(minor int64, from, fromRate, to, toRate string) (int64, error) {
	if from == to {
		return minor, nil
	}
	fromExp, err := money.Exponent(from)
	if err != nil {
		return 0, err
	}
	toExp, err := money.Exponent(to)
	if err != nil {
		return 0, err
	}
	pow10 := func(exp int) *big.Rat {
		return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil))
	}
	v := new(big.Rat).SetInt64(minor)
	v.Quo(v, pow10(fromExp))
	if from != "INR" {
		r, err := parseRate(fromRate)
		if err != nil {
			return 0, err
		}
		v.Mul(v, r)
	}
	if to != "INR" {
		r, err := parseRate(toRate)
		if err != nil {
			return 0, err
		}
		v.Quo(v, r)
	}
	v.Mul(v, pow10(toExp))
	n := new(big.Int).Abs(v.Num())
	n.Mul(n, big.NewInt(2))
	n.Add(n, v.Denom())
	n.Quo(n, new(big.Int).Mul(v.Denom(), big.NewInt(2)))
	if v.Sign() < 0 {
		n.Neg(n)
	}
	if !n.IsInt64() {
		return 0, fmt.Errorf("invoice: converted value out of range")
	}
	return n.Int64(), nil
}

// inrAmounts converts a document's amounts to paise. ok is false while the
// FX rate is pending.
func inrAmounts(a tax.Amounts, currency, rate string) (tax.Amounts, bool, error) {
	if currency == "INR" {
		return a, true, nil
	}
	if rate == "" {
		return tax.Amounts{}, false, nil
	}
	var out tax.Amounts
	for _, c := range []struct {
		in  int64
		out *int64
	}{{a.Taxable, &out.Taxable}, {a.CGST, &out.CGST}, {a.SGST, &out.SGST}, {a.IGST, &out.IGST}} {
		v, err := ToINR(c.in, currency, rate)
		if err != nil {
			return tax.Amounts{}, false, err
		}
		*c.out = v
	}
	out.Total = out.Taxable + out.CGST + out.SGST + out.IGST
	return out, true, nil
}

// ErrManualRateKept is returned by SetFXRate when an fbil rate would replace a
// manual one: a rate somebody entered by hand always wins.
var ErrManualRateKept = errors.New("invoice: a manual rate exists for that day and is kept")

// maxHolidayLookback is how many calendar days before a date the last
// published rate may lie. Longer gaps are missing history, not holidays, and
// leave the invoice fx_pending.
const maxHolidayLookback = 7

// resolveFX finds the rate that applies to an IST date: the rate of that date,
// else, on a day nothing was published (a holiday), the last rate published
// before it (Rule 34 CGST: the reference rate on the date of supply; practice
// for non-publication days). The earlier rate is only used when it is at most
// maxHolidayLookback days old and a later one exists, because until then the
// day may still get its own. rateDate is the date the rate was published for;
// source is the stored source, followed by ":" and rateDate when that is not
// the date asked for (fbil:2026-11-20). ok is false while the rate is pending.
func resolveFX(ctx context.Context, q store.Queryer, org, currency, date string) (rate, rateDate, source string, ok bool, err error) {
	r, err := store.FXRateOnOrBefore(ctx, q, org, currency, date)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	if r.Date == date {
		return r.Rate, r.Date, r.Source, true, nil
	}
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "", "", "", false, err
	}
	if r.Date < d.AddDate(0, 0, -maxHolidayLookback).Format("2006-01-02") {
		return "", "", "", false, nil
	}
	later, err := store.HasFXRateAfter(ctx, q, org, currency, date)
	if err != nil || !later {
		return "", "", "", false, err
	}
	return r.Rate, r.Date, r.Source + ":" + r.Date, true, nil
}

// RateFor returns the rate that applies to an IST date (YYYY-MM-DD) under the
// holiday rule of resolveFX, and the date it was published for. ok is false
// when no rate applies yet.
func (s *Service) RateFor(ctx context.Context, currency, date string) (rate, rateDate string, ok bool, err error) {
	err = s.db.Read(ctx, func(q store.Querier) (err error) {
		rate, rateDate, _, ok, err = resolveFX(ctx, q, store.DefaultOrgID, currency, date)
		return
	})
	return
}

// SetFXRate records the RBI/FBIL reference rate (INR per 1 unit of currency)
// for an IST calendar date (YYYY-MM-DD). Invoices still fx_pending that this
// rate settles, those of that day and those of the holidays before the next
// published day, get the rate, lose the flag and are rendered again. A rate
// with source fbil never replaces a manual one (ErrManualRateKept).
func (s *Service) SetFXRate(ctx context.Context, actor audit.Actor, currency, date, rate, source string) error {
	if _, err := money.Exponent(currency); err != nil || currency == "INR" {
		return invalid("%q is not a foreign currency", currency)
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return invalid("date %q must be YYYY-MM-DD", date)
	}
	if _, err := parseRate(rate); err != nil {
		return err
	}
	if source != "manual" && source != "provider" && source != "fbil" {
		return invalid("source %q must be manual, provider or fbil", source)
	}
	return s.db.Write(ctx, func(tx store.Tx) error {
		now := s.now().UTC()
		if source == "fbil" {
			if old, err := store.GetFXRate(ctx, tx, store.DefaultOrgID, currency, date); err == nil && old.Source == "manual" {
				return ErrManualRateKept
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if err := store.UpsertFXRate(ctx, tx, store.FXRate{OrgID: store.DefaultOrgID, Currency: currency, Date: date, Rate: rate, Source: source}, now); err != nil {
			return err
		}
		pending, err := store.InvoicesPendingFX(ctx, tx, store.DefaultOrgID, currency)
		if err != nil {
			return err
		}
		for _, inv := range pending {
			r, _, src, ok, err := resolveFX(ctx, tx, store.DefaultOrgID, currency, inv.IssuedAt.In(tax.IST).Format("2006-01-02"))
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			flags := slices.DeleteFunc(slices.Clone(inv.Flags), func(f string) bool { return f == FlagFXPending })
			if err := store.SetInvoiceFX(ctx, tx, inv.ID, r, src, flags); err != nil {
				return err
			}
			if err := s.jobs.Enqueue(ctx, tx, jobs.Job{Kind: JobRender, Payload: map[string]string{"kind": kindInvoice, "id": inv.ID},
				DedupeKey: JobRender + ":fx:" + inv.ID}); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: store.DefaultOrgID, Actor: actor, Action: "fx_rate.set",
			Target: currency + "/" + date, After: map[string]string{"rate": rate, "source": source}})
	})
}
