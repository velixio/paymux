// Package fxref keeps the daily RBI/FBIL reference rates that invoices and the
// GST register convert foreign currencies with. They are public rates: the
// fetch sends nothing but authenticated=false. Package fxmarket is unrelated:
// its rates are indicative, for display only.
package fxref

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector/money"
)

// JobFetch is the job kind that fetches the day's reference rates.
const JobFetch = "fx.reference_fetch"

// SourceFBIL is the fx_rates source of these rates.
const SourceFBIL = "fbil"

// DefaultURL is FBIL's public reference rate endpoint.
const DefaultURL = "https://www.fbil.org.in/wasdm/refrates/fetch"

const (
	// publishHour and publishMinute: FBIL publishes around 13:00 IST; the job
	// does not look before 13:30.
	publishHour, publishMinute = 13, 30
	rateDecimals               = 8
	maxRateLen                 = 20
	maxBody                    = 1 << 20
)

// alwaysStored are kept even before the first invoice in them.
var alwaysStored = []string{"USD", "EUR", "GBP", "JPY"}

// Rate is one published rate: Date is YYYY-MM-DD and INRPerUnit is INR per one
// unit of Currency, as a plain decimal.
type Rate struct {
	Date, Currency, INRPerUnit string
}

var (
	plainDecimal = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,15})?$`)
	prodName     = regexp.MustCompile(`^INR / ([0-9]+) ([A-Z]{3})$`)
)

// Parse reads FBIL's response: rows with processRunDate, subProdName
// ("INR / 100 JPY") and rate. Rates quoted per 100 or per 10000 units are
// scaled to one unit. A row of another product shape is skipped with a
// warning; a row of the expected shape with a bad date or rate is an error,
// because a silently skipped rate is a missing tax rate. A response without
// any usable row is an error.
func Parse(body []byte) ([]Rate, error) {
	var rows []struct {
		Date string      `json:"processRunDate"`
		Prod string      `json:"subProdName"`
		Rate json.Number `json:"rate"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("fxref: %w", err)
	}
	var out []Rate
	for _, r := range rows {
		if len(r.Date) < 10 {
			return nil, fmt.Errorf("fxref: bad processRunDate %q", r.Date)
		}
		date := r.Date[:10]
		if _, err := time.Parse("2006-01-02", date); err != nil {
			return nil, fmt.Errorf("fxref: bad processRunDate %q", r.Date)
		}
		m := prodName.FindStringSubmatch(r.Prod)
		if m == nil {
			slog.Warn("fxref: skipping a row of an unknown product", "product", r.Prod)
			continue
		}
		units, _ := strconv.Atoi(m[1])
		if units < 1 || units > 1_000_000 {
			return nil, fmt.Errorf("fxref: unexpected unit count in %q", r.Prod)
		}
		if !plainDecimal.MatchString(r.Rate.String()) {
			return nil, fmt.Errorf("fxref: rate %q of %s is not a plain decimal", r.Rate, r.Prod)
		}
		v, _ := new(big.Rat).SetString(r.Rate.String())
		v.Quo(v, new(big.Rat).SetInt64(int64(units)))
		s, ok := format(v)
		if !ok {
			return nil, fmt.Errorf("fxref: rate %q of %s is out of range", r.Rate, r.Prod)
		}
		out = append(out, Rate{Date: date, Currency: m[2], INRPerUnit: s})
	}
	if len(out) == 0 {
		return nil, errors.New("fxref: no usable rows")
	}
	return out, nil
}

// format prints a positive rate with up to rateDecimals decimals, without
// trailing zeros.
func format(v *big.Rat) (string, bool) {
	s := v.FloatString(rateDecimals)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if len(s) > maxRateLen || strings.Trim(s, "0.") == "" {
		return "", false
	}
	return s, true
}

// Options configures Service.
type Options struct {
	DB       *store.DB
	Invoices *invoice.Service // stores rates and clears the invoices waiting for them
	BaseURL  string           // default DefaultURL
	Client   *http.Client     // default a client with a 20 second timeout
	Clock    func() time.Time // default time.Now
	Logger   *slog.Logger     // default slog.Default()
}

// Service fetches and stores the reference rates.
type Service struct{ o Options }

// New builds a Service.
func New(o Options) *Service {
	if o.BaseURL == "" {
		o.BaseURL = DefaultURL
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o}
}

// Register installs the fetch job and its hourly schedule on q. The job only
// acts from 13:30 IST and while the newest stored rate is older than today.
func (s *Service) Register(q *jobs.Queue) error {
	q.Register(JobFetch, s.runJob)
	return q.AddSchedule(jobs.Schedule{Name: JobFetch, Kind: JobFetch, Every: time.Hour})
}

// errFetch marks a failure to get rates from FBIL.
var errFetch = errors.New("fetch failed")

// runJob is the job handler. A failed fetch is not a failed job: the next
// hourly run tries again, and queue retries would fill the logs of a host
// without outbound access.
func (s *Service) runJob(ctx context.Context, _ json.RawMessage) error {
	err := s.Run(ctx)
	if errors.Is(err, errFetch) {
		s.o.Logger.Warn("FBIL reference rates not fetched", "err", err)
		return nil
	}
	return err
}

