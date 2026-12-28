package store

import (
	"context"
	"encoding/json"
	"time"
)

// MailSender is an address documents are emailed from. The password is sealed
// (secrets.AADMailSender).
type MailSender struct {
	ID, OrgID, From, Host, Username string
	Port                            int
	PasswordEnc                     []byte
	CreatedAt                       time.Time
}

const mailSenderCols = `s.id, s.org_id, s.from_addr, s.host, s.port, s.username, s.password_enc, s.created_at`

func scanMailSender(row interface{ Scan(...any) error }) (MailSender, error) {
	var m MailSender
	var at int64
	if err := row.Scan(&m.ID, &m.OrgID, &m.From, &m.Host, &m.Port, &m.Username, &m.PasswordEnc, &at); err != nil {
		return MailSender{}, notFound(err)
	}
	m.CreatedAt = fromMS(at)
	return m, nil
}

// SaveMailSender inserts m or replaces the one with its id.
func SaveMailSender(ctx context.Context, tx Tx, m MailSender, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mail_senders (id, org_id, from_addr, host, port, username, password_enc, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET from_addr = excluded.from_addr, host = excluded.host,
		port = excluded.port, username = excluded.username, password_enc = excluded.password_enc, updated_at = excluded.updated_at`,
		m.ID, m.OrgID, m.From, m.Host, m.Port, m.Username, m.PasswordEnc, ms(now), ms(now))
	return err
}

// GetMailSender loads a sender.
func GetMailSender(ctx context.Context, q Queryer, id string) (MailSender, error) {
	return scanMailSender(q.QueryRowContext(ctx, "SELECT "+mailSenderCols+" FROM mail_senders s WHERE s.id = ?", id))
}

// AppMailSender is the sender an app uses, or ErrNotFound.
func AppMailSender(ctx context.Context, q Queryer, appID string) (MailSender, error) {
	return scanMailSender(q.QueryRowContext(ctx, "SELECT "+mailSenderCols+` FROM mail_senders s
		JOIN app_mail_senders a ON a.sender_id = s.id WHERE a.app_id = ?`, appID))
}

// ListMailSenders lists the org's senders.
func ListMailSenders(ctx context.Context, q Queryer, orgID string) ([]MailSender, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+mailSenderCols+" FROM mail_senders s WHERE s.org_id = ? ORDER BY s.from_addr, s.id", orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MailSender
	for rows.Next() {
		m, err := scanMailSender(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetAppMailSender picks the sender of an app; "" returns it to the server's own.
func SetAppMailSender(ctx context.Context, tx Tx, appID, senderID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_mail_senders WHERE app_id = ?`, appID); err != nil || senderID == "" {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_mail_senders (app_id, sender_id) VALUES (?, ?)`, appID, senderID)
	return err
}

// InvoiceSchedule issues an invoice every month.
type InvoiceSchedule struct {
	ID, OrgID, AppID, Mode, CustomerID, BankAccountID, Currency, Description string
	Amount                                                                   int64
	Day                                                                      int
	StartOn, EndOn                                                           string // IST days; EndOn may be ""
	Paused                                                                   bool
	LastMonth                                                                string // the latest month invoiced, YYYY-MM
}

const scheduleSelect = `SELECT id, org_id, app_id, mode, customer_id, bank_account_id, currency, description, amount, day, start_on, end_on, paused,
	COALESCE((SELECT MAX(month) FROM invoice_schedule_runs r WHERE r.schedule_id = invoice_schedules.id), '') FROM invoice_schedules WHERE `

func querySchedules(ctx context.Context, q Queryer, where string, args ...any) ([]InvoiceSchedule, error) {
	rows, err := q.QueryContext(ctx, scheduleSelect+where+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InvoiceSchedule
	for rows.Next() {
		var s InvoiceSchedule
		var paused int
		if err := rows.Scan(&s.ID, &s.OrgID, &s.AppID, &s.Mode, &s.CustomerID, &s.BankAccountID, &s.Currency, &s.Description, &s.Amount, &s.Day,
			&s.StartOn, &s.EndOn, &paused, &s.LastMonth); err != nil {
			return nil, err
		}
		s.Paused = paused == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// ActiveInvoiceSchedules lists every schedule that is not paused.
func ActiveInvoiceSchedules(ctx context.Context, q Queryer) ([]InvoiceSchedule, error) {
	return querySchedules(ctx, q, "paused = 0")
}

// CustomerInvoiceSchedules lists a customer's schedules.
func CustomerInvoiceSchedules(ctx context.Context, q Queryer, customerID string) ([]InvoiceSchedule, error) {
	return querySchedules(ctx, q, "customer_id = ?", customerID)
}

// GetInvoiceSchedule loads a schedule.
func GetInvoiceSchedule(ctx context.Context, q Queryer, id string) (InvoiceSchedule, error) {
	out, err := querySchedules(ctx, q, "id = ?", id)
	if err == nil && len(out) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return InvoiceSchedule{}, err
	}
	return out[0], nil
}

// InsertInvoiceSchedule inserts s.
func InsertInvoiceSchedule(ctx context.Context, tx Tx, s InvoiceSchedule, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO invoice_schedules (id, org_id, app_id, mode, customer_id, bank_account_id, amount, currency,
		description, day, start_on, end_on, paused, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.OrgID, s.AppID, s.Mode, s.CustomerID, s.BankAccountID, s.Amount, s.Currency, s.Description, s.Day, s.StartOn, s.EndOn,
		boolInt(s.Paused), ms(now), ms(now))
	return err
}

// SetInvoiceSchedulePaused pauses s, or resumes it from startOn: the months it
// was paused for are not invoiced.
func SetInvoiceSchedulePaused(ctx context.Context, tx Tx, id string, paused bool, startOn string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE invoice_schedules SET paused = ?, start_on = CASE WHEN start_on > ? THEN start_on ELSE ? END, updated_at = ? WHERE id = ?`,
		boolInt(paused), startOn, startOn, ms(now), id)
	return err
}

