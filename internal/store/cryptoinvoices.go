package store

import (
	"context"
	"time"
)

// CryptoInvoice is an invoice a crypto provider issued for a payment: what the
// buyer was told to send where, and when Paymux first and last showed it.
type CryptoInvoice struct {
	ProviderAccountID, InvoiceID, PaymentID, AttemptID string
	Currency, Network, Address, Amount, Status         string
	ExpiresAt, FirstSeen, LastSeen                     time.Time
}

// NoteCryptoInvoice records inv as shown at now. An invoice already recorded
// keeps what it was issued with and only takes the new status and last_seen.
func NoteCryptoInvoice(ctx context.Context, tx Tx, inv CryptoInvoice, now time.Time) error {
	var expires any
	if !inv.ExpiresAt.IsZero() {
		expires = ms(inv.ExpiresAt)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO crypto_invoices (provider_account_id, invoice_id, payment_id, attempt_id,
		currency, network, address, amount, status, expires_at, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider_account_id, invoice_id) DO UPDATE SET status = excluded.status, last_seen = excluded.last_seen`,
		inv.ProviderAccountID, inv.InvoiceID, inv.PaymentID, inv.AttemptID, inv.Currency, inv.Network, inv.Address,
		inv.Amount, inv.Status, expires, ms(now), ms(now))
	return err
}

// SetCryptoInvoiceStatus takes status for an invoice already recorded,
// leaving when it was shown untouched: the payment moved without the buyer
// looking. An invoice never recorded is left unrecorded.
func SetCryptoInvoiceStatus(ctx context.Context, tx Tx, providerAccountID, invoiceID, status string) error {
	_, err := tx.ExecContext(ctx, `UPDATE crypto_invoices SET status = ? WHERE provider_account_id = ? AND invoice_id = ?`,
		status, providerAccountID, invoiceID)
	return err
}

// CryptoInvoices lists the crypto invoices issued for payment paymentID, first issued first.
func CryptoInvoices(ctx context.Context, q Queryer, paymentID string) ([]CryptoInvoice, error) {
	rows, err := q.QueryContext(ctx, `SELECT provider_account_id, invoice_id, payment_id, attempt_id, currency, network,
		address, amount, status, COALESCE(expires_at, 0), first_seen, last_seen
		FROM crypto_invoices WHERE payment_id = ? ORDER BY first_seen, invoice_id`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CryptoInvoice
	for rows.Next() {
		var c CryptoInvoice
		var expires, first, last int64
		if err := rows.Scan(&c.ProviderAccountID, &c.InvoiceID, &c.PaymentID, &c.AttemptID, &c.Currency, &c.Network,
			&c.Address, &c.Amount, &c.Status, &expires, &first, &last); err != nil {
			return nil, err
		}
		if expires != 0 {
			c.ExpiresAt = fromMS(expires)
		}
		c.FirstSeen, c.LastSeen = fromMS(first), fromMS(last)
		out = append(out, c)
	}
	return out, rows.Err()
}
