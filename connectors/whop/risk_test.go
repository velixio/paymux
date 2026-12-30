package whop

import (
	"encoding/json"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
)

func decodePayment(t *testing.T, body string) paymentEntity {
	t.Helper()
	var p paymentEntity
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return p
}

func TestSnapshotReadsRiskReview(t *testing.T) {
	s, err := decodePayment(t, `{"id":"pay_1","status":"paid","total":4.99,"currency":"usd",
		"risk_score":19,"ip_address":"203.0.113.24","three_ds_verified":false,
		"billing_address":{"city":"Testville","state":"Sample State","country":"US","line1":"1 Main St","postal_code":"10080"},
		"verification_checks":{"address_line1":"FAIL","zip_code":"PASS","card_security_code":"pass","authorization_code":"A1B2C3"}}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	r := s.Risk
	if r.Score == nil || *r.Score != 19 {
		t.Fatalf("score = %v", r.Score)
	}
	if r.IPAddress != "203.0.113.24" || r.City != "Testville" || r.Region != "Sample State" || r.Country != "US" || r.PostalCode != "10080" {
		t.Fatalf("buyer facts = %+v", r)
	}
	if r.AddressCheck != "no_match" || r.PostalCheck != "match" || r.CVVCheck != "match" || r.AuthorizationCode != "A1B2C3" {
		t.Fatalf("checks = %+v", r)
	}
	if r.ThreeDSecure == nil || *r.ThreeDSecure {
		t.Fatalf("3DS = %v", r.ThreeDSecure)
	}
}

func TestSnapshotKeepsAnUnknownCheckResult(t *testing.T) {
	s, err := decodePayment(t, `{"id":"pay_1","status":"paid","total":1,"currency":"usd",
		"verification_checks":{"zip_code":"NOT_PROVIDED"}}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Risk.PostalCheck != "not_provided" {
		t.Fatalf("postal = %q", s.Risk.PostalCheck)
	}
}

// Risk data is for display: a field in an unexpected shape must never stop a
// payment from being processed.
func TestUnexpectedRiskShapesDoNotBreakThePayment(t *testing.T) {
	s, err := decodePayment(t, `{"id":"pay_1","status":"paid","total":1,"currency":"usd",
		"risk_score":{"value":1},"ip_address":7,"three_ds_verified":"yes",
		"billing_address":"none","verification_checks":[1]}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Risk.Empty() {
		t.Fatalf("risk = %+v", s.Risk)
	}
}

func TestSnapshotWithoutRiskDataIsEmpty(t *testing.T) {
	s, err := decodePayment(t, `{"id":"pay_1","status":"paid","total":1,"currency":"usd",
		"risk_score":null,"ip_address":null,"three_ds_verified":false,"verification_checks":null}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Risk.Empty() {
		t.Fatalf("a bare false 3DS flag alone should not count as risk data: %+v", s.Risk)
	}
}

func TestSnapshotReadsWhopFee(t *testing.T) {
	usd, err := decodePayment(t, `{"id":"pay_u","status":"paid","total":91.0,"currency":"eur","usd_total":99.17}`).snapshot()
	if err != nil || usd.Amount != 9100 || usd.Currency != "EUR" || usd.USDAmount != 9917 {
		t.Errorf("usd_total: %+v %v", usd, err)
	}
	s, err := decodePayment(t, `{"id":"pay_f","status":"paid","total":20.00,"currency":"usd","amount_after_fees":18.62}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Fee != 138 || s.Net != 1862 {
		t.Errorf("fee, net = %d, %d; want 138, 1862", s.Fee, s.Net)
	}
	s, err = decodePayment(t, `{"id":"pay_g","status":"paid","total":20.00,"currency":"usd"}`).snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Fee != 0 || s.Net != 0 {
		t.Errorf("without amount_after_fees: fee, net = %d, %d", s.Fee, s.Net)
	}
}

func TestFeeLinesFromTheLedger(t *testing.T) {
	var pg ledgerPage
	if err := json.Unmarshal([]byte(`{"data":[
		{"line_type":"payment_refund","amount":"-9950000000","currency":{"code":"usd","precision":"100000000"},"source":{"id":"rf_1"}},
		{"line_type":"fraud_prevention_fee","amount":"-7000000","currency":{"code":"usd","precision":"100000000"},"posted_at":"2026-11-27T20:05:08Z","source":{"id":"pay_1"}},
		{"line_type":"payment_gross","amount":"9950000000","currency":{"code":"usd","precision":"100000000"},"source":{"id":"pay_1"}},
		{"line_type":"payment_dispute_fee","amount":"-1500000000","currency":{"code":"usd","precision":"100000000"},"source":{"id":"pay_1"}},
		{"line_type":"payment_refund_fee","amount":"-50000000","currency":{"code":"usd","precision":"100000000"},"source":{"id":"rf_1"}},
		{"line_type":"withdrawal_fee_reversal","amount":"25000000","currency":{"code":"usd","precision":"100000000"},"source":{"id":"wdrl_1"}}
	]}`), &pg); err != nil {
		t.Fatal(err)
	}
	var got []connector.FeeLine
	for _, l := range pg.Data {
		f, ok, err := feeLine(l)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			got = append(got, f)
		}
	}
	want := []struct {
		kind   connector.FeeKind
		amount int64
		label  string
	}{{connector.FeePayment, 7, "Fraud prevention"}, {connector.FeeDispute, 1500, "Dispute fee"}, {connector.FeeRefund, 50, "Refund fee"}, {connector.FeeOther, -25, "Withdrawal fee reversal"}}
	if len(got) != len(want) {
		t.Fatalf("lines = %+v", got)
	}
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].Amount != w.amount || got[i].Label != w.label || got[i].Currency != "USD" {
			t.Errorf("line %d = %+v, want %+v", i, got[i], w)
		}
	}
	if got[0].At == 0 || got[2].SourceID != "rf_1" {
		t.Errorf("at/source = %+v", got)
	}
}
