package subscriptions

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/checkout"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// ImportInput is the input of Import: a purchase made in a store (the App
// Store), handed over by the app's backend.
type ImportInput struct {
	Scope core.Scope
	// Connector names the store connector ("appstore").
	Connector string
	// Signed is the store's signed transaction; it is never logged.
	Signed string
	// AccountToken is the buyer's store account token (the App Store's
	// appAccountToken): it must be the one the purchase carries, so that one
	// account cannot claim another's purchase.
	AccountToken string
	Customer     *core.CustomerInput
	// Actor is who imports (the API key); the import is audited under it.
	Actor audit.Actor
}

const (
	maxSignedLen       = 64 << 10
	maxAccountTokenLen = 128
)

// Import attaches a store purchase to the app's customer as a provider-managed
// subscription. created is false when the purchase was attached before: the
// subscription is refreshed from the store and returned. A purchase attached
// to another customer is ErrAlreadyAttached.
func (s *Service) Import(ctx context.Context, in ImportInput) (sub store.Subscription, created bool, err error) {
	if err := in.Scope.Validate(); err != nil {
		return store.Subscription{}, false, newErr(ErrInvalid, "%v", err)
	}
	switch {
	case in.Connector == "":
		return store.Subscription{}, false, newErr(ErrInvalid, "connector is required")
	case in.Signed == "" || len(in.Signed) > maxSignedLen:
		return store.Subscription{}, false, newErr(ErrInvalid, "signed_transaction is required")
	case in.AccountToken == "" || len(in.AccountToken) > maxAccountTokenLen:
		return store.Subscription{}, false, newErr(ErrInvalid, "store_account_token is required")
	case in.Customer == nil || in.Customer.ExternalRef == "":
		return store.Subscription{}, false, newErr(ErrInvalid, "customer.external_ref is required")
	}

	// The accounts of this connector linked to the app, in the app's mode.
	var accounts []store.ProviderAccount
	err = s.db.Read(ctx, func(q store.Querier) error {
		all, err := store.ListAppProviderAccounts(ctx, q, in.Scope.AppID, in.Scope.Mode)
		for _, a := range all {
			if a.Connector == in.Connector && a.Status == "active" {
				accounts = append(accounts, a)
			}
		}
		return err
	})
	if err != nil {
		return store.Subscription{}, false, err
	}
	if len(accounts) == 0 {
		return store.Subscription{}, false, newErr(ErrNoRoute, "no active %s account is linked to this app in %s mode", in.Connector, in.Scope.Mode)
	}

	acct, imp, err := s.importTransaction(ctx, accounts, in.Signed)
	if err != nil {
		return store.Subscription{}, false, err
	}
	if !strings.EqualFold(imp.AccountToken, in.AccountToken) {
		return store.Subscription{}, false, newErr(ErrAccountMismatch, "store_account_token does not match the account token of this purchase")
	}
	snap := imp.Subscription

	existing, err := s.importedBefore(ctx, acct.ID, snap.ProviderSubscriptionID)
	if err != nil {
		return store.Subscription{}, false, err
	}
	if existing == nil {
		sub, existing, err = s.insertImported(ctx, acct, in, imp)
		if err != nil {
			return store.Subscription{}, false, err
		}
		if existing == nil {
			if err := s.recordImportedPayment(ctx, sub.ID, imp); err != nil {
				return store.Subscription{}, false, err
			}
			// Only now does a store that says past_due or ended move the
			// subscription on, so the purchase charge is booked first.
			if snap.Status != "active" {
				if err := s.HandleNotification(ctx, acct.ID, connector.Notification{Kind: connector.NotifySubscription, Subscription: &imp.Subscription}); err != nil {
					return store.Subscription{}, false, err
				}
			}
			if err := s.importRefund(ctx, acct, imp); err != nil {
				return store.Subscription{}, false, err
			}
			sub, err = s.reload(ctx, sub.ID)
			return sub, true, err
		}
	}
	sub, err = s.reattach(ctx, acct, in, imp, *existing)
	return sub, false, err
}

