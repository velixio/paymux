package paddle

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
)

const (
	getTxn    = "GET /transactions/" + testTxn
	patchTxn  = "PATCH /transactions/" + testTxn
	cancelSub = "POST /subscriptions/" + testSub + "/cancel"
	getSub    = "GET /subscriptions/" + testSub
)

// txnAPI serves one transaction whose fields a test can change. A PATCH cancels
// it while it is unpaid and is refused otherwise, as Paddle does.
type txnAPI struct {
	*routes
	txn map[string]any
	// beforePatch runs when a PATCH arrives (the customer pays meanwhile).
	beforePatch func()
	// patchFails, when set, is the status every PATCH answers.
	patchFails int
}

func newTxnAPI(status string) *txnAPI {
	a := &txnAPI{routes: newRoutes(), txn: map[string]any{"id": testTxn, "status": status, "currency_code": "USD",
		"custom_data": map[string]any{"ref": "pay_ref_01"}}}
	a.h[getTxn] = func(map[string][]string, map[string]any) (int, any) { return 200, dataOf(a.txn) }
	a.h[patchTxn] = func(_ map[string][]string, body map[string]any) (int, any) {
		if a.beforePatch != nil {
			a.beforePatch()
		}
		if a.patchFails != 0 {
			return a.patchFails, errBody("transaction_error", "no")
		}
		switch a.txn["status"] {
		case "paid", "completed", "canceled":
			return 409, errBody("transaction_immutable", "Transaction can't be updated")
		}
		a.txn["status"] = body["status"]
		return 200, dataOf(a.txn)
	}
	return a
}

// count is how many requests "METHOD /path" got.
func (rt *routes) count(key string) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	n := 0
	for _, c := range rt.calls {
		if len(c) > len(key) && c[:len(key)+1] == key+"?" {
			n++
		}
	}
	return n
}

func TestCloseCheckout(t *testing.T) {
	ctx := context.Background()
	ref := connector.PaymentRef{ProviderRef: "pay_ref_01", ProviderOrderID: testTxn}
	closer := func(t *testing.T, a *txnAPI) connector.CheckoutCloser {
		t.Helper()
		c, ok := any(connWith(t, a)).(connector.CheckoutCloser)
		if !ok {
			t.Fatal("paddle does not implement connector.CheckoutCloser: a checkout stays payable")
		}
		return c
	}

	t.Run("an open checkout is canceled, and closing it again is no error", func(t *testing.T) {
		for _, status := range []string{"draft", "ready"} {
			a := newTxnAPI(status)
			c := closer(t, a)
			for range 2 {
				if err := c.CloseCheckout(ctx, ref); err != nil {
					t.Fatalf("%s: %v", status, err)
				}
			}
			if a.txn["status"] != "canceled" || a.count(patchTxn) != 1 || a.bodies[patchTxn]["status"] != "canceled" {
				t.Errorf("%s: status %v after %d patches", status, a.txn["status"], a.count(patchTxn))
			}
		}
	})
	t.Run("a settled checkout is closed already", func(t *testing.T) {
		for _, status := range []string{"paid", "completed", "canceled"} {
			a := newTxnAPI(status)
			if err := closer(t, a).CloseCheckout(ctx, ref); err != nil || a.count(patchTxn) != 0 {
				t.Errorf("%s: %v, %d patches", status, err, a.count(patchTxn))
			}
		}
	})
	t.Run("paid between the read and the cancel", func(t *testing.T) {
		a := newTxnAPI("ready")
		a.beforePatch = func() { a.txn["status"] = "paid" }
		if err := closer(t, a).CloseCheckout(ctx, ref); err != nil {
			t.Errorf("%v", err)
		}
	})
	t.Run("a refusal of a checkout that is still open is reported", func(t *testing.T) {
		a := newTxnAPI("ready")
		a.patchFails = 400
		c := closer(t, a)
		if err := c.CloseCheckout(ctx, ref); !errors.Is(err, connector.ErrRejected) {
			t.Fatalf("err = %v, want the refusal", err)
		}
		a.patchFails = 0 // the retry closes it
		if err := c.CloseCheckout(ctx, ref); err != nil || a.txn["status"] != "canceled" {
			t.Errorf("retry: %v, status %v", err, a.txn["status"])
		}
	})
	t.Run("an outage and a bad key are reported", func(t *testing.T) {
		for code, want := range map[int]error{503: connector.ErrTemporary, 403: connector.ErrInvalidCredentials} {
			a := newTxnAPI("ready")
			a.patchFails = code
			if err := closer(t, a).CloseCheckout(ctx, ref); !errors.Is(err, want) {
				t.Errorf("%d: %v", code, err)
			}
			a.h[getTxn] = func(map[string][]string, map[string]any) (int, any) { return code, errBody("x", "no") }
			if err := closer(t, a).CloseCheckout(ctx, ref); !errors.Is(err, want) {
				t.Errorf("read %d: %v", code, err)
			}
		}
	})
	t.Run("nothing to close", func(t *testing.T) {
		a := newTxnAPI("ready")
		delete(a.h, getTxn) // Paddle does not know it
		c := closer(t, a)
		if err := c.CloseCheckout(ctx, ref); err != nil {
			t.Errorf("unknown transaction: %v", err)
		}
		if err := c.CloseCheckout(ctx, connector.PaymentRef{}); err != nil {
			t.Errorf("no transaction: %v", err)
		}
	})
	t.Run("a subscription's transaction is left alone", func(t *testing.T) {
		for key, val := range map[string]any{"subscription_id": testSub, "custom_data": map[string]any{"ref": "r", "sub": "subs_01"}} {
			a := newTxnAPI("past_due")
			a.txn[key] = val
			if err := closer(t, a).CloseCheckout(ctx, ref); err != nil || slices.ContainsFunc(a.calls, func(c string) bool { return c[:5] == "PATCH" }) {
				t.Errorf("%s: %v, calls %v", key, err, a.calls)
			}
		}
	})
}
