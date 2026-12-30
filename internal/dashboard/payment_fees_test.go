package dashboard

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/fees"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

// feeConn is a connector that itemizes fees for one provider payment id.
type feeConn struct {
	connector.Connector
	lines map[string][]connector.FeeLine
	calls []string
}

func (c *feeConn) ListPaymentFees(_ context.Context, ref connector.PaymentRef) ([]connector.FeeLine, error) {
	c.calls = append(c.calls, ref.ProviderPaymentID)
	return c.lines[ref.ProviderPaymentID], nil
}

type feeConns struct{ c *feeConn }

func (f feeConns) Get(_ context.Context, id string) (connectors.Live, error) {
	return connectors.Live{Account: store.ProviderAccount{ID: id}, Connector: f.c}, nil
}

func TestFeeSyncItemizesRefundAndDisputeFees(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		at := e.clk.Now().UnixMilli()
		conn := &feeConn{lines: map[string][]connector.FeeLine{}}
		var skew time.Duration
		svc := fees.New(fees.Options{DB: db, Conns: feeConns{conn}, Now: func() time.Time { return e.clk.Now().Add(skew) }})

		// Captured a moment ago and nothing booked yet: read again later.
		if n, err := svc.Sync(ctx); err != nil || n != 0 {
			t.Fatalf("Sync with no lines = %d, %v", n, err)
		}
		if len(conn.calls) != 1 || conn.calls[0] != "pay_RZP_OK" {
			t.Fatalf("calls = %v, want only the captured try", conn.calls)
		}

		conn.lines["pay_RZP_OK"] = []connector.FeeLine{
			{Kind: connector.FeePayment, Code: "payment_processing_percentage_fee", Label: "Processing fee", Amount: 200, Currency: "INR", At: at},
			{Kind: connector.FeePayment, Code: "payment_fraud_prevention_fee", Label: "Fraud prevention", Amount: 36, Currency: "INR", At: at},
			{Kind: connector.FeeRefund, Code: "payment_refund_fee", Label: "Refund fee", Amount: 50, Currency: "INR", SourceID: "rf_1", At: at},
			{Kind: connector.FeeDispute, Code: "payment_dispute_fee", Label: "Dispute fee", Amount: 1500, Currency: "INR", SourceID: "dp_1", At: at},
		}
		if n, err := svc.Sync(ctx); err != nil || n != 1 {
			t.Fatalf("Sync = %d, %v", n, err)
		}
		// Read again for an hour after its refund, then left alone.
		conn.calls = nil
		if n, err := svc.Sync(ctx); err != nil || n != 1 {
			t.Fatalf("Sync within the refund recheck = %d, %v", n, err)
		}
		skew, conn.calls = 2*time.Hour, nil
		if n, err := svc.Sync(ctx); err != nil || n != 1 {
			t.Fatalf("Sync at the end of the recheck = %d, %v", n, err)
		}
		conn.calls = nil
		if n, err := svc.Sync(ctx); err != nil || n != 0 || len(conn.calls) != 0 {
			t.Fatalf("second Sync = %d, %v, calls %v", n, err, conn.calls)
		}
		var lines []store.PaymentFee
		if err := db.Read(ctx, func(q store.Querier) (err error) { lines, err = store.ListPaymentFeeLines(ctx, q, f.pay.ID); return }); err != nil {
			t.Fatal(err)
		}
		if len(lines) != 4 || lines[2].Kind != "refund" || lines[2].SourceID != "rf_1" {
			t.Fatalf("lines = %+v", lines)
		}

		page := e.pageOK(e.roleClient("viewer"), "/dashboard/payments/"+f.pay.ID)
		// 100.00 received less 2.36 + 0.50 + 15.00 in fees.
		has(t, page, "Processing fees", "-2.36 INR", "Fraud prevention", "-0.36 INR",
			"Refund fees", "-0.50 INR", "Dispute fees", "-15.00 INR", "82.14 INR", "Itemized by Razorpay main")
		lacks(t, page, "Provider fee", "Fee not reported yet")

		// A dispute fee booked later is picked up by "Sync from provider".
		conn.lines["pay_RZP_OK"] = conn.lines["pay_RZP_OK"][:3]
		if err := svc.SyncPayment(ctx, f.pay.ID); err != nil {
			t.Fatal(err)
		}
		page = e.pageOK(e.roleClient("admin"), "/dashboard/payments/"+f.pay.ID)
		lacks(t, page, "Dispute fees")
		has(t, page, "97.14 INR")
	})
}

