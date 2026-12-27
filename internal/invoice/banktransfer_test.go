package invoice_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/velixio/paymux/connectors/bank"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/tax"
)

// newBankEnv is newEnv with two bank accounts linked to app_1. The clock is
// 17 October 2026.
func newBankEnv(t *testing.T, db *store.DB) *env {
	t.Helper()
	e := newEnv(t, db, abcSeries)
	err := db.Write(ctx, func(tx store.Tx) error {
		for _, id := range []string{"pa_bank", "pa_bank2"} {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: "bank",
				Name: id, Status: "active", CreatedAt: e.now}); err != nil {
				return err
			}
			if err := store.LinkAppProviderAccount(ctx, tx, "app_1", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) bankPayment(account string, amount int64) store.Payment {
	e.t.Helper()
	p, err := e.core.CreateBankPayment(ctx, core.BankPaymentInput{Scope: e.scope, Actor: operator, ProviderAccountID: account,
		Amount: amount, Currency: "INR", OrderRef: "PO-7", Description: "Annual plan", Customer: intraB2C})
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) receipt(p store.Payment, amount int64, utr string) core.BankReceipt {
	return core.BankReceipt{Scope: e.scope, Actor: operator, PaymentID: p.ID, Amount: amount, UTR: utr, ReceivedOn: "2026-10-15"}
}

func (e *env) countRows(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) emittedCount(typ string) int { return len(e.eventsOf(typ)) }

func TestBankPaymentWaits(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		if p.Status != "created" || p.Amount != 11800 || p.OrderRef != "PO-7" {
			t.Errorf("payment = %+v", p)
		}
		if d := p.ExpiresAt.Sub(e.clock()); d != 90*24*time.Hour {
			t.Errorf("expires in %v", d)
		}
		if n := e.countRows(`SELECT COUNT(*) FROM payment_attempts WHERE payment_id = ? AND provider_account_id = 'pa_bank' AND status = 'created'`, p.ID); n != 1 {
			t.Errorf("%d attempts", n)
		}
		if len(e.invoices(p.ID)) != 0 {
			t.Error("invoiced before the money came")
		}
		if n := e.countRows(`SELECT COUNT(*) FROM audit_log WHERE action = 'payment.bank_create' AND target = ?`, p.ID); n != 1 {
			t.Errorf("%d audit rows", n)
		}
		in := core.BankPaymentInput{Scope: e.scope, Actor: operator, Amount: 100, Currency: "INR"}
		for name, acc := range map[string]string{"not a bank": "pa_1", "unknown": "pa_none", "another mode": "pa_test"} {
			in.ProviderAccountID = acc
			if _, err := e.core.CreateBankPayment(ctx, in); !errors.Is(err, core.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

func TestMarkBankReceived(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		res, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "utr123"))
		if err != nil {
			t.Fatal(err)
		}
		if res.Payment.Status != "succeeded" || res.Attempt.Method != "bank_transfer" || res.Attempt.ProviderPaymentID != "UTR123" || res.Attempt.ReceivedOn != "2026-10-15" {
			t.Errorf("payment %s, attempt %+v", res.Payment.Status, res.Attempt)
		}
		inv := only(t, e, p.ID)
		if inv.Number != "ABC-INV-27-0001" || inv.PaymentRef != "UTR123" || !inv.IssuedAt.Equal(e.clock()) {
			t.Errorf("invoice %s ref %s issued %v", inv.Number, inv.PaymentRef, inv.IssuedAt)
		}
		if n := e.emittedCount("payment.succeeded"); n != 1 {
			t.Errorf("payment.succeeded emitted %d times", n)
		}
		if n := e.countRows(`SELECT COUNT(*) FROM audit_log WHERE action = 'payment.bank_received' AND target = ? AND actor_id = ?`, p.ID, operator.ID); n != 1 {
			t.Errorf("%d audit rows", n)
		}
		// A provider payment and a bank transfer share the series.
		p2, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		if n := only(t, e, p2.ID).Number; n != "ABC-INV-27-0002" {
			t.Errorf("next number %s", n)
		}
	})
}

func TestMarkBankReceivedTwice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if n := e.countRows(`SELECT COUNT(*) FROM ledger_entries WHERE payment_id = ?`, p.ID); n != 1 {
			t.Errorf("%d ledger entries", n)
		}
		only(t, e, p.ID)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR999")); !errors.Is(err, core.ErrInvalidState) || !strings.Contains(err.Error(), "UTR123") {
			t.Errorf("a second UTR: %v", err)
		}
	})
}

