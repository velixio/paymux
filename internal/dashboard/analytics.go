package dashboard

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/store"
)

type analyticsQuery struct {
	revenueQuery
	Country string
}

type analyticsPoint struct {
	Label, StartS                              string
	Created, Paid, Failed, Waiting, Incomplete int64
	CreatedWidth, PaidWidth, FailedWidth       int
}

// analyticsCountry is an option of the country filter.
type analyticsCountry struct{ Code, Name string }

type analyticsCountryRow struct {
	Code, Label, PaidAmount, RefundedAmount, SuccessRate, RefundRate, Href, PaymentsHref string
	Created, Paid, Failed, Waiting, Incomplete                                           int64
	Width                                                                                int
}

type analyticsDimensionRow struct {
	Key, Label, SuccessRate string
	Attempts, Paid, Failed  int64
}

type analyticsFailureRow struct {
	Code, Message string
	Count         int64
}

type analyticsView struct {
	Query analyticsQuery

	FromS, ToS, Bucket, Currency string
	Apps                         []appOpt
	Currencies                   []string
	Countries                    []analyticsCountry
	Presets                      []revenuePreset
	Points                       []analyticsPoint
	CountryRows                  []analyticsCountryRow
	Providers, Methods           []analyticsDimensionRow
	Failures                     []analyticsFailureRow
	CountriesCSV                 string
	Href                         string

	Created, Paid, Failed, Waiting, Incomplete int64
	CreatedChange, PaidChange, FailedChange    string
	SuccessRate, PreviousSuccessRate           string
	PaidAmount, RefundedAmount                 string

	// DefaultCurrency is the default_currency setting; "" when off. Converted
	// says that amounts of every currency are added up in it, Estimated that a
	// day had no rate of its own, and Excluded names what has no rate at all.
	DefaultCurrency      string
	Converted, Estimated bool
	Excluded             []string
}

// convertAnalytics puts each country's amounts into the default currency at the
// daily rates Overview uses.
func convertAnalytics(ctx context.Context, q store.Querier, v *analyticsView, filter store.AnalyticsFilter, org string, countries []store.CountryOutcome, loc *time.Location) error {
	amounts, err := store.CountryAmounts(ctx, q, filter)
	if err != nil {
		return err
	}
	rows := make([]store.SeriesRow, len(amounts))
	for i, a := range amounts {
		rows[i] = a.SeriesRow
	}
	conv, err := newFXConverter(ctx, q, org, v.DefaultCurrency, rows, func(slot int64) string {
		return slotTime(slot, false, filter.OffsetSeconds, loc).Format("2006-01-02")
	})
	if err != nil {
		return err
	}
	_, excluded, err := conv.convert(rows)
	if err != nil {
		return err
	}
	for _, currency := range sortedKeys(excluded) {
		v.Excluded = append(v.Excluded, fmtExcluded(excluded[currency], currency))
	}
	byCountry := map[string]convRow{}
	for i, a := range amounts {
		one, _, err := conv.convert(rows[i : i+1])
		if err != nil {
			return err
		}
		for _, r := range one {
			sum := byCountry[a.Country]
			sum.Gross, sum.Refunds = sum.Gross+r.Gross, sum.Refunds+r.Refunds
			byCountry[a.Country] = sum
		}
	}
	for i := range countries {
		sum := byCountry[countries[i].Country]
		countries[i].PaidAmount, countries[i].RefundedAmount = sum.Gross, sum.Refunds
	}
	v.Converted, v.Estimated = conv.foreign, conv.estimated
	return nil
}

func (d *Dashboard) routesAnalytics() {
	d.mux.HandleFunc("GET "+prefix+"/analytics", d.authed(authz.PaymentRead, d.analyticsPage))
	d.mux.HandleFunc("GET "+prefix+"/analytics/countries.csv", d.authed(authz.PaymentRead, d.analyticsCountriesCSV))
}

func analyticsRate(n, total int64) string {
	if total == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", float64(n)*100/float64(total))
}

// analyticsPercent scales a chart value while keeping nonzero values visible.
func analyticsPercent(n, max int64) int {
	if n <= 0 || max <= 0 {
		return 0
	}
	p := int(n * 100 / max)
	if p < 2 {
		return 2
	}
	return p
}

