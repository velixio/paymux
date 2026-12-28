package clients_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

var live = core.Scope{AppID: "app_1", Mode: "live"}

// onlineInvoice is an unpaid invoice the client has opened a card payment for.
func (e *env) onlineInvoice() (store.Payment, store.Attempt) {
	e.t.Helper()
	p, err := e.svc.Issue(ctx, audit.System, order(e.client(func(c *store.Customer) { c.PayOnline = true })))
	if err != nil {
		e.t.Fatal(err)
	}
	a, err := e.core.CreateAttempt(ctx, p.ID, "pa_card")
	if err != nil {
		e.t.Fatal(err)
	}
	e.snap(a, state.AttemptPending)
	return p, a
}

func (e *env) snap(a store.Attempt, st state.AttemptStatus) {
	e.t.Helper()
	s := core.Snapshot{Status: st, Method: "card", ProviderPaymentID: "pp_" + a.ID}
	if st == state.AttemptCaptured {
		s.Amount, s.Currency = 118000, "INR"
	}
	if _, err := e.core.ApplyAttemptSnapshot(ctx, a.ID, s); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) status(p store.Payment) string {
	e.t.Helper()
	got, err := e.core.GetPayment(ctx, live, p.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return got.Status
}

func (e *env) refund(p store.Payment) error {
	e.t.Helper()
	r, err := e.core.CreateRefund(ctx, core.CreateRefundInput{Scope: live, Actor: audit.System, InitiatedBy: "api", PaymentID: p.ID, Amount: 118000, Reason: "sent back"})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.db.Write(ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE refunds SET status = 'succeeded' WHERE id = ?", r.ID); err != nil {
			return err
		}
		r.Status = "succeeded"
		return e.core.RefundSucceeded(ctx, tx, r)
	})
}

// credited is how much of each invoice of p is credited, oldest first.
func (e *env) credited(p store.Payment) (out []int64) {
	e.t.Helper()
	if err := e.db.Read(ctx, func(q store.Querier) error {
		invs, err := store.InvoicesForPayment(ctx, q, p.ID)
		if err != nil {
			return err
		}
		for _, i := range invs {
			notes, err := store.CreditNotesForInvoice(ctx, q, i.ID)
			if err != nil {
				return err
			}
			var sum int64
			for _, n := range notes {
				sum += n.Total
			}
			out = append(out, sum)
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// Money that came online after the invoice was canceled is sent back: the
// invoice was credited already, and the refund must still be recorded.
func TestRefundOfACreditedInvoice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.onlineInvoice()
		if _, err := e.core.CancelPayment(ctx, live, audit.System, p.ID); err != nil {
			t.Fatal(err)
		}
		e.snap(a, state.AttemptCaptured)
		if err := e.refund(p); err != nil {
			t.Fatalf("the refund cannot be recorded: %v", err)
		}
		if got := e.credited(p); len(got) != 1 || got[0] != 118000 {
			t.Errorf("credited %v", got)
		}
	})
}

// A reissued invoice paid online: the refund credits the new one.
func TestRefundAfterReissueCreditsTheOpenInvoice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.onlineInvoice()
		var id string
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT id FROM invoices WHERE payment_id = ?", p.ID).Scan(&id)
		}); err != nil {
			t.Fatal(err)
		}
		b := customer().Billing
		b.LegalName = "Client Limited"
		if _, err := e.inv.ReissueInvoice(ctx, audit.System, id, b, "name"); err != nil {
			t.Fatal(err)
		}
		e.snap(a, state.AttemptCaptured)
		if err := e.refund(p); err != nil {
			t.Fatalf("the refund cannot be recorded: %v", err)
		}
		if got := e.credited(p); len(got) != 2 || got[0] != 118000 || got[1] != 118000 {
			t.Errorf("credited %v", got)
		}
	})
}

// A card that was being processed and then declined leaves the invoice open:
// it can be paid again, or canceled.
func TestDeclineAfterProcessingLeavesTheInvoiceOpen(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.onlineInvoice()
		e.snap(a, state.AttemptAuthorized)
		if got := e.status(p); got != "processing" {
			t.Fatalf("authorized: %s", got)
		}
		e.snap(a, state.AttemptFailed)
		if got := e.status(p); got != "requires_action" {
			t.Errorf("declined: %s", got)
		}
		if _, err := e.core.OpenPayPage(ctx, p.ID); err != nil {
			t.Errorf("pay again: %v", err)
		}
		if _, err := e.core.CancelPayment(ctx, live, audit.System, p.ID); err != nil {
			t.Errorf("cancel: %v", err)
		}
		if got := e.credited(p); len(got) != 1 || got[0] != 118000 {
			t.Errorf("credited %v", got)
		}
	})
}

// Rejecting a held card payment cancels the payment, so its invoice is credited.
func TestRejectingAHeldPaymentCreditsTheInvoice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.onlineInvoice()
		e.snap(a, state.AttemptFailed) // the provider released the hold
		flags, _ := json.Marshal([]string{core.FlagHeld})
		e.write(func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE payments SET status = 'needs_review', flags = ? WHERE id = ?", string(flags), p.ID)
			return err
		})
		if _, err := e.core.RejectReview(ctx, audit.System, p.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.credited(p); e.status(p) != "canceled" || len(got) != 1 || got[0] != 118000 {
			t.Errorf("%s, credited %v", e.status(p), got)
		}
	})
}

// Paid online and by bank transfer: Paymux cannot send a transfer back, so it
// must not say that it is.
func TestSecondPaymentByBankIsLeftToTheOperator(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "duplicate_payment_action", []byte(`"auto_refund"`)); err != nil {
			t.Fatal(err)
		}
		p, a := e.onlineInvoice()
		e.snap(a, state.AttemptCaptured)
		if _, err := e.core.MarkBankReceived(ctx, core.BankReceipt{Scope: live, Actor: audit.System, PaymentID: p.ID, Amount: 118000, UTR: "U1", ReceivedOn: "2027-01-05"}); err != nil {
			t.Fatal(err)
		}
		if n := e.count("SELECT COUNT(*) FROM refunds"); n != 0 {
			t.Errorf("%d refunds nobody will send", n)
		}
	})
}

// A resend of a paid invoice must not ask for the money again.
func TestResendOfAPaidInvoice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, a := e.onlineInvoice()
		var id string
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT id FROM invoices WHERE payment_id = ?", p.ID).Scan(&id)
		}); err != nil {
			t.Fatal(err)
		}
		resend := func() string {
			t.Helper()
			if _, err := e.inv.ResendDocument(ctx, audit.System, "invoice", id); err != nil {
				t.Fatal(err)
			}
			return e.out.sent[len(e.out.sent)-1].Text
		}
		if got := resend(); !strings.Contains(got, "Amount due") {
			t.Errorf("unpaid: %s", got)
		}
		e.snap(a, state.AttemptCaptured)
		if got := resend(); strings.Contains(got, "Amount due") {
			t.Errorf("paid: %s", got)
		}
	})
}
