//go:build sandbox

package whop

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

// TestSandboxHold walks a held payment through the Whop sandbox one step at a
// time, chosen by WHOP_HOLD_STEP, because paying the checkout needs a browser:
//
//	on        turn holding on, then create a checkout to pay
//	fetch     read the checkout WHOP_HOLD_CHECKOUT (expect authorized)
//	capture   capture the held payment WHOP_HOLD_PAYMENT
//	void      void the held payment WHOP_HOLD_PAYMENT
//	off       turn holding off
func TestSandboxHold(t *testing.T) {
	step := os.Getenv("WHOP_HOLD_STEP")
	if step == "" {
		t.Skip("WHOP_HOLD_STEP not set")
	}
	w := sandboxWhop(t, os.Getenv("WHOP_TEST_API_KEY"))
	ctx := context.Background()
	show := func(what string, s connector.PaymentSnapshot, err error) {
		t.Logf("%s: status=%s raw=%q id=%s amount=%d capture_by=%s err=%v", what, s.Status, s.RawStatus,
			s.ProviderPaymentID, s.Amount, time.UnixMilli(s.CaptureBy).UTC().Format(time.RFC3339), err)
	}
	pay := connector.PaymentRef{ProviderPaymentID: os.Getenv("WHOP_HOLD_PAYMENT")}
	switch step {
	case "on", "off":
		st, err := w.SetHold(ctx, step == "on")
		if err != nil {
			t.Fatalf("SetHold: %v", err)
		}
		t.Logf("SetHold(%s): %+v", step, st)
		st, err = w.HoldState(ctx)
		t.Logf("HoldState: %+v err=%v", st, err)
		if step == "on" {
			ref := "HOLD" + time.Now().Format("150405")
			res, err := w.CreateCheckout(ctx, connector.CheckoutRequest{PaymentID: "pay_hold", AttemptID: "att_hold", AppID: "app_hold",
				ProviderRef: ref, Amount: 1000, Currency: "USD", Description: "Paymux hold test",
				Customer: connector.Customer{Email: "sandbox@example.com"}})
			if err != nil {
				t.Fatalf("CreateCheckout: %v", err)
			}
			t.Logf("checkout %s ref %s url %s", res.ProviderOrderID, ref, res.NextAction.URL)
		}
	case "fetch":
		s, err := w.FetchPayment(ctx, connector.PaymentRef{ProviderOrderID: os.Getenv("WHOP_HOLD_CHECKOUT"), ProviderRef: os.Getenv("WHOP_HOLD_REF")})
		show("fetch", s, err)
	case "capture":
		s, err := w.Capture(ctx, pay)
		show("capture", s, err)
		s, err = w.Capture(ctx, pay)
		show("capture again", s, err)
	case "void":
		s, err := w.Void(ctx, pay)
		show("void", s, err)
		s, err = w.Void(ctx, pay)
		show("void again", s, err)
	default:
		t.Fatalf("unknown step %q", step)
	}
}
