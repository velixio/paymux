package core_test

import (
	"encoding/json"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
)

func TestSuccessAfterRefundGoesToReview(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "review_after_refunds", json.RawMessage(`1`)); err != nil {
			t.Fatal(err)
		}
		first := e.customerPayment(500, "u-1")
		if r := e.apply(e.attempt(first.ID).ID, paidWith(500, "1111", 10)); r.Payment.Status != "succeeded" {
			t.Fatalf("first payment: %s", r.Payment.Status)
		}
		// No refund yet: the next payment succeeds.
		second := e.customerPayment(500, "u-1")
		if r := e.apply(e.attempt(second.ID).ID, paidWith(500, "1111", 10)); r.Payment.Status != "succeeded" {
			t.Fatalf("before any refund: %s %v", r.Payment.Status, r.Payment.Flags)
		}
		if _, err := e.svc.CreateRefund(ctx, core.CreateRefundInput{Scope: e.scope, Actor: audit.System, InitiatedBy: "api", PaymentID: first.ID, Amount: 500}); err != nil {
			t.Fatal(err)
		}

		// Same customer: review.
		third := e.customerPayment(500, "u-1")
		r := e.apply(e.attempt(third.ID).ID, paidWith(500, "1111", 10))
		if r.Payment.Status != "needs_review" || !r.Payment.HasFlag(core.FlagRefundHistory) || !core.Approvable(r.Payment) {
			t.Fatalf("after a refund: %s %v", r.Payment.Status, r.Payment.Flags)
		}

		// Another customer record with the same email: review too.
		res, err := e.svc.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 500, Currency: "INR", OrderRef: "ord-2",
			Customer: &core.CustomerInput{ExternalRef: "u-1-new", Email: "U-1@Example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Payment.CustomerID == first.CustomerID {
			t.Fatal("expected a new customer record")
		}
		if r := e.apply(e.attempt(res.Payment.ID).ID, paidWith(500, "1111", 10)); !r.Payment.HasFlag(core.FlagRefundHistory) {
			t.Fatalf("same email, new customer: %s %v", r.Payment.Status, r.Payment.Flags)
		}

		// Someone else is not affected.
		other := e.customerPayment(500, "u-2")
		if r := e.apply(e.attempt(other.ID).ID, paidWith(500, "2222", 10)); r.Payment.Status != "succeeded" {
			t.Fatalf("other customer: %s %v", r.Payment.Status, r.Payment.Flags)
		}

		// 0 turns it off.
		if err := e.set.SetOrg(ctx, audit.System, store.DefaultOrgID, "review_after_refunds", json.RawMessage(`0`)); err != nil {
			t.Fatal(err)
		}
		off := e.customerPayment(500, "u-1")
		if r := e.apply(e.attempt(off.ID).ID, paidWith(500, "1111", 10)); r.Payment.Status != "succeeded" {
			t.Fatalf("rule off: %s %v", r.Payment.Status, r.Payment.Flags)
		}
	})
}
