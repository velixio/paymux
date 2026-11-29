package core

import (
	"context"
	"log/slog"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// NoteCryptoInvoice keeps inv, shown for the checkout ref of provider account
// accountID, in the payment's crypto invoice history. It is a record, never a
// reason to fail the page: what cannot be stored is logged.
func (s *Service) NoteCryptoInvoice(ctx context.Context, accountID, ref string, inv *connector.CryptoInvoice) {
	if inv == nil || inv.Address == "" {
		return
	}
	id := cryptoInvoiceID(inv)
	err := s.db.Write(ctx, func(tx store.Tx) error {
		a, err := store.FindAttempt(ctx, tx, accountID, ref, "", "")
		if err != nil {
			return err
		}
		return store.NoteCryptoInvoice(ctx, tx, store.CryptoInvoice{ProviderAccountID: accountID, InvoiceID: id,
			PaymentID: a.PaymentID, AttemptID: a.ID, Currency: inv.Currency, Network: inv.Network, Address: inv.Address,
			Amount: inv.Amount, Status: inv.Status, ExpiresAt: inv.ExpiresAt}, s.nowUTC())
	})
	if err != nil {
		slog.Warn("core: crypto invoice not recorded", "account", accountID, "invoice", id, "err", err)
	}
}

// cryptoInvoiceID is how inv is keyed: the provider's id, else its coin and address.
func cryptoInvoiceID(inv *connector.CryptoInvoice) string {
	if inv.ID != "" {
		return inv.ID
	}
	return inv.Coin + ":" + inv.Address
}

// UpdateCryptoInvoiceStatus takes inv's status for the invoice Paymux
// recorded for provider account accountID, without marking it shown. Like
// NoteCryptoInvoice it is a record: what cannot be stored is logged.
func (s *Service) UpdateCryptoInvoiceStatus(ctx context.Context, accountID string, inv *connector.CryptoInvoice) {
	if inv == nil || inv.Address == "" || inv.Status == "" {
		return
	}
	id := cryptoInvoiceID(inv)
	err := s.db.Write(ctx, func(tx store.Tx) error {
		return store.SetCryptoInvoiceStatus(ctx, tx, accountID, id, inv.Status)
	})
	if err != nil {
		slog.Warn("core: crypto invoice status not recorded", "account", accountID, "invoice", id, "err", err)
	}
}

// CryptoInvoices lists the crypto invoices issued for payment paymentID, first issued first.
func (s *Service) CryptoInvoices(ctx context.Context, paymentID string) (out []store.CryptoInvoice, err error) {
	err = s.db.Read(ctx, func(q store.Querier) error {
		out, err = store.CryptoInvoices(ctx, q, paymentID)
		return err
	})
	return out, err
}
