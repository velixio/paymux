package render

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestVoucherIsNoTaxInvoice(t *testing.T) {
	v := Voucher{Number: "PRV-27-0001", Date: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC), Company: supplier(t), Payer: "Example Payments Inc",
		PayerAddress: "1 Example Street, New York", Reference: "po_123", BankRef: "FIRA-9", Currency: "USD",
		Gross: 250000, Refunds: 19900, Fees: 15326, Net: 214774, InvoiceFrom: "ABC-INV-27-0008", InvoiceTo: "ABC-INV-27-0024", SignatoryName: "A. Rao"}
	b, err := RenderVoucher(v)
	if err != nil {
		t.Fatal(err)
	}
	if p := os.Getenv("PAYMUX_SAMPLE_VOUCHER"); p != "" {
		_ = os.WriteFile(p, b, 0o600)
	}
	got := text(t, b)
	wantAll(t, got, VoucherTitle, "Not a tax invoice", "PRV-27-0001", "USD 2,147.74", "- USD 199.00", "no GST is charged", "ABC-INV-27-0024")
	if strings.Contains(got, "TAX INVOICE") {
		t.Error("headed as a tax invoice")
	}
	v.Net++
	if _, err := RenderVoucher(v); err == nil {
		t.Error("amounts that do not add up were printed")
	}
}
