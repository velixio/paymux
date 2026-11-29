package invoice_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func (e *env) issueLate(paymentID, country string, apply bool) (invoice.LateIssue, error) {
	e.t.Helper()
	return e.inv.IssueLate(ctx, audit.System, paymentID, country, apply)
}

func (e *env) customerCountry(customerID string) string {
	e.t.Helper()
	var c store.Customer
	if err := e.db.Read(ctx, func(q store.Querier) (err error) {
		c, err = store.GetCustomer(ctx, q, customerID)
		return
	}); err != nil {
		e.t.Fatal(err)
	}
	return c.Billing.Country
}

// A no-country payment the series has moved past (the backfill refuses it) is
// invoiced by IssueLate, dated now: a dry run writes nothing, apply records the
// country on the customer (audited) and numbers the invoice after the others.
func TestIssueLateInvoicesARefusedPayment(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		e.setFX("USD", "2026-11-02", "83.0000")
		e.setNow(oct1)
		nop, _ := e.payIn(5000, "USD", &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}, "")
		e.payAt(oct3, intraB2C, "pa_1")
		e.backfill(oct3, true) // the series now ends on 3 October

		// With a later invoice in the series and no country, the reason names the country.
		rep := e.backfill(from1, false)
		if r := rowFor(t, rep, nop.ID); r.Reason != "no_country" {
			t.Errorf("row = %+v, want no_country", r)
		}
		csv := e.exceptions("2026-10")
		for _, want := range []string{"no_country,payment:" + nop.ID, "after_series,payment:" + nop.ID} {
			if !strings.Contains(csv, want) {
				t.Errorf("exceptions lack %q:\n%s", want, csv)
			}
		}

		e.setNow(nov2)
		if _, err := e.issueLate(nop.ID, "", false); !errors.Is(err, invoice.ErrInvalid) {
			t.Errorf("no country: err = %v, want ErrInvalid", err)
		}
		dry, err := e.issueLate(nop.ID, "us", false)
		if err != nil || dry.Number != "INV/2627/000002" || dry.Country != "US" || !dry.CountryRecorded {
			t.Fatalf("dry run = %+v, %v", dry, err)
		}
		if len(e.invoices(nop.ID)) != 0 || e.customerCountry(nop.CustomerID) != "" {
			t.Fatalf("the dry run wrote something")
		}
		got, err := e.issueLate(nop.ID, "US", true)
		if err != nil || got.Number != dry.Number {
			t.Fatalf("apply = %+v, %v", got, err)
		}
		inv := only(t, e, nop.ID)
		if !inv.IssuedAt.Equal(nov2) || inv.SupplyType != "export_lut" || e.customerCountry(nop.CustomerID) != "US" {
			t.Errorf("invoice = %+v, customer country %q", inv, e.customerCountry(nop.CustomerID))
		}
		var n int
		_ = e.db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log WHERE action = 'invoice.issue_late'").Scan(&n)
		})
		if n != 2 { // the country and the invoice
			t.Errorf("audit rows = %d, want 2", n)
		}
		if csv := e.exceptions("2026-10"); strings.Contains(csv, nop.ID) {
			t.Errorf("the invoiced payment is still an exception:\n%s", csv)
		}
		if _, err := e.issueLate(nop.ID, "", true); !errors.Is(err, invoice.ErrInvalid) {
			t.Errorf("again: err = %v, want ErrInvalid", err)
		}
	})
}

// A payment the series has moved past, whose buyer is known, is an after_series
// exception of its month, and IssueLate clears it.
func TestAfterSeriesIsAnException(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		early := e.payAt(oct1, intraB2C, "pa_1")
		e.payAt(oct3, intraB2C, "pa_1")
		e.backfill(oct3, true)
		if csv := e.exceptions("2026-10"); !strings.Contains(csv, "after_series,payment:"+early.ID+",2026-10-01") {
			t.Fatalf("exceptions lack after_series:\n%s", csv)
		}
		e.setNow(nov2)
		if _, err := e.issueLate(early.ID, "", true); err != nil {
			t.Fatal(err)
		}
		if inv := only(t, e, early.ID); inv.Number != "INV/2627/000002" || !inv.IssuedAt.Equal(nov2) {
			t.Errorf("invoice = %+v", inv)
		}
		if csv := e.exceptions("2026-10"); strings.Contains(csv, "after_series") {
			t.Errorf("still an exception:\n%s", csv)
		}
	})
}

// Merchant-of-record, unpaid and unknown payments are refused, and a country
// never overwrites a different one the customer already has.
func TestIssueLateRefusals(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		mor := e.payAt(oct1, intraB2C, "pa_mor")
		ok := e.payAt(oct3, intraB2C, "pa_1")
		res, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 1000, Currency: "INR", OrderRef: "o", Customer: intraB2C})
		if err != nil {
			t.Fatal(err)
		}
		for name, id := range map[string]string{"mor": mor.ID, "unpaid": res.Payment.ID, "unknown": "pay_nope"} {
			if _, err := e.issueLate(id, "", true); !errors.Is(err, invoice.ErrInvalid) {
				t.Errorf("%s: err = %v, want ErrInvalid", name, err)
			}
		}
		if _, err := e.issueLate(ok.ID, "US", true); !errors.Is(err, invoice.ErrInvalid) {
			t.Errorf("a different country: err = %v, want ErrInvalid", err)
		}
		if e.countInvoices() != 0 {
			t.Errorf("a refused call issued an invoice")
		}
	})
}
