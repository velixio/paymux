package paddle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// feeServer answers the two reads ListPaymentFees makes with the given JSON.
func feeServer(t *testing.T, txn, adjustments string) *paddle {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /transactions/" + testTxn:
			_, _ = w.Write([]byte(txn))
		case "GET /adjustments":
			if r.URL.Query().Get("transaction_id") != testTxn {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write([]byte(adjustments))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c.(*paddle)
}

const liveTxn = `{"data":{"id":"` + testTxn + `","status":"completed","currency_code":"USD","created_at":"2026-12-01T10:00:00Z",
 "details":{"totals":{"total":"100","fee":"55","earnings":"45","currency_code":"USD"},
 "payout_totals":{"total":"100","fee":"55","fee_rate":"0.05","earnings":"45","currency_code":"USD"}}}}`

func TestListPaymentFeesFullRefundKeepsTheFee(t *testing.T) {
	p := feeServer(t, liveTxn, `{"data":[
	 {"id":"adj_01full","action":"refund","type":"full","status":"approved","currency_code":"USD","created_at":"2026-12-02T10:00:00Z",
	  "totals":{"total":"100","fee":"55","retained_fee":"55","earnings":"45","currency_code":"USD"},
	  "payout_totals":{"total":"100","fee":"55","retained_fee":"55","earnings":"45","currency_code":"USD"}},
	 {"id":"adj_01pend","action":"refund","type":"partial","status":"pending_approval","currency_code":"USD","payout_totals":{"fee":"10","retained_fee":"0","currency_code":"USD"}},
	 {"id":"adj_01rej","action":"refund","type":"partial","status":"rejected","currency_code":"USD","payout_totals":{"fee":"10","retained_fee":"0","currency_code":"USD"}}],
	 "meta":{"pagination":{"has_more":false}}}`)
	got, err := p.ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
	if err != nil {
		t.Fatal(err)
	}
	// The fee Paddle kept on the refund gives back nothing: one line, the fee.
	if len(got) != 1 {
		t.Fatalf("lines = %+v", got)
	}
	l := got[0]
	if l.Kind != connector.FeePayment || l.Amount != 55 || l.Currency != "USD" || l.SourceID != testTxn || l.At == 0 {
		t.Errorf("line = %+v", l)
	}
	if _, ok := connector.Connector(p).(connector.FeeLister); !ok || !p.Info().Has(connector.CapFees) {
		t.Error("not advertised as a fee lister")
	}
}

func TestListPaymentFeesPartialRefundGivesBackTheProratedFee(t *testing.T) {
	// $1.00 payment, fee 55; a 40% refund: Paddle's fee share for it is 22 and
	// it retains 7 of that, so 15 is given back. Earnings are prorated (45*40%).
	p := feeServer(t, liveTxn, `{"data":[
	 {"id":"adj_01part","action":"refund","type":"partial","status":"approved","currency_code":"USD","created_at":"2026-12-02T10:00:00Z",
	  "totals":{"total":"40","fee":"22","retained_fee":"7","earnings":"18","currency_code":"USD"},
	  "payout_totals":{"total":"40","fee":"22","retained_fee":"7","earnings":"18","currency_code":"USD"}},
	 {"id":"adj_01cred","action":"credit","type":"partial","status":"approved","currency_code":"USD","payout_totals":{"fee":"5","retained_fee":"0","currency_code":"USD"}}],
	 "meta":{"pagination":{"has_more":false}}}`)
	got, err := p.ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Amount != 55 {
		t.Fatalf("lines = %+v", got)
	}
	r := got[1]
	if r.Kind != connector.FeeRefund || r.Amount != -15 || r.SourceID != "adj_01part" || r.Currency != "USD" {
		t.Errorf("refund line = %+v", r)
	}
	var sum int64
	for _, l := range got {
		sum += l.Amount
	}
	if sum != 40 {
		t.Errorf("fees net of the give-back = %d, want 40", sum)
	}
}

func TestListPaymentFeesPrefersPayoutTotalsAndPages(t *testing.T) {
	txn := `{"data":{"id":"` + testTxn + `","currency_code":"EUR","details":{"totals":{"fee":"60","currency_code":"EUR"},"payout_totals":{"fee":"55","currency_code":"USD"}}}}`
	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/adjustments" {
			_, _ = w.Write([]byte(txn))
			return
		}
		pages++
		if r.URL.Query().Get("after") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"adj_1","action":"refund","status":"approved","payout_totals":{"fee":"10","retained_fee":"4","currency_code":"USD"}}],"meta":{"pagination":{"has_more":true}}}`))
			return
		}
		if r.URL.Query().Get("after") != "adj_1" {
			t.Errorf("after = %q", r.URL.Query().Get("after"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"adj_2","action":"refund","status":"approved","currency_code":"EUR","totals":{"fee":"3","retained_fee":"0"}}],"meta":{"pagination":{"has_more":false}}}`))
	}))
	defer srv.Close()
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.(*paddle).ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	var amounts []int64
	var curs []string
	for _, l := range got {
		amounts, curs = append(amounts, l.Amount), append(curs, l.Currency)
	}
	if pages != 2 || !slices.Equal(amounts, []int64{55, -6, -3}) || !slices.Equal(curs, []string{"USD", "USD", "EUR"}) {
		t.Errorf("pages %d, lines %s", pages, b)
	}
}

func TestListPaymentFeesErrors(t *testing.T) {
	p := feeServer(t, liveTxn, `{"data":[]}`)
	if _, err := p.ListPaymentFees(context.Background(), connector.PaymentRef{}); err == nil {
		t.Error("no id: want an error")
	}
	if _, err := p.ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: "pay_x"}); err == nil {
		t.Error("not a transaction id: want an error")
	}
	bad := feeServer(t, `{"data":{"id":"`+testTxn+`","details":{"payout_totals":{"fee":"-5"}}}}`, `{"data":[]}`)
	if _, err := bad.ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn}); err == nil {
		t.Error("negative fee: want an error")
	}
	none := feeServer(t, `{"data":{"id":"`+testTxn+`","details":{"totals":{"fee":null}}}}`, `{"data":[]}`)
	if got, err := none.ListPaymentFees(context.Background(), connector.PaymentRef{ProviderPaymentID: testTxn}); err != nil || len(got) != 0 {
		t.Errorf("no fee yet: %+v, %v", got, err)
	}
}
