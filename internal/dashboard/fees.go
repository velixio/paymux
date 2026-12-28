package dashboard

import (
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/store"
)

// feeTotals are the provider fees of a revenue view. They are built from the
// same converted rows, so providers, methods, types and periods each add up to Total.
type feeTotals struct {
	Total, NoFee int64
	TotalS, Rate string
	Excluded     []string // fees in currencies with no rate, formatted
	Providers    []feeRateRow
	Methods      []feeRateRow
	Types        []feeTypeRow
	lines        []feeLine
}

// feeRateRow is what one provider or payment method cost.
type feeRateRow struct {
	Name, GrossS, FeesS, Rate string
	Paid, NoFee               int64
	gross, fees               int64
}

type feeTypeRow struct {
	Group, Label, FeesS, Share, Rate string
	fees                             int64
}

// feeLine is one line of the CSV: a fee type of one provider in one slot.
type feeLine struct {
	row       store.FeeSeriesRow
	converted int64
}

// feeGroupLabel names the kind of a fee.
func feeGroupLabel(kind string) string {
	for _, g := range feeGroupLabels {
		if g.kind == kind {
			return g.label
		}
	}
	return "Other fees"
}

// sumFees converts the fee and account rows with inShown and totals them.
// gross is the revenue the fees are compared with.
func sumFees(fees []store.FeeSeriesRow, accounts []store.AccountSeriesRow, inShown func([]store.SeriesRow) ([]convRow, error), gross int64, currency string) (feeTotals, error) {
	var t feeTotals
	var paid int64
	providers, methods, types := map[string]*feeRateRow{}, map[string]*feeRateRow{}, map[string]*feeTypeRow{}
	row := func(m map[string]*feeRateRow, id, name string) *feeRateRow {
		if m[id] == nil {
			m[id] = &feeRateRow{Name: name}
		}
		return m[id]
	}
	rowsOf := func(id, name, method string) [2]*feeRateRow {
		return [2]*feeRateRow{row(providers, id, cmp.Or(name, "No provider")), row(methods, method, cmp.Or(methodLabel(method), "Not known"))}
	}
	for _, a := range accounts {
		rows, err := inShown([]store.SeriesRow{a.SeriesRow})
		if err != nil {
			return t, err
		}
		for _, r := range rows {
			for _, p := range rowsOf(a.AccountID, a.Account, a.Method) {
				p.gross += r.Gross
				p.Paid += a.Payments
				p.NoFee += a.NoFee
			}
			paid += a.Payments
			t.NoFee += a.NoFee
		}
	}
	for _, f := range fees {
		rows, err := inShown([]store.SeriesRow{f.SeriesRow})
		if err != nil {
			return t, err
		}
		for _, r := range rows {
			t.Total += r.Gross
			for _, p := range rowsOf(f.AccountID, f.Account, f.Method) {
				p.fees += r.Gross
			}
			group := feeGroupLabel(f.Kind)
			key := group + "\x00" + f.Label
			if types[key] == nil {
				types[key] = &feeTypeRow{Group: group, Label: f.Label}
			}
			types[key].fees += r.Gross
			t.lines = append(t.lines, feeLine{f, r.Gross})
		}
	}
	t.Providers, t.Methods = feeRates(providers, currency), feeRates(methods, currency)
	for _, x := range types {
		x.FeesS, x.Share, x.Rate = fmtSigned(x.fees, currency), analyticsRate(x.fees, t.Total), analyticsRate(x.fees, gross)
		t.Types = append(t.Types, *x)
	}
	slices.SortFunc(t.Types, func(a, b feeTypeRow) int {
		return cmp.Or(cmp.Compare(b.fees, a.fees), cmp.Compare(a.Group, b.Group), cmp.Compare(a.Label, b.Label))
	})
	t.TotalS, t.Rate = fmtSigned(t.Total, currency), analyticsRate(t.Total, gross)
	if t.Total == 0 && t.NoFee > 0 && t.NoFee == paid {
		t.TotalS, t.Rate = "Not reported", ""
	}
	return t, nil
}

// feeRates formats the rows that have money in them, the costliest first.
func feeRates(m map[string]*feeRateRow, currency string) []feeRateRow {
	var out []feeRateRow
	for _, p := range m {
		if p.gross == 0 && p.fees == 0 {
			continue
		}
		p.GrossS, p.FeesS, p.Rate = fmtSigned(p.gross, currency), fmtSigned(p.fees, currency), analyticsRate(p.fees, p.gross)
		if p.fees == 0 && p.NoFee > 0 && p.NoFee == p.Paid {
			p.FeesS, p.Rate = "Not reported", "—"
		}
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b feeRateRow) int {
		return cmp.Or(cmp.Compare(b.fees, a.fees), cmp.Compare(b.gross, a.gross), cmp.Compare(a.Name, b.Name))
	})
	return out
}

func (d *Dashboard) routesFees() {
	d.mux.HandleFunc("GET "+prefix+"/fees", d.authed(authz.PaymentRead, d.feesPage))
	d.mux.HandleFunc("GET "+prefix+"/fees.csv", d.authed(authz.PaymentRead, d.feesCSV))
}

// feesData is the revenue view with its links pointing at the Fees page.
func (d *Dashboard) feesData(ctx context.Context, w http.ResponseWriter, r *http.Request, s *session) (revenueView, bool) {
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return revenueView{}, false
	}
	v, bad, err := d.revenueData(ctx, r, s, org, d.mode(r, s))
	if err != nil {
		d.fail(w, err)
		return v, false
	}
	if bad != "" {
		badRequest(w, bad)
		return v, false
	}
	for i := range v.Presets {
		v.Presets[i].Href = strings.Replace(v.Presets[i].Href, prefix+"/overview?", prefix+"/fees?", 1)
	}
	v.CSVHref = strings.Replace(v.CSVHref, prefix+"/overview/revenue.csv?", prefix+"/fees.csv?", 1)
	return v, true
}

func (d *Dashboard) feesPage(w http.ResponseWriter, r *http.Request, s *session) {
	rev, ok := d.feesData(r.Context(), w, r, s)
	if !ok {
		return
	}
	v := d.shell(r, s, "fees", "Fees")
	v.Revenue = rev
	d.render(w, http.StatusOK, "dash_fees", v)
}

// feesCSV has a line per day (or hour), provider, fee type and native
// currency, with the amount in the report's currency beside it.
func (d *Dashboard) feesCSV(w http.ResponseWriter, r *http.Request, s *session) {
	v, ok := d.feesData(r.Context(), w, r, s)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="fees-%s-%s.csv"`, v.Query.Range, v.Currency))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"start", "provider", "method", "fee_group", "fee", "currency", "amount", "report_currency", "report_amount"})
	for _, l := range v.Fees.lines {
		_ = cw.Write([]string{v.slotStart(l.row.Slot).Format(time.RFC3339), analyticsCSVSafe(l.row.Account), analyticsCSVSafe(l.row.Method), feeGroupLabel(l.row.Kind), analyticsCSVSafe(l.row.Label),
			l.row.Currency, majorUnits(l.row.Gross, l.row.Currency), v.Currency, majorUnits(l.converted, v.Currency)})
	}
	cw.Flush()
}
