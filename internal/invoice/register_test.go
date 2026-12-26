package invoice_test

import (
	"bytes"
	"encoding/csv"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func (e *env) addAccount(id, connector string) {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: connector,
			Name: connector, Status: "active", CreatedAt: e.now})
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) setFees(a store.Attempt, fees ...store.PaymentFee) {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.ReplaceAttemptFees(ctx, tx, a.ID, a.PaymentID, fees, e.now)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

type regRow map[string]string

var registerCols = []string{"ist_date", "invoice_number", "payment_id", "provider", "method", "buyer_country", "supply_type", "currency",
	"gross", "usd_gross", "inr_rate", "inr_rate_date", "inr_gross", "fee_supplier", "fee_label", "fee_currency", "fee_amount", "fee_inr",
	"gst_on_fees", "net", "net_inr", "refunds", "refunds_inr", "credit_notes", "settlement_id", "settlement_date", "received_on"}

// register returns the rows of the month's accountant register, keyed by column.
func register(t *testing.T, e *env, month string) []regRow {
	t.Helper()
	set, err := e.inv.Reports(ctx, "te_1", month)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range set.Files {
		if f.Name != "accountant_register.csv" {
			continue
		}
		recs, err := csv.NewReader(bytes.NewReader(f.CSV)).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		if len(recs[0]) != len(registerCols) {
			t.Fatalf("header = %v", recs[0])
		}
		for i, c := range registerCols {
			if recs[0][i] != c {
				t.Fatalf("column %d = %q, want %q", i, recs[0][i], c)
			}
		}
		var out []regRow
		for _, r := range recs[1:] {
			row := regRow{}
			for i, c := range registerCols {
				row[c] = r[i]
			}
			out = append(out, row)
		}
		return out
	}
	t.Fatal("no accountant_register.csv in the report set")
	return nil
}

func (r regRow) is(t *testing.T, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if r[k] != v {
			t.Errorf("%s = %q, want %q (row %v)", k, r[k], v, r)
		}
	}
}

func fee(a store.Attempt, code, label, cur string, amount int64) store.PaymentFee {
	return store.PaymentFee{AttemptID: a.ID, PaymentID: a.PaymentID, Kind: "payment", Code: code, Label: label, Currency: cur, Amount: amount, At: day(9)}
}

func TestRegisterRowPerPaymentAndFee(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(9))
		e.setFX("USD", "2026-10-09", "83.2500")
		p, a := e.pay(5000, "USD", usBuyer, "pa_whop")
		e.setFees(a, fee(a, "processing_fee", "Processing", "USD", 150), fee(a, "network_fee", "Network", "USD", 50), fee(a, "fx_fee", "Currency", "USD", 20))

		rows := register(t, e, "2026-10")
		if len(rows) != 4 { // three fee lines and the USD totals row
			t.Fatalf("rows = %v", rows)
		}
		inv := e.invoices(p.ID)[0]
		for i, r := range rows[:3] {
			r.is(t, map[string]string{"ist_date": "2026-10-09", "invoice_number": inv.Number, "payment_id": p.ID, "provider": "whop", "method": "upi",
				"buyer_country": "US", "supply_type": "export_lut", "currency": "USD", "gross": "50.00", "usd_gross": "50.00", "inr_rate": "83.2500",
				"inr_rate_date": "2026-10-09", "inr_gross": "4162.50", "fee_supplier": "Whop (foreign)", "fee_currency": "USD", "gst_on_fees": "0.00",
				"net": "47.80", "net_inr": "3979.34", "refunds": "0.00", "refunds_inr": "0.00"})
			if i == 0 {
				r.is(t, map[string]string{"fee_label": "Processing", "fee_amount": "1.50", "fee_inr": "124.88"})
			}
		}
		rows[1].is(t, map[string]string{"fee_label": "Network", "fee_amount": "0.50", "fee_inr": "41.63"})
		rows[2].is(t, map[string]string{"fee_label": "Currency", "fee_amount": "0.20", "fee_inr": "16.65"})
	})
}

