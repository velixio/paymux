package dashboard

import (
	"regexp"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// A provider that takes its fee in its own currency: the fee is read in that one,
// not in the currency the buyer paid.
func TestFeeInAnotherCurrencyThanThePayment(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		vw := e.roleClient("viewer")
		app := e.seedApp("alpha")
		at := e.d15(13)
		if err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_1", OrgID: store.DefaultOrgID, Mode: "live", Connector: "simulator",
				Name: "Rupee fees", Status: "active", CreatedAt: at}); err != nil {
				return err
			}
			if err := store.InsertPayment(ctx, tx, store.Payment{ID: "pay_aud", OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", Kind: "one_time", Amount: 30000,
				AmountReceived: 30000, Currency: "AUD", Country: "AU", Status: "succeeded", Metadata: map[string]string{}, ClientSecretHash: "h",
				ExpiresAt: e.d15(20), Version: 1, CreatedAt: at, UpdatedAt: at}); err != nil {
				return err
			}
			if err := store.InsertAttempt(ctx, tx, store.Attempt{ID: "att_aud", OrgID: store.DefaultOrgID, Mode: "live", PaymentID: "pay_aud", ProviderAccountID: "pa_1",
				ProviderRef: "ref", Status: "captured", Method: "card", AmountReceived: 30000, CurrencyReceived: "AUD", CreatedAt: at, UpdatedAt: at}); err != nil {
				return err
			}
			if err := store.SetAttemptProviderFee(ctx, tx, "att_aud", 80000, "INR", 0); err != nil {
				return err
			}
			return store.InsertLedgerEntry(ctx, tx, store.LedgerEntry{ID: "led_aud", OrgID: store.DefaultOrgID, Mode: "live", Kind: "charge", Amount: 30000,
				Currency: "AUD", PaymentID: "pay_aud", AttemptID: "att_aud", OccurredAt: at})
		}); err != nil {
			t.Fatal(err)
		}
		e.seedRates(store.FXRate{Currency: "USD", Date: "2027-01-13", Rate: "80"}, store.FXRate{Currency: "AUD", Date: "2027-01-13", Rate: "60"})
		e.setDefaultCurrency("USD")
		// 300.00 AUD is 225.00 USD; the fee of 800.00 INR is 10.00 USD, not 600.00.
		has(t, e.pageOK(vw, "/dashboard/overview?range=7d"), "<dt>Fees</dt><dd>10.00 USD", "<dt>You keep</dt><dd>215.00 USD")
		has(t, e.pageOK(vw, "/dashboard/fees?range=7d"), "<td>225.00 USD</td><td>10.00 USD</td><td>4.4%</td>")
		body := e.pageOK(vw, "/dashboard/payments/pay_aud")
		has(t, body, "-800.00 INR", "not yet settled, in INR")
		lacks(t, body, "800.00 AUD", "Fee not reported yet")
	})
}

