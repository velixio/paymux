package bank

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Details is a bank account as a client needs it to send money. Last4 is
// always set; an account added before full numbers were kept has nothing more.
type Details struct {
	AccountName   string `json:"account_name"`
	BankName      string `json:"bank_name"`
	BankAddress   string `json:"bank_address,omitempty"`
	AccountNumber string `json:"account_number,omitempty"`
	IBAN          string `json:"iban,omitempty"`
	IFSC          string `json:"ifsc,omitempty"`
	RoutingNumber string `json:"routing_number,omitempty"`
	SWIFT         string `json:"swift,omitempty"`
	Note          string `json:"note,omitempty"`
	Last4         string `json:"last4,omitempty"`
}

var (
	last4RE   = regexp.MustCompile(`^[0-9]{4}$`)
	numberRE  = regexp.MustCompile(`^[0-9A-Z]{4,34}$`)
	ibanRE    = regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[0-9A-Z]{11,30}$`)
	ifscRE    = regexp.MustCompile(`^[A-Z]{4}0[0-9A-Z]{6}$`)
	swiftRE   = regexp.MustCompile(`^[A-Z]{6}[0-9A-Z]{2}([0-9A-Z]{3})?$`)
	routingRE = regexp.MustCompile(`^[0-9]{9}$`)
)

// Payable reports whether the account can be printed on an invoice: a client
// can send money to it.
func (d Details) Payable() bool { return d.AccountNumber != "" || d.IBAN != "" }

// ParseDetails reads and checks an account's stored config. Its errors never
// repeat a number.
func ParseDetails(raw json.RawMessage) (Details, error) {
	var d Details
	if err := json.Unmarshal(raw, &d); err != nil {
		return Details{}, fmt.Errorf("bank: config: %w", err)
	}
	for _, f := range []*string{&d.AccountName, &d.BankName, &d.BankAddress, &d.Note, &d.Last4} {
		*f = strings.TrimSpace(*f)
	}
	for _, f := range []*string{&d.AccountNumber, &d.IBAN, &d.IFSC, &d.RoutingNumber, &d.SWIFT} {
		*f = compact(*f)
	}
	switch {
	case d.AccountName == "" || d.BankName == "":
		return Details{}, errors.New("bank: account_name and bank_name are required")
	case d.AccountNumber != "" && !numberRE.MatchString(d.AccountNumber):
		return Details{}, errors.New("bank: account_number must be 4 to 34 letters and digits")
	case d.IBAN != "" && (!ibanRE.MatchString(d.IBAN) || !ibanChecks(d.IBAN)):
		return Details{}, errors.New("bank: iban is not valid: check it for a typing mistake")
	case d.IFSC != "" && !ifscRE.MatchString(d.IFSC):
		return Details{}, errors.New("bank: ifsc must be 11 characters, like ABCD0123456")
	case d.RoutingNumber != "" && (!routingRE.MatchString(d.RoutingNumber) || !routingChecks(d.RoutingNumber)):
		return Details{}, errors.New("bank: routing_number is not a valid US routing number")
	case d.SWIFT != "" && !swiftRE.MatchString(d.SWIFT):
		return Details{}, errors.New("bank: swift must be 8 or 11 characters")
	case d.Last4 != "" && !last4RE.MatchString(d.Last4):
		return Details{}, errors.New("bank: last4 must be the last four digits of the account number")
	}
	number := d.AccountNumber
	if number == "" {
		number = d.IBAN
	}
	if number == "" {
		if d.Last4 == "" {
			return Details{}, errors.New("bank: enter the account number or the IBAN")
		}
		return d, nil
	}
	end := number[len(number)-4:]
	if d.Last4 != "" && d.Last4 != end {
		return Details{}, errors.New("bank: last4 does not match the account number: correct it or leave it empty")
	}
	d.Last4 = end
	return d, nil
}

// compact drops the spaces and hyphens numbers are often printed with.
func compact(s string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "\t", "", "\u00a0", "").Replace(s))
}

// ibanChecks verifies the ISO 13616 check digits (mod 97).
func ibanChecks(iban string) bool {
	n := 0
	for _, c := range iban[4:] + iban[:4] {
		if c >= 'A' {
			n = (n*100 + int(c-'A') + 10) % 97
		} else {
			n = (n*10 + int(c-'0')) % 97
		}
	}
	return n == 1
}

// routingChecks verifies the ABA checksum.
func routingChecks(s string) bool {
	sum := 0
	for i, w := range []int{3, 7, 1, 3, 7, 1, 3, 7, 1} {
		sum += w * int(s[i]-'0')
	}
	return sum%10 == 0 && s != "000000000"
}
