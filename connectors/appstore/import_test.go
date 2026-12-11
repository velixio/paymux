package appstore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
)

const importToken = "6F1C2D3E-0000-4000-8000-000000000001"

// serveStatus makes the fake status API answer with the given transaction.
func (f *fixture) serveStatus(tx map[string]any) {
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"environment": "Sandbox", "data": []any{map[string]any{"lastTransactions": []any{
			map[string]any{"status": 1, "originalTransactionId": origTxn,
				"signedTransactionInfo": f.chain.Sign(f.t, tx), "signedRenewalInfo": f.chain.Sign(f.t, renewalPayload(nil))}}}}})
	}
}

func TestImportTransaction(t *testing.T) {
	f := newFixture(t, "Sandbox")
	tx := txPayload(map[string]any{"appAccountToken": importToken})
	f.serveStatus(tx)
	got, err := f.conn.ImportTransaction(context.Background(), f.chain.Sign(t, tx))
	if err != nil {
		t.Fatal(err)
	}
	if got.AccountToken != importToken || got.Interval != "month" || got.IntervalCount != 1 || got.ProductID != "pro.monthly" {
		t.Errorf("imported %+v", got)
	}
	s := got.Subscription
	if s.ProviderSubscriptionID != origTxn || s.Status != "active" || s.Amount != 999 || s.Currency != "USD" || s.Details["app_account_token"] != importToken || s.Details["transaction_id"] != txnID {
		t.Errorf("subscription %+v", s)
	}
	if p := got.Payment; p.ProviderPaymentID != txnID || p.SubscriptionID != origTxn || p.Amount != 999 || p.Status != connector.PaymentSucceeded {
		t.Errorf("payment %+v", p)
	}

	// A free trial charged nothing: no payment.
	free := txPayload(map[string]any{"appAccountToken": importToken, "price": 0})
	f.serveStatus(free)
	got, err = f.conn.ImportTransaction(context.Background(), f.chain.Sign(t, free))
	if err != nil || got.Payment.ProviderPaymentID != "" {
		t.Errorf("free trial: payment %+v err %v", got.Payment, err)
	}
}

func TestImportTransactionRefusals(t *testing.T) {
	f := newFixture(t, "Sandbox")
	f.serveStatus(txPayload(nil))
	signed := func(over map[string]any) string { return f.chain.Sign(t, txPayload(over)) }
	cases := []struct {
		name   string
		signed string
		want   error
		text   string
	}{
		{"forged", "a.b.c", connector.ErrInvalidSignature, ""},
		{"other app", signed(map[string]any{"bundleId": "com.other"}), connector.ErrRejected, "another app"},
		{"other environment", signed(map[string]any{"environment": "Production"}), connector.ErrEnvironmentMismatch, "Production"},
		{"not a subscription", signed(map[string]any{"type": "Consumable"}), connector.ErrRejected, "auto-renewable"},
		{"unknown product", signed(map[string]any{"productId": "pro.yearly"}), connector.ErrRejected, "pro.yearly"},
	}
	for _, tc := range cases {
		_, err := f.conn.ImportTransaction(context.Background(), tc.signed)
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) || strings.Contains(err.Error(), tc.signed) {
			t.Errorf("%s: %v, want %v mentioning %q", tc.name, err, tc.want, tc.text)
		}
	}
	// Apple's own failures are not refusals of the transaction.
	for _, code := range []int{400, 403, 500} {
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"errorCode":4000000,"errorMessage":"x"}`, code)
		}
		if _, err := f.conn.ImportTransaction(context.Background(), signed(nil)); !errors.Is(err, connector.ErrTemporary) || errors.Is(err, connector.ErrRejected) {
			t.Errorf("Apple %d: %v, want a temporary failure", code, err)
		}
	}
	// Apple does not know the subscription.
	f.handler = func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	if _, err := f.conn.ImportTransaction(context.Background(), signed(nil)); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("unknown to Apple: %v", err)
	}
}
