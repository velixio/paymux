package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Invoice is a row of invoices. Supplier, Recipient and Lines are JSON
// snapshots; amounts are minor units of Currency.
type Invoice struct {
	ID, OrgID, Mode, AppID, TaxEntityID, PaymentID, AttemptID, SubscriptionID string
	Number, SeriesPrefix, FiscalYear                                          string
	Seq                                                                       int64 // the numeric part of Number: a stable listing order
	IssuedAt                                                                  time.Time
	SupplyType, PlaceOfSupply                                                 string
	InterState                                                                bool
	Currency                                                                  string
	Supplier, Recipient, Lines                                                json.RawMessage
	Taxable, CGST, SGST, IGST, Total                                          int64
	GSTRateBP                                                                 int
	FXRate, FXSource                                                          string
	Flags                                                                     []string
	PaymentMethod, PaymentRef, LUTNumber                                      string
	TemplateVersion, PDFBlobID, AccessTokenHash                               string
	// E-invoice (offline mode): what the Invoice Registration Portal returned
	// after the operator uploaded the invoice JSON. Empty until recorded.
	IRN, AckNo, SignedQR string
	AckDate, EInvoiceAt  time.Time
	// Set on an invoice issued before it was paid: the IST day it is due and
	// the bank details it was issued with (JSON).
	DueOn string
	PayTo json.RawMessage
}

// HasFlag reports whether the invoice carries flag f.
func (i Invoice) HasFlag(f string) bool { return hasFlag(i.Flags, f) }

func hasFlag(flags []string, f string) bool {
	for _, x := range flags {
		if x == f {
			return true
		}
	}
	return false
}

const invoiceCols = `id, org_id, mode, app_id, tax_entity_id, payment_id, attempt_id, COALESCE(subscription_id,''), number,
	series_prefix, fiscal_year, seq, issued_at, supply_type, place_of_supply, inter_state, currency, supplier, recipient, lines,
	taxable, cgst, sgst, igst, total, gst_rate_bp, COALESCE(fx_rate_inr,''), COALESCE(fx_source,''), flags, payment_method,
	payment_ref, COALESCE(lut_number,''), template_version, COALESCE(pdf_blob_id,''), access_token_hash,
	COALESCE(irn,''), COALESCE(ack_no,''), COALESCE(ack_date,0), COALESCE(signed_qr,''), COALESCE(einvoice_at,0), due_on, pay_to`

func scanInvoice(row interface{ Scan(...any) error }) (Invoice, error) {
	var i Invoice
	var issued, ackDate, einvAt int64
	var inter int
	var sup, rcp, lines, flags, payTo string
	err := row.Scan(&i.ID, &i.OrgID, &i.Mode, &i.AppID, &i.TaxEntityID, &i.PaymentID, &i.AttemptID, &i.SubscriptionID,
		&i.Number, &i.SeriesPrefix, &i.FiscalYear, &i.Seq, &issued, &i.SupplyType, &i.PlaceOfSupply, &inter, &i.Currency,
		&sup, &rcp, &lines, &i.Taxable, &i.CGST, &i.SGST, &i.IGST, &i.Total, &i.GSTRateBP, &i.FXRate, &i.FXSource, &flags,
		&i.PaymentMethod, &i.PaymentRef, &i.LUTNumber, &i.TemplateVersion, &i.PDFBlobID, &i.AccessTokenHash,
		&i.IRN, &i.AckNo, &ackDate, &i.SignedQR, &einvAt, &i.DueOn, &payTo)
	if err != nil {
		return Invoice{}, notFound(err)
	}
	i.IssuedAt, i.InterState = fromMS(issued), inter == 1
	if payTo != "" {
		i.PayTo = json.RawMessage(payTo)
	}
	i.AckDate, i.EInvoiceAt = fromMSZero(ackDate), fromMSZero(einvAt)
	i.Supplier, i.Recipient, i.Lines = json.RawMessage(sup), json.RawMessage(rcp), json.RawMessage(lines)
	if err := json.Unmarshal([]byte(flags), &i.Flags); err != nil {
		return Invoice{}, fmt.Errorf("invoice %s flags: %w", i.ID, err)
	}
	return i, nil
}

