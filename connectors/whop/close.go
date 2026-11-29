package whop

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/velixio/paymux/pkg/connector"
)

var _ connector.CheckoutCloser = (*whop)(nil)

// CloseCheckout stops a one-time checkout from taking more payments. A Whop
// checkout configuration stays payable after it is paid, and the inline
// variant made for it has a purchase link of its own, so both are closed: the
// variant is archived ("No longer available"), then the configuration is
// deleted ("This checkout isn't available"). Payments made on them keep
// working: capture, void, refund, and the lookup by metadata ref (a payment of
// a deleted configuration no longer names it). Seen in the sandbox.
//
// The variant goes first, so a retry after a failed delete still finds it
// through the configuration. A configuration Whop no longer knows is closed.
// A renewal (subscription) variant is left alone: its memberships renew on it.
func (w *whop) CloseCheckout(ctx context.Context, ref connector.PaymentRef) error {
	id := ref.ProviderOrderID
	if id == "" {
		return nil
	}
	var cc struct {
		Variant struct {
			ID          string `json:"id"`
			BillingType string `json:"billing_type"`
		} `json:"variant"`
		Plan struct {
			ID          string `json:"id"`
			BillingType string `json:"billing_type"`
		} `json:"plan"`
	}
	err := w.do(ctx, "GET", "/checkout_configurations/"+url.PathEscape(id), nil, nil, &cc, nil)
	if errors.Is(err, connector.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("whop: read checkout %s to close it: %w", id, err)
	}
	variant, billing := cc.Variant.ID, cc.Variant.BillingType
	if variant == "" {
		variant, billing = cc.Plan.ID, cc.Plan.BillingType
	}
	if billing != "" && billing != "one_time" {
		return nil
	}
	if variant != "" {
		err := w.do(ctx, "PATCH", "/variants/"+url.PathEscape(variant), nil, map[string]any{"visibility": "archived"}, nil, nil)
		if err != nil && !errors.Is(err, connector.ErrNotFound) {
			return fmt.Errorf("whop: archive variant %s of checkout %s: %w", variant, id, err)
		}
	}
	err = w.do(ctx, "DELETE", "/checkout_configurations/"+url.PathEscape(id), nil, nil, nil, nil)
	if err != nil && !errors.Is(err, connector.ErrNotFound) {
		return fmt.Errorf("whop: delete checkout %s: %w", id, err)
	}
	return nil
}
