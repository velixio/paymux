package invoice_test

import (
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// indiaThenAbroad pays as a buyer with an Indian address while the app issues
// no invoices, then the same customer starts another order from Germany, which
// replaces the address kept on the customer.
func indiaThenAbroad(t *testing.T, e *env, currency string) store.Payment {
	t.Helper()
	india := *interB2C
	india.ExternalRef = "buyer_1"
	p, _ := e.payIn(11800, currency, &india, "IN")
	abroad := &core.CustomerInput{ExternalRef: "buyer_1", Name: "Ravi", Email: "ravi@example.com",
		Billing: store.Billing{Country: "DE", City: "Berlin", Line1: "1 Example Str"}}
	if _, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 10000, Currency: currency,
		OrderRef: "ord_2", Customer: abroad, Country: "DE"}); err != nil {
		t.Fatal(err)
	}
	if got := e.customerCountry(p.CustomerID); got != "DE" {
		t.Fatalf("customer country = %q, want DE", got)
	}
	return p
}

func wantIndianSale(t *testing.T, inv store.Invoice) {
	t.Helper()
	if inv.SupplyType != "b2c" || inv.PlaceOfSupply != "29" || inv.Taxable != 10000 || inv.IGST != 1800 || inv.CGST != 0 || inv.Total != 11800 {
		t.Errorf("invoice = %s, place %s, taxable %d, IGST %d, total %d", inv.SupplyType, inv.PlaceOfSupply, inv.Taxable, inv.IGST, inv.Total)
	}
	if r := string(inv.Recipient); !strings.Contains(r, `"country":"IN"`) || strings.Contains(r, "Berlin") {
		t.Errorf("recipient = %s", r)
	}
}

// An Indian billing address means GST, in any currency: an order made with one
// is invoiced as an Indian sale even when the customer's address has moved
// abroad before the invoice is issued.
func TestOrderWithAnIndianAddressKeepsItsGST(t *testing.T) {
	for _, currency := range []string{"INR", "USD", "EUR"} {
		t.Run(currency, func(t *testing.T) {
			storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
				e := newBackfillEnv(t, db)
				p := indiaThenAbroad(t, e, currency)
				e.backfill(oct1, true)
				wantIndianSale(t, only(t, e, p.ID))
			})
		})
	}
}

// The late path takes the order's own address too.
func TestIssueLateKeepsTheOrdersIndianAddress(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBackfillEnv(t, db)
		p := indiaThenAbroad(t, e, "USD")
		res, err := e.issueLate(p.ID, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Country != "IN" {
			t.Errorf("country = %q, want IN", res.Country)
		}
		wantIndianSale(t, only(t, e, p.ID))
	})
}

// An operator who corrects the address on an issued invoice still decides.
func TestReissueStillCorrectsAnIndianAddress(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, _ := e.payIn(11800, "USD", interB2C, "IN")
		if _, err := e.inv.ReissueInvoice(ctx, operator, only(t, e, p.ID).ID, store.Billing{Country: "US", Line1: "1 Main St", City: "Austin"}, ""); err != nil {
			t.Fatal(err)
		}
		invs := e.invoices(p.ID)
		if len(invs) != 2 {
			t.Fatalf("invoices = %d, want 2", len(invs))
		}
		export := 0
		for _, inv := range invs {
			if inv.PlaceOfSupply == "OUTSIDE_INDIA" {
				export++
			}
		}
		if export != 1 {
			t.Errorf("export invoices = %d, want the corrected one", export)
		}
	})
}

// A buyer who gives another country on the pay page before paying is billed there.
func TestPayPageAddressReplacesTheOrders(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-10-17", "83.0000")
		res, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 5000, Currency: "USD", OrderRef: "ord", Customer: interB2C})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.core.SetBilling(ctx, res.Payment.ID, core.BillingInput{Billing: store.Billing{Country: "DE"}}); err != nil {
			t.Fatal(err)
		}
		a, err := e.core.CreateAttempt(ctx, res.Payment.ID, "pa_1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.core.ApplyAttemptSnapshot(ctx, a.ID, core.Snapshot{Status: "captured", Amount: 5000, Currency: "USD", Method: "card", ProviderPaymentID: "pp_1"}); err != nil {
			t.Fatal(err)
		}
		if inv := only(t, e, res.Payment.ID); inv.SupplyType != "export_lut" {
			t.Errorf("supply = %s, want export_lut", inv.SupplyType)
		}
	})
}
