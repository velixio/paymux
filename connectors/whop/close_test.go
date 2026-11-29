package whop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// closeFake answers the checkout configuration read with variant (404 when
// empty) and records every call, failing those listed in fail.
type closeFake struct {
	mu      sync.Mutex
	variant map[string]any
	fail    map[string]int
	calls   []string
	bodies  map[string]string
}

func (f *closeFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1")
	f.calls = append(f.calls, key)
	b, _ := io.ReadAll(r.Body)
	f.bodies[key] = string(b)
	if code := f.fail[key]; code != 0 {
		write(w, code, map[string]any{"error": map[string]any{"message": "nope"}})
		return
	}
	switch {
	case r.Method == "GET" && f.variant == nil:
		write(w, 404, map[string]any{"error": map[string]any{"type": "not_found", "message": "Resource not found"}})
	case r.Method == "GET":
		write(w, 200, map[string]any{"id": "ch_9", "variant": f.variant})
	case r.Method == "PATCH":
		write(w, 200, map[string]any{"id": f.variant["id"], "visibility": "archived"})
	case r.Method == "DELETE":
		write(w, 200, map[string]any{"id": "ch_9", "deleted": true})
	}
}

func closeConn(t *testing.T, f *closeFake) connector.CheckoutCloser {
	t.Helper()
	if f.bodies == nil {
		f.bodies = map[string]string{}
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c.(connector.CheckoutCloser)
}

func TestCloseCheckoutArchivesTheVariantThenDeletesTheCheckout(t *testing.T) {
	f := &closeFake{variant: map[string]any{"id": "plan_9", "billing_type": "one_time"}}
	if err := closeConn(t, f).CloseCheckout(context.Background(), connector.PaymentRef{ProviderOrderID: "ch_9"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /checkout_configurations/ch_9", "PATCH /variants/plan_9", "DELETE /checkout_configurations/ch_9"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	var body map[string]string
	if json.Unmarshal([]byte(f.bodies["PATCH /variants/plan_9"]), &body) != nil || body["visibility"] != "archived" {
		t.Errorf("variant patch body = %s", f.bodies["PATCH /variants/plan_9"])
	}
}

func TestCloseCheckoutIsIdempotentAndLeavesRenewalsAlone(t *testing.T) {
	ctx := context.Background()
	gone := &closeFake{}
	if err := closeConn(t, gone).CloseCheckout(ctx, connector.PaymentRef{ProviderOrderID: "ch_9"}); err != nil || len(gone.calls) != 1 {
		t.Errorf("checkout already deleted: err=%v calls=%v", err, gone.calls)
	}
	renewal := &closeFake{variant: map[string]any{"id": "plan_9", "billing_type": "renewal"}}
	if err := closeConn(t, renewal).CloseCheckout(ctx, connector.PaymentRef{ProviderOrderID: "ch_9"}); err != nil || len(renewal.calls) != 1 {
		t.Errorf("renewal: err=%v calls=%v", err, renewal.calls)
	}
	if err := closeConn(t, &closeFake{}).CloseCheckout(ctx, connector.PaymentRef{}); err != nil {
		t.Errorf("no checkout id: %v", err)
	}
	// A variant Whop no longer knows is closed already; the checkout is still deleted.
	archived := &closeFake{variant: map[string]any{"id": "plan_9"}, fail: map[string]int{"PATCH /variants/plan_9": 404}}
	if err := closeConn(t, archived).CloseCheckout(ctx, connector.PaymentRef{ProviderOrderID: "ch_9"}); err != nil || len(archived.calls) != 3 {
		t.Errorf("variant gone: err=%v calls=%v", err, archived.calls)
	}
}

// A failed archive keeps the checkout, so the retry finds the variant again.
func TestCloseCheckoutFailureKeepsTheCheckoutForTheRetry(t *testing.T) {
	f := &closeFake{variant: map[string]any{"id": "plan_9", "billing_type": "one_time"}, fail: map[string]int{"PATCH /variants/plan_9": 500}}
	err := closeConn(t, f).CloseCheckout(context.Background(), connector.PaymentRef{ProviderOrderID: "ch_9"})
	if err == nil {
		t.Fatal("a failed archive was not reported")
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "DELETE") {
			t.Fatalf("checkout deleted after a failed archive: %v", f.calls)
		}
	}
}