func TestRegisterFeeInOtherCurrency(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(9))
		e.setFX("EUR", "2026-10-09", "90.0000")
		e.setFX("USD", "2026-10-09", "83.2500")
		_, a := e.pay(9000, "EUR", usBuyer, "pa_whop")
		e.setFees(a, fee(a, "processing_fee", "Processing", "USD", 200))

		rows := register(t, e, "2026-10")
		rows[0].is(t, map[string]string{"currency": "EUR", "gross": "90.00", "usd_gross": "97.30", "inr_rate": "90.0000", "inr_gross": "8100.00",
			"fee_currency": "USD", "fee_amount": "2.00", "fee_inr": "166.50", "net": "88.15", "net_inr": "7933.50"})
	})
}

func TestRegisterRazorpayFeeAndGST(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_rzp", "razorpay")
		e.setNow(day(3))
		_, a := e.pay(118000, "INR", intraB2C, "pa_rzp")
		e.settle("pa_rzp", "setl_1", day(5), a, 118000, 2360, 425, 2360, 425, false)

		rows := register(t, e, "2026-10")
		rows[0].is(t, map[string]string{"provider": "razorpay", "currency": "INR", "gross": "1180.00", "inr_rate": "1", "inr_gross": "1180.00",
			"fee_supplier": "Razorpay", "fee_currency": "INR", "fee_amount": "23.60", "fee_inr": "23.60", "gst_on_fees": "4.25",
			"net": "1152.15", "net_inr": "1152.15", "settlement_id": "setl_1", "settlement_date": "2026-10-05"})
	})
}

func TestRegisterRefundShowsCreditNote(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setNow(day(3))
		p, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		e.setNow(day(15))
		e.refund(p, 30000)

		rows := register(t, e, "2026-10")
		cn := e.creditNotes(p.ID)
		if len(cn) != 1 {
			t.Fatalf("credit notes = %v", cn)
		}
		rows[0].is(t, map[string]string{"refunds": "300.00", "refunds_inr": "300.00", "credit_notes": cn[0].Number, "fee_supplier": "", "fee_amount": "",
			"net": "1180.00"})
	})
}

func TestRegisterTotalsPerCurrency(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(3))
		e.pay(118000, "INR", intraB2C, "pa_1")
		e.setNow(day(9))
		e.setFX("USD", "2026-10-09", "83.2500")
		_, a1 := e.pay(5000, "USD", usBuyer, "pa_whop")
		e.setFees(a1, fee(a1, "a", "A", "USD", 150), fee(a1, "b", "B", "USD", 50))
		e.pay(1000, "USD", usBuyer, "pa_whop")

		rows := register(t, e, "2026-10")
		if len(rows) != 6 { // INR, USD x3 (two fee lines, one without), then two totals
			t.Fatalf("rows = %d: %v", len(rows), rows)
		}
		rows[4].is(t, map[string]string{"ist_date": "total", "currency": "INR", "gross": "1180.00", "inr_gross": "1180.00", "net": "1180.00"})
		rows[5].is(t, map[string]string{"ist_date": "total", "currency": "USD", "gross": "60.00", "usd_gross": "60.00", "inr_gross": "4995.00",
			"fee_currency": "USD", "fee_amount": "2.00", "fee_inr": "166.51", "net": "58.00", "net_inr": "4828.49"})
		rows[5].is(t, map[string]string{"invoice_number": "", "payment_id": ""})
	})
}

func TestRegisterBlankINRWhilePending(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(12)) // no USD rate published
		_, a := e.pay(5000, "USD", usBuyer, "pa_whop")
		e.setFees(a, fee(a, "processing_fee", "Processing", "USD", 150))

		rows := register(t, e, "2026-10")
		rows[0].is(t, map[string]string{"gross": "50.00", "inr_rate": "pending", "inr_rate_date": "", "inr_gross": "", "fee_amount": "1.50",
			"fee_inr": "", "net": "48.50", "net_inr": "", "refunds_inr": ""})
		rows[1].is(t, map[string]string{"ist_date": "total", "inr_gross": "", "fee_inr": "", "net_inr": ""})
	})
}