// InsertInvoice inserts i.
func InsertInvoice(ctx context.Context, tx Tx, i Invoice) error {
	flags, _ := json.Marshal(nonNilSlice(i.Flags))
	_, err := tx.ExecContext(ctx, `INSERT INTO invoices (id, org_id, mode, app_id, tax_entity_id, payment_id, attempt_id,
		subscription_id, number, series_prefix, fiscal_year, seq, issued_at, supply_type, place_of_supply, inter_state, currency,
		supplier, recipient, lines, taxable, cgst, sgst, igst, total, gst_rate_bp, fx_rate_inr, fx_source, flags,
		payment_method, payment_ref, lut_number, template_version, pdf_blob_id, access_token_hash, due_on, pay_to)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, i.OrgID, i.Mode, i.AppID, i.TaxEntityID, i.PaymentID, i.AttemptID, nullIfEmpty(i.SubscriptionID), i.Number,
		i.SeriesPrefix, i.FiscalYear, i.Seq, ms(i.IssuedAt), i.SupplyType, i.PlaceOfSupply, boolInt(i.InterState), i.Currency,
		string(i.Supplier), string(i.Recipient), string(i.Lines), i.Taxable, i.CGST, i.SGST, i.IGST, i.Total, i.GSTRateBP,
		nullIfEmpty(i.FXRate), nullIfEmpty(i.FXSource), string(flags), i.PaymentMethod, i.PaymentRef, nullIfEmpty(i.LUTNumber),
		i.TemplateVersion, nullIfEmpty(i.PDFBlobID), i.AccessTokenHash, i.DueOn, string(i.PayTo))
	return err
}

// GetInvoice loads an invoice by id.
func GetInvoice(ctx context.Context, q Queryer, id string) (Invoice, error) {
	return scanInvoice(q.QueryRowContext(ctx, "SELECT "+invoiceCols+" FROM invoices WHERE id = ?", id))
}

func listInvoices(ctx context.Context, q Queryer, where string, args ...any) ([]Invoice, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+invoiceCols+" FROM invoices WHERE "+where, args...)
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

// InvoicesForPayment lists a payment's invoices, oldest first.
func InvoicesForPayment(ctx context.Context, q Queryer, paymentID string) ([]Invoice, error) {
	return listInvoices(ctx, q, "payment_id = ? ORDER BY issued_at, seq, id", paymentID)
}

// InvoicesInRange lists a tax entity's invoices issued in [from, to) ordered
// by series then number.
func InvoicesInRange(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]Invoice, error) {
	return listInvoices(ctx, q, "tax_entity_id = ? AND issued_at >= ? AND issued_at < ? ORDER BY series_prefix, number",
		entityID, ms(from), ms(to))
}

// InvoicesPendingFX lists invoices flagged fx_pending for a currency.
func InvoicesPendingFX(ctx context.Context, q Queryer, orgID, currency string) ([]Invoice, error) {
	return listInvoices(ctx, q, "org_id = ? AND currency = ? AND fx_rate_inr IS NULL AND flags LIKE '%fx_pending%' ORDER BY issued_at, seq",
		orgID, currency)
}

// SetInvoiceFX records the FX rate of an invoice whose rate was pending and
// replaces its flags.
func SetInvoiceFX(ctx context.Context, tx Tx, id, rate, source string, flags []string) error {
	fl, _ := json.Marshal(nonNilSlice(flags))
	_, err := tx.ExecContext(ctx, "UPDATE invoices SET fx_rate_inr = ?, fx_source = ?, flags = ? WHERE id = ?", rate, source, string(fl), id)
	return err
}

// SetInvoicePDF records the rendered PDF blob of an invoice.
func SetInvoicePDF(ctx context.Context, tx Tx, id, blobID string) error {
	_, err := tx.ExecContext(ctx, "UPDATE invoices SET pdf_blob_id = ? WHERE id = ?", blobID, id)
	return err
}

// ClearInvoicePDF forgets the stored PDF of an invoice so that it is rendered
// again, for example after the e-invoice QR code was recorded.
func ClearInvoicePDF(ctx context.Context, tx Tx, id string) error {
	_, err := tx.ExecContext(ctx, "UPDATE invoices SET pdf_blob_id = NULL WHERE id = ?", id)
	return err
}

// SetInvoiceEInvoice records the IRN, acknowledgement and signed QR code of an
// invoice (replacing earlier values). An IRN already on another invoice is
// ErrConflict; an unknown invoice is ErrNotFound.
func SetInvoiceEInvoice(ctx context.Context, tx Tx, id, irn, ackNo string, ackDate time.Time, signedQR string, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE invoices SET irn = ?, ack_no = ?, ack_date = ?, signed_qr = ?, einvoice_at = ? WHERE id = ?`,
		irn, ackNo, ms(ackDate), signedQR, ms(now), id)
	if IsUniqueViolation(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CreditNote is a row of credit_notes.
type CreditNote struct {
	ID, OrgID, Mode, AppID, TaxEntityID, InvoiceID, PaymentID, RefundID, DisputeID string
	Number, SeriesPrefix, FiscalYear                                               string
	Seq                                                                            int64
	IssuedAt                                                                       time.Time
	Reason, Currency                                                               string
	Lines                                                                          json.RawMessage
	Taxable, CGST, SGST, IGST, Total                                               int64
	Flags                                                                          []string
	TemplateVersion, PDFBlobID, AccessTokenHash                                    string
}

const creditNoteCols = `id, org_id, mode, app_id, tax_entity_id, invoice_id, payment_id, COALESCE(refund_id,''),
	COALESCE(dispute_id,''), number, series_prefix, fiscal_year, seq, issued_at, reason, currency, lines, taxable, cgst, sgst,
	igst, total, flags, template_version, COALESCE(pdf_blob_id,''), access_token_hash`

func scanCreditNote(row interface{ Scan(...any) error }) (CreditNote, error) {
	var c CreditNote
	var issued int64
	var lines, flags string
	err := row.Scan(&c.ID, &c.OrgID, &c.Mode, &c.AppID, &c.TaxEntityID, &c.InvoiceID, &c.PaymentID, &c.RefundID, &c.DisputeID,
		&c.Number, &c.SeriesPrefix, &c.FiscalYear, &c.Seq, &issued, &c.Reason, &c.Currency, &lines, &c.Taxable, &c.CGST, &c.SGST,
		&c.IGST, &c.Total, &flags, &c.TemplateVersion, &c.PDFBlobID, &c.AccessTokenHash)
	if err != nil {
		return CreditNote{}, notFound(err)
	}
	c.IssuedAt, c.Lines = fromMS(issued), json.RawMessage(lines)
	if err := json.Unmarshal([]byte(flags), &c.Flags); err != nil {
		return CreditNote{}, fmt.Errorf("credit note %s flags: %w", c.ID, err)
	}
	return c, nil
}

// InsertCreditNote inserts c. A second credit note for the same refund fails
// with ErrConflict.
func InsertCreditNote(ctx context.Context, tx Tx, c CreditNote) error {
	flags, _ := json.Marshal(nonNilSlice(c.Flags))
	_, err := tx.ExecContext(ctx, `INSERT INTO credit_notes (id, org_id, mode, app_id, tax_entity_id, invoice_id, payment_id,
		refund_id, dispute_id, number, series_prefix, fiscal_year, seq, issued_at, reason, currency, lines, taxable, cgst, sgst,
		igst, total, flags, template_version, pdf_blob_id, access_token_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.OrgID, c.Mode, c.AppID, c.TaxEntityID, c.InvoiceID, c.PaymentID, nullIfEmpty(c.RefundID),
		nullIfEmpty(c.DisputeID), c.Number, c.SeriesPrefix, c.FiscalYear, c.Seq, ms(c.IssuedAt), c.Reason, c.Currency,
		string(c.Lines), c.Taxable, c.CGST, c.SGST, c.IGST, c.Total, string(flags), c.TemplateVersion,
		nullIfEmpty(c.PDFBlobID), c.AccessTokenHash)
	if IsUniqueViolation(err) {
		return fmt.Errorf("%w: credit note already exists", ErrConflict)
	}
	return err
}

// GetCreditNote loads a credit note by id.
func GetCreditNote(ctx context.Context, q Queryer, id string) (CreditNote, error) {
	return scanCreditNote(q.QueryRowContext(ctx, "SELECT "+creditNoteCols+" FROM credit_notes WHERE id = ?", id))
}

func listCreditNotes(ctx context.Context, q Queryer, where string, args ...any) ([]CreditNote, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+creditNoteCols+" FROM credit_notes WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CreditNote
	for rows.Next() {
		c, err := scanCreditNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreditNotesForInvoice lists an invoice's credit notes, oldest first.
func CreditNotesForInvoice(ctx context.Context, q Queryer, invoiceID string) ([]CreditNote, error) {
	return listCreditNotes(ctx, q, "invoice_id = ? ORDER BY issued_at, seq, id", invoiceID)
}

// CreditNotesForPayment lists a payment's credit notes, oldest first.
func CreditNotesForPayment(ctx context.Context, q Queryer, paymentID string) ([]CreditNote, error) {
	return listCreditNotes(ctx, q, "payment_id = ? ORDER BY issued_at, seq, id", paymentID)
}

// CreditNotesInRange lists a tax entity's credit notes issued in [from, to).
func CreditNotesInRange(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]CreditNote, error) {
	return listCreditNotes(ctx, q, "tax_entity_id = ? AND issued_at >= ? AND issued_at < ? ORDER BY series_prefix, number",
		entityID, ms(from), ms(to))
}

// SetCreditNotePDF records the rendered PDF blob of a credit note.
func SetCreditNotePDF(ctx context.Context, tx Tx, id, blobID string) error {
	_, err := tx.ExecContext(ctx, "UPDATE credit_notes SET pdf_blob_id = ? WHERE id = ?", blobID, id)
	return err
}

// RefundFlag is a tax flag on a refund.
type RefundFlag struct {
	RefundID, Flag string
	CreatedAt      time.Time
}

// AddRefundFlag records a tax flag on a refund; repeating it is a no-op.
func AddRefundFlag(ctx context.Context, tx Tx, refundID, flag string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO refund_flags (refund_id, flag, created_at) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, refundID, flag, ms(now))
	return err
}

// RefundFlagsInRange lists refund flags raised in [from, to) for refunds of
// the apps that issue invoices under a tax entity.
func RefundFlagsInRange(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]RefundFlag, error) {
	rows, err := q.QueryContext(ctx, `SELECT f.refund_id, f.flag, f.created_at FROM refund_flags f
		JOIN refunds r ON r.id = f.refund_id JOIN app_tax_profiles t ON t.app_id = r.app_id
		WHERE t.tax_entity_id = ? AND f.created_at >= ? AND f.created_at < ? ORDER BY f.created_at, f.refund_id`,
		entityID, ms(from), ms(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefundFlag
	for rows.Next() {
		var f RefundFlag
		var at int64
		if err := rows.Scan(&f.RefundID, &f.Flag, &at); err != nil {
			return nil, err
		}
		f.CreatedAt = fromMS(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// RefundFlags lists the flags of one refund.
func RefundFlags(ctx context.Context, q Queryer, refundID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT flag FROM refund_flags WHERE refund_id = ? ORDER BY flag", refundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DocumentSend records one email delivery attempt of a document.
type DocumentSend struct {
	ID, Kind, DocID, Recipient, Status, Error string
	SentAt                                    time.Time
}

// InsertDocumentSend records a send.
func InsertDocumentSend(ctx context.Context, tx Tx, s DocumentSend) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_sends (id, doc_kind, doc_id, recipient, status, error, sent_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, s.ID, s.Kind, s.DocID, s.Recipient, s.Status, nullIfEmpty(s.Error), ms(s.SentAt))
	return err
}

// DocumentSends lists the sends of a document, oldest first.
func DocumentSends(ctx context.Context, q Queryer, kind, docID string) ([]DocumentSend, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, doc_kind, doc_id, recipient, status, COALESCE(error,''), sent_at
		FROM document_sends WHERE doc_kind = ? AND doc_id = ? ORDER BY sent_at, id`, kind, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocumentSend
	for rows.Next() {
		var s DocumentSend
		var at int64
		if err := rows.Scan(&s.ID, &s.Kind, &s.DocID, &s.Recipient, &s.Status, &s.Error, &at); err != nil {
			return nil, err
		}
		s.SentAt = fromMS(at)
		out = append(out, s)
	}
	return out, rows.Err()
}

// capturedAttemptJoin joins the attempts that took a payment's money (captured
// and not a duplicate) to payments p as a.
const capturedAttemptJoin = `payment_attempts a ON a.payment_id = p.id AND a.status = 'captured' AND a.duplicate = 0`

// ledgerPaidAt is when the payment's capture was booked: the earliest charge
// entry of the ledger (NULL when there is none). A payment has no paid_at
// column, and an attempt's updated_at is rewritten by later enrichment, so the
// ledger entry is the paid time; without one the earliest captured attempt's
// updated_at stands in. The no-country exceptions and the invoice
// backfill both date a payment this way, so the register and the exceptions
// agree.
const ledgerPaidAt = `(SELECT MIN(l.occurred_at) FROM ledger_entries l WHERE l.payment_id = p.id AND l.kind = 'charge')`

// buyerCountrySQL is the buyer's country of a payment p, as the invoice takes
// it: the payment's own, else the customer's billing country (c), else the
// subscription's (sub), else IN for a payment received in rupees (a is its
// captured attempt), else empty. Invoice issuance, the no-country exceptions
// and the register all use it, so they agree.
const buyerCountrySQL = `COALESCE(NULLIF(p.country, ''), NULLIF(c.billing_country, ''), NULLIF(sub.country, ''),
		CASE WHEN COALESCE(NULLIF(a.currency_received, ''), p.currency) = 'INR' THEN 'IN' ELSE '' END)`

// UninvoicedPayment is a paid live payment that has no invoice, as
// TaxUninvoicedPayments lists it.
type UninvoicedPayment struct {
	PaymentID, AppID string
	PaidAt           time.Time // when its attempt was captured
	// NoCountry is true when no buyer country is known (see buyerCountrySQL).
	NoCountry bool
	// The provider account that took the payment: a merchant-of-record account
	// issues no invoice by design, which the caller decides from the connector.
	Connector                             string
	MerchantOfRecord, NotMerchantOfRecord bool
}

// TaxUninvoicedPayments lists the succeeded live payments of the apps with a tax
// profile under the tax entity (whether or not they issue invoices now,
// as PaidLivePayments does, so a backfill run with live issuance off agrees),
// captured in [from, to), that have no invoice. It is derived from the data, so
// a payment drops out of the list as soon as it gets an invoice. NoCountry says
// whether the buyer's country is unknown; a rupee payment's buyer is Indian.
func TaxUninvoicedPayments(ctx context.Context, q Queryer, entityID string, from, to time.Time) ([]UninvoicedPayment, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, p.app_id, COALESCE(`+ledgerPaidAt+`, MIN(a.updated_at)), pa.connector, pa.merchant_of_record, pa.not_merchant_of_record,
			MIN(CASE WHEN `+buyerCountrySQL+` = '' THEN 1 ELSE 0 END)
		FROM payments p
		JOIN app_tax_profiles t ON t.app_id = p.app_id AND t.tax_entity_id = ?
		JOIN `+capturedAttemptJoin+`
		JOIN provider_accounts pa ON pa.id = a.provider_account_id
		LEFT JOIN customers c ON c.id = p.customer_id
		LEFT JOIN subscriptions sub ON sub.id = p.subscription_id
		WHERE p.mode = 'live' AND p.status = 'succeeded' AND p.kind <> 'mandate_setup'
			AND NOT EXISTS (SELECT 1 FROM invoices i WHERE i.payment_id = p.id)
		GROUP BY p.id, p.app_id, pa.connector, pa.merchant_of_record, pa.not_merchant_of_record
		HAVING COALESCE(`+ledgerPaidAt+`, MIN(a.updated_at)) >= ? AND COALESCE(`+ledgerPaidAt+`, MIN(a.updated_at)) < ?
		ORDER BY COALESCE(`+ledgerPaidAt+`, MIN(a.updated_at)), p.id`, entityID, ms(from), ms(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UninvoicedPayment
	for rows.Next() {
		var u UninvoicedPayment
		var at int64
		var noCountry int
		if err := rows.Scan(&u.PaymentID, &u.AppID, &at, &u.Connector, &u.MerchantOfRecord, &u.NotMerchantOfRecord, &noCountry); err != nil {
			return nil, err
		}
		u.PaidAt, u.NoCountry = fromMS(at), noCountry != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// PaidPayment is a succeeded live payment of an app with a tax profile, with
// the attempt that took the money and when it did.
type PaidPayment struct {
	// AttemptID is the attempt the capture's charge entry belongs to, else the earliest captured one.
	PaymentID, AttemptID, AppID string
	PaidAt                      time.Time // the capture's ledger entry, else the earliest captured attempt's updated_at
}

// PaidLivePayments lists the succeeded live payments (not mandate setups) of
// the apps that have a tax profile (whether or not they issue invoices now),
// paid at or after from, in payment order: by paid time, then payment id. Payments with or without an invoice are listed.
func PaidLivePayments(ctx context.Context, q Queryer, from time.Time) ([]PaidPayment, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, a.id, p.app_id, COALESCE(`+ledgerPaidAt+`, a.updated_at)
		FROM payments p
		JOIN app_tax_profiles t ON t.app_id = p.app_id
		JOIN `+capturedAttemptJoin+`
		WHERE p.mode = 'live' AND p.status = 'succeeded' AND p.kind <> 'mandate_setup'
		ORDER BY p.id,
			CASE WHEN EXISTS (SELECT 1 FROM ledger_entries l WHERE l.payment_id = p.id AND l.kind = 'charge' AND l.attempt_id = a.id) THEN 0 ELSE 1 END,
			COALESCE(`+ledgerPaidAt+`, a.updated_at), a.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaidPayment
	for rows.Next() {
		var pp PaidPayment
		var at int64
		if err := rows.Scan(&pp.PaymentID, &pp.AttemptID, &pp.AppID, &at); err != nil {
			return nil, err
		}
		pp.PaidAt = fromMS(at)
		if n := len(out); n > 0 && out[n-1].PaymentID == pp.PaymentID {
			continue // a later captured attempt of the same payment
		}
		out = append(out, pp)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, pp := range out {
		if !pp.PaidAt.Before(from) {
			kept = append(kept, pp)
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

// LatestInvoiceDate is the latest issued_at in an invoice series (tax entity,
// prefix and fiscal year, or every fiscal year when seriesYear is "", the key
// of a series that never resets); ok is false for a series with no invoice.
func LatestInvoiceDate(ctx context.Context, q Queryer, entityID, prefix, seriesYear string) (t time.Time, ok bool, err error) {
	query := `SELECT MAX(issued_at) FROM invoices WHERE tax_entity_id = ? AND series_prefix = ?`
	args := []any{entityID, prefix}
	if seriesYear != "" {
		query += ` AND fiscal_year = ?`
		args = append(args, seriesYear)
	}
	var at sql.NullInt64
	err = q.QueryRowContext(ctx, query, args...).Scan(&at)
	if err != nil || !at.Valid {
		return time.Time{}, false, err
	}
	return fromMS(at.Int64), true, nil
}
