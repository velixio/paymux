package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// CloseCheckouts handles checkout.close: every checkout of the payment whose
// connector can close one (connector.CheckoutCloser) is closed, so it takes no
// more cards. A failure leaves the job to be tried again; checkouts already
// closed are closed again harmlessly.
func (s *Service) CloseCheckouts(ctx context.Context, payload json.RawMessage) error {
	var in struct {
		PaymentID string `json:"payment_id"`
	}
	if err := json.Unmarshal(payload, &in); err != nil || in.PaymentID == "" {
		return jobs.Permanent(fmt.Errorf("checkout: bad checkout.close payload: %s", payload))
	}
	var attempts []store.Attempt
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		attempts, err = store.ListAttempts(ctx, q, in.PaymentID)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, a := range attempts {
		if a.ProviderOrderID == "" {
			continue
		}
		live, err := s.o.Conns.Get(ctx, a.ProviderAccountID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cc, ok := live.Connector.(connector.CheckoutCloser)
		if !ok {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		err = cc.CloseCheckout(cctx, connector.PaymentRef{ProviderRef: a.ProviderRef, ProviderOrderID: a.ProviderOrderID})
		cancel()
		if err != nil {
			s.o.Logger.Warn("checkout: a paid checkout could not be closed; it is tried again", "payment", in.PaymentID,
				"attempt", a.ID, "account", a.ProviderAccountID, "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
