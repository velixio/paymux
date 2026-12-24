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
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/velixio/paymux/pkg/connector"
)

// Name is the connector's registry name.
const Name = "bank"

const configSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["account_name", "bank_name", "last4"],
  "additionalProperties": false,
  "properties": {
    "account_name": {"type": "string", "title": "Account holder", "minLength": 1, "maxLength": 200},
    "bank_name": {"type": "string", "title": "Bank", "minLength": 1, "maxLength": 100},
    "last4": {"type": "string", "title": "Last four digits of the account number", "pattern": "^[0-9]{4}$"}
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

type config struct {
	AccountName string `json:"account_name"`
	BankName    string `json:"bank_name"`
	Last4       string `json:"last4"`
}

var last4RE = regexp.MustCompile(`^[0-9]{4}$`)

type conn struct{}

// New builds the connector.
func New(raw json.RawMessage, _ connector.Deps) (connector.Connector, error) {
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("bank: config: %w", err)
	}
	if strings.TrimSpace(cfg.AccountName) == "" || strings.TrimSpace(cfg.BankName) == "" {
		return nil, errors.New("bank: account_name and bank_name are required")
	}
	if !last4RE.MatchString(cfg.Last4) {
		return nil, errors.New("bank: last4 must be the last four digits of the account number")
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
