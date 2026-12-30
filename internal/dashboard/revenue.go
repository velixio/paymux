package dashboard

import (
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/velixio/paymux/internal/fxmarket"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

// revenueQuery is the parsed, resolved query of the overview revenue chart.
type revenueQuery struct {
	Range    string // today|yesterday|7d|30d|month|lastmonth|3m|6m|12m|ytd|all|custom; default month
	Bucket   string // auto|hour|day|week|month|quarter; default auto
	App      string
	Currency string    // "" = the default_currency setting, else the default rule (spec §6); an ISO code is a native view
	From, To time.Time // resolved, local midnight boundaries; To is exclusive
}

var (
	revenueRanges = []struct{ ID, Label string }{{"today", "Today"}, {"yesterday", "Yesterday"}, {"7d", "7D"}, {"30d", "30D"},
		{"month", "This month"}, {"lastmonth", "Last month"}, {"3m", "3M"}, {"6m", "6M"},
		{"12m", "12M"}, {"ytd", "YTD"}, {"all", "All time"}}
)

// parseRevenueQuery resolves the URL query against now in loc. first is the
// time of the earliest ledger entry (hasFirst false when there is none); it
// anchors the all-time range.
func parseRevenueQuery(v url.Values, now time.Time, loc *time.Location, first time.Time, hasFirst bool) (revenueQuery, error) {
	rq := revenueQuery{Range: v.Get("range"), Bucket: v.Get("bucket"), App: v.Get("app"), Currency: v.Get("currency")}
	if rq.Range == "" {
		rq.Range = "month"
	}
	if rq.Bucket == "" {
		rq.Bucket = "auto"
	}
	switch rq.Bucket {
	case "auto", "hour", "day", "week", "month", "quarter":
	default:
		return rq, fmt.Errorf("unknown bucket %q", rq.Bucket)
	}
	if rq.Currency != "" && !currencyRE.MatchString(rq.Currency) {
		return rq, fmt.Errorf("currency %q must be a three-letter code", rq.Currency)
	}
	n := now.In(loc)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	rq.To = today.AddDate(0, 0, 1)
	switch rq.Range {
	case "today":
		rq.From = today
	case "yesterday":
		rq.From, rq.To = today.AddDate(0, 0, -1), today
	case "7d":
		rq.From = rq.To.AddDate(0, 0, -7)
	case "30d":
		rq.From = rq.To.AddDate(0, 0, -30)
	case "month":
		rq.From = time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, loc)
	case "lastmonth":
		rq.To = time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, loc)
		rq.From = rq.To.AddDate(0, -1, 0)
	case "3m":
		rq.From = rq.To.AddDate(0, -3, 0)
	case "6m":
		rq.From = rq.To.AddDate(0, -6, 0)
	case "12m":
		rq.From = rq.To.AddDate(-1, 0, 0)
	case "ytd":
		rq.From = time.Date(n.Year(), 1, 1, 0, 0, 0, 0, loc)
	case "all":
		if !hasFirst {
			rq.From, rq.To = today, today
			break
		}
		f := first.In(loc)
		rq.From = time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, loc)
	case "custom":
		from, err := time.ParseInLocation("2006-01-02", v.Get("from"), loc)
		if err != nil {
			return rq, fmt.Errorf("from must be YYYY-MM-DD")
		}
		to, err := time.ParseInLocation("2006-01-02", v.Get("to"), loc)
		if err != nil {
			return rq, fmt.Errorf("to must be YYYY-MM-DD")
		}
		if to.Before(from) {
			return rq, fmt.Errorf("from must not be after to")
		}
		// The ledger cannot reach before 2000, and nothing happens later than
		// next year; this keeps the window (and its series) bounded.
		if from.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, loc)) || to.After(today.AddDate(1, 0, 0)) {
			return rq, fmt.Errorf("range out of bounds: from 2000-01-01 to one year ahead")
		}
		rq.From, rq.To = from, to.AddDate(0, 0, 1)
	default:
		return rq, fmt.Errorf("unknown range %q", rq.Range)
	}
	return rq, nil
}

