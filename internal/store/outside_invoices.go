package store

import (
	"context"
	"time"
)

// OutsideInvoice is an invoice the company issued in another tool, kept with
// its original PDF. IssuedOn is its date as printed (YYYY-MM-DD).
type OutsideInvoice struct {
	ID, OrgID, Mode, TaxEntityID   string
	Source, Number, IssuedOn       string
	Buyer, Currency, Note, PDFBlob string
	Total                          int64
	CreatedAt                      time.Time
}

const outsideInvoiceCols = `id, org_id, mode, tax_entity_id, source, number, issued_on, buyer, currency, total, note, pdf_blob_id, created_at`

func scanOutsideInvoice(row interface{ Scan(...any) error }) (OutsideInvoice, error) {
	var o OutsideInvoice
	var created int64
	if err := row.Scan(&o.ID, &o.OrgID, &o.Mode, &o.TaxEntityID, &o.Source, &o.Number, &o.IssuedOn, &o.Buyer, &o.Currency, &o.Total, &o.Note,
		&o.PDFBlob, &created); err != nil {
		return OutsideInvoice{}, notFound(err)
	}
	o.CreatedAt = fromMS(created)
	return o, nil
}

// InsertOutsideInvoice inserts o.
func InsertOutsideInvoice(ctx context.Context, tx Tx, o OutsideInvoice) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO outside_invoices (`+outsideInvoiceCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.OrgID, o.Mode, o.TaxEntityID, o.Source, o.Number, o.IssuedOn, o.Buyer, o.Currency, o.Total, o.Note, o.PDFBlob, ms(o.CreatedAt))
	return err
}

// GetOutsideInvoice loads one, or returns ErrNotFound.
func GetOutsideInvoice(ctx context.Context, q Queryer, id string) (OutsideInvoice, error) {
	return scanOutsideInvoice(q.QueryRowContext(ctx, "SELECT "+outsideInvoiceCols+" FROM outside_invoices WHERE id = ?", id))
}

// DeleteOutsideInvoice removes the record and its PDF.
func DeleteOutsideInvoice(ctx context.Context, tx Tx, o OutsideInvoice) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM outside_invoices WHERE id = ?`, o.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM blobs WHERE id = ? AND kind = 'outside_invoice_pdf'`, o.PDFBlob)
	return err
}

// OutsideNumberExists reports whether the entity used this number in another tool.
func OutsideNumberExists(ctx context.Context, q Queryer, entityID, number string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM outside_invoices WHERE tax_entity_id = ? AND number = ?`, entityID, number).Scan(&n)
	return n > 0, err
}

// outside is the filter for invoices issued elsewhere. They belong to no app
// and carry no flags, so a filter on either matches none (ok is false).
func (f DocFilter) outside(afterID string) (cond string, args []any, ok bool) {
	if f.AppID != "" || len(f.AppIDs) > 0 || f.Flag != "" {
		return "", nil, false
	}
	cond, args = "org_id = ?", []any{f.OrgID}
	add := func(c string, a ...any) {
		cond += " AND " + c
		args = append(args, a...)
	}
	if f.EntityID != "" {
		add("tax_entity_id = ?", f.EntityID)
	}
	if f.Mode != "" {
		add("mode = ?", f.Mode)
	}
	istDay := func(t time.Time) string {
		return t.Add(time.Duration(istOffsetMS) * time.Millisecond).UTC().Format("2006-01-02")
	}
	if !f.From.IsZero() {
		add("issued_on >= ?", istDay(f.From))
	}
	if !f.To.IsZero() {
		add("issued_on < ?", istDay(f.To))
	}
	if f.Q != "" {
		pat := "%" + likeEscape(f.Q) + "%"
		add(`(LOWER(number) LIKE ? ESCAPE '\' OR LOWER(buyer) LIKE ? ESCAPE '\')`, pat, pat)
	}
	if afterID != "" {
		add("id < ?", afterID)
	}
	return cond, args, true
}

// SearchOutsideInvoices lists matching invoices issued elsewhere, newest id
// first. afterID is an exclusive cursor. f.From and f.To must be IST midnights.
func SearchOutsideInvoices(ctx context.Context, q Queryer, f DocFilter, afterID string, limit int) ([]OutsideInvoice, error) {
	cond, args, ok := f.outside(afterID)
	if !ok {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT "+outsideInvoiceCols+" FROM outside_invoices WHERE "+cond+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutsideInvoice
	for rows.Next() {
		o, err := scanOutsideInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
