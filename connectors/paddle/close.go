package paddle

import (
	"context"
	"errors"
	"fmt"

	"github.com/velixio/paymux/pkg/connector"
)

var _ connector.CheckoutCloser = (*paddle)(nil)

// CloseCheckout stops a one-time checkout from taking a payment: its
// transaction is canceled, so the payment link and an overlay opened for it no
// longer work. A transaction already paid, completed or canceled takes no more
// payments, and one Paddle does not know cannot take any. A transaction of a
// subscription is left alone: canceling one that is past due would end Paddle's
// own retries.
func (p *paddle) CloseCheckout(ctx context.Context, ref connector.PaymentRef) error {
	id := ref.ProviderOrderID
	if id == "" {
		return nil
	}
	t, err := p.getTransaction(ctx, id)
	if err == nil && !t.ofSubscription() {
		_, err = p.cancelUnpaid(ctx, t)
	}
	if err != nil && !errors.Is(err, connector.ErrNotFound) {
		return fmt.Errorf("paddle: close checkout %s: %w", id, err)
	}
	return nil
}

// ofSubscription is whether t belongs to a subscription, or is the checkout
// that will create one.
func (t transaction) ofSubscription() bool {
	return t.SubscriptionID != "" || t.CustomData["sub"] != nil
}

// paid is whether the customer's money was taken.
func (t transaction) paid() bool { return t.Status == "paid" || t.Status == "completed" }

// cancelUnpaid cancels t unless it is settled, and returns it as it then is:
// canceled or paid. Paddle refuses to cancel a transaction that was paid since
// t was read, so after a refusal the status is read again; a refusal while the
// transaction is still open is an error.
func (p *paddle) cancelUnpaid(ctx context.Context, t transaction) (transaction, error) {
	if t.paid() || t.Status == "canceled" {
		return t, nil
	}
	refused := p.CancelCheckout(ctx, connector.PaymentRef{ProviderOrderID: t.ID})
	if refused == nil {
		t.Status = "canceled"
		return t, nil
	}
	if !errors.Is(refused, connector.ErrRejected) {
		return t, refused
	}
	now, err := p.getTransaction(ctx, t.ID)
	if err != nil {
		return t, err
	}
	if now.paid() || now.Status == "canceled" {
		return now, nil
	}
	return now, refused
}
