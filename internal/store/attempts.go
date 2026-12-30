package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Attempt is a row of payment_attempts.
type Attempt struct {
	ID, OrgID, Mode, PaymentID, ProviderAccountID, ProviderRef string
	ProviderOrderID, ProviderPaymentID, Status, Method         string
	FailureCode, FailureMessage                                string
	AmountReceived                                             int64
	CurrencyReceived                                           string
	MethodDetails                                              string
	RiskDetails                                                string // connector.PaymentRisk as JSON
	Duplicate                                                  bool   // an extra success on an already-succeeded payment
	CreatedAt, UpdatedAt                                       time.Time
	// NextAction is the checkout's connector.NextAction as JSON, kept so a
	// reload of the pay page can show it again; CheckoutExpiresAt is when the
	// checkout stops being worth showing. Both are set by SetAttemptCheckout.
	NextAction        string
	CheckoutExpiresAt time.Time
	// FinishBy is when a started attempt stops holding its payment open. Zero
	// for a renewal or an older attempt, which keep the 72h polling window.
	FinishBy time.Time
	// ReceivedOn is the IST day (YYYY-MM-DD) a manually recorded bank transfer
	// reached the account; "" for every other attempt.
	ReceivedOn string
	// USDAmount is what the provider says AmountReceived was worth in USD when
	// charged; 0 when it did not say.
	USDAmount int64
}

// ProviderPaymentAttempt is one provider-side payment made against a Paymux
// checkout attempt. Providers such as Razorpay can accept a successful retry
// on the same order after an earlier payment failed.
type ProviderPaymentAttempt struct {
	ProviderAccountID, ProviderPaymentID, AttemptID, ProviderOrderID string
	Status, Method, FailureCode, FailureMessage, Currency            string
	Amount                                                           int64
	CreatedAt, UpdatedAt                                             time.Time
	// TryID keys the row within its account. Empty means ProviderPaymentID
	// identifies the try, as it does for every provider but Stripe.
	TryID string
	// MethodDetails and RiskDetails are JSON of the display-safe connector
	// types. ThreeDS is one of the connector.ThreeDS values, or empty.
	MethodDetails, RiskDetails, ThreeDS string
}

const attemptCols = `id, org_id, mode, payment_id, provider_account_id, provider_ref, COALESCE(provider_order_id,''),
	COALESCE(provider_payment_id,''), status, COALESCE(method,''), COALESCE(failure_code,''),
	COALESCE(failure_message,''), amount_received, COALESCE(currency_received,''), COALESCE(method_details,'{}'), COALESCE(risk_details,'{}'), duplicate, created_at, updated_at,
	COALESCE(next_action,''), COALESCE(checkout_expires_at,0), COALESCE(finish_by,0), received_on, COALESCE(usd_amount,0)`

func scanAttempt(row interface{ Scan(...any) error }) (Attempt, error) {
	var a Attempt
	var dup int
	var created, updated, checkoutExp, finishBy int64
	err := row.Scan(&a.ID, &a.OrgID, &a.Mode, &a.PaymentID, &a.ProviderAccountID, &a.ProviderRef, &a.ProviderOrderID,
		&a.ProviderPaymentID, &a.Status, &a.Method, &a.FailureCode, &a.FailureMessage, &a.AmountReceived,
		&a.CurrencyReceived, &a.MethodDetails, &a.RiskDetails, &dup, &created, &updated, &a.NextAction, &checkoutExp, &finishBy, &a.ReceivedOn, &a.USDAmount)
	if err != nil {
		return Attempt{}, notFound(err)
	}
	a.Duplicate = dup == 1
	a.CreatedAt, a.UpdatedAt = fromMS(created), fromMS(updated)
	if checkoutExp != 0 {
		a.CheckoutExpiresAt = fromMS(checkoutExp)
	}
	if finishBy != 0 {
		a.FinishBy = fromMS(finishBy)
	}
	return a, nil
}

// InsertAttempt inserts a.
func InsertAttempt(ctx context.Context, tx Tx, a Attempt) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO payment_attempts (id, org_id, mode, payment_id, provider_account_id,
		provider_ref, provider_order_id, provider_payment_id, status, method, failure_code, failure_message,
		amount_received, currency_received, method_details, risk_details, duplicate, created_at, updated_at, finish_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.OrgID, a.Mode, a.PaymentID, a.ProviderAccountID, a.ProviderRef, nullIfEmpty(a.ProviderOrderID),
		nullIfEmpty(a.ProviderPaymentID), a.Status, nullIfEmpty(a.Method), nullIfEmpty(a.FailureCode),
		nullIfEmpty(a.FailureMessage), a.AmountReceived, nullIfEmpty(a.CurrencyReceived), nonEmptyJSON(a.MethodDetails), nonEmptyJSON(a.RiskDetails), boolInt(a.Duplicate),
		ms(a.CreatedAt), ms(a.UpdatedAt), zeroMS(a.FinishBy))
	return err
}

