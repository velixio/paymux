package invoice_test

import (
	"strings"
	"testing"
	"time"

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
func (e *env) payIn(amount int64, currency string, cust *core.CustomerInput, country string) (store.Payment, store.Attempt) {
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
	a, _ = e.core.GetAttempt(ctx, a.ID)
	return p, a
}

func (e *env) exceptions(month string) string {
	e.t.Helper()
	set, err := e.inv.Reports(ctx, "te_1", month)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range set.Files {
		if f.Name == "exceptions.csv" {
			return string(f.CSV)
		}
	}
	e.t.Fatal("no exceptions.csv")
	return ""
}

// With no billing country, the payment's country is the buyer's.
func TestRecipientFallsBackToPaymentCountry(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-10-17", "83.0000")
		p, _ := e.payIn(5000, "USD", &core.CustomerInput{Name: "Bob", Email: "bob@example.com"}, "US")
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
		p, _ := e.payIn(5000, "USD", &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}, "")
		if n := len(e.invoices(p.ID)); n != 0 {
			t.Fatalf("invoices = %d, want none", n)
		}
		// The series counter was not advanced: the next invoice is number 1.
		q, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		if inv := only(t, e, q.ID); inv.Number != "INV/2627/000001" {
			t.Errorf("next number = %q, want INV/2627/000001", inv.Number)
		}
		csv := e.exceptions("2026-10")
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

// The exceptions sheet is read from the payments: it lists a payment in the
// month it was paid, whenever the alert was raised or acknowledged, and drops
// it once the payment has an invoice.
func TestNoCountryExceptionFollowsThePayment(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.payIn(5000, "USD", &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}, "")
		want := "no_country,payment:" + p.ID + ",2026-10-17"
		e.setNow(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
		e.runJobs() // the alert is raised in December
		if csv := e.exceptions("2026-10"); !strings.Contains(csv, want) {
			t.Errorf("October exceptions lack %q:\n%s", want, csv)
		}
		if csv := e.exceptions("2026-12"); strings.Contains(csv, p.ID) {
			t.Errorf("December exceptions list an October payment:\n%s", csv)
		}
		// Acknowledging the alert does not hide the payment.
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE alerts SET acknowledged_at = 1")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if csv := e.exceptions("2026-10"); !strings.Contains(csv, want) {
			t.Errorf("an acknowledged alert hid the payment:\n%s", csv)
		}
		// The country is learned and the invoice issued: no exception is left.
		err := e.db.Write(ctx, func(tx store.Tx) error {
			c, err := store.GetCustomer(ctx, tx, p.CustomerID)
			if err != nil {
				return err
			}
			c.Billing.Country = "US"
			if err := store.UpdateCustomerBilling(ctx, tx, c.ID, c.Billing, e.clock()); err != nil {
				return err
			}
			_, err = e.inv.IssueForPayment(ctx, tx, p, a, c)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := len(e.invoices(p.ID)); n != 1 {
			t.Fatalf("invoices = %d, want 1", n)
		}
		if csv := e.exceptions("2026-10"); strings.Contains(csv, p.ID) {
			t.Errorf("an invoiced payment is still an exception:\n%s", csv)
		}
	})
}

// A rupee payment whose buyer's country nobody knows is an Indian buyer's: a
// domestic sale, flagged pos_defaulted, never refused.
func TestINRWithNoCountryIsDomestic(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, _ := e.payIn(118000, "INR", &core.CustomerInput{Name: "Nina", Email: "nina@example.com"}, "")
		inv := only(t, e, p.ID)
		if inv.InterState || inv.CGST != 9000 || !inv.HasFlag("pos_defaulted") {
			t.Errorf("invoice = %+v", inv)
		}
		if csv := e.exceptions("2026-10"); strings.Contains(csv, "no_country") {
			t.Errorf("a domestic payment is listed as no_country:\n%s", csv)
		}
	})
}

// renewal creates a captured renewal payment of a subscription of customerID
// whose country is subCountry, through the core's renewal path.
func (e *env) renewal(customerID, currency, subCountry string) (store.Payment, store.Attempt) {
	e.t.Helper()
	now := e.clock()
	sub := store.Subscription{ID: "sub_" + subCountry + currency, OrgID: store.DefaultOrgID, Mode: "live", AppID: e.scope.AppID, CustomerID: customerID,
		Status: "active", BillingMode: "merchant_triggered", ProviderAccountID: "pa_1", ProviderRef: "sref_" + subCountry + currency, Amount: 5000, Currency: currency,
		Interval: "month", IntervalCount: 1, AnchorAt: now, CurrentPeriodStart: now, CurrentPeriodEnd: now.AddDate(0, 1, 0), Country: subCountry,
		Version: 1, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.AddDate(0, 1, 0)}
	var p store.Payment
	var a store.Attempt
	if err := e.db.Write(ctx, func(tx store.Tx) (err error) {
		if err = store.InsertSubscription(ctx, tx, sub); err != nil {
			return
		}
		p, a, err = e.core.CreateRenewalPayment(ctx, tx, core.RenewalInput{OrgID: sub.OrgID, AppID: sub.AppID, Mode: sub.Mode,
			SubscriptionID: sub.ID, CustomerID: sub.CustomerID, Description: "renewal", Amount: sub.Amount, Currency: currency,
			ProviderAccountID: "pa_1", Country: sub.Country})
		return
	}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.core.ApplyAttemptSnapshot(ctx, a.ID, core.Snapshot{Status: state.AttemptCaptured, Amount: p.Amount, Currency: currency,
		Method: "upi", ProviderPaymentID: "pp_" + a.ID}); err != nil {
		e.t.Fatal(err)
	}
	p, err := e.core.GetPayment(ctx, e.scope, p.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return p, a
}

// A renewal carries its subscription's country, so a customer who never gave a
// billing country is still invoiced as a buyer of that country.
func TestRenewalTakesTheSubscriptionsCountry(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-10-17", "83.0000")
		first, _ := e.payIn(5000, "USD", &core.CustomerInput{Name: "Bob", Email: "bob@example.com"}, "") // no country: no invoice
		p, _ := e.renewal(first.CustomerID, "USD", "US")
		if p.Country != "US" {
			t.Fatalf("renewal payment country = %q, want US", p.Country)
		}
		if inv := only(t, e, p.ID); inv.SupplyType != "export_lut" || !strings.Contains(string(inv.Recipient), `"country":"US"`) {
			t.Errorf("invoice = %+v", inv)
		}
	})
}

// A renewal made before payments carried the country has none of its own: the
// subscription's country still applies at issuance, and the exceptions agree.
func TestRenewalWithoutOwnCountryFallsBackToTheSubscription(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-10-17", "83.0000")
		first, _ := e.payIn(5000, "USD", &core.CustomerInput{Name: "Bob", Email: "bob@example.com"}, "")
		e.invoicingOff()
		p, a := e.renewal(first.CustomerID, "USD", "US")
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE payments SET country = '' WHERE id = ?", p.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if csv := e.exceptions("2026-10"); strings.Contains(csv, p.ID) {
			t.Errorf("a payment of a subscription with a country is listed as no_country:\n%s", csv)
		}
		e.invoicingOn()
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			p, _ = store.GetPayment(ctx, tx, p.ID)
			c, err := store.GetCustomer(ctx, tx, p.CustomerID)
			if err != nil {
				return err
			}
			_, err = e.inv.IssueForPayment(ctx, tx, p, a, c)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if inv := only(t, e, p.ID); !strings.Contains(string(inv.Recipient), `"country":"US"`) {
			t.Errorf("invoice = %+v", inv)
		}
	})
}
