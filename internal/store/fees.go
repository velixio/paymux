package store

import (
	"context"
	"strings"
	"time"
)

// PaymentFee is one fee a provider charged for a payment, as its books list it
// (table payment_fees). Amount is in minor units, positive when charged.
type PaymentFee struct {
	AttemptID, PaymentID, Kind, Code, Label, Currency, SourceID string
	Amount                                                      int64
	At                                                          time.Time
}

// FeeDue is a captured attempt whose fees are to be read from its provider,
// with the provider-side ids of its captured tries.
type FeeDue struct {
	AttemptID, PaymentID, ProviderAccountID string
	UpdatedAt                               time.Time
	ProviderPaymentIDs                      []string
}

// feeRecheck is how long after a refund or dispute changed its payment's fees
// are read again: the provider books the fee a little after the event.
const feeRecheck = time.Hour

// ListFeesDue returns up to limit captured attempts of the given accounts whose
// fees were never read, or were read before a refund or dispute of theirs
// changed (or within feeRecheck after it), newest first.
func ListFeesDue(ctx context.Context, q Queryer, accountIDs []string, limit int) ([]FeeDue, error) {
	if len(accountIDs) == 0 {
		return nil, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(accountIDs)), ",")
	args := make([]any, 0, len(accountIDs)+3)
	for _, id := range accountIDs {
		args = append(args, id)
	}
	gap := feeRecheck.Milliseconds()
	args = append(args, gap, gap, limit)
	rows, err := q.QueryContext(ctx, `SELECT a.id, a.payment_id, a.provider_account_id, a.updated_at FROM payment_attempts a
		WHERE a.status = 'captured' AND a.provider_account_id IN (`+marks+`) AND (a.fees_synced_at IS NULL
			OR EXISTS (SELECT 1 FROM refunds r WHERE r.attempt_id = a.id AND r.updated_at > a.fees_synced_at - ?)
			OR EXISTS (SELECT 1 FROM disputes d WHERE d.attempt_id = a.id AND d.updated_at > a.fees_synced_at - ?))
		ORDER BY a.created_at DESC, a.id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	var out []FeeDue
	for rows.Next() {
		var d FeeDue
		var upd int64
		if err := rows.Scan(&d.AttemptID, &d.PaymentID, &d.ProviderAccountID, &upd); err != nil {
			rows.Close()
			return nil, err
		}
		d.UpdatedAt = fromMS(upd)
		out = append(out, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, loadFeeTries(ctx, q, out)
}

// PaymentFeesDue returns the captured attempts of one payment, whatever their
// last read, to read their fees now.
func PaymentFeesDue(ctx context.Context, q Queryer, paymentID string) ([]FeeDue, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, payment_id, provider_account_id, updated_at FROM payment_attempts
		WHERE payment_id = ? AND status = 'captured' ORDER BY created_at, id`, paymentID)
	if err != nil {
		return nil, err
	}
	var out []FeeDue
	for rows.Next() {
		var d FeeDue
		var upd int64
		if err := rows.Scan(&d.AttemptID, &d.PaymentID, &d.ProviderAccountID, &upd); err != nil {
			rows.Close()
			return nil, err
		}
		d.UpdatedAt = fromMS(upd)
		out = append(out, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, loadFeeTries(ctx, q, out)
}

func loadFeeTries(ctx context.Context, q Queryer, out []FeeDue) error {
	for i := range out {
		r, err := q.QueryContext(ctx, `SELECT provider_payment_id FROM provider_payment_attempts
			WHERE attempt_id = ? AND status IN ('captured', 'succeeded') ORDER BY created_at, try_id`, out[i].AttemptID)
		if err != nil {
			return err
		}
		for r.Next() {
			var id string
			if err := r.Scan(&id); err != nil {
				r.Close()
				return err
			}
			out[i].ProviderPaymentIDs = append(out[i].ProviderPaymentIDs, id)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceAttemptFees stores the attempt's fees as read from its provider,
// replacing what was read before, and notes when.
func ReplaceAttemptFees(ctx context.Context, tx Tx, attemptID, paymentID string, fees []PaymentFee, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM payment_fees WHERE attempt_id = ?", attemptID); err != nil {
		return err
	}
	for i, f := range fees {
		if _, err := tx.ExecContext(ctx, `INSERT INTO payment_fees (attempt_id, payment_id, seq, kind, code, label, amount, currency, source_id, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, attemptID, paymentID, i, f.Kind, f.Code, f.Label, f.Amount, f.Currency, f.SourceID, ms(f.At)); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET fees_synced_at = ? WHERE id = ?", ms(now), attemptID)
	return err
}

// ListPaymentFeeLines returns the stored fee lines of a payment, oldest first.
func ListPaymentFeeLines(ctx context.Context, q Queryer, paymentID string) ([]PaymentFee, error) {
	rows, err := q.QueryContext(ctx, `SELECT attempt_id, payment_id, kind, code, label, amount, currency, source_id, occurred_at
		FROM payment_fees WHERE payment_id = ? ORDER BY occurred_at, attempt_id, seq`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaymentFee
	for rows.Next() {
		var f PaymentFee
		var at int64
		if err := rows.Scan(&f.AttemptID, &f.PaymentID, &f.Kind, &f.Code, &f.Label, &f.Amount, &f.Currency, &f.SourceID, &at); err != nil {
			return nil, err
		}
		f.At = fromMS(at)
		out = append(out, f)
	}
	return out, rows.Err()
}
