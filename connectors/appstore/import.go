package appstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/velixio/paymux/pkg/connector"
)

var _ connector.TransactionImporter = (*Connector)(nil)

// ImportTransaction implements connector.TransactionImporter. It verifies the
// signed transaction (StoreKit 2 Transaction.jwsRepresentation), checks it is
// an auto-renewable subscription of this app and environment, reads the
// billing interval of its product from the account's products, and asks Apple
// for the subscription's current state. No error quotes the transaction.
func (c *Connector) ImportTransaction(ctx context.Context, signed string) (connector.ImportedTransaction, error) {
	tx := new(txInfo)
	if err := c.verifier.verify(signed, tx); err != nil {
		return connector.ImportedTransaction{}, invalid(err)
	}
	if tx.BundleID != c.cfg.BundleID {
		return connector.ImportedTransaction{}, fmt.Errorf("%w: the transaction is for another app (bundle id)", connector.ErrRejected)
	}
	if tx.Environment != c.cfg.Environment {
		return connector.ImportedTransaction{}, fmt.Errorf("%w: the transaction is for the %s environment, this account is %s",
			connector.ErrEnvironmentMismatch, tx.Environment, c.cfg.Environment)
	}
	if tx.Type != subscriptionType {
		return connector.ImportedTransaction{}, fmt.Errorf("%w: the transaction is not an auto-renewable subscription", connector.ErrRejected)
	}
	var products map[string]struct {
		Interval      string `json:"interval"`
		IntervalCount int    `json:"interval_count"`
	}
	if c.cfg.Products != "" {
		if err := json.Unmarshal([]byte(c.cfg.Products), &products); err != nil {
			return connector.ImportedTransaction{}, fmt.Errorf("%w: the account's products are not valid JSON", connector.ErrRejected)
		}
	}
	p, ok := products[tx.ProductID]
	if !ok {
		return connector.ImportedTransaction{}, fmt.Errorf("%w: product %q is not in this account's products; add it with its billing interval",
			connector.ErrRejected, tx.ProductID)
	}
	amount, err := toMinor(tx.Price, tx.Currency)
	if err != nil {
		return connector.ImportedTransaction{}, fmt.Errorf("%w: %v", connector.ErrRejected, err)
	}
	snap, err := c.FetchSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: tx.OriginalTransactionID})
	switch {
	case errors.Is(err, connector.ErrNotFound):
		return connector.ImportedTransaction{}, err // Apple has no such subscription: the transaction is no good
	case err != nil:
		// Apple's answer is not the buyer's fault, whatever it was (a 4xx, a
		// response that does not verify): the import can be retried, so it must
		// not look like a refused transaction.
		if errors.Is(err, connector.ErrTemporary) || errors.Is(err, connector.ErrInvalidCredentials) || errors.As(err, new(connector.ErrRateLimited)) {
			return connector.ImportedTransaction{}, err
		}
		return connector.ImportedTransaction{}, fmt.Errorf("%w: Apple's subscription status could not be used: %v", connector.ErrTemporary, err)
	}
	out := connector.ImportedTransaction{Subscription: snap, AccountToken: tx.AppAccountToken,
		Interval: p.Interval, IntervalCount: p.IntervalCount, ProductID: tx.ProductID}
	if amount > 0 {
		out.Payment = connector.PaymentSnapshot{ProviderPaymentID: tx.TransactionID, SubscriptionID: tx.OriginalTransactionID,
			Status: connector.PaymentSucceeded, RawStatus: "succeeded", Amount: amount, Currency: tx.Currency, CreatedAt: tx.PurchaseDate}
	}
	return out, nil
}