// GetAttempt loads an attempt by id.
func GetAttempt(ctx context.Context, q Queryer, id string) (Attempt, error) {
	return scanAttempt(q.QueryRowContext(ctx, "SELECT "+attemptCols+" FROM payment_attempts WHERE id = ?", id))
}

// ListAttempts returns the attempts of a payment, oldest first.
func ListAttempts(ctx context.Context, q Queryer, paymentID string) ([]Attempt, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+attemptCols+" FROM payment_attempts WHERE payment_id = ? ORDER BY id", paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAttemptsForPayments returns every attempt for the requested payments in
// one query. Dashboard list pages use it to show provider, method and attempt
// count without issuing one query per payment.
func ListAttemptsForPayments(ctx context.Context, q Queryer, paymentIDs []string) ([]Attempt, error) {
	if len(paymentIDs) == 0 {
		return []Attempt{}, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(paymentIDs)), ",")
	args := make([]any, len(paymentIDs))
	for i, id := range paymentIDs {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, "SELECT "+attemptCols+" FROM payment_attempts WHERE payment_id IN ("+marks+") ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountProviderPaymentAttemptsForPayments returns the number of distinct
// provider-side payment tries attached to each Paymux payment. One Paymux
// checkout attempt can contain several provider tries when a customer retries
// a failed payment on the same provider order.
func CountProviderPaymentAttemptsForPayments(ctx context.Context, q Queryer, paymentIDs []string) (map[string]int, error) {
	out := make(map[string]int, len(paymentIDs))
	if len(paymentIDs) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(paymentIDs)), ",")
	args := make([]any, len(paymentIDs))
	for i := range paymentIDs {
		args[i] = paymentIDs[i]
	}
	rows, err := q.QueryContext(ctx, `SELECT a.payment_id, COUNT(*)
		FROM provider_payment_attempts p JOIN payment_attempts a ON a.id = p.attempt_id
		WHERE a.payment_id IN (`+marks+`) GROUP BY a.payment_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var paymentID string
		var count int
		if err := rows.Scan(&paymentID, &count); err != nil {
			return nil, err
		}
		out[paymentID] = count
	}
	return out, rows.Err()
}

// UpsertProviderPaymentAttempt records the latest known state of one provider
// payment without changing the Paymux attempt or its ledger effects. A try stays
// with the attempt it first belonged to, and a finished try doesn't reopen. It
// keeps the earliest time known: one with no provider time is dated when first
// seen, which a later event or fetch can only improve on.
func UpsertProviderPaymentAttempt(ctx context.Context, tx Tx, p ProviderPaymentAttempt) error {
	tryID := p.TryID
	if tryID == "" {
		tryID = p.ProviderPaymentID
	}
	if tryID != p.ProviderPaymentID {
		// A row keyed by the provider payment stood in until tries could be told
		// apart. A failure it holds is kept unless this try reports one too.
		standIn := `DELETE FROM provider_payment_attempts WHERE provider_account_id = ? AND try_id = ? AND provider_payment_id = ?`
		if p.FailureCode == "" && p.FailureMessage == "" {
			standIn += ` AND COALESCE(failure_code,'') = '' AND COALESCE(failure_message,'') = ''`
		}
		if p.Status != "captured" {
			standIn += ` AND status <> 'captured'` // only a capture replaces the record of one
		}
		if _, err := tx.ExecContext(ctx, standIn, p.ProviderAccountID, p.ProviderPaymentID, p.ProviderPaymentID); err != nil {
			return err
		}
		if p.Status == "captured" {
			// The capture now has its own row, so what stays only records the failure.
			if _, err := tx.ExecContext(ctx, `UPDATE provider_payment_attempts SET status = 'failed'
				WHERE provider_account_id = ? AND try_id = ? AND provider_payment_id = ? AND status = 'captured'`,
				p.ProviderAccountID, p.ProviderPaymentID, p.ProviderPaymentID); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO provider_payment_attempts
		(provider_account_id, try_id, provider_payment_id, attempt_id, provider_order_id, status, method, failure_code,
		 failure_message, amount, currency, method_details, risk_details, three_d_secure, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider_account_id, try_id) DO UPDATE SET
		provider_order_id = excluded.provider_order_id,
		status = CASE WHEN provider_payment_attempts.status IN ('failed', 'captured') AND excluded.status NOT IN ('failed', 'captured')
			THEN provider_payment_attempts.status ELSE excluded.status END,
		method = COALESCE(excluded.method, provider_payment_attempts.method),
		failure_code = COALESCE(excluded.failure_code, provider_payment_attempts.failure_code),
		failure_message = COALESCE(excluded.failure_message, provider_payment_attempts.failure_message),
		amount = CASE WHEN excluded.amount > 0 THEN excluded.amount ELSE provider_payment_attempts.amount END,
		currency = COALESCE(excluded.currency, provider_payment_attempts.currency),
		method_details = COALESCE(excluded.method_details, provider_payment_attempts.method_details),
		risk_details = COALESCE(excluded.risk_details, provider_payment_attempts.risk_details),
		three_d_secure = COALESCE(excluded.three_d_secure, provider_payment_attempts.three_d_secure),
		created_at = CASE WHEN excluded.created_at < provider_payment_attempts.created_at
			THEN excluded.created_at ELSE provider_payment_attempts.created_at END,
		updated_at = excluded.updated_at`,
		p.ProviderAccountID, tryID, p.ProviderPaymentID, p.AttemptID, nullIfEmpty(p.ProviderOrderID), p.Status,
		nullIfEmpty(p.Method), nullIfEmpty(p.FailureCode), nullIfEmpty(p.FailureMessage), p.Amount,
		nullIfEmpty(p.Currency), nullIfEmpty(p.MethodDetails), nullIfEmpty(p.RiskDetails), nullIfEmpty(p.ThreeDS),
		ms(p.CreatedAt), ms(p.UpdatedAt))
	return err
}

