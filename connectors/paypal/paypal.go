// Package paypal is the PayPal connector. It talks to the REST API (Orders v2,
// Payments v2, Webhooks v1, Disputes v1) with a thin typed client (no provider
// SDK) and imports only the stdlib and pkg/....
//
// A checkout is an order with intent CAPTURE; the buyer is redirected to PayPal
// to approve it. Approving moves no money: FetchPayment captures an approved
// order, once it has matched it to the attempt. The attempt's provider_ref is
// the order's custom_id and invoice_id, so every capture carries it, and
// everything read back must name it. Nothing is searched for.
//
// Written from PayPal's published documentation and OpenAPI files; what still
// has to be seen on a real account is listed in docs/provider-verification.md.
package paypal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	maxRef         = 100 // of custom_id, invoice_id and PayPal-Request-Id, the shortest is 108
	maxDescription = 127
	maxNote        = 255
	// closedTTL is how long a closed checkout is remembered: longer than PayPal
	// keeps an order that was not captured.
	closedTTL = 30 * 24 * time.Hour
)

const configSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["client_id", "client_secret"],
  "additionalProperties": false,
  "properties": {
    "client_id": {"type": "string", "title": "Client ID", "minLength": 1},
    "client_secret": {"type": "string", "title": "Secret key", "minLength": 1, "x-secret": true},
    "webhook_secret": {"type": "string", "title": "Webhook ID (filled in by Configure webhook)", "x-webhook-secret": true},
    "sandbox": {"type": "boolean", "title": "Use the sandbox (sandbox.paypal.com)"}
  }
}`

var info = connector.Info{
	Version:     "0.1.0",
	DisplayName: "PayPal",
	// The buyer is only ever redirected.
	CheckoutHosts: &connector.CheckoutHosts{Redirect: []string{"https://www.paypal.com", "https://www.sandbox.paypal.com"}},
	Capabilities:  []connector.Capability{connector.CapRefund, connector.CapDisputeRead, connector.CapWebhookConfig, connector.CapFees},
	WebhookEvents: webhookEvents,
	ConfigSchema:  json.RawMessage(configSchema),
	// PayPal's list, without HUF and TWD (PayPal takes them without decimals,
	// unlike ISO 4217) and BRL, CNY and MYR (accounts of those countries only).
	// PayPal does not take INR.
	Currencies: []string{"USD", "EUR", "GBP", "AUD", "CAD", "SGD", "NZD", "HKD", "JPY", "CHF", "SEK", "NOK", "DKK", "PLN", "CZK", "ILS", "MXN", "PHP", "THB"},
	Methods:    []string{"paypal"},
	// PayPal publishes no limits; stay modest.
	RateLimit: connector.RateLimit{RequestsPerSecond: 5, Burst: 10},
}

func init() { connector.Register("paypal", New, info) }

type config struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	// WebhookID is not a secret, but it is what a webhook's signature is checked
	// with, and webhook_secret is the field the hub fills in.
	WebhookID string `json:"webhook_secret"`
	Sandbox   bool   `json:"sandbox"`
}

type paypal struct {
	cfg   config
	deps  connector.Deps
	api   *client
	certs certGate
}

// New is the connector.Factory for PayPal.
func New(raw json.RawMessage, deps connector.Deps) (connector.Connector, error) {
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("paypal: invalid config: %w", err)
	}
	cfg.ClientID, cfg.ClientSecret, cfg.WebhookID = strings.TrimSpace(cfg.ClientID), strings.TrimSpace(cfg.ClientSecret), strings.TrimSpace(cfg.WebhookID)
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("paypal: client_id and client_secret are required")
	}
	if deps.KV == nil {
		return nil, errors.New("paypal: a key/value store is required")
	}
	hc := deps.HTTP
	if hc == nil {
		hc = connector.NewHTTPClient(connector.HTTPOptions{Logger: deps.Logger, Secrets: []string{cfg.ClientSecret}, RateLimit: info.RateLimit})
	}
	base := liveBase
	if cfg.Sandbox {
		base = sandboxBase
	}
	// A token belongs to the credentials it was issued for: new ones must not
	// go on with the old app's.
	sum := sha256.Sum256([]byte(base + "\n" + cfg.ClientID + "\n" + cfg.ClientSecret))
	return &paypal{cfg: cfg, deps: deps, api: &client{http: hc, kv: deps.KV, base: base, id: cfg.ClientID, secret: cfg.ClientSecret,
		tokenKey: "paypal:token:" + hex.EncodeToString(sum[:8])}}, nil
}

func (p *paypal) Info() connector.Info {
	i := info
	i.Name = "paypal"
	return i
}

// TestConnection implements connector.ConnectionTester: PayPal has no lookup by
// our reference, so the credentials are tried where they are used, on a new
// access token.
func (p *paypal) TestConnection(ctx context.Context) error {
	_, err := p.api.token(ctx, true)
	return err
}

var (
	idRE    = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	orderRE = regexp.MustCompile(`^[A-Z0-9]{1,36}$`)
)

type amount struct {
	Currency string `json:"currency_code"`
	Value    string `json:"value"`
}

func (a amount) minor() (int64, error) {
	if a.Value == "" {
		return 0, nil
	}
	return money.ParseDecimal(a.Value, a.Currency)
}

func newAmount(minor int64, currency string) (amount, error) {
	if !slices.Contains(info.Currencies, currency) {
		return amount{}, fmt.Errorf("paypal: currency %q is not supported", currency)
	}
	if minor <= 0 {
		return amount{}, errors.New("paypal: amount must be positive")
	}
	v, err := money.FormatDecimal(minor, currency)
	return amount{Currency: currency, Value: v}, err
}

type link struct {
	Href string `json:"href"`
	Rel  string `json:"rel"`
}

func linkOf(links []link, rels ...string) string {
	for _, rel := range rels {
		for _, l := range links {
			if l.Rel == rel {
				return l.Href
			}
		}
	}
	return ""
}

// cut shortens s to at most n characters.
func cut(s string, n int) string {
	if r := []rune(strings.TrimSpace(s)); len(r) > n {
		return string(r[:n])
	} else {
		return string(r)
	}
}

func parseTime(s string) int64 {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UnixMilli()
	}
	return 0
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// CreateCheckout creates an order and sends the buyer to PayPal to approve it.
func (p *paypal) CreateCheckout(ctx context.Context, req connector.CheckoutRequest) (connector.CheckoutResult, error) {
	if req.ProviderRef == "" || len(req.ProviderRef) > maxRef {
		return connector.CheckoutResult{}, fmt.Errorf("paypal: provider_ref must be 1..%d characters", maxRef)
	}
	amt, err := newAmount(req.Amount, req.Currency)
	if err != nil {
		return connector.CheckoutResult{}, err
	}
	unit := map[string]any{"amount": amt, "custom_id": req.ProviderRef, "invoice_id": req.ProviderRef}
	if d := cut(req.Description, maxDescription); d != "" {
		unit["description"] = d
	}
	back := p.deps.URLs.ReturnURL(req.ProviderRef)
	in := map[string]any{
		"intent":         "CAPTURE",
		"purchase_units": []any{unit},
		"payment_source": map[string]any{"paypal": map[string]any{"experience_context": map[string]any{
			"return_url": back, "cancel_url": back, "user_action": "PAY_NOW", "shipping_preference": "NO_SHIPPING",
			// No eCheck, which would leave the payment pending for days.
			"payment_method_preference": "IMMEDIATE_PAYMENT_REQUIRED",
		}}},
	}
	var o order
	if err := p.api.do(ctx, "POST", "/v2/checkout/orders", nil, in, &o, req.ProviderRef); err != nil {
		return connector.CheckoutResult{}, err
	}
	to := linkOf(o.Links, "payer-action", "approve")
	if !orderRE.MatchString(o.ID) || to == "" {
		return connector.CheckoutResult{}, errors.New("paypal: the order response has no id or no approval link")
	}
	return connector.CheckoutResult{ProviderOrderID: o.ID, NextAction: connector.NextAction{Kind: connector.ActionRedirect, URL: to}}, nil
}

// HandleReturn accepts the buyer's return, approved or canceled. PayPal signs
// nothing: it adds the order id as token, which is only a pointer. FetchPayment
// checks that the order is this attempt's.
func (p *paypal) HandleReturn(_ context.Context, req connector.ReturnRequest) (connector.ReturnResult, error) {
	id := req.Param("token")
	if req.ProviderRef == "" || id != "" && !orderRE.MatchString(id) {
		return connector.ReturnResult{}, connector.ErrInvalidReturn
	}
	return connector.ReturnResult{ProviderRef: req.ProviderRef, ProviderOrderID: id}, nil
}

func closedKey(orderID string) string { return "paypal:closed:" + orderID }

// CloseCheckout makes an order take no money any more. PayPal cannot cancel an
// order, but it takes money only when it is captured, and only FetchPayment
// captures: a closed order is not. An approval nobody captures lapses, and the
// buyer is not charged.
func (p *paypal) CloseCheckout(ctx context.Context, ref connector.PaymentRef) error {
	if ref.ProviderOrderID == "" {
		return nil
	}
	return p.deps.KV.Set(ctx, closedKey(ref.ProviderOrderID), []byte("1"), closedTTL)
}

func escape(id string) string { return url.PathEscape(id) }

var (
	_ connector.ConnectionTester = (*paypal)(nil)
	_ connector.CheckoutCloser   = (*paypal)(nil)
)