func TestBankUTRUnique(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(e.bankPayment("pa_bank", 11800), 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		other := e.bankPayment("pa_bank", 11800)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(other, 11800, " utr 123 ")); !errors.Is(err, core.ErrConflict) {
			t.Errorf("repeated UTR: %v", err)
		}
		if p, _ := e.core.GetPayment(ctx, e.scope, other.ID); p.Status != "created" || len(e.invoices(other.ID)) != 0 {
			t.Errorf("payment after a repeated UTR: %s", p.Status)
		}
		// Two payments racing for one UTR: one gets it.
		a, b := e.bankPayment("pa_bank", 11800), e.bankPayment("pa_bank", 11800)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, p := range []store.Payment{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); _, errs[i] = e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "RACE1")) }()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Errorf("race: %v / %v", errs[0], errs[1])
		}
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(e.bankPayment("pa_bank2", 11800), 11800, "UTR123")); err != nil {
			t.Errorf("the same UTR at another bank account: %v", err)
		}
	})
}

// Another amount records nothing, so a slip can be put right and the UTR is
// still free for the payment the money belongs to.
func TestBankAmountMismatch(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 1180, "UTR123")); !errors.Is(err, core.ErrInvalid) || !strings.Contains(err.Error(), "118.00 INR") {
			t.Errorf("another amount: %v", err)
		}
		if got, _ := e.core.GetPayment(ctx, e.scope, p.ID); got.Status != "created" || got.AmountReceived != 0 {
			t.Errorf("payment = %s, received %d", got.Status, got.AmountReceived)
		}
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		only(t, e, p.ID)
		// Already received: a repeat that says something else is not a success.
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 1180, "UTR123")); err == nil {
			t.Error("a repeat with another amount passed")
		}
		in := e.receipt(p, 11800, "UTR123")
		in.ReceivedOn = "2026-10-14"
		if _, err := e.core.MarkBankReceived(ctx, in); !errors.Is(err, core.ErrInvalidState) || !strings.Contains(err.Error(), "2026-10-15") {
			t.Errorf("a repeat with another date: %v", err)
		}
	})
}

func TestBankRefundUTRUnique(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		paid := func(account, utr string) store.Payment {
			p := e.bankPayment(account, 11800)
			if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, utr)); err != nil {
				t.Fatal(err)
			}
			return p
		}
		refund := func(p store.Payment, utr string) error {
			_, err := e.core.RecordBankRefund(ctx, core.BankRefund{Scope: e.scope, Actor: operator, PaymentID: p.ID, Amount: 5900, UTR: utr})
			return err
		}
		a, b := paid("pa_bank", "IN1"), paid("pa_bank", "IN2")
		if err := refund(a, "OUT1"); err != nil {
			t.Fatal(err)
		}
		for name, utr := range map[string]string{"another payment's refund": "OUT1", "its own receipt": "IN2", "another receipt": "IN1"} {
			if err := refund(b, utr); !errors.Is(err, core.ErrConflict) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n := len(e.creditNotes(b.ID)); n != 0 {
			t.Errorf("%d credit notes", n)
		}
		if err := refund(paid("pa_bank2", "IN1"), "OUT1"); err != nil {
			t.Errorf("the same UTR at another bank account: %v", err)
		}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, p := range []store.Payment{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = refund(p, "RACE1") }()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Errorf("race: %v / %v", errs[0], errs[1])
		}
	})
}

// The amount of a bank payment is what the buyer sends, also for an app whose
// prices exclude tax: the GST is inside it.
func TestBankAmountIsTheTotal(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		if _, err := e.inv.SetAppTaxProfile(ctx, operator, invoice.AppTaxInput{AppID: "app_1", TaxEntityID: "te_1", IssueInvoices: true,
			SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: false}); err != nil {
			t.Fatal(err)
		}
		p := e.bankPayment("pa_bank", 11800)
		if p.Amount != 11800 {
			t.Fatalf("amount = %d", p.Amount)
		}
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		if inv := only(t, e, p.ID); inv.Total != 11800 || inv.Taxable != 10000 {
			t.Errorf("invoice total %d, taxable %d", inv.Total, inv.Taxable)
		}
	})
}

func TestBankReceiptRefused(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		card, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 11800, Currency: "INR"})
		if err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(*core.BankReceipt){
			"no UTR":          func(r *core.BankReceipt) { r.UTR = "  " },
			"UTR with symbol": func(r *core.BankReceipt) { r.UTR = "UTR<1>" },
			"long UTR":        func(r *core.BankReceipt) { r.UTR = strings.Repeat("A", 65) },
			"future date":     func(r *core.BankReceipt) { r.ReceivedOn = "2026-10-18" },
			"bad date":        func(r *core.BankReceipt) { r.ReceivedOn = "15/10/2026" },
			"zero":            func(r *core.BankReceipt) { r.Amount = 0 },
			"card payment":    func(r *core.BankReceipt) { r.PaymentID = card.Payment.ID },
		} {
			in := e.receipt(p, 11800, "UTR123")
			change(&in)
			if _, err := e.core.MarkBankReceived(ctx, in); !errors.Is(err, core.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		in := e.receipt(p, 11800, "UTR123")
		in.Scope.AppID = "app_other"
		if _, err := e.core.MarkBankReceived(ctx, in); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("another app: %v", err)
		}
		if _, err := e.core.CancelPayment(ctx, e.scope, operator, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); !errors.Is(err, core.ErrInvalidState) {
			t.Errorf("canceled: %v", err)
		}
	})
}