// importTransaction asks each account's connector about the transaction and
// returns the first that accepts it. A failure of the transaction itself
// becomes ErrInvalidTransaction or ErrEnvironmentMismatch; any other error
// (the store unreachable, say) is returned as it is, to be retried.
func (s *Service) importTransaction(ctx context.Context, accounts []store.ProviderAccount, signed string) (store.ProviderAccount, connector.ImportedTransaction, error) {
	var first error
	for _, a := range accounts {
		conn, err := s.connectors.Get(ctx, a.ID)
		if err != nil {
			return store.ProviderAccount{}, connector.ImportedTransaction{}, err
		}
		imp, ok := conn.(connector.TransactionImporter)
		if !ok {
			if first == nil {
				first = newErr(ErrUnsupported, "%s cannot import transactions", a.Connector)
			}
			continue
		}
		res, err := imp.ImportTransaction(ctx, signed)
		var kind error
		switch {
		case err == nil:
			return a, res, nil
		case errors.Is(err, connector.ErrEnvironmentMismatch):
			kind = newErr(ErrEnvironmentMismatch, "%s", importMessage(err))
		case errors.Is(err, connector.ErrInvalidSignature):
			kind = newErr(ErrInvalidTransaction, "the signed transaction is not genuine")
		case errors.Is(err, connector.ErrRejected), errors.Is(err, connector.ErrNotFound):
			kind = newErr(ErrInvalidTransaction, "%s", importMessage(err))
		case errors.Is(err, connector.ErrTemporary), errors.Is(err, connector.ErrInvalidCredentials), errors.As(err, new(connector.ErrRateLimited)):
			return store.ProviderAccount{}, connector.ImportedTransaction{}, newErr(ErrProviderUnavailable, "the store could not confirm the purchase; try again shortly")
		default:
			return store.ProviderAccount{}, connector.ImportedTransaction{}, err
		}
		if first == nil {
			first = kind
		}
	}
	return store.ProviderAccount{}, connector.ImportedTransaction{}, first
}

// importMessage is a connector's error text without its "connector: ..." prefix chain.
func importMessage(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 && strings.HasPrefix(msg, "connector:") {
		return msg[i+2:]
	}
	return msg
}

func (s *Service) importedBefore(ctx context.Context, accountID, providerSubID string) (*store.Subscription, error) {
	var found store.Subscription
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		found, err = store.GetSubscriptionByProviderID(ctx, q, accountID, providerSubID)
		return
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &found, nil
}

// insertImported stores the purchase as a new active subscription. When it was
// attached meanwhile (a concurrent import), that subscription is returned as
// existing instead.
func (s *Service) insertImported(ctx context.Context, acct store.ProviderAccount, in ImportInput, imp connector.ImportedTransaction) (sub store.Subscription, existing *store.Subscription, err error) {
	snap := imp.Subscription
	if snap.CurrentPeriodStart <= 0 || snap.CurrentPeriodEnd <= 0 {
		return sub, nil, newErr(ErrInvalidTransaction, "the store reported no billing period for this purchase")
	}
	start, end := time.UnixMilli(snap.CurrentPeriodStart).UTC(), time.UnixMilli(snap.CurrentPeriodEnd).UTC()
	_, tokenHash := newToken()
	err = s.db.Write(ctx, func(tx store.Tx) error {
		existing, sub = nil, store.Subscription{}
		if f, err := store.GetSubscriptionByProviderID(ctx, tx, acct.ID, snap.ProviderSubscriptionID); err == nil {
			existing = &f
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		app, err := store.GetApp(ctx, tx, in.Scope.AppID)
		if err != nil {
			return mapNotFound(err, "app")
		}
		now := s.nowUTC()
		cid, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: ids.New("cus"), OrgID: app.OrgID, AppID: app.ID, Mode: in.Scope.Mode,
			ExternalRef: in.Customer.ExternalRef, Name: in.Customer.Name, Email: in.Customer.Email, Phone: in.Customer.Phone,
			Billing: in.Customer.Billing}, now)
		if err != nil {
			return err
		}
		info := maps.Clone(snap.Details)
		if info == nil {
			info = map[string]string{}
		}
		info["app_account_token"] = imp.AccountToken
		sub = store.Subscription{ID: ids.New("sub"), OrgID: app.OrgID, Mode: in.Scope.Mode, AppID: app.ID, CustomerID: cid,
			Status: "incomplete", BillingMode: string(connector.ProviderManaged), ProviderAccountID: acct.ID,
			ProviderSubscriptionID: snap.ProviderSubscriptionID, ProviderRef: ids.ProviderRef(),
			Amount: snap.Amount, Currency: snap.Currency, Interval: imp.Interval, IntervalCount: imp.IntervalCount,
			AnchorAt: start, CurrentPeriodStart: start, CurrentPeriodEnd: end,
			CancelAtPeriodEnd: snap.CancelAtPeriodEnd != nil && *snap.CancelAtPeriodEnd,
			ProviderInfo:      info, CheckoutTokenHash: tokenHash, ExpiresAt: end, Version: 1, CreatedAt: now, UpdatedAt: now}
		if err := store.InsertSubscription(ctx, tx, sub); err != nil {
			return err
		}
		if err := s.emitSub(ctx, tx, EvCreated, sub, eventData{}); err != nil {
			return err
		}
		// Active from the start; a store that says otherwise (grace period,
		// already ended) moves it on after the purchase payment is booked.
		if err := s.activateManaged(ctx, tx, &sub, snap); err != nil {
			return err
		}
		return s.auditImport(ctx, tx, in, acct, imp, sub, true)
	})
	if err != nil && store.IsUniqueViolation(err) {
		// Attached by a concurrent import between the check and the insert.
		if f, ferr := s.importedBefore(ctx, acct.ID, snap.ProviderSubscriptionID); ferr == nil && f != nil {
			return store.Subscription{}, f, nil
		}
	}
	return sub, existing, err
}

