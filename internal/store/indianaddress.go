package store

import (
	"context"
	"errors"
	"strings"
)

// KeepIndianAddress records the Indian billing address the payment's customer
// has now as the one the payment is made with, replacing what was kept. With an
// address abroad, or no customer, nothing is kept.
func KeepIndianAddress(ctx context.Context, tx Tx, paymentID string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM payment_indian_addresses WHERE payment_id = ?", paymentID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO payment_indian_addresses
			(payment_id, name, legal_name, gstin, line1, line2, city, state_code, postal_code)
		SELECT p.id, COALESCE(c.name, ''), COALESCE(c.billing_legal_name, ''), COALESCE(c.billing_gstin, ''),
			COALESCE(c.billing_line1, ''), COALESCE(c.billing_line2, ''), COALESCE(c.billing_city, ''),
			COALESCE(c.billing_state_code, ''), COALESCE(c.billing_postal_code, '')
		FROM payments p JOIN customers c ON c.id = p.customer_id
		WHERE p.id = ? AND UPPER(c.billing_country) = 'IN'`, paymentID)
	return err
}

// BuyerOfPayment is c, the payment's customer, as the payment's buyer: when the
// payment was made with an Indian address and c now has one abroad, the name
// and address are those the payment was made with, so the sale keeps its GST.
func BuyerOfPayment(ctx context.Context, q Queryer, paymentID string, c Customer) (Customer, error) {
	country := strings.ToUpper(strings.TrimSpace(c.Billing.Country))
	if country == "" || country == "IN" {
		return c, nil
	}
	name, b := "", Billing{Country: "IN"}
	err := notFound(q.QueryRowContext(ctx, `SELECT name, legal_name, gstin, line1, line2, city, state_code, postal_code
		FROM payment_indian_addresses WHERE payment_id = ?`, paymentID).
		Scan(&name, &b.LegalName, &b.GSTIN, &b.Line1, &b.Line2, &b.City, &b.StateCode, &b.PostalCode))
	if errors.Is(err, ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	c.Name, c.Billing = name, b
	return c, nil
}
