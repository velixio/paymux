package invoice

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector/money"
)

// MaxOutsidePDFBytes is the largest PDF AddOutside keeps.
const MaxOutsidePDFBytes = 2 << 20

// AddOutside keeps an invoice the company issued in another tool, with its
// original PDF. It is a record: it takes no number from a series, is never
// emailed and is in no GST report. o.OrgID is the caller's organisation, which
// must own the tax entity.
func (s *Service) AddOutside(ctx context.Context, actor audit.Actor, o store.OutsideInvoice, pdf []byte) (string, error) {
	for _, f := range []*string{&o.Source, &o.Number, &o.Buyer, &o.Note} {
		*f = strings.TrimSpace(*f)
		if len(*f) > 300 {
			return "", invalid("one of the details is too long")
		}
	}
	now := s.now()
	day, err := time.Parse("2006-01-02", o.IssuedOn)
	switch {
	case o.Source == "" || o.Number == "" || o.Buyer == "":
		return "", invalid("enter where the invoice was issued, its number and the buyer")
	case err != nil || day.Format("2006-01-02") > now.In(tax.IST).Format("2006-01-02"):
		return "", invalid("enter the invoice's date, not later than today")
	case o.Total <= 0:
		return "", invalid("enter the invoice's total as a positive amount")
	case len(pdf) == 0:
		return "", invalid("choose the invoice's PDF file")
	case len(pdf) > MaxOutsidePDFBytes:
		return "", invalid("the PDF must be 2 MB or smaller")
	case !bytes.HasPrefix(pdf, []byte("%PDF-")):
		return "", invalid("the file is not a PDF")
	}
	if _, err := money.Exponent(o.Currency); err != nil {
		return "", invalid("choose a currency")
	}
	o.ID, o.PDFBlob, o.CreatedAt = ids.New("xinv"), ids.New("blob"), now.UTC()
	err = s.db.Write(ctx, func(tx store.Tx) error {
		ent, err := store.GetTaxEntity(ctx, tx, o.TaxEntityID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		// The entity comes from a form: another organisation's is no choice.
		if err != nil || o.OrgID == "" || ent.OrgID != o.OrgID {
			return invalid("choose the company that issued the invoice")
		}
		for _, taken := range []func() (bool, error){
			func() (bool, error) { return store.InvoiceNumberExists(ctx, tx, ent.ID, o.Mode, o.Number) },
			func() (bool, error) { return store.OutsideNumberExists(ctx, tx, ent.ID, o.Number) },
		} {
			if used, err := taken(); err != nil {
				return err
			} else if used {
				return invalid("there is already an invoice %s", o.Number)
			}
		}
		if err := store.InsertBlob(ctx, tx, store.Blob{ID: o.PDFBlob, OrgID: o.OrgID, Kind: "outside_invoice_pdf", ContentType: "application/pdf",
			Data: pdf, CreatedAt: o.CreatedAt}); err != nil {
			return err
		}
		if err := store.InsertOutsideInvoice(ctx, tx, o); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: o.OrgID, Actor: actor, Action: "outside_invoice.create", Target: o.ID, After: outsideAudit(o)})
	})
	return o.ID, err
}

// RemoveOutside removes a record entered by mistake, with its PDF. The invoice
// itself still exists where it was issued.
func (s *Service) RemoveOutside(ctx context.Context, actor audit.Actor, id string) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		o, err := store.GetOutsideInvoice(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := store.DeleteOutsideInvoice(ctx, tx, o); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: o.OrgID, Actor: actor, Action: "outside_invoice.remove", Target: id, Before: outsideAudit(o)})
	})
}

func outsideAudit(o store.OutsideInvoice) map[string]any {
	return map[string]any{"source": o.Source, "number": o.Number, "issued_on": o.IssuedOn, "total": o.Total, "currency": o.Currency}
}
