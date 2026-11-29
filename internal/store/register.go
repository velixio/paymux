package store

import (
	"context"
	"sort"
	"time"
)

// RegisterPayment is a paid live payment of an app under a tax entity, with
// what the accountant register shows of it besides its invoice, credit notes
// and fee lines.
type RegisterPayment struct {
	PaymentID, AttemptID string
	Currency             string
	// Amount is what was asked; AmountReceived what the provider took (0 when
	// not recorded); AmountRefunded the succeeded refunds.
	Amount, AmountReceived, AmountRefunded int64
	// Country is the buyer's country: the payment's own, else the customer's billing country.
	Country string
	PaidAt  time.Time // the capture's ledger entry, else the captured attempt's updated_at (as the invoice backfill dates it)
	Method  string
	// Connector is the connector of the provider account that took the money.
	Connector string
	// Fee and FeeTax are what the settlement booked for the attempt (Razorpay);
	// zero until it is settled.
	Fee, FeeTax         int64
	SettlementID        string // the provider's settlement id, "" until settled
	SettlementCurrency  string // the currency Fee and FeeTax are in
	SettledAt           time.Time
	MerchantOfRecord    bool
	NotMerchantOfRecord bool
}

// RegisterPayments lists the succeeded live payments (not mandate setups) of
// the apps under the tax entity that were paid in [from, to), by paid time and
// payment id. A payment is dated as PaidLivePayments and the invoice backfill
// date it, so the register agrees with them.
func RegisterPayments(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]RegisterPayment, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, a.id, p.currency, p.amount, p.amount_received,
			(SELECT COALESCE(SUM(r.amount), 0) FROM refunds r WHERE r.payment_id = p.id AND r.status = 'succeeded'),
			COALESCE(NULLIF(p.country, ''), COALESCE(c.billing_country, '')), COALESCE(`+ledgerPaidAt+`, a.updated_at),
			COALESCE(a.method, ''), pa.connector,
			COALESCE(a.fee, 0), COALESCE(a.fee_tax, 0), COALESCE(s.provider_settlement_id, ''), COALESCE(s.currency, ''), COALESCE(s.settled_at, 0)
		FROM payments p
		JOIN app_tax_profiles t ON t.app_id = p.app_id AND t.tax_entity_id = ?
		JOIN `+capturedAttemptJoin+`
		JOIN provider_accounts pa ON pa.id = a.provider_account_id
		LEFT JOIN settlements s ON s.id = a.settlement_id
		LEFT JOIN customers c ON c.id = p.customer_id
		WHERE p.mode = 'live' AND p.status = 'succeeded' AND p.kind <> 'mandate_setup'
		ORDER BY p.id,
			CASE WHEN EXISTS (SELECT 1 FROM ledger_entries l WHERE l.payment_id = p.id AND l.kind = 'charge' AND l.attempt_id = a.id) THEN 0 ELSE 1 END,
			COALESCE(`+ledgerPaidAt+`, a.updated_at), a.id`, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegisterPayment
	for rows.Next() {
		var r RegisterPayment
		var paid, settled int64
		if err := rows.Scan(&r.PaymentID, &r.AttemptID, &r.Currency, &r.Amount, &r.AmountReceived, &r.AmountRefunded, &r.Country, &paid,
			&r.Method, &r.Connector, &r.Fee, &r.FeeTax, &r.SettlementID, &r.SettlementCurrency, &settled); err != nil {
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
	kept := out[:0]
	for _, r := range out {
		if !r.PaidAt.Before(from) && r.PaidAt.Before(to) {
			kept = append(kept, r)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if !kept[i].PaidAt.Equal(kept[j].PaidAt) {
			return kept[i].PaidAt.Before(kept[j].PaidAt)
		}
		return kept[i].PaymentID < kept[j].PaymentID
	})
	return kept, nil
}
