package render

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/go-pdf/fpdf"

	"github.com/velixio/paymux/pkg/connector/money"
)

// VoucherTitle heads a payout voucher. It must not read as a GST document: a
// "receipt voucher" is what rule 50 of the CGST Rules calls one for advances.
const VoucherTitle = "PAYOUT RECEIVED VOUCHER"

// Voucher records a payout received from a payment provider.
type Voucher struct {
	Number                       string
	Date                         time.Time // the day the money arrived
	Company                      Party     // who received it
	Payer, PayerAddress          string
	Reference, BankRef, Currency string
	Gross, Refunds, Fees, Net    int64
	InvoiceFrom, InvoiceTo       string
	SignatoryName                string
	Voided                       bool
}

// RenderVoucher produces the PDF of v. Identical input renders identical bytes.
func RenderVoucher(v Voucher) ([]byte, error) {
	if v.Number == "" || v.Date.IsZero() || v.Payer == "" || v.Net <= 0 || v.Gross-v.Refunds-v.Fees != v.Net {
		return nil, errors.New("voucher render: incomplete voucher, or its amounts do not add up")
	}
	if _, err := money.Exponent(v.Currency); err != nil {
		return nil, fmt.Errorf("voucher render: %w", err)
	}
	p := fpdf.New("P", "mm", "A4", "")
	p.SetCompression(true)
	p.SetCatalogSort(true)
	p.SetCreationDate(v.Date.UTC())
	p.SetModificationDate(v.Date.UTC())
	p.SetMargins(marginX, 12, marginX)
	p.SetAutoPageBreak(false, 0)
	p.SetTitle(VoucherTitle+" "+v.Number, true)
	p.AddUTF8FontFromBytes("noto", "", fontRegular)
	p.AddUTF8FontFromBytes("noto", "B", fontBold)
	p.AddPage()
	r := &renderer{p: p, d: Document{OwnCurrency: true, Currency: v.Currency, Supplier: v.Company}}

	r.font("B", 15)
	p.SetXY(marginX, 12)
	p.CellFormat(contentW, 8, VoucherTitle, "", 0, "C", false, 0, "")
	r.font("B", 10)
	p.SetXY(marginX, 20)
	sub := "Not a tax invoice"
	if v.Voided {
		sub = "VOID - not a tax invoice"
	}
	p.CellFormat(contentW, 6, sub, "", 0, "C", false, 0, "")

	r.y = 30
	half := contentW/2 - 2
	h := r.supplierBlock(marginX, r.y, half)
	if r.err != nil {
		return nil, fmt.Errorf("voucher render: %w", r.err)
	}
	x, rh := marginX+half+5, 0.0
	for _, kv := range [][2]string{{"Voucher No", v.Number}, {"Date received", v.Date.Format("02-01-2006")}, {"Payout reference", v.Reference}, {"Bank reference", v.BankRef}} {
		if kv[1] != "" {
			rh += r.para(x, r.y+rh, half-2, "", 8.5, kv[0]+": "+kv[1])
		}
	}
	h = max(h, rh)
	p.Rect(marginX, r.y-1, half, h+2, "D")
	p.Rect(marginX+half+4, r.y-1, half, h+2, "D")
	r.y += h + 5

	h = r.para(marginX+1, r.y, contentW-2, "B", 8.5, "Received from")
	h += r.para(marginX+1, r.y+h, contentW-2, "B", 10, v.Payer)
	if v.PayerAddress != "" {
		h += r.para(marginX+1, r.y+h, contentW-2, "", 8.5, v.PayerAddress)
	}
	p.Rect(marginX, r.y-1, contentW, h+2, "D")
	r.y += h + 6

	row := func(style, label string, amount int64) {
		r.font(style, 9)
		p.SetXY(marginX, r.y)
		p.CellFormat(contentW-50, 7, " "+label, "1", 0, "L", false, 0, "")
		sign := ""
		if amount < 0 { // money is never negative, so the sign is ours
			sign, amount = "- ", -amount
		}
		p.CellFormat(50, 7, sign+r.money(amount)+" ", "1", 0, "R", false, 0, "")
		r.y += 7
	}
	row("", "Gross sales collected by the payer", v.Gross)
	row("", "Less: refunds and disputes", -v.Refunds)
	row("", "Less: the payer's fees", -v.Fees)
	row("B", "Net amount received", v.Net)
	r.y += 5

	r.y += r.para(marginX, r.y, contentW, "", 9, "Sales covered: tax invoices "+v.InvoiceFrom+" to "+v.InvoiceTo+", issued to the buyers.") + 2
	r.y += r.para(marginX, r.y, contentW, "", 9, "This voucher records the payout of sales invoiced separately to the buyers. It is not a tax invoice, a bill of supply or a GST receipt voucher, and no GST is charged on it.") + 8
	sx, w := marginX+contentW-80, 80.0
	r.para(sx, r.y, w, "B", 8.5, "For "+firstNonEmpty(v.Company.LegalName, v.Company.TradeName))
	if v.SignatoryName != "" {
		r.para(sx, r.y+14, w, "", 8.5, "Authorised signatory: "+v.SignatoryName)
	}
	r.para(sx, r.y+19, w, "", 7.5, "This is a computer-generated document")
	if r.err != nil {
		return nil, fmt.Errorf("voucher render: %w", r.err)
	}
	var buf bytes.Buffer
	if err := p.Output(&buf); err != nil {
		return nil, fmt.Errorf("voucher render: %w", err)
	}
	return buf.Bytes(), nil
}
