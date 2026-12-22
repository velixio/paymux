// Package paddle is the Paddle Billing connector. Paddle is the merchant of
// record, so Paymux issues no invoice for these payments. It imports only the
// stdlib and pkg/....
//
// How a payment runs: CreateCheckout creates an automatically-collected
// transaction with a non-catalog price and product (no catalog setup in Paddle),
// and the customer is sent to checkout.url, which is the merchant's own default
// payment link plus ?_ptxn=<transaction id>. That page must include Paddle.js,
// which opens the checkout for the transaction. Paddle captures instantly, so
// there is nothing to capture. The transaction id is the provider order id and
// the provider payment id; refunds are adjustments of action "refund".
//
// Written from the Paddle Billing documentation (developer.paddle.com), not yet
// run against a Paddle sandbox. TODO(spec): confirm in the sandbox, in this
// order: the shape of a failed attempt in transaction.payments[], a partial
// refund of the whole line total on a taxed sale, the amounts of the currencies
// whose minor unit Paddle may not share with ISO 4217 (HUF, TWD, COP), and
// whether a webhook retry is signed again with a fresh timestamp.
package paddle

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	apiBase        = "https://api.paddle.com"
	sandboxAPIBase = "https://sandbox-api.paddle.com"
	// apiVersion is sent as Paddle-Version; Paddle's current API version is 1.
	apiVersion       = "1"
	webhookTolerance = 5 * time.Minute
	// refundReasonPrefix tags the reason of a refund adjustment with Paymux's
	// refund reference. Paddle has no idempotency key and no custom data on an
	// adjustment, so the reference is how a repeated Refund finds its own.
	refundReasonPrefix = "paymux:"
	// paidWait is how long after its capture a transaction may stay "paid" (it
	// becomes "completed" once Paddle has processed it) before a refund stops
	// waiting for it. It must be shorter than the time the hub retries a refund
	// (ten tries over 34 to 51 minutes): the last try then gets a final answer,
	// and the refund fails with a reason instead of staying pending.
	paidWait = 30 * time.Minute
)

const configSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["api_key"],
  "additionalProperties": false,
  "properties": {
    "api_key": {"type": "string", "title": "API key (pdl_live_apikey_... or pdl_sdbx_apikey_...), with transaction.read, transaction.write, adjustment.read, adjustment.write, subscription.read, subscription.write and notification_setting.read/write", "minLength": 1, "x-secret": true},
    "checkout_url": {"type": "string", "title": "Payment link page (https://...). Must be your Paddle default payment link, or another page on a domain approved under Paddle > Settings > Website approval, and the page must include Paddle.js. Paddle appends ?_ptxn=<transaction> to it. Sandbox and live have separate default payment links.", "pattern": "^https://", "minLength": 9},
    "client_token": {"type": "string", "title": "Client-side token (test_... or live_...). With it, Paymux opens the Paddle checkout on its own pay page, as it does for Razorpay: approve Paymux's domain in Paddle and set a Paymux page as the default payment link. Without it, set the payment link page instead.", "pattern": "^(test|live)_[A-Za-z0-9]+$"},
    "webhook_secret": {"type": "string", "title": "Notification destination secret key (pdl_ntfset_...)", "minLength": 1, "x-secret": true, "x-webhook-secret": true},
    "tax_category": {"type": "string", "title": "Tax category of the product Paddle sells (must be enabled on your Paddle account)", "enum": ["standard", "digital-goods", "ebooks", "implementation-services", "professional-services", "saas", "software-programming-services", "training-services", "website-hosting"], "default": "standard"},
    "sandbox": {"type": "boolean", "title": "Use the Paddle sandbox (sandbox-api.paddle.com)", "default": false}
  }
}`

// paddleWebhookEvents is the complete set of events ParseWebhook consumes.
var paddleWebhookEvents = []string{
	"transaction.paid",
	"transaction.completed",
	"transaction.payment_failed",
	"transaction.past_due",
	"transaction.canceled",
	"adjustment.created",
	"adjustment.updated",
	"subscription.created",
	"subscription.activated",
	"subscription.updated",
	"subscription.trialing",
	"subscription.past_due",
	"subscription.paused",
	"subscription.resumed",
	"subscription.canceled",
}

var info = connector.Info{
	Version:     "0.1.0",
	DisplayName: "Paddle",
	Capabilities: []connector.Capability{connector.CapRefund, connector.CapCancel, connector.CapWebhookConfig,
		connector.CapSubscriptionManager, connector.CapDisputeRead, connector.CapFees},
	WebhookEvents: paddleWebhookEvents,
	ConfigSchema:  json.RawMessage(configSchema),
	// There is no fixed checkout host: the customer goes to the merchant's own
	// payment link page, which the connector reports per account (CheckoutHosts).
	Currencies: []string{"USD", "EUR", "GBP", "JPY", "AUD", "CAD", "CHF", "HKD", "SGD", "SEK", "ARS", "BRL", "CLP", "CNY", "COP",
		"CZK", "DKK", "HUF", "ILS", "INR", "KRW", "MXN", "NOK", "NZD", "PEN", "PLN", "RUB", "THB", "TRY", "TWD", "UAH", "VND", "ZAR"},
	Methods:          []string{"card", "wallet", "upi", "bank_transfer"},
	MerchantOfRecord: true,
	// Recurring billing is Paddle's: subscriptions from a recurring checkout (subscriptions.go).
	SubscriptionModes: []connector.BillingMode{connector.ProviderManaged},
	RateLimit:         connector.RateLimit{RequestsPerSecond: 3, Burst: 10},
}

func init() { connector.Register("paddle", New, info) }

type config struct {
	APIKey        string `json:"api_key"`
	CheckoutURL   string `json:"checkout_url"`
	ClientToken   string `json:"client_token"`
	WebhookSecret string `json:"webhook_secret"`
	TaxCategory   string `json:"tax_category"`
	Sandbox       bool   `json:"sandbox"`
}

type paddle struct {
	cfg    config
	deps   connector.Deps
	http   *http.Client
	origin string // https://host[:port] of cfg.CheckoutURL; empty when the pay page opens the checkout
}

// New is the connector.Factory for Paddle.
func New(raw json.RawMessage, deps connector.Deps) (connector.Connector, error) {
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("paddle: invalid config: %w", err)
	}
	if cfg.APIKey == "" || (cfg.CheckoutURL == "" && cfg.ClientToken == "") {
		return nil, errors.New("paddle: api_key and either client_token or checkout_url are required")
	}
	// A key says which system it belongs to; a mismatch would send live
	// credentials to the sandbox host (or the reverse) and fail with a vague 403.
	switch {
	case strings.HasPrefix(cfg.APIKey, "pdl_sdbx_") && !cfg.Sandbox:
		return nil, errors.New("paddle: this is a sandbox API key; turn on the sandbox setting, or use a live key")
	case strings.HasPrefix(cfg.APIKey, "pdl_live_") && cfg.Sandbox:
		return nil, errors.New("paddle: this is a live API key; turn off the sandbox setting, or use a sandbox key")
	case strings.HasPrefix(cfg.ClientToken, "test_") && !cfg.Sandbox:
		return nil, errors.New("paddle: this is a sandbox client-side token; turn on the sandbox setting, or use a live token")
	case strings.HasPrefix(cfg.ClientToken, "live_") && cfg.Sandbox:
		return nil, errors.New("paddle: this is a live client-side token; turn off the sandbox setting, or use a sandbox token")
	case cfg.ClientToken != "" && !validClientToken(cfg.ClientToken):
		return nil, errors.New("paddle: client_token must be a client-side token (test_... or live_...), not an API key")
	}
	origin := ""
	if cfg.ClientToken == "" {
		u, err := url.Parse(cfg.CheckoutURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return nil, errors.New("paddle: checkout_url must be an https URL of your default payment link page")
		}
		origin = "https://" + strings.ToLower(u.Host)
		if _, err := netip.ParseAddr(u.Hostname()); err == nil || !connector.ValidOrigin(origin) {
			return nil, errors.New("paddle: checkout_url must be on a public domain name of yours, not an address or localhost")
		}
	}
	if cfg.TaxCategory == "" {
		cfg.TaxCategory = "standard"
	}
	hc := deps.HTTP
	if hc == nil {
		hc = connector.NewHTTPClient(connector.HTTPOptions{Logger: deps.Logger, Secrets: []string{cfg.APIKey, cfg.WebhookSecret}, RateLimit: info.RateLimit})
	}
	return &paddle{cfg: cfg, deps: deps, http: hc, origin: origin}, nil
}

func (p *paddle) Info() connector.Info {
	i := info
	i.Name = "paddle"
	return i
}

// CheckoutHosts implements connector.CheckoutHoster: the customer is sent to
// the merchant's own payment link page, never to a Paddle host.
func (p *paddle) CheckoutHosts() connector.CheckoutHosts {
	if p.cfg.ClientToken != "" {
		// Paddle.js on the pay page: the script, the checkout frame and the
		// checkout service it talks to, for live and the sandbox.
		// In the sandbox Paddle.js loads its stylesheet and assets from
		// sandbox-cdn.paddle.com.
		cdn := []string{"https://cdn.paddle.com", "https://sandbox-cdn.paddle.com"}
		return connector.CheckoutHosts{
			Script:  cdn,
			Frame:   []string{"https://buy.paddle.com", "https://sandbox-buy.paddle.com"},
			Connect: append([]string{"https://checkout-service.paddle.com", "https://sandbox-checkout-service.paddle.com"}, cdn...),
			Img:     cdn,
			Style:   cdn,
		}
	}
	return connector.CheckoutHosts{Redirect: []string{p.origin}}
}

// validClientToken: Paddle client-side tokens are test_ or live_ and a run of
// letters and digits; an API key (pdl_...) must never reach a browser.
func validClientToken(t string) bool {
	rest, ok := strings.CutPrefix(t, "test_")
	if !ok {
		rest, ok = strings.CutPrefix(t, "live_")
	}
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// paddleJS is the Paddle.js v2 script the pay page loads.
const paddleJS = "https://cdn.paddle.com/paddle/v2/paddle.js"

// checkoutAction is how the customer pays transaction txn. With a client-side
// token the pay page opens Paddle.js for it and sends the customer back to
// Paymux's return URL when the checkout completes; otherwise the customer goes
// to checkoutURL, the payment link page with ?_ptxn=.
func (p *paddle) checkoutAction(txn, checkoutURL, providerRef, email string) (connector.NextAction, error) {
	if p.cfg.ClientToken != "" {
		opts := map[string]any{"token": p.cfg.ClientToken, "transaction_id": txn}
		if p.cfg.Sandbox {
			opts["environment"] = "sandbox"
		}
		if p.deps.URLs != nil {
			back := p.deps.URLs.ReturnURL(providerRef)
			if back != "" {
				sep := "?"
				if strings.Contains(back, "?") {
					sep = "&"
				}
				opts["success_url"] = back + sep + "_ptxn=" + url.QueryEscape(txn)
			}
		}
		if email != "" {
			opts["email"] = email
		}
		return connector.NextAction{Kind: connector.ActionSDK, ScriptURL: paddleJS, Options: opts}, nil
	}
	if checkoutURL == "" {
		return connector.NextAction{}, errors.New("paddle: transaction response lacks checkout.url (is a default payment link set in Paddle?)")
	}
	return connector.NextAction{Kind: connector.ActionRedirect, URL: checkoutURL}, nil
}

// checkoutField is the transaction's checkout object: the payment link page
// when the customer is sent there; none when Paddle.js opens on the pay page
// (Paddle then uses the account's default payment link for its own links).
func (p *paddle) checkoutField(in map[string]any) {
	if p.cfg.ClientToken == "" {
		in["checkout"] = map[string]string{"url": p.cfg.CheckoutURL}
	}
}

var _ connector.CheckoutHoster = (*paddle)(nil)

func (p *paddle) base() string {
	if p.cfg.Sandbox {
		return sandboxAPIBase
	}
	return apiBase
}

func (p *paddle) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	u := p.base() + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Paddle-Version", apiVersion)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%w: %v", connector.ErrTemporary, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%w: reading response: %v", connector.ErrTemporary, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			connector.ReportDecodeError(resp, err)
			return fmt.Errorf("paddle: decoding %s %s: %w", method, path, err)
		}
		return nil
	}
	return classify(resp, raw)
}

// classify maps an error response to a typed SDK error, keeping the *apiError in
// the chain. Paddle's envelope is {"error":{"type","code","detail","errors":[{"field","message"}]}}.
func classify(resp *http.Response, raw []byte) error {
	var env struct {
		Error struct {
			Type   string `json:"type"`
			Code   string `json:"code"`
			Detail string `json:"detail"`
			Errors []struct {
				Field   string `json:"field"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	msg := env.Error.Detail
	for _, fe := range env.Error.Errors {
		msg += "; " + fe.Field + ": " + fe.Message
	}
	ae := &apiError{Status: resp.StatusCode, Code: env.Error.Code, Message: msg}
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		// 401 is a key Paddle does not know; 403 is a key that lacks a permission
		// (or belongs to the other system). Either way the operator fixes the key.
		return fmt.Errorf("%w: %w", connector.ErrInvalidCredentials, ae)
	case resp.StatusCode == 404:
		return fmt.Errorf("%w: %w", connector.ErrNotFound, ae)
	case resp.StatusCode == 429:
		after := 10 * time.Second
		if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s >= 0 {
			after = time.Duration(s) * time.Second
		}
		return fmt.Errorf("%w: %w", connector.ErrRateLimited{RetryAfter: after}, ae)
	case resp.StatusCode >= 500:
		return fmt.Errorf("%w: %w", connector.ErrTemporary, ae)
	case resp.StatusCode >= 400:
		return fmt.Errorf("%w: %w", connector.ErrRejected, ae)
	}
	return ae
}

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("paddle: HTTP %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("paddle: HTTP %d: %s", e.Status, e.Message)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// minor reads a Paddle amount: an integer string in the lowest denomination of
// the currency ("1000" is 10.00 USD, "500" is 500 JPY), the same unit Paymux
// uses. An empty or null amount is 0; a sign, a fraction or an overflow is an
// error rather than a guess.
func minor(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("paddle: amount %q is not a whole number of minor units", s)
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("paddle: amount %q: %w", s, err)
	}
	return v, nil
}