// autoBucket is the bucket used when none is asked for (spec §6).
func autoBucket(rangeID string, from, to time.Time) string {
	switch rangeID {
	case "today", "yesterday":
		return "hour"
	case "7d", "30d", "month", "lastmonth":
		return "day"
	case "3m", "6m":
		return "week"
	case "12m", "ytd":
		return "month"
	case "all":
		if from.AddDate(0, 36, 0).Before(to) {
			return "quarter"
		}
		return "month"
	}
	// custom: by length
	days := int(to.Sub(from).Hours() / 24)
	switch {
	case days <= 1:
		return "hour"
	case days <= 45:
		return "day"
	case days <= 200:
		return "week"
	}
	return autoBucket("all", from, to)
}

// bucketStart is the start of the bucket containing t in loc. Weeks start on
// Monday, quarters on Jan, Apr, Jul and Oct 1.
func bucketStart(t time.Time, bucket string, loc *time.Location) time.Time {
	t = t.In(loc)
	y, m, d := t.Date()
	switch bucket {
	case "hour":
		return time.Date(y, m, d, t.Hour(), 0, 0, 0, loc)
	case "week":
		back := (int(t.Weekday()) + 6) % 7
		return time.Date(y, m, d-back, 0, 0, 0, 0, loc)
	case "month":
		return time.Date(y, m, 1, 0, 0, 0, 0, loc)
	case "quarter":
		return time.Date(y, m-(m-1)%3, 1, 0, 0, 0, 0, loc)
	}
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

type revenuePoint struct {
	Start                                  time.Time
	Label                                  string
	Gross, Refunds, PrevGross, PrevRefunds int64
	Fees, PrevFees                         int64
	StartS, GrossS, RefundsS, FeesS, KeptS string // RFC 3339 start and formatted amounts, for the template and CSV
	FeeRate                                string
}

type revenuePreset struct {
	ID, Label, Href string
	Current         bool
}

type revenueCurrencyTotal struct {
	Currency, GrossS, RefundsS, NetS string
}

// revenueCountry is one row of the Overview's top countries: the gross of the
// buyers of one country, or of all the countries not listed (no Href).
type revenueCountry struct {
	Label, GrossS, Href string
	Paid, Gross         int64
	Width               int
}

// topCountries is how many countries the Overview lists before the rest.
const topCountries = 5

type revenueView struct {
	Countries                 []revenueCountry
	Query                     revenueQuery
	Bucket                    string   // the bucket in use (auto resolved)
	Currency                  string   // currency of the amounts shown
	Exp                       int      // its minor-unit exponent
	DefaultCurrency           string   // the default_currency setting; "" when off
	Converted                 bool     // other currencies were converted into Currency; native views are always false
	Estimated                 bool     // some conversion used a non-same-day rate
	MarketRates               bool     // some conversion used an indicative market rate
	Excluded                  []string // what the currencies left out for want of a rate amounted to, formatted
	PrevExcluded              []string // the same for the previous period, which the change figures compare against
	Points                    []revenuePoint
	Gross, Refunds            int64
	Kept                      int64 // gross less refunds and provider fees
	Fees                      feeTotals
	slotStart                 func(slot int64) time.Time
	GrossS, RefundsS, KeptS   string
	GrossChange, KeptChange   string
	RefundsChange, FeesChange string
	Currencies                []string
	CurrencyTotals            []revenueCurrencyTotal
	Presets                   []revenuePreset
	Apps                      []appOpt
	CSVHref                   string
	FromS, ToS                string // custom range inputs, YYYY-MM-DD (To inclusive)
}

// revenue builds the revenue chart data of one org and mode.
func (d *Dashboard) revenue(ctx context.Context, q store.Querier, org, mode string, appIDs []string, rq revenueQuery, loc *time.Location) (revenueView, error) {
	v := revenueView{Query: rq, Bucket: rq.Bucket}
	if v.Bucket == "auto" {
		v.Bucket = autoBucket(rq.Range, rq.From, rq.To)
	}
	if v.Bucket == "hour" && rq.To.Sub(rq.From) > 7*24*time.Hour {
		v.Bucket = "day" // an hourly series over weeks is unreadable and large
	}
	v.Bucket = capBucket(rq.From, rq.To, v.Bucket, loc)
	hourly := v.Bucket == "hour"
	_, off := rq.From.In(loc).Zone()

	var rows, prevRows []store.SeriesRow
	var countryRows []store.CountrySeriesRow
	var feeRows, prevFeeRows []store.FeeSeriesRow
	var accountRows []store.AccountSeriesRow
	prevFrom := rq.From
	if rq.To.After(rq.From) {
		days := int(math.Round(rq.To.Sub(rq.From).Hours() / 24))
		prevFrom = rq.From.AddDate(0, 0, -days)
		if rq.Range == "lastmonth" {
			prevFrom = rq.From.AddDate(0, -1, 0) // the whole month before, not the same number of days
		}
		f := store.SeriesFilter{OrgID: org, Mode: mode, AppID: rq.App, AppIDs: appIDs, From: rq.From, To: rq.To, Hourly: hourly, OffsetSeconds: off}
		var err error
		if rows, err = store.LedgerSeries(ctx, q, f); err != nil {
			return v, err
		}
		if countryRows, err = store.CountryLedgerSeries(ctx, q, f); err != nil {
			return v, err
		}
		if feeRows, err = store.FeeSeries(ctx, q, f); err != nil {
			return v, err
		}
		if accountRows, err = store.AccountLedgerSeries(ctx, q, f); err != nil {
			return v, err
		}
		f.From, f.To = prevFrom, rq.From
		if prevRows, err = store.LedgerSeries(ctx, q, f); err != nil {
			return v, err
		}
		if prevFeeRows, err = store.FeeSeries(ctx, q, f); err != nil {
			return v, err
		}
	}

	// Revenue stays in its native currency unless the org opted into a default
	// currency and no single currency was asked for. Converted totals depend on
	// stored (and potentially stale) FX rates rather than the provider's
	// settlement, so the page says when they are used.
	present := map[string]bool{}
	for _, r := range rows {
		present[r.Currency] = true
	}
	target, err := defaultCurrency(ctx, q, org)
	if err != nil {
		return v, err
	}
	v.DefaultCurrency = target
	shown := rq.Currency
	convert := shown == "" && target != ""
	if convert {
		shown = target
	}
	if shown == "" {
		if present["USD"] {
			shown = "USD"
		} else {
			activity := map[string]int64{}
			for _, r := range rows {
				activity[r.Currency] += abs64(r.Gross) + abs64(r.Refunds)
			}
			for currency, amount := range activity {
				if shown == "" || amount > activity[shown] || amount == activity[shown] && currency < shown {
					shown = currency
				}
			}
		}
		if shown == "" {
			shown = "USD"
		}
	}
	v.Currency = shown
	v.Exp = 2
	if e, err := money.Exponent(shown); err == nil {
		v.Exp = e
	}
	v.slotStart = func(slot int64) time.Time { return slotTime(slot, hourly, off, loc) }
	feeSeries, prevFeeSeries := seriesOf(feeRows), seriesOf(prevFeeRows)
	cur, prev := native(rows, shown), native(prevRows, shown)
	prevFees := native(prevFeeSeries, shown)
	inShown := func(rows []store.SeriesRow) ([]convRow, error) { return native(rows, shown), nil }
	if convert {
		c, err := newFXConverter(ctx, q, org, target, slices.Concat(rows, prevRows, feeSeries, prevFeeSeries), func(slot int64) string {
			return slotTime(slot, hourly, off, loc).Format("2006-01-02")
		})
		if err != nil {
			return v, err
		}
		var excluded, prevExcluded map[string]convRow
		if cur, excluded, err = c.convert(rows); err != nil {
			return v, err
		}
		if prev, prevExcluded, err = c.convert(prevRows); err != nil {
			return v, err
		}
		_, feesExcluded, err := c.convert(feeSeries)
		if err != nil {
			return v, err
		}
		for _, currency := range sortedKeys(feesExcluded) {
			v.Fees.Excluded = append(v.Fees.Excluded, fmtMoney(feesExcluded[currency].Gross, currency))
		}
		if prevFees, _, err = c.convert(prevFeeSeries); err != nil {
			return v, err
		}
		for _, currency := range sortedKeys(excluded) {
			v.Excluded = append(v.Excluded, fmtExcluded(excluded[currency], currency))
		}
		for _, currency := range sortedKeys(prevExcluded) {
			v.PrevExcluded = append(v.PrevExcluded, fmtExcluded(prevExcluded[currency], currency))
		}
		v.Converted, v.Estimated, v.MarketRates = c.foreign, c.estimated, c.market
		inShown = func(rows []store.SeriesRow) ([]convRow, error) {
			out, _, err := c.convert(rows)
			return out, err
		}
	}

	var gross int64
	for _, r := range cur {
		gross += r.Gross
	}
	feesExcluded := v.Fees.Excluded
	if v.Fees, err = sumFees(feeRows, accountRows, inShown, gross, shown); err != nil {
		return v, err
	}
	v.Fees.Excluded = feesExcluded

	// Points.
	if rq.To.After(rq.From) {
		idx := map[int64]int{}
		for s := bucketStart(rq.From, v.Bucket, loc); s.Before(rq.To); s = nextBucket(s, v.Bucket) {
			idx[s.Unix()] = len(v.Points)
			v.Points = append(v.Points, revenuePoint{Start: s, Label: bucketLabel(s, v.Bucket, rq)})
		}
		for _, r := range cur {
			if i, ok := idx[bucketStart(slotTime(r.Slot, hourly, off, loc), v.Bucket, loc).Unix()]; ok {
				v.Points[i].Gross += r.Gross
				v.Points[i].Refunds += r.Refunds
			}
		}
		for _, l := range v.Fees.lines {
			if i, ok := idx[bucketStart(v.slotStart(l.row.Slot), v.Bucket, loc).Unix()]; ok {
				v.Points[i].Fees += l.converted
			}
		}
		pidx := map[int64]int{}
		n := 0
		for s := bucketStart(prevFrom, v.Bucket, loc); s.Before(rq.From); s = nextBucket(s, v.Bucket) {
			pidx[s.Unix()] = n
			n++
		}
		for _, r := range prev {
			if i, ok := pidx[bucketStart(slotTime(r.Slot, hourly, off, loc), v.Bucket, loc).Unix()]; ok && i < len(v.Points) {
				v.Points[i].PrevGross += r.Gross
				v.Points[i].PrevRefunds += r.Refunds
			}
		}
		for _, r := range prevFees {
			if i, ok := pidx[bucketStart(v.slotStart(r.Slot), v.Bucket, loc).Unix()]; ok && i < len(v.Points) {
				v.Points[i].PrevFees += r.Gross
			}
		}
	}
	var pg, pr, pf int64
	for _, r := range cur {
		v.Gross += r.Gross
		v.Refunds += r.Refunds
	}
	for _, r := range prev {
		pg += r.Gross
		pr += r.Refunds
	}
	for _, r := range prevFees {
		pf += r.Gross
	}
	v.Kept = v.Gross - v.Refunds - v.Fees.Total
	if v.Countries, err = revenueCountries(countryRows, inShown, v.Gross, shown, rq); err != nil {
		return v, err
	}
	v.GrossChange, v.RefundsChange = pctChange(v.Gross, pg), pctChange(v.Refunds, pr)
	v.FeesChange, v.KeptChange = pctChange(v.Fees.Total, pf), pctChange(v.Kept, pg-pr-pf)
	v.GrossS, v.RefundsS, v.KeptS = fmtSigned(v.Gross, shown), fmtSigned(v.Refunds, shown), fmtSigned(v.Kept, shown)
	for i := range v.Points {
		p := &v.Points[i]
		p.StartS = p.Start.Format(time.RFC3339)
		p.GrossS, p.RefundsS = fmtSigned(p.Gross, shown), fmtSigned(p.Refunds, shown)
		p.FeesS, p.KeptS = fmtSigned(p.Fees, shown), fmtSigned(p.Gross-p.Refunds-p.Fees, shown)
		p.FeeRate = analyticsRate(p.Fees, p.Gross)
	}

	// Pickers and links.
	present[shown] = shown != ""
	v.Currencies = sortedKeys(present)
	totals := map[string][2]int64{}
	for _, r := range rows {
		t := totals[r.Currency]
		t[0] += r.Gross
		t[1] += r.Refunds
		totals[r.Currency] = t
	}
	for _, currency := range sortedKeys(totals) {
		t := totals[currency]
		v.CurrencyTotals = append(v.CurrencyTotals, revenueCurrencyTotal{
			Currency: currency,
			GrossS:   fmtSigned(t[0], currency),
			RefundsS: fmtSigned(t[1], currency),
			NetS:     fmtSigned(t[0]-t[1], currency),
		})
	}
	v.FromS, v.ToS = rq.From.Format("2006-01-02"), rq.To.AddDate(0, 0, -1).Format("2006-01-02")
	for _, p := range revenueRanges {
		qv := url.Values{"range": {p.ID}}
		if rq.App != "" {
			qv.Set("app", rq.App)
		}
		if rq.Currency != "" {
			qv.Set("currency", rq.Currency)
		}
		v.Presets = append(v.Presets, revenuePreset{ID: p.ID, Label: p.Label, Href: prefix + "/overview?" + qv.Encode(), Current: p.ID == rq.Range})
	}
	qv := url.Values{"range": {rq.Range}}
	if rq.Bucket != "auto" {
		qv.Set("bucket", rq.Bucket)
	}
	if rq.App != "" {
		qv.Set("app", rq.App)
	}
	if rq.Currency != "" {
		qv.Set("currency", rq.Currency)
	}
	if rq.Range == "custom" {
		qv.Set("from", v.FromS)
		qv.Set("to", v.ToS)
	}
	v.CSVHref = prefix + "/overview/revenue.csv?" + qv.Encode()
	return v, nil
}

// revenueCountries ranks the countries by gross, converted as the revenue is,
// and puts those after the first topCountries in one last row, so that the rows
// add up to gross.
func revenueCountries(rows []store.CountrySeriesRow, inShown func([]store.SeriesRow) ([]convRow, error), gross int64, currency string, rq revenueQuery) ([]revenueCountry, error) {
	var out []revenueCountry
	for len(rows) > 0 {
		code, n := rows[0].Country, 0
		c := revenueCountry{Label: countryName(code)}
		for ; n < len(rows) && rows[n].Country == code; n++ {
			one, err := inShown([]store.SeriesRow{rows[n].SeriesRow})
			if err != nil {
				return nil, err
			}
			for _, r := range one {
				c.Gross += r.Gross
				c.Paid += rows[n].Payments
			}
		}
		rows = rows[n:]
		if c.Gross == 0 {
			continue // only refunds, or a currency with no rate
		}
		qv := url.Values{"range": {rq.Range}, "country": {code}}
		if rq.App != "" {
			qv.Set("app", rq.App)
		}
		if rq.Currency != "" {
			qv.Set("currency", rq.Currency)
		}
		if rq.Range == "custom" {
			qv.Set("from", rq.From.Format("2006-01-02"))
			qv.Set("to", rq.To.AddDate(0, 0, -1).Format("2006-01-02"))
		}
		c.Href = prefix + "/analytics?" + qv.Encode()
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b revenueCountry) int {
		return cmp.Or(cmp.Compare(b.Gross, a.Gross), cmp.Compare(a.Label, b.Label))
	})
	if len(out) > topCountries+1 {
		rest := revenueCountry{Label: fmt.Sprintf("%d other countries", len(out)-topCountries), Gross: gross}
		for i, c := range out {
			if i < topCountries {
				rest.Gross -= c.Gross
			} else {
				rest.Paid += c.Paid
			}
		}
		out = append(out[:topCountries], rest)
	}
	top := int64(0)
	for _, c := range out {
		top = max(top, c.Gross)
	}
	for i := range out {
		out[i].GrossS, out[i].Width = fmtSigned(out[i].Gross, currency), analyticsPercent(out[i].Gross, top)
	}
	return out, nil
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// seriesOf is the plain series of fee rows.
func seriesOf(rows []store.FeeSeriesRow) []store.SeriesRow {
	out := make([]store.SeriesRow, len(rows))
	for i, r := range rows {
		out[i] = r.SeriesRow
	}
	return out
}

// native is the rows of one currency, unconverted.
func native(rows []store.SeriesRow, currency string) []convRow {
	var out []convRow
	for _, r := range rows {
		if r.Currency == currency {
			out = append(out, convRow{Slot: r.Slot, Gross: r.Gross, Refunds: r.Refunds})
		}
	}
	return out
}

// convRow is a normalized series row in one native currency.
type convRow struct {
	Slot           int64
	Gross, Refunds int64
}

// defaultCurrency is the org's default_currency setting; "" when off.
func defaultCurrency(ctx context.Context, q store.Querier, org string) (string, error) {
	val, err := settings.ResolveOrgWith(ctx, q, org, "default_currency")
	if err != nil {
		return "", err
	}
	var code string
	if err := val.Decode(&code); err != nil {
		return "", err
	}
	if code == "off" {
		return "", nil
	}
	return code, nil
}

// marketSource marks a market rate among the rates an fxConverter holds.
const marketSource = "market"

// fxConverter turns series rows of any currency into one currency, using the
// rates (INR per unit) of each row's day: the org's stored rate, else the
// indicative market rate. This is display only; invoices read fx_rates alone.
type fxConverter struct {
	to        string
	rates     map[string][]store.FXRate // by currency, oldest date first
	slotDate  func(slot int64) string
	foreign   bool // some row was in another currency
	estimated bool // some conversion used a non-same-day rate
	market    bool // some conversion used a market rate
}

// newFXConverter loads the rates needed to convert rows into to.
func newFXConverter(ctx context.Context, q store.Querier, org, to string, rows []store.SeriesRow, slotDate func(int64) string) (*fxConverter, error) {
	c := &fxConverter{to: to, rates: map[string][]store.FXRate{}, slotDate: slotDate}
	provider, err := fxmarket.Selected(ctx, q, org)
	if err != nil {
		return nil, err
	}
	useMarket := provider != fxmarket.Off
	load := func(currency string) error {
		if _, ok := c.rates[currency]; ok || currency == "INR" {
			return nil
		}
		stored, err := store.ListFXRatesFor(ctx, q, org, currency)
		if err != nil {
			return err
		}
		var market []store.MarketRate
		if useMarket {
			if market, err = store.ListMarketRatesFor(ctx, q, currency); err != nil {
				return err
			}
		}
		c.rates[currency] = mergeRates(stored, market)
		return nil
	}
	if err := load(to); err != nil {
		return nil, err
	}
	for _, r := range rows {
		if err := load(r.Currency); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// mergeRates combines one currency's rates, oldest date first. A stored rate
// wins over a market rate of the same day.
func mergeRates(stored []store.FXRate, market []store.MarketRate) []store.FXRate {
	out := slices.Clone(stored)
	for _, m := range market {
		if !slices.ContainsFunc(stored, func(r store.FXRate) bool { return r.Date == m.Date }) {
			out = append(out, store.FXRate{Currency: m.Currency, Date: m.Date, Rate: m.Rate, Source: marketSource})
		}
	}
	slices.SortFunc(out, func(a, b store.FXRate) int { return cmp.Compare(a.Date, b.Date) })
	return out
}

// rate finds a currency's rate for date: that day's, else the latest earlier
// one, else the earliest later one. The last two are estimates. ok is false
// when the currency cannot be converted at all.
func (c *fxConverter) rate(currency, date string) (rate store.FXRate, exact, ok bool) {
	if currency == "INR" {
		return store.FXRate{}, true, true
	}
	if _, err := money.Exponent(currency); err != nil {
		return store.FXRate{}, false, false
	}
	rates := c.rates[currency]
	if len(rates) == 0 {
		return store.FXRate{}, false, false
	}
	i, found := slices.BinarySearchFunc(rates, date, func(r store.FXRate, d string) int { return cmp.Compare(r.Date, d) })
	switch {
	case found:
		return rates[i], true, true
	case i > 0:
		return rates[i-1], false, true
	}
	return rates[0], false, true
}

// convert turns rows into the target currency. Currencies with no usable rate
// are left out and reported in excluded (their gross and refunds).
func (c *fxConverter) convert(rows []store.SeriesRow) (out []convRow, excluded map[string]convRow, err error) {
	excluded = map[string]convRow{}
	for _, r := range rows {
		if r.Currency == c.to {
			out = append(out, convRow{Slot: r.Slot, Gross: r.Gross, Refunds: r.Refunds})
			continue
		}
		c.foreign = true
		date := c.slotDate(r.Slot)
		fromRate, fromExact, fromOK := c.rate(r.Currency, date)
		toRate, toExact, toOK := c.rate(c.to, date)
		if !fromOK || !toOK {
			x := excluded[r.Currency]
			x.Gross += r.Gross
			x.Refunds += r.Refunds
			excluded[r.Currency] = x
			continue
		}
		gross, err := invoice.ConvertMinor(r.Gross, r.Currency, fromRate.Rate, c.to, toRate.Rate)
		if err != nil {
			return nil, nil, err
		}
		refunds, err := invoice.ConvertMinor(r.Refunds, r.Currency, fromRate.Rate, c.to, toRate.Rate)
		if err != nil {
			return nil, nil, err
		}
		c.estimated = c.estimated || !fromExact || !toExact
		c.market = c.market || fromRate.Source == marketSource || toRate.Source == marketSource
		out = append(out, convRow{Slot: r.Slot, Gross: gross, Refunds: refunds})
	}
	return out, excluded, nil
}

// fmtExcluded describes what a left-out currency amounted to.
func fmtExcluded(x convRow, currency string) string {
	switch {
	case x.Refunds == 0:
		return fmtMoney(x.Gross, currency)
	case x.Gross == 0:
		return fmtMoney(x.Refunds, currency) + " refunded"
	}
	return fmtMoney(x.Gross, currency) + " (" + fmtMoney(x.Refunds, currency) + " refunded)"
}

// slotTime is the local start of a LedgerSeries slot.
func slotTime(slot int64, hourly bool, off int, loc *time.Location) time.Time {
	if hourly {
		return time.UnixMilli(slot*3_600_000 - int64(off)*1000).In(loc)
	}
	u := time.UnixMilli(slot * 86_400_000).UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, loc)
}

const maxPoints = 400

// capBucket steps the bucket up (hour, day, week, month, quarter) until the
// window has at most maxPoints buckets. Quarter is never capped.
func capBucket(from, to time.Time, bucket string, loc *time.Location) string {
	order := []string{"hour", "day", "week", "month", "quarter"}
	i := slices.Index(order, bucket)
	for ; i >= 0 && i < len(order)-1; i++ {
		n := 0
		for s := bucketStart(from, order[i], loc); s.Before(to) && n <= maxPoints; s = nextBucket(s, order[i]) {
			n++
		}
		if n <= maxPoints {
			return order[i]
		}
	}
	if i >= 0 {
		return order[i]
	}
	return bucket
}

func nextBucket(t time.Time, bucket string) time.Time {
	switch bucket {
	case "hour":
		return t.Add(time.Hour)
	case "week":
		return t.AddDate(0, 0, 7)
	case "month":
		return t.AddDate(0, 1, 0)
	case "quarter":
		return t.AddDate(0, 3, 0)
	}
	return t.AddDate(0, 0, 1)
}

func bucketLabel(t time.Time, bucket string, rq revenueQuery) string {
	switch bucket {
	case "hour":
		return t.Format("15:04")
	case "month":
		return t.Format("Jan 2006")
	case "quarter":
		return fmt.Sprintf("Q%d %d", (int(t.Month())-1)/3+1, t.Year())
	}
	if rq.From.Year() != rq.To.AddDate(0, 0, -1).Year() {
		return t.Format("2 Jan 2006")
	}
	return t.Format("2 Jan")
}

// pctChange is "+12.4%" or "−3.0%"; "" when the previous value is zero.
func pctChange(cur, prev int64) string {
	if prev == 0 {
		return ""
	}
	p := math.Round(float64(cur-prev)/math.Abs(float64(prev))*1000) / 10
	if p < 0 {
		return fmt.Sprintf("−%.1f%%", -p)
	}
	return fmt.Sprintf("+%.1f%%", p)
}

// fmtSigned is fmtMoney for values that may be negative (a net).
func fmtSigned(minor int64, currency string) string {
	if minor < 0 {
		return "-" + fmtMoney(-minor, currency)
	}
	return fmtMoney(minor, currency)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// revenueData parses the request query and builds the view. bad is a message
// for a 400 response.
func (d *Dashboard) revenueData(ctx context.Context, r *http.Request, s *session, org, mode string) (v revenueView, bad string, err error) {
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		first, hasFirst, err := store.FirstLedgerAt(ctx, q, org, mode, s.appIDs())
		if err != nil {
			return err
		}
		loc := d.location() // once, so one view never mixes two zones
		rq, perr := parseRevenueQuery(r.URL.Query(), d.o.Now(), loc, first, hasFirst)
		if perr != nil {
			bad = perr.Error()
			return nil
		}
		apps, err := store.ListAppsInMode(ctx, q, org, mode)
		if err != nil {
			return err
		}
		apps = s.visibleApps(apps)
		known := rq.App == ""
		var opts []appOpt
		for _, a := range apps {
			opts = append(opts, appOpt{ID: a.ID, Name: a.Name})
			known = known || a.ID == rq.App
		}
		if !known {
			bad = "unknown app"
			return nil
		}
		if v, err = d.revenue(ctx, q, org, mode, s.appIDs(), rq, loc); err != nil {
			return err
		}
		v.Apps = opts
		return nil
	})
	return v, bad, err
}

func (d *Dashboard) revenueCSV(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	v, bad, err := d.revenueData(ctx, r, s, org, d.mode(r, s))
	if err != nil {
		d.fail(w, err)
		return
	}
	if bad != "" {
		badRequest(w, bad)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="revenue-%s-%s.csv"`, v.Query.Range, v.Currency))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"start", "label", "currency", "gross", "refunds", "net", "fees", "kept"})
	for _, p := range v.Points {
		_ = cw.Write([]string{p.StartS, p.Label, v.Currency, majorUnits(p.Gross, v.Currency), majorUnits(p.Refunds, v.Currency), majorUnits(p.Gross-p.Refunds, v.Currency),
			majorUnits(p.Fees, v.Currency), majorUnits(p.Gross-p.Refunds-p.Fees, v.Currency)})
	}
	cw.Flush()
}

// majorUnits renders minor units as a plain decimal such as "-120.00".
func majorUnits(minor int64, currency string) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	out, err := money.FormatDecimal(minor, currency)
	if err != nil {
		return fmt.Sprint(minor)
	}
	return sign + out
}
