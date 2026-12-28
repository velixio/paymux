package core

import (
	"context"
	"slices"

	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
)

// OpenPayPage returns a fresh client secret for the pay page of a payment that
// was invoiced up front and may be paid online. The caller has checked that the
// buyer holds the invoice's own link. Earlier secrets stop working.
func (s *Service) OpenPayPage(ctx context.Context, paymentID string) (string, error) {
	secret := newClientSecret()
	err := s.db.Write(ctx, func(tx store.Tx) error {
		p, err := store.GetPaymentForUpdate(ctx, tx, paymentID)
		if err != nil {
			return mapStoreErr(err, "payment")
		}
		if !slices.Contains([]string{string(state.PaymentCreated), string(state.PaymentRequiresAction), string(state.PaymentFailed)}, p.Status) {
			return newErr(ErrInvalidState, "a payment that is %s cannot be paid", p.Status)
		}
		if !slices.ContainsFunc(p.AllowedConnectors, func(c string) bool { return !isManual(c) }) {
			return newErr(ErrInvalid, "this invoice is paid by bank transfer")
		}
		return store.SetPaymentSecretHash(ctx, tx, p.ID, hashSecret(secret), s.nowUTC())
	})
	return secret, err
}
