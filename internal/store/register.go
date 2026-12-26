package store

import (
	"context"
	"sort"
	"strings"
	"time"
)

// RegisterPayment is a paid live payment of an app under a tax entity, with
// what the accountant register shows of it besides its invoice, credit notes
// and fee lines.
type RegisterPayment struct {
	PaymentID, AttemptID string
	Currency             string
	// Amount is what was asked; AmountReceived what the provider took (0 when not recorded).
	Amount, AmountReceived int64
	// Country is the buyer's country: the payment's own, else the customer's billing country.
	Country string
	PaidAt  time.Time // the capture's ledger entry, else the captured attempt's updated_at (as the invoice backfill dates it)
	Method  string
	// Connector is the connector of the provider account that took the money.
	Connector string
	// Fee and FeeTax are what the settlement booked for the attempt (Razorpay);
	// zero until it is settled.
	Fee, FeeTax        int64
	SettlementID       string // the provider's settlement id, "" until settled
	SettlementCurrency string // the currency Fee and FeeTax are in
	SettledAt          time.Time
	ReceivedOn         string // the day a recorded bank transfer arrived, "" for other payments
}

// RegisterPayments lists the succeeded live payments (not mandate setups) of
// the apps under the tax entity that were paid in [from, to), by paid time and
// payment id. A payment is dated as PaidLivePayments and the invoice backfill
// date it, so the register agrees with them.
func RegisterPayments(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]RegisterPayment, error) {
	all, err := registerPayments(ctx, q, entityID, "", nil)
	if err != nil {
		return nil, err
	}
	kept := all[:0]
	for _, r := range all {
		if !r.PaidAt.Before(from) && r.PaidAt.Before(to) {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// RegisterPaymentsByID is RegisterPayments for the given payments, whenever
// they were paid.
func RegisterPaymentsByID(ctx context.Context, q Queryer, entityID string, ids []string) ([]RegisterPayment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return registerPayments(ctx, q, entityID, " AND p.id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args)
}

// RefundPaymentsInRange lists the payments of the entity's apps that had a
// refund succeed or a credit note issued in [from, to).
func RefundPaymentsInRange(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT r.payment_id FROM refunds r
			JOIN payments p ON p.id = r.payment_id
			JOIN app_tax_profiles t ON t.app_id = p.app_id AND t.tax_entity_id = ?
			WHERE p.mode = 'live' AND r.status = 'succeeded' AND r.updated_at >= ? AND r.updated_at < ?
		UNION SELECT payment_id FROM credit_notes WHERE tax_entity_id = ? AND mode = 'live' AND issued_at >= ? AND issued_at < ?`,
		entityID, ms(from), ms(to), entityID, ms(from), ms(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func registerPayments(ctx context.Context, q Queryer, entityID, extraWhere string, extraArgs []any) ([]RegisterPayment, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, a.id, COALESCE(NULLIF(a.currency_received, ''), p.currency), p.amount, p.amount_received,
			`+buyerCountrySQL+`, COALESCE(`+ledgerPaidAt+`, a.updated_at),
			COALESCE(a.method, ''), pa.connector,
			COALESCE(a.fee, 0), COALESCE(a.fee_tax, 0), COALESCE(s.provider_settlement_id, ''), COALESCE(s.currency, ''), COALESCE(s.settled_at, 0), a.received_on
		FROM payments p
		JOIN app_tax_profiles t ON t.app_id = p.app_id AND t.tax_entity_id = ?
		JOIN `+capturedAttemptJoin+`
		JOIN provider_accounts pa ON pa.id = a.provider_account_id
		LEFT JOIN settlements s ON s.id = a.settlement_id
		LEFT JOIN customers c ON c.id = p.customer_id
		LEFT JOIN subscriptions sub ON sub.id = p.subscription_id
		WHERE p.mode = 'live' AND p.status = 'succeeded' AND p.kind <> 'mandate_setup'`+extraWhere+`
		ORDER BY p.id,
			CASE WHEN EXISTS (SELECT 1 FROM ledger_entries l WHERE l.payment_id = p.id AND l.kind = 'charge' AND l.attempt_id = a.id) THEN 0 ELSE 1 END,
			COALESCE(`+ledgerPaidAt+`, a.updated_at), a.id`, append([]any{entityID}, extraArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegisterPayment
	for rows.Next() {
		var r RegisterPayment
		var paid, settled int64
		if err := rows.Scan(&r.PaymentID, &r.AttemptID, &r.Currency, &r.Amount, &r.AmountReceived, &r.Country, &paid,
			&r.Method, &r.Connector, &r.Fee, &r.FeeTax, &r.SettlementID, &r.SettlementCurrency, &settled, &r.ReceivedOn); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].PaymentID == r.PaymentID {
			continue // a later captured attempt of the same payment
		}
		r.PaidAt = fromMS(paid)
		if settled > 0 {
			r.SettledAt = fromMS(settled)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kept := out
	sort.SliceStable(kept, func(i, j int) bool {
		if !kept[i].PaidAt.Equal(kept[j].PaidAt) {
			return kept[i].PaidAt.Before(kept[j].PaidAt)
		}
		return kept[i].PaymentID < kept[j].PaymentID
	})
	return kept, nil
}