// amountString renders minor units the way Paddle takes them, after checking
// the currency is one Paddle sells in and one the money package knows.
func amountString(amount int64, currency string) (string, error) {
	if amount <= 0 {
		return "", errors.New("paddle: the amount must be positive")
	}
	if _, err := money.Exponent(currency); err != nil {
		return "", fmt.Errorf("paddle: %w", err)
	}
	if !supported[currency] {
		return "", fmt.Errorf("paddle: currency %s is not supported by Paddle", currency)
	}
	return strconv.FormatInt(amount, 10), nil
}

var supported = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range info.Currencies {
		m[c] = true
	}
	return m
}()

func parseTime(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// title bounds a merchant description to what Paddle shows (150 characters)
// without splitting a multibyte character.
func title(description, fallback string) string {
	t := []rune(firstNonEmpty(strings.TrimSpace(description), fallback))
	if len(t) > 150 {
		t = t[:150]
	}
	return string(t)
}

// oneOnly is the quantity range of every price Paymux sends. Without one Paddle
// allows 1 to 100 and lets the buyer change the quantity in the checkout, so
// they could pay a multiple of the amount asked for.
func oneOnly() map[string]int { return map[string]int{"minimum": 1, "maximum": 1} }

// CreateCheckout creates an automatically-collected transaction for one
// non-catalog item and sends the customer to its checkout.url.
func (p *paddle) CreateCheckout(ctx context.Context, req connector.CheckoutRequest) (connector.CheckoutResult, error) {
	if req.ProviderRef == "" {
		return connector.CheckoutResult{}, errors.New("paddle: provider_ref is required")
	}
	amount, err := amountString(req.Amount, req.Currency)
	if err != nil {
		return connector.CheckoutResult{}, err
	}
	name := title(req.Description, "Payment")
	in := map[string]any{
		"items": []any{map[string]any{
			"quantity": 1,
			"price": map[string]any{
				"description": "Paymux payment " + req.ProviderRef,
				"name":        name,
				"unit_price":  map[string]string{"amount": amount, "currency_code": req.Currency},
				// The customer pays exactly the amount Paymux asked for; Paddle
				// takes the tax out of it.
				"tax_mode": "internal",
				"quantity": oneOnly(),
				"product":  map[string]any{"name": name, "tax_category": p.cfg.TaxCategory},
			},
		}},
		"currency_code":   req.Currency,
		"collection_mode": "automatic",
		"custom_data":     map[string]string{"ref": req.ProviderRef, "pay": req.PaymentID, "att": req.AttemptID, "app": req.AppID},
	}
	p.checkoutField(in)
	var out struct {
		Data struct {
			ID       string `json:"id"`
			Checkout *struct {
				URL string `json:"url"`
			} `json:"checkout"`
		} `json:"data"`
	}
	if err := p.do(ctx, "POST", "/transactions", nil, in, &out); err != nil {
		return connector.CheckoutResult{}, err
	}
	if out.Data.ID == "" {
		return connector.CheckoutResult{}, errors.New("paddle: transaction response lacks an id")
	}
	link := ""
	if out.Data.Checkout != nil {
		link = out.Data.Checkout.URL
	}
	action, err := p.checkoutAction(out.Data.ID, link, req.ProviderRef, req.Customer.Email)
	if err != nil {
		return connector.CheckoutResult{}, err
	}
	return connector.CheckoutResult{ProviderOrderID: out.Data.ID, NextAction: action}, nil
}

// HandleReturn: nothing on the customer's return is signed, so it only echoes
// the transaction id when the return carries one (_ptxn); the caller fetches the
// truth and must not trust the redirect.
func (p *paddle) HandleReturn(_ context.Context, req connector.ReturnRequest) (connector.ReturnResult, error) {
	id := firstNonEmpty(req.Param("_ptxn"), req.Param("transaction_id"))
	if !strings.HasPrefix(id, "txn_") {
		id = ""
	}
	return connector.ReturnResult{ProviderRef: req.ProviderRef, ProviderOrderID: id, ProviderPaymentID: id}, nil
}

// VerifyWebhook checks Paddle-Signature: "ts=<unix>;h1=<hex HMAC-SHA256 of
// "<ts>:<raw body>" keyed with the notification destination's secret key>". More
// than one h1 may be present while Paddle rotates a secret. The timestamp must
// be within five minutes of the delivery.
func (p *paddle) VerifyWebhook(_ context.Context, req connector.WebhookRequest) error {
	if p.cfg.WebhookSecret == "" {
		return connector.ErrInvalidSignature
	}
	hdr := req.Header("Paddle-Signature")
	if hdr == "" {
		return connector.ErrInvalidSignature
	}
	var ts string
	var sigs []string
	for _, part := range strings.Split(hdr, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "ts":
			ts = v
		case "h1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return connector.ErrInvalidSignature
	}
	now := p.deps.Now()
	if req.ReceivedAt > 0 {
		now = time.UnixMilli(req.ReceivedAt)
	}
	if d := now.Sub(time.Unix(sec, 0)); d > webhookTolerance || d < -webhookTolerance {
		return connector.ErrInvalidSignature
	}
	m := hmac.New(sha256.New, []byte(p.cfg.WebhookSecret))
	m.Write([]byte(ts + ":"))
	m.Write(req.Body)
	want := m.Sum(nil)
	for _, s := range sigs {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(want, got) {
			return nil
		}
	}
	return connector.ErrInvalidSignature
}

// transaction is the part of Paddle's transaction entity this connector reads.
type transaction struct {
	ID             string         `json:"id"`
	Status         string         `json:"status"`
	CurrencyCode   string         `json:"currency_code"`
	CustomData     map[string]any `json:"custom_data"`
	SubscriptionID string         `json:"subscription_id"`
	CreatedAt      string         `json:"created_at"`
	BilledAt       string         `json:"billed_at"`
	Details        struct {
		Totals struct {
			Total      string `json:"total"`
			GrandTotal string `json:"grand_total"`
			Tax        string `json:"tax"`
			Fee        string `json:"fee"`
		} `json:"totals"`
		LineItems []struct {
			ID     string `json:"id"`
			Totals struct {
				Total string `json:"total"`
			} `json:"totals"`
		} `json:"line_items"`
	} `json:"details"`
	Payments    []payment    `json:"payments"`
	Adjustments []adjustment `json:"adjustments"`
}

type payment struct {
	ID            string  `json:"payment_attempt_id"`
	Amount        string  `json:"amount"`
	Status        string  `json:"status"`
	ErrorCode     *string `json:"error_code"`
	CreatedAt     string  `json:"created_at"`
	CapturedAt    string  `json:"captured_at"`
	MethodDetails struct {
		Type string `json:"type"`
		Card *struct {
			Type  string `json:"type"`
			Last4 string `json:"last4"`
		} `json:"card"`
	} `json:"method_details"`
}

type adjustment struct {
	ID            string `json:"id"`
	Action        string `json:"action"`
	Type          string `json:"type"`
	TransactionID string `json:"transaction_id"`
	Reason        string `json:"reason"`
	Status        string `json:"status"`
	CurrencyCode  string `json:"currency_code"`
	CreatedAt     string `json:"created_at"`
	Totals        struct {
		Total string `json:"total"`
	} `json:"totals"`
}

func (t transaction) ref() string {
	s, _ := t.CustomData["ref"].(string)
	return s
}

// latestAttempt is the payment attempt made last, or nil when none was made.
func (t transaction) latestAttempt() *payment {
	var best *payment
	var bestAt int64
	for i := range t.Payments {
		if at := parseTime(t.Payments[i].CreatedAt); best == nil || at > bestAt {
			best, bestAt = &t.Payments[i], at
		}
	}
	return best
}

// capturedAt is when the transaction was paid (unix ms), or 0 when Paddle does
// not say.
func (t transaction) capturedAt() int64 {
	for _, p := range t.Payments {
		if p.Status != "captured" {
			continue
		}
		if at := parseTime(firstNonEmpty(p.CapturedAt, p.CreatedAt)); at > 0 {
			return at
		}
	}
	return parseTime(t.BilledAt)
}

// mapStatus maps a transaction (with its latest payment attempt) to the SDK
// status. Paddle keeps a transaction draft or ready while the customer retries
// after a failed attempt, so such an attempt is requires_action with an error,
// not a failed payment; a transaction is failed only once it is past due.
func mapStatus(status string, latest *payment) connector.PaymentStatus {
	switch strings.ToLower(status) {
	case "completed", "paid":
		return connector.PaymentSucceeded
	case "canceled":
		return connector.PaymentCanceled
	case "past_due":
		return connector.PaymentFailed
	case "billed":
		return connector.PaymentProcessing
	}
	// draft, ready and anything new: look at the latest attempt.
	if latest != nil {
		switch latest.Status {
		case "captured":
			return connector.PaymentSucceeded
		case "authorized", "authorized_flagged", "pending_no_action_required", "created":
			return connector.PaymentProcessing
		}
	}
	return connector.PaymentRequiresAction
}

func methodOf(t string) string {
	switch t {
	case "card", "south_korea_local_card":
		return "card"
	case "apple_pay", "google_pay", "paypal", "alipay", "wechat_pay", "kakao_pay", "naver_pay", "payco", "samsung_pay", "korea_local":
		return "wallet"
	case "upi":
		return "upi"
	case "ideal", "bancontact", "blik", "mb_way", "pix", "wire_transfer", "offline":
		return "bank_transfer"
	}
	return ""
}

func (t transaction) snapshot() (connector.PaymentSnapshot, error) {
	cur := strings.ToUpper(t.CurrencyCode)
	total := firstNonEmpty(t.Details.Totals.GrandTotal, t.Details.Totals.Total)
	amt, err := minor(total)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	tax, err := minor(t.Details.Totals.Tax)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	fee, err := minor(t.Details.Totals.Fee)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	var refunded int64
	for _, a := range t.Adjustments {
		if a.Action == "refund" && a.Status == "approved" {
			v, err := minor(a.Totals.Total)
			if err != nil {
				return connector.PaymentSnapshot{}, err
			}
			refunded += v
		}
	}
	latest := t.latestAttempt()
	snap := connector.PaymentSnapshot{
		ProviderRef: t.ref(), ProviderOrderID: t.ID, ProviderPaymentID: t.ID, SubscriptionID: t.SubscriptionID,
		Status: mapStatus(t.Status, latest), RawStatus: t.Status,
		Amount: amt, Currency: cur, Tax: tax, Fee: fee, AmountRefunded: refunded, CreatedAt: parseTime(t.CreatedAt),
	}
	if latest != nil {
		snap.TryID = latest.ID
		snap.Method = methodOf(latest.MethodDetails.Type)
		if c := latest.MethodDetails.Card; c != nil && snap.Method == "card" {
			snap.MethodDetails.Card = &connector.CardDetails{Network: c.Type, Last4: c.Last4}
		}
		if latest.ErrorCode != nil && *latest.ErrorCode != "" && snap.Status != connector.PaymentSucceeded {
			snap.ErrorCode, snap.ErrorMessage = *latest.ErrorCode, *latest.ErrorCode
		}
		if at := parseTime(latest.CreatedAt); at > 0 && latest.Status != "" {
			snap.CreatedAt = at
		}
	}
	return snap, nil
}

func (a adjustment) snapshot() (connector.RefundSnapshot, error) {
	amt, err := minor(a.Totals.Total)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	return connector.RefundSnapshot{
		ProviderRef: refOfReason(a.Reason), ProviderRefundID: a.ID, ProviderPaymentID: a.TransactionID,
		Status: mapRefundStatus(a.Status), RawStatus: a.Status,
		Amount: amt, Currency: strings.ToUpper(a.CurrencyCode), CreatedAt: parseTime(a.CreatedAt),
	}, nil
}

// mapRefundStatus: a refund is pending until Paddle approves it (live refunds
// are mostly reviewed by hand; the sandbox approves every ten minutes).
func mapRefundStatus(s string) connector.RefundStatus {
	switch strings.ToLower(s) {
	case "approved":
		return connector.RefundSucceeded
	case "rejected", "reversed":
		return connector.RefundFailed
	}
	return connector.RefundPending // pending_approval, unknown
}

func refOfReason(reason string) string {
	rest, ok := strings.CutPrefix(reason, refundReasonPrefix)
	if !ok {
		return ""
	}
	ref, _, _ := strings.Cut(rest, " ")
	return ref
}

// ParseWebhook maps transaction.*, adjustment.* and subscription.* events;
// others are ignored, as are one-time transactions that carry no Paymux
// reference (a checkout opened by something else). A transaction of a
// subscription (the first payment or a renewal) is a subscription notification
// carrying the payment; a chargeback adjustment is a dispute notification.
func (p *paddle) ParseWebhook(_ context.Context, req connector.WebhookRequest) ([]connector.Notification, error) {
	var ev struct {
		EventID    string          `json:"event_id"`
		EventType  string          `json:"event_type"`
		OccurredAt string          `json:"occurred_at"`
		Data       json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(req.Body, &ev); err != nil {
		return nil, fmt.Errorf("paddle: bad webhook body: %w", err)
	}
	if ev.EventID == "" {
		return nil, errors.New("paddle: webhook has no event_id")
	}
	n := connector.Notification{EventID: ev.EventID, EventType: ev.EventType, OccurredAt: parseTime(ev.OccurredAt)}
	switch ev.EventType {
	case "transaction.paid", "transaction.completed", "transaction.payment_failed", "transaction.past_due", "transaction.canceled":
		var t transaction
		if err := json.Unmarshal(ev.Data, &t); err != nil {
			return nil, fmt.Errorf("paddle: %s data: %w", ev.EventType, err)
		}
		if t.ofSubscription() {
			if t.SubscriptionID == "" {
				// The first payment of a subscription checkout before Paddle has
				// made the subscription: transaction.completed names it.
				return nil, nil
			}
			s, err := t.snapshot()
			if err != nil {
				return nil, err
			}
			if s.CreatedAt == 0 {
				s.CreatedAt = n.OccurredAt
			}
			st := "active"
			if s.Status == connector.PaymentFailed || s.Status == connector.PaymentCanceled {
				st = "past_due"
			}
			n.Kind = connector.NotifySubscription
			n.Subscription = &connector.SubscriptionSnapshot{ProviderSubscriptionID: t.SubscriptionID, ProviderRef: t.ref(), Status: st,
				RawStatus: t.Status, Amount: s.Amount, Currency: s.Currency}
			n.Payment = &s
			break
		}
		if t.ref() == "" {
			return nil, nil
		}
		s, err := t.snapshot()
		if err != nil {
			return nil, err
		}
		if s.CreatedAt == 0 {
			s.CreatedAt = n.OccurredAt
		}
		n.Kind, n.Payment = connector.NotifyPayment, &s
	case "adjustment.created", "adjustment.updated":
		var a adjustment
		if err := json.Unmarshal(ev.Data, &a); err != nil {
			return nil, fmt.Errorf("paddle: %s data: %w", ev.EventType, err)
		}
		if isChargeback(a.Action) {
			d, ok, err := disputeOf(a.TransactionID, []adjustment{a}, p.deps.Now())
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, nil
			}
			n.Kind, n.Dispute = connector.NotifyDispute, &d
			break
		}
		if a.Action != "refund" {
			return nil, nil // credits are not refunds of Paymux
		}
		s, err := a.snapshot()
		if err != nil {
			return nil, err
		}
		n.Kind, n.Refund = connector.NotifyRefund, &s
	case "subscription.created", "subscription.activated", "subscription.updated", "subscription.trialing",
		"subscription.past_due", "subscription.paused", "subscription.resumed", "subscription.canceled":
		var sub subscriptionEntity
		if err := json.Unmarshal(ev.Data, &sub); err != nil {
			return nil, fmt.Errorf("paddle: %s data: %w", ev.EventType, err)
		}
		if sub.ID == "" {
			return nil, fmt.Errorf("paddle: %s without a subscription id", ev.EventType)
		}
		snap, err := sub.snapshot()
		if err != nil {
			return nil, err
		}
		n.Kind, n.Subscription = connector.NotifySubscription, &snap
	default:
		return nil, nil
	}
	if err := n.Validate(); err != nil {
		return nil, fmt.Errorf("paddle: %w", err)
	}
	return []connector.Notification{n}, nil
}

func (p *paddle) getTransaction(ctx context.Context, id string) (transaction, error) {
	if !strings.HasPrefix(id, "txn_") {
		return transaction{}, fmt.Errorf("%w: %q is not a Paddle transaction id", connector.ErrNotFound, id)
	}
	var out struct {
		Data transaction `json:"data"`
	}
	q := url.Values{"include": {"adjustments"}}
	if err := p.do(ctx, "GET", "/transactions/"+url.PathEscape(id), q, nil, &out); err != nil {
		return transaction{}, err
	}
	return out.Data, nil
}

// FetchPayment reads the transaction by id, matched strictly: a caller that
// names a provider_ref gets only a transaction that carries that reference.
// Paddle cannot look a transaction up by a reference alone.
func (p *paddle) FetchPayment(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	id := firstNonEmpty(ref.ProviderPaymentID, ref.ProviderOrderID)
	if id == "" {
		return connector.PaymentSnapshot{}, errors.New("paddle: PaymentRef needs a transaction id (txn_...)")
	}
	t, err := p.getTransaction(ctx, id)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	// The id may come from outside (the return URL carries one, unsigned).
	if ref.ProviderRef != "" && t.ref() != ref.ProviderRef {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: transaction %s is not of the reference asked about", connector.ErrNotFound, t.ID)
	}
	s, err := t.snapshot()
	if s.ProviderRef == "" {
		s.ProviderRef = ref.ProviderRef
	}
	return s, err
}

// Refund refunds a completed transaction with an adjustment of action refund:
// type full for the whole amount of a transaction not refunded before, else a
// partial adjustment of its line item. Paddle approves most live refunds by
// hand, so the answer is usually pending. A repeated call finds the adjustment
// it made before (the refund reference is in its reason) and answers with it. A
// transaction that was just paid cannot be refunded until Paddle completes it:
// that is a temporary error for paidWait after the capture, and a refusal then.
func (p *paddle) Refund(ctx context.Context, req connector.RefundRequest) (connector.RefundSnapshot, error) {
	if req.ProviderPaymentID == "" || req.Amount <= 0 {
		return connector.RefundSnapshot{}, errors.New("paddle: refund needs a transaction id and a positive amount")
	}
	amount, err := amountString(req.Amount, req.Currency)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	t, err := p.getTransaction(ctx, req.ProviderPaymentID)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	var held int64 // refunds approved or waiting for approval
	for _, a := range t.Adjustments {
		if a.Action != "refund" {
			continue
		}
		if req.ProviderRef != "" && refOfReason(a.Reason) == req.ProviderRef {
			s, err := a.snapshot()
			if err != nil {
				return connector.RefundSnapshot{}, err
			}
			return s, nil
		}
		if a.Status == "approved" || a.Status == "pending_approval" {
			v, err := minor(a.Totals.Total)
			if err != nil {
				return connector.RefundSnapshot{}, err
			}
			held += v
		}
	}
	if t.Status == "paid" && p.deps.Now().UnixMilli()-t.capturedAt() < paidWait.Milliseconds() {
		return connector.RefundSnapshot{}, fmt.Errorf("%w: paddle: transaction %s is paid but not completed yet; it can be refunded once it is", connector.ErrTemporary, t.ID)
	}
	if t.Status != "completed" {
		return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: fmt.Sprintf("transaction is %s; only a completed transaction can be refunded", t.Status)}
	}
	total, err := minor(firstNonEmpty(t.Details.Totals.GrandTotal, t.Details.Totals.Total))
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	if cur := strings.ToUpper(t.CurrencyCode); cur != "" && req.Currency != "" && cur != strings.ToUpper(req.Currency) {
		return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: fmt.Sprintf("transaction is in %s, not %s", cur, req.Currency)}
	}
	if left := total - held; req.Amount > left {
		return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: fmt.Sprintf("only %d of %d is left to refund", left, total)}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "refund"
	}
	in := map[string]any{"action": "refund", "transaction_id": t.ID, "reason": refundReasonPrefix + req.ProviderRef + " " + reason}
	if held == 0 && req.Amount == total {
		in["type"] = "full"
	} else {
		if len(t.Details.LineItems) != 1 || t.Details.LineItems[0].ID == "" {
			return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: "a partial refund needs a transaction with exactly one line item"}
		}
		in["type"] = "partial"
		in["items"] = []any{map[string]string{"item_id": t.Details.LineItems[0].ID, "type": "partial", "amount": amount}}
	}
	var out struct {
		Data adjustment `json:"data"`
	}
	if err := p.do(ctx, "POST", "/adjustments", nil, in, &out); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && errors.Is(err, connector.ErrRejected) {
			return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: ae.Message}
		}
		return connector.RefundSnapshot{}, err
	}
	s, err := out.Data.snapshot()
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	if s.ProviderRefundID == "" {
		return connector.RefundSnapshot{}, errors.New("paddle: adjustment response lacks an id")
	}
	s.ProviderRef, s.ProviderPaymentID = req.ProviderRef, req.ProviderPaymentID
	if s.Amount == 0 {
		s.Amount, s.Currency = req.Amount, req.Currency
	}
	return s, nil
}

