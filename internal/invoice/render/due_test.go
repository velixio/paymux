package render

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/tax"
)

func unpaidExport(t *testing.T) Document {
	d := exportLUT(t)
	d.TemplateVersion, d.OwnCurrency = Version2, true
	d.Currency, d.FXRate, d.ForeignAmount = "USD", "", 770000
	d.PaymentMethod, d.PaymentRef = "", ""
	d.Lines = []Line{{Description: "Implementation services, October 2026", SAC: "998314", Qty: 1, Unit: "service", Taxable: 770000}}
	d.Totals = tax.Amounts{Taxable: 770000, Total: 770000}
	d.Due = &Due{On: time.Date(2026, 11, 26, 0, 0, 0, 0, tax.IST), URL: "https://pay.example.com/i/inv_0000000000000000000000?t=" + strings.Repeat("x", 43),
		Note: "Please send the full amount; bank charges are the sender's.",
		Details: [][2]string{{"Account holder", "Acme Notes Pvt Ltd"}, {"Bank", "Sample Bank"}, {"Bank address", "1 Example Street, New York, NY 10001, United States"},
			{"Account number", "001234567890"}, {"Routing number", "021000021"}, {"SWIFT/BIC", "SMPLUS33"}, {"Payment reference", d.Number}}}
	return d
}

func TestUnpaidInvoiceSaysHowToPay(t *testing.T) {
	b := mustRender(t, unpaidExport(t))
	if p := os.Getenv("PAYMUX_SAMPLE_PDF"); p != "" {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := text(t, b)
	wantAll(t, got, "TAX INVOICE", "Due Date: 26-11-2026", "Amount due: USD 7,700.00 by 26-11-2026", "001234567890", "021000021", "SMPLUS33", "USD 0.00")
	for _, not := range []string{"Amount received", "Total in words", "exchange rate", "₹"} {
		if strings.Contains(got, not) {
			t.Errorf("prints %q", not)
		}
	}
}

func TestUnpaidInvoiceInOtherAmounts(t *testing.T) {
	d := unpaidExport(t)
	d.Currency, d.Totals.Total, d.Totals.Taxable = "JPY", 1234567, 1234567
	d.Lines[0].Taxable = 1234567
	wantAll(t, text(t, mustRender(t, d)), "Amount due: JPY 1,234,567 by")

	in := intraB2C(t)
	in.TemplateVersion, in.OwnCurrency, in.Currency = Version2, true, ""
	in.Due = unpaidExport(t).Due
	wantAll(t, text(t, mustRender(t, in)), "Amount due: ₹", "Total in words")
}

// A paid sale to a buyer abroad is in the currency they paid, with no rupees.
func TestPaidExportIsInItsOwnCurrency(t *testing.T) {
	d := unpaidExport(t)
	d.Due, d.PaymentMethod, d.FXRate = nil, "card", "94.3996"
	got := text(t, mustRender(t, d))
	wantAll(t, got, "TAX INVOICE", "USD 7,700.00", "Payment method: card", "LUT No")
	for _, not := range []string{"₹", "INR", "Rupees", "Amount due", "Due Date"} {
		if strings.Contains(got, not) {
			t.Errorf("prints %q", not)
		}
	}
}
