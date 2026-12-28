package bank

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDetailsOfAccountsAClientCanPay(t *testing.T) {
	for name, tc := range map[string]struct {
		raw   string
		last4 string
	}{
		"India": {`{"account_name":"Example Ltd","bank_name":"Sample Bank","account_number":"0012 3456 7890","ifsc":"smpl0001234"}`, "7890"},
		"US":    {`{"account_name":"Example Ltd","bank_name":"Sample Bank","account_number":"123456789","routing_number":"021000021"}`, "6789"},
		"SWIFT": {`{"account_name":"Example Ltd","bank_name":"Sample Bank","account_number":"123456789","swift":"smplus33"}`, "6789"},
		"IBAN":  {`{"account_name":"Example Ltd","bank_name":"Sample Bank","iban":"DE89 3704 0044 0532 0130 00","swift":"SMPLDEFF"}`, "3000"},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := ParseDetails(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if !d.Payable() || d.Last4 != tc.last4 {
				t.Fatalf("payable %v, last4 %q; want true, %q", d.Payable(), d.Last4, tc.last4)
			}
			if strings.Contains(d.AccountNumber+d.IBAN, " ") || d.IFSC != strings.ToUpper(d.IFSC) || d.SWIFT != strings.ToUpper(d.SWIFT) {
				t.Fatalf("not normalized: %+v", d)
			}
		})
	}
}

// Accounts added before full numbers were kept stay valid, but no client can
// be asked to pay into them.
func TestDetailsWithOnlyLast4AreNotPayable(t *testing.T) {
	d, err := ParseDetails(json.RawMessage(`{"account_name":"Example Ltd","bank_name":"Sample Bank","last4":"1234"}`))
	if err != nil || d.Payable() || d.Last4 != "1234" {
		t.Fatalf("got %+v, %v", d, err)
	}
}

func TestDetailsRefusesMistakes(t *testing.T) {
	const head = `{"account_name":"Example Ltd","bank_name":"Sample Bank",`
	for name, raw := range map[string]string{
		"no number at all":   head + `"swift":"SMPLUS33"}`,
		"bad IBAN checksum":  head + `"iban":"DE89370400440532013001"}`,
		"bad routing number": head + `"account_number":"123456789","routing_number":"021000022"}`,
		"bad IFSC":           head + `"account_number":"123456789","ifsc":"SMPL1001234"}`,
		"bad SWIFT":          head + `"account_number":"123456789","swift":"SMPL"}`,
		"number has symbols": head + `"account_number":"1234<b>5678"}`,
		"last4 disagrees":    head + `"account_number":"123456789","last4":"0000"}`,
	} {
		if d, err := ParseDetails(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted %+v", name, d)
		} else if strings.Contains(err.Error(), "123456789") || strings.Contains(err.Error(), "DE8937") {
			t.Errorf("%s: the error repeats the number: %v", name, err)
		}
	}
}
