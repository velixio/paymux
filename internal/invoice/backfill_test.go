package invoice_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/tax"
)

// Backfill tests start with invoicing switched off for the app, so the payments
// are paid without invoices, as they were before GST invoices existed; then
// invoicing is switched on and the backfill runs.
func newBackfillEnv(t *testing.T, db *store.DB) *env {
	t.Helper()
	return newEnv(t, db, func(_ *store.TaxEntity, p *store.AppTaxProfile) { p.IssueInvoices = false })
}

func (e *env) invoicingOn() {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: "app_1", TaxEntityID: "te_1", IssueInvoices: true,
			SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true}, e.now)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) invoicingOff() {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: "app_1", TaxEntityID: "te_1", IssueInvoices: false,
			SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true}, e.now)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// payAt pays at the given instant (the capture time of the attempt).
func (e *env) payAt(at time.Time, cust *core.CustomerInput, providerAccount string) store.Payment {
	e.t.Helper()
	e.setNow(at)
	p, _ := e.pay(118000, "INR", cust, providerAccount)
	return p
}

func (e *env) backfill(from time.Time, apply bool) invoice.BackfillReport {
	e.t.Helper()
	rep, err := e.inv.Backfill(ctx, audit.System, from, time.Time{}, apply)
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func (e *env) countInvoices() int {
	e.t.Helper()
	var n int
	if err := e.db.Read(ctx, func(q store.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM invoices").Scan(&n)
	}); err != nil {
		e.t.Fatal(err)
	}
	return n
}

var (
	oct1  = time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)
	oct3  = time.Date(2026, 10, 3, 10, 15, 0, 0, time.UTC)
	nov2  = time.Date(2026, 11, 2, 14, 0, 0, 0, time.UTC)
	from1 = time.Date(2026, 10, 1, 0, 0, 0, 0, tax.IST)
)

func rowFor(t *testing.T, rep invoice.BackfillReport, paymentID string) invoice.BackfillRow {
	t.Helper()
	for _, r := range rep.Rows {
		if r.PaymentID == paymentID {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", paymentID, rep.Rows)
	return invoice.BackfillRow{}
}

func TestBackfillIssuesInPaymentOrderWithPaymentDates(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		p3 := e.payAt(oct3, intraB2C, "pa_1") // created first, paid second
		p1 := e.payAt(oct1, intraB2C, "pa_1")
		p2 := e.payAt(nov2, intraB2C, "pa_1")
		e.setNow(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))

		rep := e.backfill(from1, true)
		if rep.Issued != 3 || rep.Skipped != 0 || rep.Exceptions != 0 || len(rep.Rows) != 3 {
			t.Fatalf("report = %+v", rep)
		}
		for _, w := range []struct {
			p      store.Payment
			number string
			at     time.Time
			date   string
		}{
			{p1, "INV/2627/000001", oct1, "2026-10-01"},
			{p3, "INV/2627/000002", oct3, "2026-10-03"},
			{p2, "INV/2627/000003", nov2, "2026-11-02"},
		} {
			inv := only(t, e, w.p.ID)
			if inv.Number != w.number || !inv.IssuedAt.Equal(w.at) {
				t.Errorf("payment %s: invoice %s issued %s, want %s at %s", w.p.ID, inv.Number, inv.IssuedAt, w.number, w.at)
			}
			if r := rowFor(t, rep, w.p.ID); r.Number != w.number || r.PaidAt != w.date || r.Currency != "INR" || r.Amount != "1180.00" || r.Supply == "" || r.Reason != "" {
				t.Errorf("row = %+v", r)
			}
		}
		// The report lists payments in the order they were numbered.
		if rep.Rows[0].PaymentID != p1.ID || rep.Rows[1].PaymentID != p3.ID || rep.Rows[2].PaymentID != p2.ID {
			t.Errorf("row order = %v", rep.Rows)
		}
		var rows []store.AuditRow
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			rows, err = store.ListAudit(ctx, q, store.DefaultOrgID, "invoice.backfill", 10)
			return
		}); err != nil || len(rows) != 1 {
			t.Errorf("audit rows = %d (%v)", len(rows), err)
		}
	})
}