func TestFeeSyncMarksOldPaymentsWithNoFees(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		conn := &feeConn{lines: map[string][]connector.FeeLine{}}
		later := func() time.Time { return e.clk.Now().Add(48 * time.Hour) }
		svc := fees.New(fees.Options{DB: db, Conns: feeConns{conn}, Now: later})
		if n, err := svc.Sync(ctx); err != nil || n != 1 {
			t.Fatalf("Sync = %d, %v", n, err)
		}
		var due []store.FeeDue
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			due, err = store.ListFeesDue(ctx, q, []string{"pa_rzp"}, 10)
			return
		}); err != nil || len(due) != 0 {
			t.Fatalf("due = %+v, %v", due, err)
		}
		_ = f
	})
}

func TestFeesInAnotherCurrencyStillShow(t *testing.T) {
	p := store.Payment{Amount: 15264, AmountReceived: 15264, Currency: "AUD"}
	lines := []store.PaymentFee{{Kind: "payment", Label: "Processing (%)", Amount: 269, Currency: "USD"}, {Kind: "payment", Label: "Fraud prevention", Amount: 7, Currency: "USD"}}
	groups, total, cur, ok := itemizedFees(p, lines)
	if !ok || cur != "USD" || total != 276 || len(groups) != 1 || groups[0].Total != "-2.76 USD" {
		t.Fatalf("itemizedFees = %+v %d %s %v", groups, total, cur, ok)
	}
	d := &Dashboard{}
	m := d.paymentMoney(p, nil, lines, nil, nil)
	if m.Net != "" || m.FeeNote != "Itemized by the provider, in USD" {
		t.Errorf("money = %+v", m)
	}
}

// Paddle refunds the buyer in full and keeps its fee: the fee job stores one
// payment fee line (the refund gives none back) and the payment shows the fee
// and a net that is the loss.
func TestPaddleKeptFeeShowsAsNegativeNet(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		at := e.clk.Now().UnixMilli()
		conn := &feeConn{lines: map[string][]connector.FeeLine{"pay_RZP_OK": {
			{Kind: connector.FeePayment, Code: "paddle_fee", Label: "Paddle fee", Amount: 5500, Currency: "INR", SourceID: "pay_RZP_OK", At: at}}}}
		svc := fees.New(fees.Options{DB: db, Conns: feeConns{conn}, Now: e.clk.Now})
		if n, err := svc.Sync(ctx); err != nil || n != 1 {
			t.Fatalf("Sync = %d, %v", n, err)
		}
		var lines []store.PaymentFee
		if err := db.Read(ctx, func(q store.Querier) (err error) { lines, err = store.ListPaymentFeeLines(ctx, q, f.pay.ID); return }); err != nil {
			t.Fatal(err)
		}
		if len(lines) != 1 || lines[0].Amount != 5500 {
			t.Fatalf("lines = %+v", lines)
		}
		d := &Dashboard{}
		refunded := store.Payment{Amount: 10000, AmountReceived: 10000, AmountRefunded: 10000, Currency: "INR"}
		m := d.paymentMoney(refunded, nil, lines, nil, nil)
		if len(m.FeeGroups) != 1 || m.FeeGroups[0].Total != "-55.00 INR" || m.Net != "-55.00 INR" || !m.NetNegative {
			t.Errorf("full refund money = %+v", m)
		}
		// Partial refund of 40.00: 15.00 of the fee comes back, so 40.00 is kept.
		part := append(slices.Clone(lines), store.PaymentFee{Kind: "refund", Code: "paddle_fee_returned", Amount: -1500, Currency: "INR"})
		m = d.paymentMoney(store.Payment{Amount: 10000, AmountReceived: 10000, AmountRefunded: 4000, Currency: "INR"}, nil, part, nil, nil)
		if m.Net != "20.00 INR" || m.NetNegative {
			t.Errorf("partial refund money = %+v", m)
		}
	})
}