// HasTryOfProviderPayment reports whether any try names this provider payment.
func HasTryOfProviderPayment(ctx context.Context, q Queryer, accountID, providerPaymentID string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_payment_attempts
		WHERE provider_account_id = ? AND provider_payment_id = ?`, accountID, providerPaymentID).Scan(&n)
	return n > 0, err
}

// ProviderPaymentSettled reports whether the provider payment already settles
// an attempt of the account.
func ProviderPaymentSettled(ctx context.Context, q Queryer, accountID, providerPaymentID string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM payment_attempts
		WHERE provider_account_id = ? AND provider_payment_id = ? AND status = 'captured'`, accountID, providerPaymentID).Scan(&n)
	return n > 0, err
}

// LockProviderAccount makes the transactions that call it for one account take
// turns (Postgres; SQLite has a single writer).
func LockProviderAccount(ctx context.Context, tx Tx, id string) error {
	var one int
	return tx.QueryRowContext(ctx, "SELECT 1 FROM provider_accounts WHERE id = ?"+tx.Dialect().ForUpdate(), id).Scan(&one)
}

// AccountTransferRecorded reports whether the reference names money of the
// account already: a payment it settled or a refund of one.
func AccountTransferRecorded(ctx context.Context, q Queryer, accountID, ref string) (bool, error) {
	if settled, err := ProviderPaymentSettled(ctx, q, accountID, ref); err != nil || settled {
		return settled, err
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM refunds r JOIN payment_attempts a ON a.id = r.attempt_id
		WHERE a.provider_account_id = ? AND r.provider_refund_id = ?`, accountID, ref).Scan(&n)
	return n > 0, err
}

// ListProviderPaymentAttempts returns every provider-side payment of a Paymux
// payment, oldest first.
func ListProviderPaymentAttempts(ctx context.Context, q Queryer, paymentID string) ([]ProviderPaymentAttempt, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.provider_account_id, p.provider_payment_id, p.attempt_id,
		COALESCE(p.provider_order_id,''), p.status, COALESCE(p.method,''), COALESCE(p.failure_code,''),
		COALESCE(p.failure_message,''), p.amount, COALESCE(p.currency,''), p.created_at, p.updated_at,
		p.try_id, COALESCE(p.method_details,''), COALESCE(p.risk_details,''), COALESCE(p.three_d_secure,'')
		FROM provider_payment_attempts p JOIN payment_attempts a ON a.id = p.attempt_id
		WHERE a.payment_id = ? ORDER BY p.created_at, p.try_id`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderPaymentAttempt
	for rows.Next() {
		var p ProviderPaymentAttempt
		var created, updated int64
		if err := rows.Scan(&p.ProviderAccountID, &p.ProviderPaymentID, &p.AttemptID, &p.ProviderOrderID,
			&p.Status, &p.Method, &p.FailureCode, &p.FailureMessage, &p.Amount, &p.Currency, &created, &updated,
			&p.TryID, &p.MethodDetails, &p.RiskDetails, &p.ThreeDS); err != nil {
			return nil, err
		}
		p.CreatedAt, p.UpdatedAt = fromMS(created), fromMS(updated)
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateAttempt writes the mutable fields of a. Capturing it with a provider
// payment that another captured, non-duplicate attempt of the account already
// holds is ErrConflict.
func UpdateAttempt(ctx context.Context, tx Tx, a Attempt, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE payment_attempts SET status = ?, method = ?, failure_code = ?, failure_message = ?,
		provider_payment_id = ?, provider_order_id = ?, amount_received = ?, currency_received = ?, method_details = ?, risk_details = ?, duplicate = ?, received_on = ?, updated_at = ? WHERE id = ?`,
		a.Status, nullIfEmpty(a.Method), nullIfEmpty(a.FailureCode), nullIfEmpty(a.FailureMessage),
		nullIfEmpty(a.ProviderPaymentID), nullIfEmpty(a.ProviderOrderID), a.AmountReceived, nullIfEmpty(a.CurrencyReceived), nonEmptyJSON(a.MethodDetails), nonEmptyJSON(a.RiskDetails), boolInt(a.Duplicate), a.ReceivedOn,
		ms(now), a.ID)
	if IsUniqueViolation(err) {
		return fmt.Errorf("%w: the provider payment settles another attempt", ErrConflict)
	}
	return err
}

func nonEmptyJSON(v string) string {
	if v == "" {
		return "{}"
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetAttemptCheckout records what CreateCheckout returned: the provider order,
// the next action (JSON) and when the checkout expires.
//
// firstPoll is when the provider is first asked about the attempt: a customer
// can pay and never come back, and the provider may send no webhook, so
// nothing else would ever look.
func SetAttemptCheckout(ctx context.Context, tx Tx, id, providerOrderID, nextAction string, expiresAt, now, firstPoll time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE payment_attempts SET provider_order_id = ?, next_action = ?, checkout_expires_at = ?,
		poll_count = 0, next_poll_at = ?, updated_at = ? WHERE id = ?`,
		nullIfEmpty(providerOrderID), nullIfEmpty(nextAction), ms(expiresAt), ms(firstPoll), ms(now), id)
	return err
}

// LatestOpenAttempt returns the newest attempt of the payment that is still
// waiting for the customer (created or pending) and has a stored next
// action; ErrNotFound when there is none.
func LatestOpenAttempt(ctx context.Context, q Queryer, paymentID string) (Attempt, error) {
	return scanAttempt(q.QueryRowContext(ctx, "SELECT "+attemptCols+` FROM payment_attempts WHERE payment_id = ?
		AND status IN ('created','pending') AND next_action IS NOT NULL ORDER BY created_at DESC, id DESC LIMIT 1`, paymentID))
}

// RiskCheckItem is a settled attempt the risk backfill has not asked about yet.
// RiskChecked is set when only its USD amount is missing.
type RiskCheckItem struct {
	ID, ProviderPaymentID string
	RiskChecked           bool
}

// ListAttemptsToRiskCheck returns an account's settled attempts, last settled
// before settledBefore, that have a provider payment and no risk check yet, or
// a payment in another currency than USD whose USD amount was never asked for,
// most recent first.
func ListAttemptsToRiskCheck(ctx context.Context, q Queryer, accountID string, settledBefore time.Time, limit int) ([]RiskCheckItem, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, provider_payment_id, risk_checked_at FROM payment_attempts
		WHERE provider_account_id = ? AND updated_at < ? AND (risk_checked_at = 0 AND status IN ('captured', 'failed')
			OR usd_amount IS NULL AND status = 'captured' AND currency_received <> 'USD')
		AND provider_payment_id IS NOT NULL AND provider_payment_id <> ''
		ORDER BY updated_at DESC, id LIMIT ?`, accountID, ms(settledBefore), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RiskCheckItem
	for rows.Next() {
		var it RiskCheckItem
		var checked int64
		if err := rows.Scan(&it.ID, &it.ProviderPaymentID, &checked); err != nil {
			return nil, err
		}
		it.RiskChecked = checked != 0
		out = append(out, it)
	}
	return out, rows.Err()
}

// SetAttemptRiskDetails stores an attempt's risk review, leaving it unchecked
// unless it already was, and leaves updated_at alone.
func SetAttemptRiskDetails(ctx context.Context, tx Tx, id, risk string) error {
	_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET risk_details = ? WHERE id = ?", nonEmptyJSON(risk), id)
	return err
}

// SetAttemptUSDAmount stores what the provider says the attempt's payment was
// worth in USD (0: it names nothing) and leaves updated_at alone.
func SetAttemptUSDAmount(ctx context.Context, tx Tx, id string, usd int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET usd_amount = ? WHERE id = ?", usd, id)
	return err
}

// SetAttemptMethodDetails stores an attempt's payment method details and
// leaves updated_at alone: this is display data, not a change of the attempt.
func SetAttemptMethodDetails(ctx context.Context, tx Tx, id, details string) error {
	_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET method_details = ? WHERE id = ?", details, id)
	return err
}

// SetAttemptRiskChecked stores an attempt's risk review and marks it checked.
// It leaves updated_at alone: this is display data, not a change of the attempt.
func SetAttemptRiskChecked(ctx context.Context, tx Tx, id, risk string, checkedAt time.Time) error {
	_, err := tx.ExecContext(ctx, "UPDATE payment_attempts SET risk_details = ?, risk_checked_at = ? WHERE id = ?",
		nonEmptyJSON(risk), ms(checkedAt), id)
	return err
}

// DeclinedCards returns the distinct cards declined on the payment's provider
// tries, each as a key (network and last four digits, or the provider payment
// id when the provider gave no card), mapped to its number of declines.
func DeclinedCards(ctx context.Context, q Queryer, paymentID string) (map[string]int, error) {
	return declinedCards(ctx, q, `SELECT p.provider_payment_id, COALESCE(p.method_details,'')
		FROM provider_payment_attempts p JOIN payment_attempts a ON a.id = p.attempt_id
		WHERE a.payment_id = ? AND `+declinedTry("p"), paymentID)
}

// CustomerDeclinedCards is DeclinedCards over every payment of a customer.
func CustomerDeclinedCards(ctx context.Context, q Queryer, customerID string) (map[string]int, error) {
	return declinedCards(ctx, q, `SELECT p.provider_payment_id, COALESCE(p.method_details,'')
		FROM provider_payment_attempts p JOIN payment_attempts a ON a.id = p.attempt_id
		JOIN payments y ON y.id = a.payment_id
		WHERE y.customer_id = ? AND `+declinedTry("p"), customerID)
}

// declinedTry is the SQL condition, on provider_payment_attempts aliased t,
// that a try declined a card: it failed, took no crypto, and did not merely
// expire unpaid (an open crypto invoice or checkout that ran out of time).
func declinedTry(t string) string {
	return t + ".status = 'failed' AND COALESCE(" + t + ".method,'') <> 'crypto' AND COALESCE(" + t + ".failure_code,'') <> 'expired'"
}

func declinedCards(ctx context.Context, q Queryer, query string, arg string) (map[string]int, error) {
	rows, err := q.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var providerPaymentID, details string
		if err := rows.Scan(&providerPaymentID, &details); err != nil {
			return nil, err
		}
		out[CardKey(details, providerPaymentID)]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dropCardlessTries(out), nil
}

// dropCardlessTries removes the tries that reported no card (keyed by their
// provider payment id) when another declined try reported one: a provider
// that leaves the card off some tries (one dropped before 3D Secure, say) is
// usually showing the same card again, and counting each such try as another
// card blocks a buyer retrying one card. A provider that never reports the
// card still has each try counted.
func dropCardlessTries(cards map[string]int) map[string]int {
	hasCard := false
	for k := range cards {
		if strings.HasPrefix(k, "card:") {
			hasCard = true
			break
		}
	}
	if hasCard {
		for k := range cards {
			if !strings.HasPrefix(k, "card:") {
				delete(cards, k)
			}
		}
	}
	return cards
}

// CardKey identifies the card of a try from its stored method details. Two
// cards of one network with the same last four digits count as one, which only
// ever undercounts.
func CardKey(methodDetails, providerPaymentID string) string {
	var d struct {
		Card *struct {
			Last4   string `json:"last4"`
			Network string `json:"network"`
		} `json:"card"`
	}
	if json.Unmarshal([]byte(methodDetails), &d) == nil && d.Card != nil && d.Card.Last4 != "" {
		return "card:" + strings.ToLower(d.Card.Network) + ":" + d.Card.Last4
	}
	return "try:" + providerPaymentID
}