func TestBackfillDryRunWritesNothing(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.payAt(oct3, intraB2C, "pa_1")
		e.payAt(oct1, intraB2C, "pa_1")
		e.payAt(nov2, intraB2C, "pa_1")

		dry := e.backfill(from1, false)
		if dry.Issued != 3 || dry.Skipped != 0 || dry.Exceptions != 0 {
			t.Fatalf("dry report = %+v", dry)
		}
		if dry.Rows[0].Number != "INV/2627/000001" || dry.Rows[2].Number != "INV/2627/000003" {
			t.Errorf("dry run numbers = %+v", dry.Rows)
		}
		if n := e.countInvoices(); n != 0 {
			t.Fatalf("%d invoices after a dry run", n)
		}
		var audits, jobs int
		_ = db.Read(ctx, func(q store.Querier) error {
			if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log WHERE action = 'invoice.backfill'").Scan(&audits); err != nil {
				return err
			}
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind = 'invoice.render'").Scan(&jobs)
		})
		if audits != 0 || jobs != 0 {
			t.Errorf("a dry run left %d audit rows and %d render jobs", audits, jobs)
		}
		// It consumed no numbers: the real run gets the same ones.
		real := e.backfill(from1, true)
		if real.Issued != 3 || real.Rows[0].Number != dry.Rows[0].Number || real.Rows[2].Number != dry.Rows[2].Number {
			t.Errorf("real run = %+v, dry run = %+v", real, dry)
		}
	})
}

func TestBackfillTwiceIssuesNothingNew(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.payAt(oct3, intraB2C, "pa_1")
		e.payAt(oct1, intraB2C, "pa_1")
		if rep := e.backfill(from1, true); rep.Issued != 2 {
			t.Fatalf("first run = %+v", rep)
		}
		rep := e.backfill(from1, true)
		if rep.Issued != 0 || rep.Skipped != 2 || rep.Exceptions != 0 {
			t.Errorf("second run = %+v", rep)
		}
		for _, r := range rep.Rows {
			if r.Reason != "already_invoiced" || r.Number == "" {
				t.Errorf("row = %+v", r)
			}
		}
		if n := e.countInvoices(); n != 2 {
			t.Errorf("invoices = %d, want 2", n)
		}
	})
}

func TestBackfillRefusesDatesBeforeTheSeriesLatest(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		old := e.payAt(time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), intraB2C, "pa_1")
		e.invoicingOn()
		live := e.payAt(time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC), intraB2C, "pa_1") // issued live
		if n := len(e.invoices(live.ID)); n != 1 {
			t.Fatalf("live payment got %d invoices", n)
		}
		e.invoicingOff()
		rep := e.backfill(from1, true)
		if rep.Issued != 0 || rep.Exceptions != 1 || rep.Skipped != 1 {
			t.Fatalf("report = %+v", rep)
		}
		if r := rowFor(t, rep, old.ID); r.Reason != "after_series" || r.Number != "" || r.PaidAt != "2026-11-01" {
			t.Errorf("row = %+v", r)
		}
		if n := len(e.invoices(old.ID)); n != 0 {
			t.Errorf("the older payment was invoiced out of order")
		}
	})
}

func TestBackfillSkipsTestModeAndUnpaid(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.setNow(oct1)
		// Unpaid live payment.
		unpaid, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 118000, Currency: "INR", OrderRef: "u", Customer: intraB2C})
		if err != nil {
			t.Fatal(err)
		}
		// Paid test-mode payment.
		ts := core.Scope{AppID: "app_1", Mode: "test"}
		res, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: ts, Amount: 118000, Currency: "INR", OrderRef: "t", Customer: intraB2C})
		if err != nil {
			t.Fatal(err)
		}
		a, err := e.core.CreateAttempt(ctx, res.Payment.ID, "pa_test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.core.ApplyAttemptSnapshot(ctx, a.ID, core.Snapshot{Status: state.AttemptCaptured, Amount: 118000, Currency: "INR",
			Method: "upi", ProviderPaymentID: "pp_t"}); err != nil {
			t.Fatal(err)
		}
		rep := e.backfill(from1, true)
		if rep.Issued != 0 || rep.Exceptions != 0 || len(rep.Rows) != 0 {
			t.Errorf("report = %+v", rep)
		}
		if n := e.countInvoices(); n != 0 {
			t.Errorf("invoices = %d", n)
		}
		_ = unpaid
	})
}

func TestBackfillSkipsMerchantOfRecordAndPaymentsBeforeFrom(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		early := e.payAt(time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC), intraB2C, "pa_1")
		mor := e.payAt(oct1, intraB2C, "pa_mor")
		ok := e.payAt(oct3, intraB2C, "pa_mor_off")
		rep := e.backfill(from1, true)
		if rep.Issued != 1 || rep.Skipped != 1 || len(rep.Rows) != 2 {
			t.Fatalf("report = %+v", rep)
		}
		if r := rowFor(t, rep, mor.ID); r.Reason != "merchant_of_record" {
			t.Errorf("row = %+v", r)
		}
		if only(t, e, ok.ID).Number != "INV/2627/000001" || len(e.invoices(early.ID)) != 0 || len(e.invoices(mor.ID)) != 0 {
			t.Errorf("wrong invoices issued")
		}
	})
}