// InsertScheduleRun records the invoice of a month; the same month again
// fails on the primary key, and with it the transaction that would issue it.
func InsertScheduleRun(ctx context.Context, tx Tx, scheduleID, month, paymentID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO invoice_schedule_runs (schedule_id, month, payment_id, created_at) VALUES (?, ?, ?, ?)`,
		scheduleID, month, paymentID, ms(now))
	return err
}

// ScheduleRan reports whether the month was invoiced.
func ScheduleRan(ctx context.Context, q Queryer, scheduleID, month string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM invoice_schedule_runs WHERE schedule_id = ? AND month = ?`, scheduleID, month).Scan(&n)
	return n > 0, err
}

// PayoutVoucher records a payout received from a payment provider.
type PayoutVoucher struct {
	ID, OrgID, Mode, TaxEntityID, FiscalYear, Number string
	Seq                                              int64
	ReceivedOn, Payer, PayerAddress                  string
	Reference, BankRef, Currency                     string
	Gross, Refunds, Fees, Net                        int64
	InvoiceFrom, InvoiceTo                           string
	Supplier                                         json.RawMessage
	VoidedAt, CreatedAt                              time.Time
}

const voucherCols = `id, org_id, mode, tax_entity_id, fiscal_year, seq, number, received_on, payer, payer_address, reference, bank_ref,
	currency, gross, refunds, fees, net, invoice_from, invoice_to, supplier, voided_at, created_at`

func scanVoucher(row interface{ Scan(...any) error }) (PayoutVoucher, error) {
	var v PayoutVoucher
	var sup string
	var voided, created int64
	if err := row.Scan(&v.ID, &v.OrgID, &v.Mode, &v.TaxEntityID, &v.FiscalYear, &v.Seq, &v.Number, &v.ReceivedOn, &v.Payer, &v.PayerAddress,
		&v.Reference, &v.BankRef, &v.Currency, &v.Gross, &v.Refunds, &v.Fees, &v.Net, &v.InvoiceFrom, &v.InvoiceTo, &sup, &voided, &created); err != nil {
		return PayoutVoucher{}, notFound(err)
	}
	v.Supplier, v.VoidedAt, v.CreatedAt = json.RawMessage(sup), fromMSZero(voided), fromMS(created)
	return v, nil
}

