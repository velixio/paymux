package clients

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	// JobMonthly issues the monthly invoices that are due. It runs every hour,
	// so one that failed is tried again and a restart misses nothing.
	JobMonthly = "clients.monthly_invoices"
	// AlertMonthlyFailed is raised when a monthly invoice could not be issued.
	AlertMonthlyFailed = "invoice.monthly_failed"
	// issueFromHour is the IST hour monthly invoices start going out.
	issueFromHour = 9
)

// RegisterJobs registers the monthly invoices.
func (s *Service) RegisterJobs(q *jobs.Queue) error {
	q.Register(JobMonthly, func(ctx context.Context, _ json.RawMessage) error { _, err := s.IssueDue(ctx); return err })
	return q.AddSchedule(jobs.Schedule{Name: JobMonthly, Kind: JobMonthly, Every: time.Hour})
}

// AddSchedule starts a monthly invoice for a kept customer.
func (s *Service) AddSchedule(ctx context.Context, actor audit.Actor, m store.InvoiceSchedule) (string, error) {
	m.Description = strings.TrimSpace(m.Description)
	if m.StartOn == "" {
		m.StartOn = s.today()
	}
	switch {
	case m.Amount <= 0:
		return "", invalid("the amount must be positive")
	case m.Description == "" || len(m.Description) > 900:
		return "", invalid("describe what the invoice is for: it is printed on it")
	case m.Day < 1 || m.Day > 28:
		return "", invalid("the day must be between 1 and 28, which every month has")
	case !isDay(m.StartOn) || m.EndOn != "" && !isDay(m.EndOn):
		return "", invalid("enter dates like 2027-01-15")
	case m.StartOn < s.today():
		return "", invalid("the start is in the past: an invoice is never dated back")
	case m.EndOn != "" && m.EndOn < m.StartOn:
		return "", invalid("the end is before the start")
	}
	if _, err := money.Exponent(m.Currency); err != nil {
		return "", invalid("choose a currency")
	}
	m.ID = ids.New("isc")
	err := s.db.Write(ctx, func(tx store.Tx) error {
		c, err := kept(ctx, tx, m.CustomerID, m.AppID, m.Mode)
		if err != nil {
			return err
		}
		if m.BankAccountID == "" {
			m.BankAccountID = c.BankAccountID
		}
		pa, err := bankAccount(ctx, tx, m.AppID, m.Mode, m.BankAccountID)
		if err != nil {
			return err
		}
		if !accepts(pa, m.Currency) {
			return invalid("%s does not accept %s", pa.Name, m.Currency)
		}
		m.OrgID = c.OrgID
		if err := store.InsertInvoiceSchedule(ctx, tx, m, s.now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: m.OrgID, Actor: actor, Action: "invoice_schedule.create", Target: m.ID, After: m})
	})
	return m.ID, err
}

func accepts(pa store.ProviderAccount, currency string) bool {
	if len(pa.AcceptedCurrencies) == 0 {
		return true
	}
	for _, c := range pa.AcceptedCurrencies {
		if c == currency {
			return true
		}
	}
	return false
}

func isDay(s string) bool { _, err := time.Parse("2006-01-02", s); return err == nil }

// PauseSchedule pauses or resumes a schedule. The months it was paused for
// are not invoiced.
func (s *Service) PauseSchedule(ctx context.Context, actor audit.Actor, id string, paused bool) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		m, err := store.GetInvoiceSchedule(ctx, tx, id)
		if err != nil {
			return err
		}
		if m.Paused == paused {
			return nil
		}
		from := m.StartOn
		if !paused {
			from = s.today()
		}
		if err := store.SetInvoiceSchedulePaused(ctx, tx, id, paused, from, s.now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: m.OrgID, Actor: actor, Action: "invoice_schedule.pause", Target: id, After: map[string]bool{"paused": paused}})
	})
}

var errMonthDone = errors.New("the month is already invoiced")