func TestRecordBankRefund(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		refund := func(amount int64, utr string) error {
			_, err := e.core.RecordBankRefund(ctx, core.BankRefund{Scope: e.scope, Actor: operator, PaymentID: p.ID, Amount: amount, UTR: utr, Reason: "Returned"})
			return err
		}
		if err := refund(11800, "R0"); !errors.Is(err, core.ErrNotRefundable) {
			t.Errorf("refund before the money came: %v", err)
		}
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.core.CreateRefund(ctx, core.CreateRefundInput{Scope: e.scope, Actor: operator, InitiatedBy: "api", PaymentID: p.ID}); !errors.Is(err, core.ErrNotRefundable) ||
			!strings.Contains(err.Error(), "bank transfer") {
			t.Errorf("CreateRefund: %v", err)
		}
		if err := refund(11801, "R1"); !errors.Is(err, core.ErrRefundExceeds) {
			t.Errorf("over the balance: %v", err)
		}
		for i := 0; i < 2; i++ { // the second is the same submit again
			if err := refund(5900, "r 1"); err != nil {
				t.Fatal(err)
			}
		}
		if err := refund(100, "R1"); !errors.Is(err, core.ErrConflict) {
			t.Errorf("the same UTR with another amount: %v", err)
		}
		cns := e.creditNotes(p.ID)
		if len(cns) != 1 || cns[0].Number != "ABC-CN-27-0001" || cns[0].Total != 5900 || cns[0].Reason != "Returned" {
			t.Errorf("credit notes = %+v", cns)
		}
		if err := refund(5901, "R2"); !errors.Is(err, core.ErrRefundExceeds) {
			t.Errorf("over what is left: %v", err)
		}
		if n := e.countRows(`SELECT COUNT(*) FROM audit_log WHERE action = 'refund.bank_recorded' AND actor_id = ?`, operator.ID); n != 1 {
			t.Errorf("%d audit rows", n)
		}
		if n := e.countRows(`SELECT COUNT(*) FROM jobs WHERE kind = 'refund.submit'`); n != 0 {
			t.Errorf("%d refund jobs: nothing is sent to a bank", n)
		}
	})
}

func TestRegisterShowsTheDayReceived(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		p := e.bankPayment("pa_bank", 11800)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(p, 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		card, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		want := map[string]string{p.ID: "2026-10-15", card.ID: ""}
		for _, r := range register(t, e, "2026-10") {
			if w, ok := want[r["payment_id"]]; ok && r["received_on"] != w {
				t.Errorf("%s received_on = %q want %q", r["provider"], r["received_on"], w)
			}
		}
	})
}

// A transfer typed in weeks later is still money of the day it arrived: the
// backfill numbers it in that place, with that date.
func TestBackfillDatesABankTransferByTheDayItArrived(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newBankEnv(t, db)
		e.invoicingOff()
		start := e.clock()
		before := e.payAt(time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC), intraB2C, "pa_1")
		after := e.payAt(time.Date(2026, 10, 16, 6, 0, 0, 0, time.UTC), intraB2C, "pa_1")
		e.setNow(start.AddDate(0, 2, 0))
		bank := e.bankPayment("pa_bank", 11800)
		if _, err := e.core.MarkBankReceived(ctx, e.receipt(bank, 11800, "UTR123")); err != nil {
			t.Fatal(err)
		}
		if len(e.invoices(bank.ID)) != 0 {
			t.Fatal("invoiced while issuance is off")
		}
		rep, err := e.inv.Backfill(ctx, operator, from1, time.Date(2026, 11, 1, 0, 0, 0, 0, tax.IST), true)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Rows) != 3 || rep.Rows[0].PaymentID != before.ID || rep.Rows[1].PaymentID != bank.ID || rep.Rows[2].PaymentID != after.ID {
			t.Fatalf("report = %+v", rep)
		}
		if d := only(t, e, bank.ID).IssuedAt.In(tax.IST).Format("2006-01-02"); d != "2026-10-15" {
			t.Errorf("invoice dated %s", d)
		}
	})
}