// reattach answers an import of a purchase Paymux holds already: for the same
// customer it refreshes the subscription from the store's truth (and books the
// purchase payment if an earlier import was cut short); for another customer,
// or another app, it refuses.
func (s *Service) reattach(ctx context.Context, acct store.ProviderAccount, in ImportInput, imp connector.ImportedTransaction, found store.Subscription) (store.Subscription, error) {
	var owner store.Customer
	if found.AppID == in.Scope.AppID && found.Mode == in.Scope.Mode {
		if err := s.db.Read(ctx, func(q store.Querier) (err error) { owner, err = store.GetCustomer(ctx, q, found.CustomerID); return }); err != nil {
			return store.Subscription{}, err
		}
	}
	if owner.ExternalRef == "" || owner.ExternalRef != in.Customer.ExternalRef {
		return store.Subscription{}, newErr(ErrAlreadyAttached, "this purchase is already attached to another customer")
	}
	if err := s.db.Write(ctx, func(tx store.Tx) error { return s.auditImport(ctx, tx, in, acct, imp, found, false) }); err != nil {
		return store.Subscription{}, err
	}
	n := connector.Notification{Kind: connector.NotifySubscription, Subscription: &imp.Subscription}
	if imp.Payment.ProviderPaymentID != "" {
		n.Payment = &imp.Payment
	}
	if err := s.HandleNotification(ctx, acct.ID, n); err != nil {
		return store.Subscription{}, err
	}
	if err := s.importRefund(ctx, acct, imp); err != nil {
		return store.Subscription{}, err
	}
	return s.reload(ctx, found.ID)
}

func (s *Service) reload(ctx context.Context, id string) (sub store.Subscription, err error) {
	err = s.db.Read(ctx, func(q store.Querier) (err error) { sub, err = store.GetSubscription(ctx, q, id); return })
	return sub, err
}

// recordImportedPayment books the purchase charge the way a renewal is booked
// (deduplicated by the store's transaction id).
func (s *Service) recordImportedPayment(ctx context.Context, subID string, imp connector.ImportedTransaction) error {
	if imp.Payment.ProviderPaymentID == "" {
		return nil
	}
	return s.recordProviderRenewal(ctx, subID, imp.Payment)
}

// importRefund books the refund of a purchase the store had already refunded
// or revoked before it was imported. Its notification came first, found no
// payment and was recorded as unknown, so nothing else would book it. It goes
// through the path a refund notification takes, under the same refund id, so a
// REFUND that arrives later finds it. Only a purchase the store reports as
// ended can have been revoked, so only then is the store asked.
func (s *Service) importRefund(ctx context.Context, acct store.ProviderAccount, imp connector.ImportedTransaction) error {
	if imp.Subscription.Status != "ended" || imp.Payment.ProviderPaymentID == "" {
		return nil
	}
	conn, err := s.connectors.Get(ctx, acct.ID)
	if err != nil {
		return err
	}
	rf, ok := conn.(connector.Refunder)
	if !ok {
		return nil
	}
	snap, err := rf.FetchRefund(ctx, connector.RefundRef{ProviderPaymentID: imp.Payment.ProviderPaymentID})
	switch {
	case errors.Is(err, connector.ErrNotFound):
		return nil // ended, but not refunded
	case errors.Is(err, connector.ErrTemporary), errors.Is(err, connector.ErrInvalidCredentials), errors.As(err, new(connector.ErrRateLimited)):
		return newErr(ErrProviderUnavailable, "the store could not confirm the refund; try again shortly")
	case err != nil:
		return err
	}
	_, err = checkout.ImportRefund(ctx, s.db, s.core, acct.ID, snap)
	if errors.Is(err, core.ErrInvalid) || errors.Is(err, core.ErrNotRefundable) {
		s.log.Warn("subscriptions: a refunded purchase's refund cannot be booked", "account", acct.ID, "err", err)
		return nil
	}
	return err
}

// auditImport records subscription.import: who attached which purchase. Neither
// the signed transaction nor the account token is in it.
func (s *Service) auditImport(ctx context.Context, tx store.Tx, in ImportInput, acct store.ProviderAccount, imp connector.ImportedTransaction, sub store.Subscription, created bool) error {
	return audit.Record(ctx, tx, audit.Entry{OrgID: sub.OrgID, Actor: in.Actor, Action: "subscription.import", Target: sub.ID,
		After: map[string]any{"connector": acct.Connector, "provider_account_id": acct.ID, "original_transaction_id": imp.Subscription.ProviderSubscriptionID,
			"product_id": imp.ProductID, "customer_id": sub.CustomerID, "status": sub.Status, "created": created}})
}
