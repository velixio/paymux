package store

import (
	"context"
	"fmt"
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

// FeeSeriesRow is the fees of one provider account, payment method and fee type
// in one slot and currency; Gross is the amount charged.
type FeeSeriesRow struct {
	AccountID, Account, Method, Kind, Code, Label string
	SeriesRow
}

// FeeSeries sums what the providers charged per account, method, fee type, slot and
// currency. An attempt whose fees are itemized counts its lines, any other the
// fee and the tax on it that its settlement or capture reported. A payment's
// own fees are dated by its charge, so that they fall in the same slot; refund
// and dispute fees by their own date.
func FeeSeries(ctx context.Context, q Queryer, f SeriesFilter) ([]FeeSeriesRow, error) {
	unit := int64(86_400_000)
	if f.Hourly {
		unit = 3_600_000
	}
	const plain = `SELECT a.id, a.payment_id, a.provider_account_id, 'payment', %s, UPPER(COALESCE(NULLIF(a.fee_currency,''), NULLIF(a.currency_received,''), p.currency)), %s,
			COALESCE(c.at, a.created_at)
		FROM payment_attempts a JOIN payments p ON p.id = a.payment_id LEFT JOIN charged c ON c.attempt_id = a.id
		WHERE a.org_id = ? AND a.mode = ? AND COALESCE(%s, 0) <> 0 AND NOT EXISTS (SELECT 1 FROM payment_fees x WHERE x.attempt_id = a.id)`
	where, args := "", []any{f.OrgID, f.Mode, f.OrgID, f.Mode, f.OrgID, f.Mode, f.OrgID, f.Mode, int64(f.OffsetSeconds) * 1000, unit, ms(f.From), ms(f.To)}
	if f.AppID != "" {
		where += " AND p.app_id = ?"
		args = append(args, f.AppID)
	}
	if len(f.AppIDs) > 0 {
		where += " AND p.app_id IN (" + placeholders(len(f.AppIDs)) + ")"
		args = append(args, anyStrings(f.AppIDs)...)
	}
	rows, err := q.QueryContext(ctx, `WITH charged AS (
			SELECT attempt_id, MIN(occurred_at) AS at FROM ledger_entries
			WHERE org_id = ? AND mode = ? AND kind = 'charge' AND attempt_id IS NOT NULL GROUP BY attempt_id
		), fees (attempt_id, payment_id, account_id, kind, code, label, currency, amount, at) AS (
			SELECT a.id, a.payment_id, a.provider_account_id, f.kind, f.code, f.label, UPPER(f.currency), f.amount,
				CASE WHEN f.kind = 'payment' THEN COALESCE(c.at, f.occurred_at) ELSE f.occurred_at END
			FROM payment_fees f JOIN payment_attempts a ON a.id = f.attempt_id LEFT JOIN charged c ON c.attempt_id = a.id
			WHERE a.org_id = ? AND a.mode = ?
			UNION ALL `+fmt.Sprintf(plain, "'provider_fee', 'Provider fee'", "a.fee", "a.fee")+`
			UNION ALL `+fmt.Sprintf(plain, "'fee_tax', 'Tax on fees'", "a.fee_tax", "a.fee_tax")+`
		)
		SELECT f.account_id, pa.name, COALESCE(a.method, '') AS method, f.kind, f.code, MAX(f.label), (f.at + ?) / ? AS slot, f.currency, SUM(f.amount)
		FROM fees f JOIN payment_attempts a ON a.id = f.attempt_id JOIN payments p ON p.id = f.payment_id JOIN provider_accounts pa ON pa.id = f.account_id
		WHERE f.at >= ? AND f.at < ?`+where+`
		GROUP BY f.account_id, pa.name, COALESCE(a.method, ''), f.kind, f.code, slot, f.currency
		ORDER BY slot, pa.name, f.account_id, method, f.kind, f.code, f.currency`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeeSeriesRow
	for rows.Next() {
		var r FeeSeriesRow
		if err := rows.Scan(&r.AccountID, &r.Account, &r.Method, &r.Kind, &r.Code, &r.Label, &r.Slot, &r.Currency, &r.Gross); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AccountSeriesRow is a SeriesRow of one provider account and method, with the number of
// payments charged in it and how many of them have no fee reported.
type AccountSeriesRow struct {
	AccountID, Account, Method string
	Payments, NoFee            int64
	SeriesRow
}

// AccountLedgerSeries is LedgerSeries split by provider account and method; an entry of no
// attempt has an empty account.
func AccountLedgerSeries(ctx context.Context, q Queryer, f SeriesFilter) ([]AccountSeriesRow, error) {
	unit := int64(86_400_000)
	if f.Hourly {
		unit = 3_600_000
	}
	where, args := "", []any{int64(f.OffsetSeconds) * 1000, unit, f.OrgID, f.Mode, ms(f.From), ms(f.To)}
	if f.AppID != "" {
		where += " AND p.app_id = ?"
		args = append(args, f.AppID)
	}
	if len(f.AppIDs) > 0 {
		where += " AND p.app_id IN (" + placeholders(len(f.AppIDs)) + ")"
		args = append(args, anyStrings(f.AppIDs)...)
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(pa.id, '') AS account_id, COALESCE(pa.name, '') AS account, COALESCE(a.method, '') AS method, (l.occurred_at + ?) / ? AS slot, l.currency,
			COUNT(DISTINCT CASE WHEN l.kind = 'charge' THEN l.payment_id END),
			COUNT(DISTINCT CASE WHEN l.kind = 'charge' AND a.fee IS NULL
				AND NOT EXISTS (SELECT 1 FROM payment_fees x WHERE x.attempt_id = a.id) THEN l.payment_id END),
			COALESCE(SUM(CASE WHEN l.kind = 'charge' THEN l.amount ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN l.kind = 'refund' THEN -l.amount ELSE 0 END), 0)
		FROM ledger_entries l LEFT JOIN payment_attempts a ON a.id = l.attempt_id
			LEFT JOIN provider_accounts pa ON pa.id = a.provider_account_id LEFT JOIN payments p ON p.id = l.payment_id AND p.org_id = l.org_id
		WHERE l.org_id = ? AND l.mode = ? AND l.occurred_at >= ? AND l.occurred_at < ?
			AND l.kind IN ('charge','refund') AND COALESCE(a.duplicate, 0) = 0`+where+`
		GROUP BY COALESCE(pa.id, ''), COALESCE(pa.name, ''), COALESCE(a.method, ''), slot, l.currency ORDER BY account, account_id, method, slot, l.currency`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountSeriesRow
	for rows.Next() {
		var r AccountSeriesRow
		if err := rows.Scan(&r.AccountID, &r.Account, &r.Method, &r.Slot, &r.Currency, &r.Payments, &r.NoFee, &r.Gross, &r.Refunds); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
