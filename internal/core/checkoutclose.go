package core

import (
	"context"

	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
)

// JobCheckoutClose closes the provider checkouts of a payment that takes no
// more payments (payload {"payment_id"}), so a hosted link that stays payable
// after it is paid cannot be used to try more cards. See connector.CheckoutCloser.
const JobCheckoutClose = "checkout.close"

// checkoutsClosedAt reports whether a payment in status takes no more
// payments on its checkouts: paid, held for a decision, canceled or expired.
// A failed payment is not: the buyer may try another card on the same page.
func checkoutsClosedAt(status string) bool {
	switch state.PaymentStatus(status) {
	case state.PaymentSucceeded, state.PaymentNeedsReview, state.PaymentCanceled, state.PaymentExpired:
		return true
	}
	return false
}

// TakesNoMorePayments reports whether p's checkouts are closed.
func TakesNoMorePayments(p store.Payment) bool { return checkoutsClosedAt(p.Status) }

// closeCheckoutsTx queues the closing of p's checkouts in tx when p takes no
// more payments. A job already waiting for p is not queued twice.
func (s *Service) closeCheckoutsTx(ctx context.Context, tx store.Tx, p store.Payment) error {
	if s.jobs == nil || !checkoutsClosedAt(p.Status) {
		return nil
	}
	return s.jobs.Enqueue(ctx, tx, jobs.Job{Kind: JobCheckoutClose, Payload: map[string]string{"payment_id": p.ID},
		DedupeKey: JobCheckoutClose + ":" + p.ID})
}