// Fees are the itemized lines of an attempt, or else its settlement's fee and
// tax; they are converted as the revenue is and taken off what is kept.
func TestFeesPageAndWhatIsKept(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		vw := e.roleClient("viewer")
		app, other := e.seedApp("alpha"), e.seedApp("beta")
		at := e.d15(13)
		pay := func(id, appID, account, currency string, amount int64, fee, tax *int64, lines ...store.PaymentFee) {
			t.Helper()
			err := db.Write(ctx, func(tx store.Tx) error {
				if err := store.InsertPayment(ctx, tx, store.Payment{ID: id, OrgID: store.DefaultOrgID, AppID: appID, Mode: "live", Kind: "one_time", Amount: amount,
					AmountReceived: amount, Currency: currency, Country: "US", Status: "succeeded", Metadata: map[string]string{}, ClientSecretHash: "h",
					ExpiresAt: e.d15(20), Version: 1, CreatedAt: at, UpdatedAt: at}); err != nil {
					return err
				}
				if err := store.InsertAttempt(ctx, tx, store.Attempt{ID: "att_" + id, OrgID: store.DefaultOrgID, Mode: "live", PaymentID: id, ProviderAccountID: account,
					ProviderRef: "ref_" + id, Status: "captured", Method: "card", CurrencyReceived: currency, CreatedAt: at, UpdatedAt: at}); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET currency_received = ?, fee = ?, fee_tax = ? WHERE id = ?", currency, fee, tax, "att_"+id); err != nil {
					return err
				}
				if err := store.InsertLedgerEntry(ctx, tx, store.LedgerEntry{ID: "led_" + id, OrgID: store.DefaultOrgID, Mode: "live", Kind: "charge", Amount: amount,
					Currency: currency, PaymentID: id, AttemptID: "att_" + id, OccurredAt: at}); err != nil {
					return err
				}
				if len(lines) == 0 {
					return nil
				}
				return store.ReplaceAttemptFees(ctx, tx, "att_"+id, id, lines, at)
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			for _, a := range [][2]string{{"pa_items", "Itemizer"}, {"pa_settles", "Settler"}, {"pa_silent", "Silent"}} {
				if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: a[0], OrgID: store.DefaultOrgID, Mode: "live", Connector: "simulator",
					Name: a[1], Status: "active", CreatedAt: at}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		n := func(v int64) *int64 { return &v }
		line := func(kind, label, currency string, amount int64, day int) store.PaymentFee {
			return store.PaymentFee{Kind: kind, Code: label, Label: label, Currency: currency, Amount: amount, SourceID: "s", At: e.d15(day)}
		}
		// The lines win over the attempt's own fee, and count once. The booking
		// fee is dated by the charge, the dispute fee by its own day.
		pay("usd", app.ID, "pa_items", "USD", 10000, n(300), nil, line("payment", "Processing", "USD", 300, 14), line("dispute", "Dispute alert", "USD", 200, 14))
		pay("eur", app.ID, "pa_items", "EUR", 8000, nil, nil, line("payment", "Processing", "EUR", 160, 13)) // 90.00 and 1.80 USD
		pay("inr", app.ID, "pa_settles", "INR", 800000, n(16000), n(2880))                                   // 100.00, 2.00 and 0.36 USD
		pay("none", app.ID, "pa_silent", "USD", 1000, nil, nil)
		pay("beta", other.ID, "pa_items", "USD", 5000, nil, nil, line("payment", "Processing", "USD", 100, 13))
		e.seedLedger(ledRow{"usd", "refund", "USD", -1000, at})
		for _, day := range []string{"2027-01-13", "2027-01-14"} {
			e.seedRates(store.FXRate{Currency: "USD", Date: day, Rate: "80"}, store.FXRate{Currency: "EUR", Date: day, Rate: "90"})
		}
		e.setDefaultCurrency("USD")

		tile := func(label, value string) string { return "<span>" + label + "</span><strong>" + value + "</strong>" }
		body := e.pageOK(vw, "/dashboard/fees?range=7d&app="+app.ID)
		has(t, body, tile("Gross", "300.00 USD"), tile("Refunds", "10.00 USD"), tile("Fees", "9.16 USD"), tile("You keep", "280.84 USD"),
			"3.1% of gross", "1 payment has no fee reported",
			`<th scope="row">Itemizer</th><td>2</td><td>190.00 USD</td><td>6.80 USD</td><td>3.6%</td><td>0</td>`,
			`<th scope="row">Settler</th><td>1</td><td>100.00 USD</td><td>2.36 USD</td><td>2.4%</td><td>0</td>`,
			`<th scope="row">Silent</th><td>1</td><td>10.00 USD</td><td>Not reported</td><td>—</td><td>1</td>`,
			`<th scope="row">Processing</th><td>Processing fees</td><td>4.80 USD</td>`, `<th scope="row">Dispute alert</th><td>Dispute fees</td><td>2.00 USD</td>`,
			`<th scope="row">Provider fee</th><td>Processing fees</td><td>2.00 USD</td>`, `<th scope="row">Tax on fees</th><td>Processing fees</td><td>0.36 USD</td>`,
			// Every payment here is by card, so its row is the whole of the three providers.
			`<h2>By payment method</h2>`, `<td>4</td><td>300.00 USD</td><td>9.16 USD</td><td>3.1%</td><td>1</td>`, `<td>2.00 USD</td><td>21.8%</td><td>0.7%</td>`,
			`href="/dashboard/fees?`)
		lacks(t, body, "/dashboard/overview?")

		// One currency on its own is native.
		has(t, e.pageOK(vw, "/dashboard/fees?range=7d&currency=EUR"), tile("Gross", "80.00 EUR"), tile("Fees", "1.60 EUR"), tile("You keep", "78.40 EUR"))

		// Payments that all lack a fee are never shown as costing nothing.
		pay("pay_gbp", app.ID, "pa_silent", "GBP", 5000, nil, nil)
		has(t, e.pageOK(vw, "/dashboard/fees?range=7d&currency=GBP"), tile("Fees", "Not reported"), "1 payment has no fee reported")
		has(t, e.pageOK(vw, "/dashboard/overview?range=7d&currency=GBP"), "<dt>Fees</dt><dd>Not reported")

		// The Overview takes the same fees off, day by day.
		body = e.pageOK(vw, "/dashboard/overview?range=7d")
		has(t, body, "<dt>Fees</dt><dd>10.16 USD", "<dt>You keep</dt><dd>329.84 USD", `href="/dashboard/fees"`)
		fees := map[string]string{}
		for _, m := range regexp.MustCompile(`<tr data-start="(.{10})[^>]*data-fees="(-?\d+)"`).FindAllStringSubmatch(body, -1) {
			fees[m[1]] = m[2]
		}
		if fees["2027-01-13"] != "816" || fees["2027-01-14"] != "200" {
			t.Errorf("fees by day: %v", fees)
		}

		_, csv := e.get(vw, "/dashboard/fees.csv?range=7d&app="+app.ID)
		has(t, csv, "start,provider,method,fee_group,fee,currency,amount,report_currency,report_amount", ",Itemizer,card,Processing fees,Processing,EUR,1.60,USD,1.80",
			",Settler,card,Processing fees,Tax on fees,INR,28.80,USD,0.36")
	})
}
