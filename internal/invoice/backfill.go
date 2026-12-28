package invoice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
)

// BackfillRow is what the backfill did, or would do, for one paid payment.
type BackfillRow struct {
	PaymentID string
	PaidAt    string // the IST date the payment was paid, YYYY-MM-DD
	Supply    string // supply type of the invoice, when there is one
	Currency  string
	Amount    string // received, as a plain decimal in Currency
	Number    string // the invoice number, empty when none was issued
	// Reason is empty for a newly issued invoice (or fx_pending when it was
	// issued without its exchange rate). Otherwise: already_invoiced,
	// merchant_of_record, left_out (skipped); no_country, after_series (exceptions).
	Reason string
}

// BackfillReport lists a backfill's rows in payment order. An exception is a
// payment that needs the operator: no_country (no buyer country known) and
// after_series (its date is earlier than the series' latest invoice, so
// numbering it now would break the date order) and
// series_full. The other payments that get no
// invoice are skipped.
type BackfillReport struct {
	Rows                        []BackfillRow
	Issued, Skipped, Exceptions int
}

func (r *BackfillReport) add(row BackfillRow) {
	r.Rows = append(r.Rows, row)
	switch row.Reason {
	case "", FlagFXPending:
		r.Issued++
	case reasonNoCountry, reasonAfterSeries, reasonSeriesFull:
		r.Exceptions++
	default:
		r.Skipped++
	}
}

// reasonLeftOut marks a payment the operator told the backfill to skip.
const reasonLeftOut = "left_out"

// errDryRun rolls a dry run's transaction back.
var errDryRun = errors.New("invoice: dry run")

// Backfill issues the invoices of the live payments paid in [from, to) that
// have none (a zero to is no end), in the order they were paid, each dated by the day it was paid
// (IssuedAt is the capture time of its attempt). It goes through the same
// issuance path as live issuance, with the same rules: no test mode, no
// merchant-of-record accounts, no duplicates, one invoice per payment, except
// that it ignores the app's issue_invoices switch: it is meant to run while live
// issuance is off. Its invoices are rendered but never emailed to buyers.
//
// A payment dated before the latest invoice of its series is reported
// (after_series) and not issued: a series never goes back in date. A buyer
// with no known country is reported (no_country) and takes no number.
//
// With apply false nothing is written: the same run happens in a transaction
// that is rolled back, so the report shows the numbers a real run would assign.
// With apply true each payment is issued in a transaction of its own and the
// run stops at the first error, returning the rows so far; the run is audited
// as invoice.backfill.
//
// The payments in skip get no invoice and take no number: the operator's own
// tests, say. One that is not among the payments to backfill is refused before
// anything is issued, as it is likely mistyped.
func (s *Service) Backfill(ctx context.Context, actor audit.Actor, from, to time.Time, apply bool, skip ...string) (BackfillReport, error) {
	var cands []store.PaidPayment
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		cands, err = store.PaidLivePayments(ctx, q, from)
		return
	}); err != nil {
		return BackfillReport{}, err
	}
	if !to.IsZero() {
		cands = slices.DeleteFunc(cands, func(c store.PaidPayment) bool { return !c.PaidAt.Before(to) })
	}
	for _, id := range skip {
		if !slices.ContainsFunc(cands, func(c store.PaidPayment) bool { return c.PaymentID == id }) {
			return BackfillReport{}, invalid("payment %q to skip is not a paid payment in this backfill", id)
		}
	}
	one := func(tx store.Tx, c store.PaidPayment) (BackfillRow, error) {
		return s.backfillOne(ctx, tx, c, slices.Contains(skip, c.PaymentID))
	}
	var rep BackfillReport
	if !apply {
		err := s.db.Write(ctx, func(tx store.Tx) error {
			for _, c := range cands {
				row, err := one(tx, c)
				if err != nil {
					return err
				}
				rep.add(row)
			}
			return errDryRun
		})
		if errors.Is(err, errDryRun) {
			err = nil
		}
		return rep, err
	}
	var runErr error
	for _, c := range cands {
		var row BackfillRow
		if runErr = s.db.Write(ctx, func(tx store.Tx) (err error) {
			row, err = one(tx, c)
			return
		}); runErr != nil {
			break
		}
		rep.add(row)
	}
	auditErr := s.db.Write(ctx, func(tx store.Tx) error {
		after := map[string]string{"from": istDate(from), "issued": strconv.Itoa(rep.Issued), "skipped": strconv.Itoa(rep.Skipped),
			"exceptions": strconv.Itoa(rep.Exceptions), "complete": strconv.FormatBool(runErr == nil)}
		if !to.IsZero() {
			after["before"] = istDate(to)
		}
		if len(skip) > 0 {
			after["left_out"] = strings.Join(skip, ",")
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: store.DefaultOrgID, Actor: actor, Action: "invoice.backfill", Target: "invoices", After: after})
	})
	return rep, errors.Join(runErr, auditErr)
}

// backfillOne handles one payment inside tx; with skip it only reports it.
func (s *Service) backfillOne(ctx context.Context, tx store.Tx, c store.PaidPayment, skip bool) (BackfillRow, error) {
	fail := func(err error) (BackfillRow, error) {
		return BackfillRow{}, fmt.Errorf("invoice backfill: payment %s: %w", c.PaymentID, err)
	}
	// The lock serialises with the live path on a payment, as capture does.
	p, err := store.GetPaymentForUpdate(ctx, tx, c.PaymentID)
	if err != nil {
		return fail(err)
	}
	a, err := store.GetAttempt(ctx, tx, c.AttemptID)
	if err != nil {
		return fail(err)
	}
	var cust store.Customer
	if p.CustomerID != "" {
		if cust, err = store.GetCustomer(ctx, tx, p.CustomerID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fail(err)
		}
	}
	cur := firstNonEmpty(a.CurrencyReceived, p.Currency)
	row := BackfillRow{PaymentID: p.ID, PaidAt: istDate(c.PaidAt), Currency: cur, Amount: minorStr(p.AmountReceived, cur)}
	if skip {
		row.Reason = reasonLeftOut
		return row, nil
	}
	inv, reason, err := s.issueForPayment(ctx, tx, p, a, cust, c.PaidAt.UTC(), true)
	if err != nil {
		return fail(err)
	}
	row.Reason = reason
	if inv != nil {
		row.Number, row.Supply = inv.Number, inv.SupplyType
		if reason == "" {
			if inv.HasFlag(FlagFXPending) {
				row.Reason = FlagFXPending
			}
			// Rendered (the job is queued) but never mailed to the buyer.
			if err := store.InsertDocumentSend(ctx, tx, store.DocumentSend{ID: ids.New("snd"), Kind: kindInvoice, DocID: inv.ID,
				Status: sendSuppressed, Error: "backfilled invoice: not delivered", SentAt: s.now().UTC()}); err != nil {
				return fail(err)
			}
		}
	}
	return row, nil
}
