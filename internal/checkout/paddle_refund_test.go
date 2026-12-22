package checkout_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/velixio/paymux/connectors/paddle"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// A Paddle transaction is "paid" for a moment before it is "completed", and
// only then can it be refunded. The refund job waits for it. One that never
// completes must end as a failed refund before the job's tries run out: a dead
// job would leave the refund pending, and its amount reserved, for good. The
// real connector and the real queue run here, because the connector's patience
// has to fit inside the queue's retries (at their shortest: jitter -20%).
func TestRefundOfAPaidPaddleTransaction(t *testing.T) {
	const txn = "txn_01hv8wptq8987qeep44cyrewp9"
	for name, tc := range map[string]struct {
		completesAfter time.Duration // 0: never
		status         string
		sent           int32
	}{
		"it completes and the retry refunds it": {completesAfter: 3 * time.Minute, status: "succeeded", sent: 1},
		"it never completes":                    {status: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, e *env) {
				p, _ := paid(t, e)
				start := e.clk.Now()
				var sent atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var data map[string]any
					if r.Method == "POST" {
						sent.Add(1)
						data = map[string]any{"id": "adj_1", "action": "refund", "status": "approved", "transaction_id": txn, "currency_code": "INR",
							"totals": map[string]any{"total": "50000"}}
					} else {
						status := "paid"
						if tc.completesAfter > 0 && e.clk.Now().Sub(start) >= tc.completesAfter {
							status = "completed"
						}
						data = map[string]any{"id": txn, "status": status, "currency_code": "INR",
							"details":  map[string]any{"totals": map[string]any{"grand_total": "50000"}},
							"payments": []any{map[string]any{"status": "captured", "captured_at": start.Format(time.RFC3339)}}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				}))
				defer srv.Close()
				deps := connectortest.NewDeps(srv, start)
				deps.Clock = e.clk.Now
				pc, err := paddle.New(json.RawMessage(`{"api_key":"k","checkout_url":"https://pay.example.com/checkout","sandbox":true}`), deps)
				if err != nil {
					t.Fatal(err)
				}
				e.fake.Locked(func() {
					e.fake.RefundFn = func(req connector.RefundRequest) (connector.RefundSnapshot, error) {
						req.ProviderPaymentID = txn
						return pc.(connector.Refunder).Refund(ctx, req)
					}
				})
				r, err := e.core.CreateRefund(ctx, core.CreateRefundInput{Scope: e.scope, Actor: audit.System, InitiatedBy: "api", PaymentID: p.ID})
				if err != nil {
					t.Fatal(err)
				}
				q := jobs.New(e.db, jobs.Options{Clock: e.clk.Now, Jitter: func() float64 { return -0.2 }})
				q.Register(core.JobRefundSubmit, e.flow.SubmitRefund)
				q.Register(core.JobCheckoutClose, e.flow.CloseCheckouts)
				for range 60 * 6 { // an hour, ten seconds at a time
					if _, err := q.RunOnce(ctx); err != nil {
						t.Fatal(err)
					}
					e.clk.Add(10 * time.Second)
				}
				got, err := e.core.GetRefund(ctx, e.scope, r.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Status != tc.status || sent.Load() != tc.sent {
					t.Errorf("refund is %s after %d sends, want %s after %d", got.Status, sent.Load(), tc.status, tc.sent)
				}
				if n := e.count("SELECT COUNT(*) FROM jobs WHERE kind = 'refund.submit' AND state = 'done'"); n != 1 {
					t.Errorf("the refund job did not finish (%d done)", n)
				}
			})
		})
	}
}