// FetchRefund reads a refund adjustment by id (adj_...), or finds the one a
// Refund call made for a transaction by its reference.
func (p *paddle) FetchRefund(ctx context.Context, ref connector.RefundRef) (connector.RefundSnapshot, error) {
	q := url.Values{"action": {"refund"}, "per_page": {"50"}}
	switch {
	case strings.HasPrefix(ref.ProviderRefundID, "adj_"):
		q.Set("id", ref.ProviderRefundID)
	case ref.ProviderPaymentID != "":
		q.Set("transaction_id", ref.ProviderPaymentID)
	default:
		return connector.RefundSnapshot{}, errors.New("paddle: RefundRef needs a refund id (adj_...) or a transaction id")
	}
	var out struct {
		Data []adjustment `json:"data"`
	}
	if err := p.do(ctx, "GET", "/adjustments", q, nil, &out); err != nil {
		return connector.RefundSnapshot{}, err
	}
	for _, a := range out.Data {
		if a.ID != ref.ProviderRefundID && (ref.ProviderRef == "" || refOfReason(a.Reason) != ref.ProviderRef) {
			continue
		}
		s, err := a.snapshot()
		if s.ProviderRef == "" {
			s.ProviderRef = ref.ProviderRef
		}
		return s, err
	}
	return connector.RefundSnapshot{}, fmt.Errorf("%w: no refund adjustment found", connector.ErrNotFound)
}

var _ connector.Refunder = (*paddle)(nil)

// CancelCheckout cancels a transaction that is still draft or ready, so its
// payment link can no longer be paid. Paddle refuses (a rejected error) for a
// transaction that is already paid or being paid.
func (p *paddle) CancelCheckout(ctx context.Context, ref connector.PaymentRef) error {
	id := firstNonEmpty(ref.ProviderOrderID, ref.ProviderPaymentID)
	if !strings.HasPrefix(id, "txn_") {
		return fmt.Errorf("%w: %q is not a Paddle transaction id", connector.ErrNotFound, id)
	}
	return p.do(ctx, "PATCH", "/transactions/"+url.PathEscape(id), nil, map[string]string{"status": "canceled"}, nil)
}

var _ connector.Canceler = (*paddle)(nil)