// A buyer with no known country is an exception, dated like the exceptions
// sheet dates it, and consumes no number.
func TestBackfillCountsNoCountryAsAnException(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		nina := &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}
		e.setNow(oct1)
		nop, _ := e.payIn(5000, "USD", nina, "")
		okp := e.payAt(oct3, intraB2C, "pa_1")
		rep := e.backfill(from1, true)
		if rep.Issued != 1 || rep.Exceptions != 1 || rep.Skipped != 0 {
			t.Fatalf("report = %+v", rep)
		}
		if r := rowFor(t, rep, nop.ID); r.Reason != "no_country" || r.Number != "" || r.PaidAt != "2026-10-01" {
			t.Errorf("row = %+v", r)
		}
		if inv := only(t, e, okp.ID); inv.Number != "INV/2627/000001" {
			t.Errorf("number = %s", inv.Number)
		}
		if csv := e.exceptions("2026-10"); !strings.Contains(csv, "no_country,payment:"+nop.ID+",2026-10-01") {
			t.Errorf("the exceptions sheet disagrees with the backfill:\n%s", csv)
		}
	})
}

// A payment in a foreign currency takes the rate of its own day.
func TestBackfillUsesTheRateOfThePaymentDate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.setFX("USD", "2026-10-01", "83.0000")
		e.setFX("USD", "2026-12-01", "90.0000")
		e.setNow(oct1)
		p, _ := e.payIn(5000, "USD", usBuyer, "")
		e.setNow(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		e.backfill(from1, true)
		if inv := only(t, e, p.ID); inv.FXRate != "83.0000" || inv.HasFlag("fx_pending") {
			t.Errorf("fx = %q flags %v", inv.FXRate, inv.Flags)
		}
	})
}

// The backfill ignores the app's issue_invoices switch, but live issuance does
// not: with it off, a new live payment still gets no invoice.
func TestBackfillRunsWithLiveIssuanceOffAndLiveStaysOff(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		p := e.payAt(oct1, intraB2C, "pa_1")
		if rep := e.backfill(from1, true); rep.Issued != 1 {
			t.Fatalf("report = %+v", rep)
		}
		if n := len(e.invoices(p.ID)); n != 1 {
			t.Fatalf("invoices = %d", n)
		}
		q := e.payAt(nov2, intraB2C, "pa_1")
		if n := len(e.invoices(q.ID)); n != 0 {
			t.Errorf("live issuance is off, yet the new payment got %d invoices", n)
		}
	})
}

// The paid time is the capture's ledger entry, not the attempt's updated_at,
// which later enrichment rewrites; the exceptions sheet dates it the same way.
func TestBackfillDatesByTheLedgerChargeNotTheAttemptUpdate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		p := e.payAt(oct1, intraB2C, "pa_1")
		nina := &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}
		e.setNow(oct3)
		np, _ := e.payIn(5000, "USD", nina, "")
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET updated_at = ?", time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC).UnixMilli())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var charges int
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM ledger_entries WHERE kind = 'charge' AND payment_id = ?", p.ID).Scan(&charges)
		})
		if charges != 1 {
			t.Fatalf("charge ledger entries = %d, want 1", charges)
		}
		rep := e.backfill(from1, true)
		if inv := only(t, e, p.ID); !inv.IssuedAt.Equal(oct1) {
			t.Errorf("IssuedAt = %s, want the ledger time %s", inv.IssuedAt, oct1)
		}
		if r := rowFor(t, rep, np.ID); r.PaidAt != "2026-10-03" || r.Reason != "no_country" {
			t.Errorf("row = %+v", r)
		}
		if csv := e.exceptions("2026-10"); !strings.Contains(csv, "no_country,payment:"+np.ID+",2026-10-03") {
			t.Errorf("the exceptions sheet dates it differently:\n%s", csv)
		}
	})
}

// A backfilled invoice is rendered but never emailed, whatever invoice_delivery
// says; live issuance still delivers.
func TestBackfilledInvoicesAreRenderedButNeverEmailed(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.setDelivery("both")
		p := e.payAt(oct1, intraB2C, "pa_1")
		e.backfill(from1, true)
		var render int
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind = 'invoice.render'").Scan(&render)
		})
		if render != 1 {
			t.Fatalf("render jobs = %d, want 1", render)
		}
		e.runJobs()
		if n := e.mailer.count(); n != 0 {
			t.Errorf("%d emails for a backfilled invoice", n)
		}
		if inv := only(t, e, p.ID); inv.PDFBlobID == "" {
			t.Errorf("the backfilled invoice was not rendered")
		}
		e.invoicingOn()
		e.payAt(nov2, intraB2C, "pa_1")
		e.runJobs()
		if n := e.mailer.count(); n != 1 {
			t.Errorf("live issuance sent %d emails, want 1", n)
		}
	})
}