// analyticsCSVSafe prevents spreadsheet programs from interpreting exported
// untrusted text as a formula.
func analyticsCSVSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// sumAnalyticsPoints computes payment-level totals across time buckets.
func sumAnalyticsPoints(points []store.PaymentOutcomePoint) (created, paid, failed, waiting, incomplete int64) {
	for _, p := range points {
		created += p.Created
		paid += p.Paid
		failed += p.Failed
		waiting += p.Waiting
		incomplete += p.Incomplete
	}
	return
}

// analyticsFilter converts a validated dashboard query into a store filter.
func analyticsFilter(org, mode string, appIDs []string, aq analyticsQuery, bucket string, loc *time.Location) store.AnalyticsFilter {
	_, off := aq.From.In(loc).Zone()
	return store.AnalyticsFilter{OrgID: org, Mode: mode, AppID: aq.App, AppIDs: appIDs, Currency: aq.Currency, Country: aq.Country,
		From: aq.From, To: aq.To, Hourly: bucket == "hour", OffsetSeconds: off}
}

// analyticsData validates filters and assembles all payment- and attempt-level
// datasets used by the Analytics page and the compact Overview panels. With a
// default currency set, and no currency asked for, the payments of every
// currency are counted and their amounts converted to it.
func (d *Dashboard) analyticsData(ctx context.Context, r *http.Request, s *session, org, mode string) (v analyticsView, bad string, err error) {
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		first, hasFirst, err := store.FirstPaymentAt(ctx, q, org, mode, s.appIDs())
		if err != nil {
			return err
		}
		loc := d.location() // once, so one view never mixes two zones
		rq, perr := parseRevenueQuery(r.URL.Query(), d.o.Now(), loc, first, hasFirst)
		if perr != nil {
			bad = perr.Error()
			return nil
		}
		country := strings.TrimSpace(r.URL.Query().Get("country"))
		if !strings.EqualFold(country, "Unknown") {
			country = strings.ToUpper(country)
		} else {
			country = "Unknown"
		}
		aq := analyticsQuery{revenueQuery: rq, Country: country}
		if aq.Country != "" && aq.Country != "Unknown" && (len(aq.Country) != 2 || aq.Country[0] < 'A' || aq.Country[0] > 'Z' || aq.Country[1] < 'A' || aq.Country[1] > 'Z') {
			bad = "country must be a two-letter code or Unknown"
			return nil
		}
		apps, err := store.ListAppsInMode(ctx, q, org, mode)
		if err != nil {
			return err
		}
		apps = s.visibleApps(apps)
		knownApp := aq.App == ""
		for _, app := range apps {
			v.Apps = append(v.Apps, appOpt{ID: app.ID, Name: app.Name})
			knownApp = knownApp || app.ID == aq.App
		}
		if !knownApp {
			bad = "unknown app"
			return nil
		}

		picker := store.AnalyticsFilter{OrgID: org, Mode: mode, AppID: aq.App, AppIDs: s.appIDs(), Country: aq.Country, From: aq.From, To: aq.To}
		if v.Currencies, err = store.AnalyticsCurrencies(ctx, q, picker); err != nil {
			return err
		}
		if v.DefaultCurrency, err = defaultCurrency(ctx, q, org); err != nil {
			return err
		}
		convert := aq.Currency == "" && v.DefaultCurrency != ""
		if aq.Currency == "" && !convert {
			for _, currency := range v.Currencies {
				if currency == "USD" {
					aq.Currency = currency
				}
			}
			if aq.Currency == "" && len(v.Currencies) > 0 {
				aq.Currency = v.Currencies[0]
			}
			if aq.Currency == "" {
				aq.Currency = "USD"
			}
		}
		shown := aq.Currency
		if convert {
			shown = v.DefaultCurrency
		}
		knownCurrency := convert
		for _, currency := range v.Currencies {
			knownCurrency = knownCurrency || currency == aq.Currency
		}
		if len(v.Currencies) > 0 && !knownCurrency {
			bad = "currency has no payments in this range"
			return nil
		}
		if len(v.Currencies) == 0 {
			v.Currencies = []string{shown}
		}

		bucket := aq.Bucket
		if bucket == "auto" {
			bucket = autoBucket(aq.Range, aq.From, aq.To)
		}
		if bucket == "hour" && aq.To.Sub(aq.From) > 7*24*time.Hour {
			bucket = "day"
		}
		bucket = capBucket(aq.From, aq.To, bucket, loc)
		filter := analyticsFilter(org, mode, s.appIDs(), aq, bucket, loc)
		points, err := store.PaymentOutcomeSeries(ctx, q, filter)
		if err != nil {
			return err
		}
		prevFilter := filter
		prevFilter.To = filter.From
		prevFilter.From = filter.From.Add(-filter.To.Sub(filter.From))
		previous, err := store.PaymentOutcomeSeries(ctx, q, prevFilter)
		if err != nil {
			return err
		}
		countries, err := store.CountryOutcomes(ctx, q, filter, 50)
		if err != nil {
			return err
		}
		if convert {
			if err := convertAnalytics(ctx, q, &v, filter, org, countries, loc); err != nil {
				return err
			}
		}
		countryPicker := filter
		countryPicker.Country = ""
		codes, err := store.AnalyticsCountries(ctx, q, countryPicker)
		if err != nil {
			return err
		}
		v.Countries = nil
		for _, c := range codes {
			v.Countries = append(v.Countries, analyticsCountry{Code: c, Name: countryName(c)})
		}
		slices.SortFunc(v.Countries, func(a, b analyticsCountry) int { return strings.Compare(a.Name, b.Name) })
		providers, err := store.ProviderOutcomes(ctx, q, filter, 8)
		if err != nil {
			return err
		}
		methods, err := store.MethodOutcomes(ctx, q, filter, 8)
		if err != nil {
			return err
		}
		failures, err := store.FailureOutcomes(ctx, q, filter, 8)
		if err != nil {
			return err
		}

		v.Query, v.Bucket, v.Currency = aq, bucket, shown
		v.FromS, v.ToS = aq.From.Format("2006-01-02"), aq.To.AddDate(0, 0, -1).Format("2006-01-02")
		v.Created, v.Paid, v.Failed, v.Waiting, v.Incomplete = sumAnalyticsPoints(points)
		pc, pp, pf, _, _ := sumAnalyticsPoints(previous)
		v.CreatedChange, v.PaidChange, v.FailedChange = pctChange(v.Created, pc), pctChange(v.Paid, pp), pctChange(v.Failed, pf)
		v.SuccessRate, v.PreviousSuccessRate = analyticsRate(v.Paid, v.Created), analyticsRate(pp, pc)
		pointIndex := map[int64]int{}
		for start := bucketStart(aq.From, bucket, loc); start.Before(aq.To); start = nextBucket(start, bucket) {
			pointIndex[start.Unix()] = len(v.Points)
			v.Points = append(v.Points, analyticsPoint{Label: bucketLabel(start, bucket, aq.revenueQuery), StartS: start.Format(time.RFC3339)})
		}
		for _, point := range points {
			start := bucketStart(slotTime(point.Slot, bucket == "hour", filter.OffsetSeconds, loc), bucket, loc)
			if i, ok := pointIndex[start.Unix()]; ok {
				p := &v.Points[i]
				p.Created += point.Created
				p.Paid += point.Paid
				p.Failed += point.Failed
				p.Waiting += point.Waiting
				p.Incomplete += point.Incomplete
			}
		}
		maxCreated := int64(0)
		for _, point := range v.Points {
			if point.Created > maxCreated {
				maxCreated = point.Created
			}
		}
		for i := range v.Points {
			p := &v.Points[i]
			p.CreatedWidth = analyticsPercent(p.Created, maxCreated)
			p.PaidWidth = analyticsPercent(p.Paid, maxCreated)
			p.FailedWidth = analyticsPercent(p.Failed, maxCreated)
		}
		maxPaid := int64(0)
		for _, country := range countries {
			if country.Paid > maxPaid {
				maxPaid = country.Paid
			}
		}
		var paidAmount, refundedAmount int64
		for _, country := range countries {
			paidAmount += country.PaidAmount
			refundedAmount += country.RefundedAmount
			qv := r.URL.Query()
			qv.Set("country", country.Country)
			paymentsQuery := url.Values{"from": {v.FromS}, "to": {v.ToS}, "country": {country.Country}}
			if aq.Currency != "" {
				paymentsQuery.Set("currency", aq.Currency)
			}
			if aq.App != "" {
				paymentsQuery.Set("app", aq.App)
			}
			v.CountryRows = append(v.CountryRows, analyticsCountryRow{Code: country.Country, Label: countryName(country.Country),
				Created: country.Created, Paid: country.Paid, Failed: country.Failed, Waiting: country.Waiting, Incomplete: country.Incomplete,
				PaidAmount: fmtMoney(country.PaidAmount, shown), RefundedAmount: fmtMoney(country.RefundedAmount, shown),
				SuccessRate: analyticsRate(country.Paid, country.Created), RefundRate: analyticsRate(country.RefundedAmount, country.PaidAmount),
				Width: analyticsPercent(country.Paid, maxPaid), Href: prefix + "/analytics?" + qv.Encode(),
				PaymentsHref: prefix + "/payments?" + paymentsQuery.Encode()})
		}
		v.PaidAmount, v.RefundedAmount = fmtMoney(paidAmount, shown), fmtMoney(refundedAmount, shown)
		for _, row := range providers {
			v.Providers = append(v.Providers, analyticsDimensionRow{Key: row.Key, Label: row.Label, Attempts: row.Attempts,
				Paid: row.Paid, Failed: row.Failed, SuccessRate: analyticsRate(row.Paid, row.Paid+row.Failed)})
		}
		for _, row := range methods {
			v.Methods = append(v.Methods, analyticsDimensionRow{Key: row.Key, Label: strings.ToUpper(row.Label), Attempts: row.Attempts,
				Paid: row.Paid, Failed: row.Failed, SuccessRate: analyticsRate(row.Paid, row.Paid+row.Failed)})
		}
		for _, row := range failures {
			v.Failures = append(v.Failures, analyticsFailureRow{Code: row.Code, Message: row.Message, Count: row.Count})
		}
		for _, preset := range revenueRanges {
			qv := url.Values{"range": {preset.ID}}
			for key, value := range map[string]string{"app": aq.App, "currency": aq.Currency, "country": aq.Country} {
				if value != "" {
					qv.Set(key, value)
				}
			}
			v.Presets = append(v.Presets, revenuePreset{ID: preset.ID, Label: preset.Label,
				Href: prefix + "/analytics?" + qv.Encode(), Current: preset.ID == aq.Range})
		}
		qv := r.URL.Query()
		if aq.Currency != "" {
			qv.Set("currency", aq.Currency)
		}
		v.CountriesCSV = prefix + "/analytics/countries.csv?" + qv.Encode()
		v.Href = prefix + "/analytics?" + qv.Encode()
		return nil
	})
	return v, bad, err
}