// IssueDue issues the monthly invoices that are due and returns how many. One
// that fails raises an alert and does not hold up the others.
func (s *Service) IssueDue(ctx context.Context) (int, error) {
	now := s.now().In(tax.IST)
	if now.Hour() < issueFromHour {
		return 0, nil
	}
	var all []store.InvoiceSchedule
	if err := s.db.Read(ctx, func(q store.Querier) (err error) { all, err = store.ActiveInvoiceSchedules(ctx, q); return }); err != nil {
		return 0, err
	}
	issued := 0
	for _, m := range all {
		// Last month's too: the hub may have been down over the month's end.
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, tax.IST)
		for _, month := range []time.Time{first.AddDate(0, -1, 0), first} {
			ok, err := s.issueMonth(ctx, m, month, now)
			if err != nil {
				if ctx.Err() != nil {
					return issued, ctx.Err()
				}
				if s.alerts != nil {
					_ = s.alerts.Raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: AlertMonthlyFailed,
						Message: "the monthly invoice for " + month.Format("January 2006") + " could not be issued, and is tried again every hour: " + strings.TrimPrefix(err.Error(), "invalid: "),
						Refs:    map[string]string{"schedule": m.ID, "customer": m.CustomerID, "month": month.Format("2006-01")}})
				}
				break // a later month must not take an earlier number
			}
			if ok {
				issued++
			}
		}
	}
	return issued, nil
}

// monthDay is the IST day m is due in the month that starts at first, or ""
// when it issues none that month.
func monthDay(m store.InvoiceSchedule, first time.Time) string {
	day := first.AddDate(0, 0, m.Day-1).Format("2006-01-02")
	if day < m.StartOn || m.EndOn != "" && day > m.EndOn {
		return ""
	}
	return day
}

// NextIssue is the IST day of the next invoice of m, or "" when there is none.
func NextIssue(m store.InvoiceSchedule, now time.Time) string {
	if m.Paused {
		return ""
	}
	from := now.In(tax.IST).Format("2006-01-02")
	if m.StartOn > from {
		from = m.StartOn
	}
	t, err := time.ParseInLocation("2006-01-02", from, tax.IST)
	if err != nil {
		return ""
	}
	for i := range 2 {
		first := time.Date(t.Year(), t.Month()+time.Month(i), 1, 0, 0, 0, 0, tax.IST)
		if first.Format("2006-01") <= m.LastMonth {
			continue
		}
		if day := monthDay(m, first); day != "" {
			return day
		}
	}
	return ""
}

func (s *Service) issueMonth(ctx context.Context, m store.InvoiceSchedule, month, now time.Time) (bool, error) {
	day, key := monthDay(m, month), month.Format("2006-01")
	if day == "" || day > now.Format("2006-01-02") {
		return false, nil
	}
	var done bool
	if err := s.db.Read(ctx, func(q store.Querier) (err error) { done, err = store.ScheduleRan(ctx, q, m.ID, key); return }); err != nil || done {
		return false, err
	}
	_, err := s.issue(ctx, audit.System, Order{CustomerID: m.CustomerID, AppID: m.AppID, Mode: m.Mode, BankAccountID: m.BankAccountID, Amount: m.Amount,
		Currency: m.Currency, Description: strings.ReplaceAll(m.Description, "{month}", month.Format("January 2006"))},
		func(ctx context.Context, tx store.Tx, p store.Payment, _ store.Attempt) error {
			// Read again in the transaction: it may have been paused, or issued by
			// another process, whose row the insert below then collides with.
			cur, err := store.GetInvoiceSchedule(ctx, tx, m.ID)
			if err != nil {
				return err
			}
			ran, err := store.ScheduleRan(ctx, tx, m.ID, key)
			if err != nil {
				return err
			}
			if cur.Paused || ran {
				return errMonthDone
			}
			return store.InsertScheduleRun(ctx, tx, m.ID, key, p.ID, s.now())
		})
	if errors.Is(err, errMonthDone) {
		return false, nil
	}
	return err == nil, err
}