func TestRegisterLaterRefundOnItsOwnMonth(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setNow(day(3))
		p, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		e.setNow(time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC))
		e.refund(p, 30000)
		cn := e.creditNotes(p.ID)[0]

		oct := register(t, e, "2026-10")
		oct[0].is(t, map[string]string{"gross": "1180.00", "refunds": "0.00", "refunds_inr": "0.00", "credit_notes": ""})
		nov := register(t, e, "2026-11")
		if len(nov) != 2 {
			t.Fatalf("november rows = %v", nov)
		}
		nov[0].is(t, map[string]string{"ist_date": "2026-11-05", "invoice_number": e.invoices(p.ID)[0].Number, "payment_id": p.ID, "provider": "fake",
			"method": "upi", "buyer_country": "IN", "supply_type": "b2c", "currency": "INR", "gross": "", "usd_gross": "", "inr_gross": "", "fee_amount": "",
			"net": "", "net_inr": "", "refunds": "300.00", "refunds_inr": "300.00", "credit_notes": cn.Number})
		nov[1].is(t, map[string]string{"ist_date": "total", "currency": "INR", "gross": "0.00", "inr_gross": "0.00", "net": "0.00", "fee_amount": "0.00",
			"gst_on_fees": "0.00", "refunds": "300.00", "refunds_inr": "300.00"})
	})
}

func TestRegisterDisputeCreditNoteCountsAsRefund(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setNow(day(3))
		p, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		e.setNow(day(15))
		e.refund(p, 30000)
		c := e.creditNotes(p.ID)[0]
		c.ID, c.Number, c.Seq, c.RefundID, c.DisputeID, c.Total, c.IssuedAt = "cn_dispute", "CN/2627/000099", 99, "", "dp_1", 50000, day(20)
		err := db.Write(ctx, func(tx store.Tx) error { return store.InsertCreditNote(ctx, tx, c) })
		if err != nil {
			t.Fatal(err)
		}

		rows := register(t, e, "2026-10")
		rows[0].is(t, map[string]string{"refunds": "800.00", "refunds_inr": "800.00", "credit_notes": "CN/2627/000001 CN/2627/000099"})
	})
}

func TestRegisterHolidayRateDate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(9))
		e.setFX("USD", "2026-10-09", "83.2500")
		p, _ := e.pay(5000, "USD", usBuyer, "pa_whop")
		err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE invoices SET fx_source = ? WHERE payment_id = ?", "fbil:2026-10-07", p.ID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		register(t, e, "2026-10")[0].is(t, map[string]string{"inr_rate": "83.2500", "inr_rate_date": "2026-10-07"})
	})
}

func TestRegisterINRPaymentWithUSDFee(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(9))
		e.setFX("USD", "2026-10-09", "83.2500")
		_, a := e.pay(118000, "INR", intraB2C, "pa_whop")
		e.setFees(a, fee(a, "processing_fee", "Processing", "USD", 200))
		register(t, e, "2026-10")[0].is(t, map[string]string{"inr_rate": "1", "fee_currency": "USD", "fee_amount": "2.00", "fee_inr": "166.50",
			"net": "1013.50", "net_inr": "1013.50"})
	})
}

func TestRegisterTotalsMixedFeeCurrencies(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.addAccount("pa_whop", "whop")
		e.setNow(day(9))
		e.setFX("USD", "2026-10-09", "83.2500")
		_, a := e.pay(118000, "INR", intraB2C, "pa_whop")
		e.setFees(a, fee(a, "a", "A", "USD", 200), fee(a, "b", "B", "INR", 5000))
		rows := register(t, e, "2026-10")
		// fee_currency and fee_amount are blank; fee_inr still adds the lines up.
		rows[2].is(t, map[string]string{"ist_date": "total", "fee_currency": "", "fee_amount": "", "fee_inr": "216.50", "gst_on_fees": "0.00",
			"net": "963.50", "net_inr": "963.50"})
	})
}

// The register's currency is the one the money was received in, as the invoice
// takes it, not the one the payment asked for.
func TestRegisterCurrencyIsTheCurrencyReceived(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET currency_received = 'USD' WHERE payment_id = ?", p.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var rows []store.RegisterPayment
		if err := e.db.Read(ctx, func(q store.Querier) (err error) {
			rows, err = store.RegisterPaymentsByID(ctx, q, "te_1", []string{p.ID})
			return
		}); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Currency != "USD" {
			t.Errorf("rows = %+v, want currency USD", rows)
		}
	})
}