func (d *Dashboard) analyticsPage(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	analytics, bad, err := d.analyticsData(ctx, r, s, org, d.mode(r, s))
	if err != nil {
		d.fail(w, err)
		return
	}
	if bad != "" {
		badRequest(w, bad)
		return
	}
	v := d.shell(r, s, "analytics", "Analytics")
	v.Analytics = &analytics
	d.render(w, http.StatusOK, "dash_analytics", v)
}

func (d *Dashboard) analyticsCountriesCSV(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	v, bad, err := d.analyticsData(ctx, r, s, org, d.mode(r, s))
	if err != nil {
		d.fail(w, err)
		return
	}
	if bad != "" {
		badRequest(w, bad)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="payment-analytics-by-country.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"country", "created", "paid", "failed", "waiting", "expired_or_canceled", "success_rate", "paid_amount", "refunded_amount", "currency"})
	for _, row := range v.CountryRows {
		_ = cw.Write([]string{analyticsCSVSafe(row.Code), strconv.FormatInt(row.Created, 10), strconv.FormatInt(row.Paid, 10), strconv.FormatInt(row.Failed, 10),
			strconv.FormatInt(row.Waiting, 10), strconv.FormatInt(row.Incomplete, 10), row.SuccessRate, row.PaidAmount, row.RefundedAmount, v.Currency})
	}
	cw.Flush()
}