// A failing payment stops the run: the rows before it stay issued, the ones
// after are untouched, and the audit entry says the run was not complete.
func TestBackfillStopsAtTheFirstError(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		p1 := e.payAt(oct1, intraB2C, "pa_1")
		p2 := e.payAt(oct3, intraB2C, "pa_1")
		p3 := e.payAt(nov2, intraB2C, "pa_1")
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE payments SET amount_received = 0 WHERE id = ?", p2.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		rep, err := e.inv.Backfill(ctx, audit.System, from1, time.Time{}, true)
		if err == nil || !strings.Contains(err.Error(), p2.ID) {
			t.Fatalf("err = %v", err)
		}
		if rep.Issued != 1 || len(rep.Rows) != 1 || rep.Rows[0].PaymentID != p1.ID {
			t.Errorf("report = %+v", rep)
		}
		if len(e.invoices(p1.ID)) != 1 || len(e.invoices(p2.ID)) != 0 || len(e.invoices(p3.ID)) != 0 {
			t.Errorf("wrong invoices after the stop")
		}
		var rows []store.AuditRow
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			rows, err = store.ListAudit(ctx, q, store.DefaultOrgID, "invoice.backfill", 10)
			return
		}); err != nil || len(rows) != 1 {
			t.Fatalf("audit rows = %d (%v)", len(rows), err)
		}
		if after := string(rows[0].After); !strings.Contains(after, `"complete":"false"`) || !strings.Contains(after, `"issued":"1"`) {
			t.Errorf("audit after = %s", after)
		}
	})
}

// A series' number order is its date order: a live invoice dated later holds
// the series, so an older payment is refused rather than numbered after it,
// and the refusal leaves the series counter untouched.
func TestBackfillNeverNumbersAnOlderPaymentAfterALaterInvoice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		old := e.payAt(oct1, intraB2C, "pa_1")
		e.invoicingOn()
		late := e.payAt(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), intraB2C, "pa_1")
		e.invoicingOff()
		if rep := e.backfill(from1, true); rep.Exceptions != 1 {
			t.Fatalf("report = %+v", rep)
		}
		if len(e.invoices(old.ID)) != 0 {
			t.Fatal("older payment was numbered after the later invoice")
		}
		var next int64
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT next_number FROM document_series WHERE tax_entity_id = 'te_1' AND kind = 'invoice'").Scan(&next)
		})
		if next != 2 || only(t, e, late.ID).Number != "INV/2627/000001" {
			t.Errorf("next number = %d", next)
		}
	})
}

// An end date leaves later payments out entirely, so one month can be invoiced
// without numbering the next. The end is exclusive.
func TestBackfillStopsBeforeTheEndDate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		end := time.Date(2026, 11, 1, 0, 0, 0, 0, tax.IST)
		last := e.payAt(end.Add(-time.Minute), intraB2C, "pa_1")
		next := e.payAt(end, intraB2C, "pa_1")
		for _, apply := range []bool{false, true} {
			rep, err := e.inv.Backfill(ctx, audit.System, from1, end, apply)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Issued != 1 || len(rep.Rows) != 1 || rep.Rows[0].PaymentID != last.ID {
				t.Errorf("apply=%t: report = %+v", apply, rep)
			}
		}
		if len(e.invoices(last.ID)) != 1 || len(e.invoices(next.ID)) != 0 {
			t.Error("the end date did not bound the invoices")
		}
	})
}

// The operator's own test payments get no invoice and leave no gap.
func TestBackfillLeavesOutPayments(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		day := func(d int) time.Time { return time.Date(2026, 10, d, 6, 0, 0, 0, time.UTC) }
		e.payAt(day(5), intraB2C, "pa_1")
		test := e.payAt(day(6), intraB2C, "pa_1")
		e.payAt(day(7), intraB2C, "pa_1")
		e.setNow(day(20))
		for _, apply := range []bool{false, true} {
			if _, err := e.inv.Backfill(ctx, audit.System, day(1), time.Time{}, apply, test.ID, "mistyped"); !errors.Is(err, invoice.ErrInvalid) {
				t.Fatalf("unknown payment: %v", err)
			}
			if n := e.countInvoices(); n != 0 {
				t.Fatalf("%d invoices after a refused run", n)
			}
		}
		rep, err := e.inv.Backfill(ctx, audit.System, day(1), time.Time{}, true, test.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Issued != 2 || rep.Skipped != 1 || rep.Rows[1].Reason != "left_out" || rep.Rows[1].Number != "" ||
			!strings.HasSuffix(rep.Rows[0].Number, "1") || !strings.HasSuffix(rep.Rows[2].Number, "2") {
			t.Errorf("report %+v", rep)
		}
	})
}