// NextVoucherSeq is the next voucher number of an entity, mode and year. It
// locks the entity, so two vouchers never take one number.
func NextVoucherSeq(ctx context.Context, tx Tx, entityID, mode, fy string) (int64, error) {
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM tax_entities WHERE id = ?`+tx.Dialect().ForUpdate(), entityID).Scan(&id); err != nil {
		return 0, notFound(err)
	}
	var last int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM payout_vouchers WHERE tax_entity_id = ? AND mode = ? AND fiscal_year = ?`,
		entityID, mode, fy).Scan(&last)
	return last + 1, err
}

// InsertPayoutVoucher inserts v.
func InsertPayoutVoucher(ctx context.Context, tx Tx, v PayoutVoucher) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO payout_vouchers (`+voucherCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		v.ID, v.OrgID, v.Mode, v.TaxEntityID, v.FiscalYear, v.Seq, v.Number, v.ReceivedOn, v.Payer, v.PayerAddress, v.Reference, v.BankRef,
		v.Currency, v.Gross, v.Refunds, v.Fees, v.Net, v.InvoiceFrom, v.InvoiceTo, string(v.Supplier), ms(v.CreatedAt))
	return err
}

// GetPayoutVoucher loads a voucher.
func GetPayoutVoucher(ctx context.Context, q Queryer, id string) (PayoutVoucher, error) {
	return scanVoucher(q.QueryRowContext(ctx, "SELECT "+voucherCols+" FROM payout_vouchers WHERE id = ?", id))
}

// ListPayoutVouchers lists the org's vouchers of a mode, newest first.
func ListPayoutVouchers(ctx context.Context, q Queryer, orgID, mode string) ([]PayoutVoucher, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+voucherCols+" FROM payout_vouchers WHERE org_id = ? AND mode = ? ORDER BY created_at DESC, seq DESC", orgID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayoutVoucher
	for rows.Next() {
		v, err := scanVoucher(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VoidPayoutVoucher voids v; its number is not used again.
func VoidPayoutVoucher(ctx context.Context, tx Tx, id string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE payout_vouchers SET voided_at = ? WHERE id = ? AND voided_at = 0`, ms(now), id)
	return err
}

// LiveVoucherWithReference reports whether a payout already has a voucher.
func LiveVoucherWithReference(ctx context.Context, q Queryer, entityID, mode, payer, ref string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_vouchers WHERE tax_entity_id = ? AND mode = ? AND payer = ? AND reference = ? AND voided_at = 0`,
		entityID, mode, payer, ref).Scan(&n)
	return n > 0, err
}

// InvoiceNumberExists reports whether the entity issued an invoice with this number.
func InvoiceNumberExists(ctx context.Context, q Queryer, entityID, mode, number string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM invoices WHERE tax_entity_id = ? AND mode = ? AND number = ?`, entityID, mode, number).Scan(&n)
	return n > 0, err
}

// CustomerInvoices lists the invoices of a customer's payments, newest first.
func CustomerInvoices(ctx context.Context, q Queryer, customerID string) ([]Invoice, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+invoiceCols+` FROM invoices WHERE payment_id IN (SELECT id FROM payments WHERE customer_id = ?)
		ORDER BY issued_at DESC, seq DESC LIMIT 200`, customerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invoice
	for rows.Next() {
		i, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// SamePaymentSince reports whether another payment of the same customer,
// amount and description was created after since.
func SamePaymentSince(ctx context.Context, q Queryer, p Payment, since time.Time) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM payments WHERE customer_id = ? AND amount = ? AND currency = ? AND COALESCE(description, '') = ?
		AND created_at > ? AND status <> 'canceled' AND id <> ?`, p.CustomerID, p.Amount, p.Currency, p.Description, ms(since), p.ID).Scan(&n)
	return n > 0, err
}
