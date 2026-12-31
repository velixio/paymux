package dashboard

import (
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestScaledRoundsHalfAwayFromZero(t *testing.T) {
	for _, c := range [][4]int64{{364, 9917, 9100, 397}, {-364, 9917, 9100, -397}, {1, 1, 2, 1}, {-1, 1, 2, -1}, {0, 5, 3, 0},
		{9_000_000_000_000, 9_000_000, 9_000_000, 9_000_000_000_000}} {
		if got := scaled(c[0], c[1], c[2]); got != c[3] {
			t.Errorf("scaled(%d,%d,%d) = %d, want %d", c[0], c[1], c[2], got, c[3])
		}
	}
}

func TestPaymentsShowTheDefaultCurrency(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		vw := e.roleClient("viewer")
		app := e.seedApp("alpha")
		at := e.d15(12)
		seed := func(id, currency, status string, amount, refunded int64) {
			p := store.Payment{ID: id, OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", Kind: "one_time", Amount: amount, AmountRefunded: refunded,
				Currency: currency, Country: "DE", Status: status, Metadata: map[string]string{}, ClientSecretHash: "h", ExpiresAt: at.Add(time.Hour), Version: 1, CreatedAt: at, UpdatedAt: at}
			if status == "succeeded" {
				p.AmountReceived = amount
			}
			if err := db.Write(ctx, func(tx store.Tx) error { return store.InsertPayment(ctx, tx, p) }); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_1", OrgID: store.DefaultOrgID, Mode: "live", Connector: "simulator", Name: "Sim", Status: "active", CreatedAt: at})
		}); err != nil {
			t.Fatal(err)
		}
		seed("pay_told", "EUR", "succeeded", 9100, 1000)
		seed("pay_rate", "EUR", "succeeded", 2000, 0)
		seed("pay_open", "EUR", "created", 5000, 0)
		seed("pay_usd", "USD", "succeeded", 4900, 0)
		seed("pay_norate", "GBP", "succeeded", 7000, 0)
		seed("pay_inr", "INR", "succeeded", 800000, 0)
		e.seedAttempt(store.Attempt{ID: "att_told", OrgID: store.DefaultOrgID, Mode: "live", PaymentID: "pay_told", ProviderAccountID: "pa_1", ProviderRef: "r1", Status: "captured",
			AmountReceived: 9100, CurrencyReceived: "EUR", CreatedAt: at, UpdatedAt: at})
		if err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.SetAttemptUSDAmount(ctx, tx, "att_told", 9917); err != nil {
				return err
			}
			return store.SetAttemptProviderFee(ctx, tx, "att_told", 364, "", 8736)
		}); err != nil {
			t.Fatal(err)
		}
		e.seedRates(store.FXRate{Currency: "USD", Date: "2027-01-12", Rate: "80"}, store.FXRate{Currency: "EUR", Date: "2027-01-12", Rate: "90"})
		row := func(body, id string) string {
			i := strings.Index(body, `href="/dashboard/payments/`+id+`"`)
			if i < 0 {
				t.Fatalf("no row for %s", id)
			}
			r, _, _ := strings.Cut(body[i:], "</tr>")
			return r
		}
		list := func(id string) string { return row(e.pageOK(vw, "/dashboard/payments?q="+id), id) }

		// Off: only the currency paid.
		if r := list("pay_told"); strings.Contains(r, "USD") || !strings.Contains(r, "91.00 EUR") {
			t.Errorf("setting off: %s", r)
		}
		e.setDefaultCurrency("USD")
		if r := list("pay_told"); !strings.Contains(r, ">99.17 USD</span>") || !strings.Contains(r, "91.00 EUR</small>") {
			t.Errorf("reported by the provider: %s", r)
		}
		has(t, list("pay_rate"), "≈ 22.50 USD", "20.00 EUR</small>", "1 EUR = 1.1250 USD, rate of 2027-01-12")
		has(t, list("pay_open"), "≈ 56.25 USD", "50.00 EUR</small>")
		has(t, list("pay_inr"), "≈ 100.00 USD", "8000.00 INR</small>")
		if r := list("pay_usd"); strings.Contains(r, "≈") || strings.Count(r, "49.00 USD") != 1 {
			t.Errorf("already USD: %s", r)
		}
		if r := list("pay_norate"); strings.Contains(r, "USD") || !strings.Contains(r, "70.00 GBP") {
			t.Errorf("no rate: %s", r)
		}

		body := e.pageOK(vw, "/dashboard/payments/pay_told")
		has(t, body, `<span class="pt-default">99.17 USD</span> <small class="muted">91.00 EUR</small>`,
			`<span class="pt-default">≈ -3.97 USD</span> <small class="muted">-3.64 EUR</small>`,
			`<span class="pt-default">≈ -10.90 USD</span> <small class="muted">-10.00 EUR</small>`,
			`<span class="pt-default">≈ 95.20 USD</span> <small class="muted">87.36 EUR</small>`, "as the provider reported it")
		has(t, e.pageOK(vw, "/dashboard/payments/pay_rate"), `<span class="pt-default">≈ 22.50 USD</span>`, "≈ 1 EUR = 1.1250 USD")
		lacks(t, e.pageOK(vw, "/dashboard/payments/pay_usd"), "pt-default\"")

		// The provider's figure is in USD, so another default uses the rate.
		e.setDefaultCurrency("INR")
		has(t, list("pay_told"), "≈ 8190.00 INR", "91.00 EUR</small>")

		// Analytics adds every currency up at the daily rates.
		e.setDefaultCurrency("USD")
		an := e.pageOK(vw, "/dashboard/analytics?range=7d")
		// 91.00 + 20.00 EUR = 124.875 (102.38 + 22.50 by currency and day: 124.88), 49.00 USD, 8000.00 INR = 100.00
		has(t, an, "273.88 USD", "11.25 USD", "All, converted to USD", "USD, converted", "Amounts not included: 70.00 GBP")
		eur := e.pageOK(vw, "/dashboard/analytics?range=7d&currency=EUR")
		has(t, eur, "111.00 EUR", "EUR, native amount")
		lacks(t, eur, "Amounts not included")
		_, csv := e.get(vw, "/dashboard/analytics/countries.csv?range=7d")
		has(t, csv, "273.88 USD,11.25 USD,USD")
	})
}
