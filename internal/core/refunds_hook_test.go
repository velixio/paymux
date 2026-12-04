package core_test

import (
	"context"
	"errors"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
)

// A BeforeInsert error aborts the refund: no refund row, no job.
func TestCreateRefundBeforeInsertAborts(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		p, _ := paidPayment(t, e, 1000)
		boom := errors.New("no")
		var gotAmount int64
		var gotCur string
		_, err := e.svc.CreateRefund(ctx, core.CreateRefundInput{Scope: e.scope, Actor: audit.System, InitiatedBy: "mcp", PaymentID: p.ID,
			BeforeInsert: func(_ context.Context, _ store.Tx, _ store.Payment, amount int64, currency string) error {
				gotAmount, gotCur = amount, currency
				return boom
			}})
		if !errors.Is(err, boom) {
			t.Fatalf("want the hook's error, got %v", err)
		}
		if gotAmount != 1000 || gotCur == "" {
			t.Fatalf("hook saw amount %d currency %q, want the resolved 1000", gotAmount, gotCur)
		}
		var refunds, jobs int
		if err := e.db.Read(ctx, func(q store.Querier) error {
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM refunds`).Scan(&refunds); err != nil {
				return err
			}
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE kind = ?`, core.JobRefundSubmit).Scan(&jobs)
		}); err != nil {
			t.Fatal(err)
		}
		if refunds != 0 || jobs != 0 {
			t.Fatalf("aborted refund left %d refunds and %d jobs", refunds, jobs)
		}
	})
}
