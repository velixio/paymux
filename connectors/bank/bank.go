// Package bank is money received straight into a bank account, outside every
// provider. Nothing can be asked of the bank: an operator records a transfer
// when it arrives (core.MarkBankReceived) and the refunds they send
// (core.RecordBankRefund). The connector exists so that the bank account is a
// provider account like any other, and its payments are booked, reported and
// invoiced the same way. It is Manual: no checkout or subscription is ever
// routed to it. It imports only the standard library and pkg/....
package bank

import (
	"context"
	"encoding/json"

	"github.com/velixio/paymux/pkg/connector"
)

// Name is the connector's registry name.
const Name = "bank"

const configSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["account_name", "bank_name"],
  "additionalProperties": false,
  "properties": {
    "account_name": {"type": "string", "title": "Account holder", "minLength": 1, "maxLength": 200},
    "bank_name": {"type": "string", "title": "Bank", "minLength": 1, "maxLength": 100},
    "account_number": {"type": "string", "title": "Account number (printed in full on invoices)", "maxLength": 50},
    "iban": {"type": "string", "title": "IBAN (euro and other accounts that have one)", "maxLength": 50},
    "ifsc": {"type": "string", "title": "IFSC (accounts in India)", "maxLength": 20},
    "routing_number": {"type": "string", "title": "Routing number (US clients)", "maxLength": 20},
    "swift": {"type": "string", "title": "SWIFT/BIC (clients in other countries)", "maxLength": 20},
    "bank_address": {"type": "string", "title": "Bank address", "maxLength": 300},
    "note": {"type": "string", "title": "Note for the client, printed under the bank details", "maxLength": 300},
    "last4": {"type": "string", "title": "Last four digits (only if you leave the full number out)", "maxLength": 4}
  }
}`

var info = connector.Info{
	Version:      "0.1.0",
	DisplayName:  "Bank transfer",
	ConfigSchema: json.RawMessage(configSchema),
	Currencies:   []string{"INR", "USD", "EUR", "GBP", "AUD", "CAD", "CHF", "SGD", "HKD", "JPY", "AED", "NZD", "SEK", "NOK", "DKK"},
	Methods:      []string{"bank_transfer"},
	Manual:       true,
	RateLimit:    connector.RateLimit{RequestsPerSecond: 1, Burst: 1},
}

func init() { connector.Register(Name, New, info) }

type conn struct{}

// New builds the connector.
func New(raw json.RawMessage, _ connector.Deps) (connector.Connector, error) {
	if _, err := ParseDetails(raw); err != nil {
		return nil, err
	}
	return conn{}, nil
}

func (conn) Info() connector.Info { i := info; i.Name = Name; return i }

func (conn) CreateCheckout(context.Context, connector.CheckoutRequest) (connector.CheckoutResult, error) {
	return connector.CheckoutResult{}, connector.ErrUnsupported
}

func (conn) HandleReturn(context.Context, connector.ReturnRequest) (connector.ReturnResult, error) {
	return connector.ReturnResult{}, connector.ErrUnsupported
}

func (conn) VerifyWebhook(context.Context, connector.WebhookRequest) error {
	return connector.ErrUnsupported
}

func (conn) ParseWebhook(context.Context, connector.WebhookRequest) ([]connector.Notification, error) {
	return nil, connector.ErrUnsupported
}

func (conn) FetchPayment(context.Context, connector.PaymentRef) (connector.PaymentSnapshot, error) {
	return connector.PaymentSnapshot{}, connector.ErrUnsupported
}