// Run fetches when it is 13:30 IST or later and the newest stored fbil rate is
// older than today's IST date.
func (s *Service) Run(ctx context.Context) error {
	now := s.o.Clock().In(tax.IST)
	if h, m := now.Hour(), now.Minute(); h < publishHour || h == publishHour && m < publishMinute {
		return nil
	}
	var newest string
	err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		newest, _, err = store.NewestFXRateDate(ctx, q, store.DefaultOrgID, SourceFBIL)
		return
	})
	if err != nil {
		return err
	}
	if newest >= now.Format("2006-01-02") {
		return nil
	}
	return s.Fetch(ctx)
}

// Fetch asks FBIL for its latest rates and stores those of wanted currencies:
// the ones with live invoices plus USD, EUR, GBP and JPY. The request carries
// authenticated=false and nothing else. A manual rate is never replaced.
func (s *Service) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.o.BaseURL+"?authenticated=false", nil)
	if err != nil {
		return err
	}
	resp, err := s.o.Client.Do(req)
	if err != nil {
		return fmt.Errorf("fxref: %w: %w", errFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fxref: %w: status %d", errFetch, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("fxref: %w: %w", errFetch, err)
	}
	rates, err := Parse(body)
	if err != nil {
		return fmt.Errorf("%w: %w", errFetch, err)
	}
	var want []string
	err = s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		want, err = store.LiveInvoiceCurrencies(ctx, q, store.DefaultOrgID)
		return
	})
	if err != nil {
		return err
	}
	want = append(want, alwaysStored...)
	// Oldest first, so a later day settles the holidays before it.
	slices.SortStableFunc(rates, func(a, b Rate) int { return strings.Compare(a.Date, b.Date) })
	for _, r := range rates {
		if !slices.Contains(want, r.Currency) {
			continue
		}
		if err := s.store(ctx, r); err != nil && !errors.Is(err, invoice.ErrManualRateKept) {
			return err
		}
	}
	return nil
}

func (s *Service) store(ctx context.Context, r Rate) error {
	var old store.FXRate
	err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		old, err = store.GetFXRate(ctx, q, store.DefaultOrgID, r.Currency, r.Date)
		return
	})
	switch {
	case err == nil && old.Rate == r.INRPerUnit && old.Source == SourceFBIL:
		return nil // already stored: no write, no audit entry, nothing to clear
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return err
	}
	return s.o.Invoices.SetFXRate(ctx, audit.System, r.Currency, r.Date, r.INRPerUnit, SourceFBIL)
}

// RateFor returns the rate that applies to date (IST, YYYY-MM-DD) and the date
// it was published for, by the same holiday rule invoices use (invoice
// resolveFX): the rate of that day, else the last earlier one when it is at
// most 7 days old and a later rate exists. ok is false when none applies;
// database errors are returned.
func (s *Service) RateFor(ctx context.Context, currency, date string) (rate, rateDate string, ok bool, err error) {
	return s.o.Invoices.RateFor(ctx, currency, date)
}

// ImportResult counts what ImportCSV did.
type ImportResult struct {
	Stored     int // rows stored
	KeptManual int // rows left alone because a manual rate exists for the day
}

// ImportCSV stores historic rates from a CSV of "date,currency,rate" rows
// (YYYY-MM-DD, ISO code, INR per one unit; a header row is optional), copied
// from FBIL's archive page. Nothing is stored unless every row is valid. A
// manual rate is never replaced.
func (s *Service) ImportCSV(ctx context.Context, data []byte) (ImportResult, error) {
	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = 3
	cr.TrimLeadingSpace = true
	recs, err := cr.ReadAll()
	if err != nil {
		return ImportResult{}, fmt.Errorf("fxref: csv: %w", err)
	}
	if len(recs) > 0 && strings.EqualFold(strings.TrimSpace(recs[0][0]), "date") {
		recs = recs[1:]
	}
	if len(recs) == 0 {
		return ImportResult{}, errors.New("fxref: csv has no rows")
	}
	rates := make([]Rate, 0, len(recs))
	for i, rec := range recs {
		r := Rate{Date: strings.TrimSpace(rec[0]), Currency: strings.ToUpper(strings.TrimSpace(rec[1])), INRPerUnit: strings.TrimSpace(rec[2])}
		if _, err := time.Parse("2006-01-02", r.Date); err != nil {
			return ImportResult{}, fmt.Errorf("fxref: row %d: date %q must be YYYY-MM-DD", i+1, r.Date)
		}
		if _, err := money.Exponent(r.Currency); err != nil || r.Currency == "INR" {
			return ImportResult{}, fmt.Errorf("fxref: row %d: %q is not a foreign currency", i+1, r.Currency)
		}
		if !plainDecimal.MatchString(r.INRPerUnit) || len(r.INRPerUnit) > maxRateLen || strings.Trim(r.INRPerUnit, "0.") == "" {
			return ImportResult{}, fmt.Errorf("fxref: row %d: rate %q must be a positive decimal", i+1, r.INRPerUnit)
		}
		rates = append(rates, r)
	}
	slices.SortStableFunc(rates, func(a, b Rate) int { return strings.Compare(a.Date, b.Date) })
	var res ImportResult
	for _, r := range rates {
		switch err := s.store(ctx, r); {
		case err == nil:
			res.Stored++
		case errors.Is(err, invoice.ErrManualRateKept):
			res.KeptManual++
		default:
			return res, err
		}
	}
	return res, nil
}
