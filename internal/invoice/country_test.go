package invoice_test

import (
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/alertcenter"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// A buyer abroad paying in rupees is not a domestic B2C sale: the buyer's
// country (kept on the customer) makes it an export taxed with IGST, flagged
// for the operator because no LUT covers a payment in INR.
func TestForeignBuyerPayingInINRIsAnExport(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		abroad := &core.CustomerInput{Name: "Bob", Billing: store.Billing{Country: "US"}}
		p, _ := e.pay(118000, "INR", abroad, "pa_1")
		inv := only(t, e, p.ID)
		if inv.SupplyType != "export_igst" || inv.PlaceOfSupply != "OUTSIDE_INDIA" || !inv.HasFlag("export_igst") || inv.CGST != 0 || inv.SGST != 0 {
			t.Errorf("invoice = %+v", inv)
		}
	})
}

// payIn pays like env.pay, with the payment's own country set (the country the
// buyer's request came from, kept on the payment).
func (e *env) payIn(amount int64, currency string, cust *core.CustomerInput, country string) store.Payment {
	e.t.Helper()
	res, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: amount, Currency: currency,
		OrderRef: "ord", Description: "Voicestudio Pro - Oct 2026", Customer: cust, Country: country})
	if err != nil {
		e.t.Fatal(err)
	}
	a, err := e.core.CreateAttempt(ctx, res.Payment.ID, "pa_1")
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.core.ApplyAttemptSnapshot(ctx, a.ID, core.Snapshot{Status: state.AttemptCaptured, Amount: res.Payment.Amount, Currency: currency,
		Method: "upi", ProviderPaymentID: "pp_" + a.ID}); err != nil {
		e.t.Fatal(err)
	}
	p, err := e.core.GetPayment(ctx, e.scope, res.Payment.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// With no billing country, the payment's country is the buyer's.
func TestRecipientFallsBackToPaymentCountry(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-10-17", "83.0000")
		p := e.payIn(5000, "USD", &core.CustomerInput{Name: "Bob", Email: "bob@example.com"}, "US")
		inv := only(t, e, p.ID)
		if inv.SupplyType != "export_lut" || inv.PlaceOfSupply != "OUTSIDE_INDIA" || inv.IGST != 0 || inv.CGST != 0 {
			t.Errorf("invoice = %+v", inv)
		}
		if !strings.Contains(string(inv.Recipient), `"country":"US"`) {
			t.Errorf("recipient = %s", inv.Recipient)
		}
	})
}

// A buyer whose country nobody knows is never taken to be Indian: no invoice,
// no number consumed, and the payment is listed in the month's exceptions.
func TestNoCountryIssuesNothingAndListsException(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p := e.payIn(118000, "INR", &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}, "")
		if n := len(e.invoices(p.ID)); n != 0 {
			t.Fatalf("invoices = %d, want none", n)
		}
		// The alert is recorded the way the running service does.
		e.runJobs()
		if k := e.alerts.kinds(); len(k) != 1 || k[0] != "tax.no_country" {
			t.Fatalf("alerts = %v", k)
		}
		rec := alertcenter.New(db, e.clock)
		for _, al := range e.alerts.got {
			if err := rec.Record(ctx, al, e.clock()); err != nil {
				t.Fatal(err)
			}
		}
		// The series counter was not advanced: the next invoice is number 1.
		q, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		if inv := only(t, e, q.ID); !strings.HasSuffix(inv.Number, "0001") && !strings.HasSuffix(inv.Number, "/1") {
			t.Errorf("next number = %q, want the first of the series", inv.Number)
		}
		set, err := e.inv.Reports(ctx, "te_1", "2026-10")
		if err != nil {
			t.Fatal(err)
		}
		var csv string
		for _, f := range set.Files {
			if f.Name == "exceptions.csv" {
				csv = string(f.CSV)
			}
		}
		found := false
		for _, line := range strings.Split(csv, "\n") {
			if strings.Contains(line, p.ID) && strings.Contains(line, "no_country") {
				found = true
			}
		}
		if !found {
			t.Errorf("exceptions.csv lacks the payment %s with no_country:\n%s", p.ID, csv)
		}
	})
}
