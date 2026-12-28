package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/invoice/render"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector/money"
)

// AddVoucher records a payout received from a payment provider. It is not a
// GST document: it takes no invoice number and appears in no GST report. The
// invoices it names must exist, because it says the sales were invoiced.
func (s *Service) AddVoucher(ctx context.Context, actor audit.Actor, v store.PayoutVoucher) (string, error) {
	for _, f := range []*string{&v.Payer, &v.PayerAddress, &v.Reference, &v.BankRef, &v.InvoiceFrom, &v.InvoiceTo} {
		*f = strings.TrimSpace(*f)
		if len(*f) > 300 {
			return "", invalid("one of the details is too long")
		}
	}
	v.Net = v.Gross - v.Refunds - v.Fees
	switch {
	case v.Payer == "" || v.Reference == "":
		return "", invalid("enter who paid and their payout reference")
	case !isDay(v.ReceivedOn) || v.ReceivedOn > s.today():
		return "", invalid("enter the day the money arrived, not later than today")
	case v.Gross <= 0 || v.Refunds < 0 || v.Fees < 0:
		return "", invalid("enter the sales, refunds and fees as positive amounts")
	case v.Net <= 0:
		return "", invalid("the refunds and fees are not less than the sales")
	case v.InvoiceFrom == "" || v.InvoiceTo == "":
		return "", invalid("enter the first and last invoice number of the sales in this payout")
	}
	if _, err := money.Exponent(v.Currency); err != nil {
		return "", invalid("choose a currency")
	}
	v.ID, v.CreatedAt = ids.New("prv"), s.now().UTC()
	err := s.db.Write(ctx, func(tx store.Tx) error {
		ent, err := store.GetTaxEntity(ctx, tx, v.TaxEntityID)
		if err != nil {
			return invalid("choose the company that received the money")
		}
		v.OrgID = ent.OrgID
		for _, n := range []string{v.InvoiceFrom, v.InvoiceTo} {
			ok, err := store.InvoiceNumberExists(ctx, tx, ent.ID, v.Mode, n)
			if err != nil {
				return err
			}
			if !ok {
				return invalid("there is no invoice %s: issue the buyers' invoices first, then the voucher", n)
			}
		}
		day, _ := time.ParseInLocation("2006-01-02", v.ReceivedOn, tax.IST)
		v.FiscalYear = tax.FiscalYear(day)
		if v.Seq, err = store.NextVoucherSeq(ctx, tx, ent.ID, v.Mode, v.FiscalYear); err != nil {
			return err
		}
		if used, err := store.LiveVoucherWithReference(ctx, tx, ent.ID, v.Mode, v.Payer, v.Reference); err != nil {
			return err
		} else if used {
			return invalid("payout %s already has a voucher", v.Reference)
		}
		prefix := "PRV"
		if v.Mode == "test" {
			prefix = "TESTPRV"
		}
		v.Number = fmt.Sprintf("%s-%s-%04d", prefix, v.FiscalYear[2:], v.Seq)
		state, _ := tax.StateName(ent.StateCode)
		v.Supplier, _ = json.Marshal(invoice.Supplier{LegalName: ent.LegalName, TradeName: ent.TradeName, GSTIN: ent.GSTIN, Address: ent.Address,
			StateCode: ent.StateCode, StateName: state, SignatoryName: ent.SignatoryName, LogoBlobID: ent.LogoBlobID})
		if err := store.InsertPayoutVoucher(ctx, tx, v); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: v.OrgID, Actor: actor, Action: "payout_voucher.create", Target: v.ID,
			After: map[string]any{"number": v.Number, "reference": v.Reference, "net": v.Net, "currency": v.Currency}})
	})
	return v.ID, err
}

// VoidVoucher voids a voucher entered by mistake. Its number stays used.
func (s *Service) VoidVoucher(ctx context.Context, actor audit.Actor, id string) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		v, err := store.GetPayoutVoucher(ctx, tx, id)
		if err != nil || !v.VoidedAt.IsZero() {
			return err
		}
		if err := store.VoidPayoutVoucher(ctx, tx, id, s.now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: v.OrgID, Actor: actor, Action: "payout_voucher.void", Target: id, After: map[string]string{"number": v.Number}})
	})
}

// VoucherPDF renders a voucher and names its file.
func (s *Service) VoucherPDF(ctx context.Context, id string) (pdf []byte, name string, err error) {
	var v store.PayoutVoucher
	var sup invoice.Supplier
	var logo []byte
	err = s.db.Read(ctx, func(q store.Querier) error {
		if v, err = store.GetPayoutVoucher(ctx, q, id); err != nil {
			return err
		}
		if err := json.Unmarshal(v.Supplier, &sup); err != nil {
			return err
		}
		if sup.LogoBlobID != "" {
			b, err := store.GetBlob(ctx, q, sup.LogoBlobID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			logo = b.Data
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	day, err := time.Parse("2006-01-02", v.ReceivedOn)
	if err != nil {
		return nil, "", err
	}
	doc := render.Voucher{Number: v.Number, Date: day, Company: render.Party{LegalName: sup.LegalName, TradeName: sup.TradeName, Address: sup.Address,
		GSTIN: sup.GSTIN, StateName: sup.StateName, StateCode: sup.StateCode, Logo: logo}, Payer: v.Payer, PayerAddress: v.PayerAddress,
		Reference: v.Reference, BankRef: v.BankRef, Currency: v.Currency, Gross: v.Gross, Refunds: v.Refunds, Fees: v.Fees, Net: v.Net,
		InvoiceFrom: v.InvoiceFrom, InvoiceTo: v.InvoiceTo, SignatoryName: sup.SignatoryName, Voided: !v.VoidedAt.IsZero()}
	if pdf, err = render.RenderVoucher(doc); err != nil && len(logo) > 0 {
		doc.Company.Logo = nil // a broken logo must not stop it
		pdf, err = render.RenderVoucher(doc)
	}
	return pdf, v.Number + ".pdf", err
}
