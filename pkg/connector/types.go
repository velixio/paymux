// Package connector is the SDK every payment provider integration implements.
// All request and response types are plain JSON-serializable structs: no
// funcs or interfaces, raw bodies are []byte and headers map[string][]string.
package connector

import (
	"encoding/json"
	"slices"
	"strings"
)

// Capability names an optional interface a connector implements.
type Capability string

// Optional capabilities declared in Info.Capabilities.
const (
	CapRefund              Capability = "refund"
	CapDisputeRead         Capability = "dispute_read"
	CapDisputeRespond      Capability = "dispute_respond"
	CapList                Capability = "list"
	CapSettle              Capability = "settle"
	CapCancel              Capability = "cancel"
	CapSubscriptionManager Capability = "subscription_manager"
	CapMandateManager      Capability = "mandate_manager"
	CapPayout              Capability = "payout"
	CapOAuth               Capability = "oauth"
	CapWebhookConfig       Capability = "webhook_config"
	CapCapture             Capability = "capture"
	CapFees                Capability = "fees"
)

// BillingMode is how recurring renewals are driven.
type BillingMode string

// Billing modes (spec 6.8).
const (
	ProviderManaged   BillingMode = "provider_managed"
	MerchantTriggered BillingMode = "merchant_triggered"
)

// RateLimit is a token bucket description.
type RateLimit struct {
	RequestsPerSecond float64 `json:"requests_per_second"`
	Burst             int     `json:"burst"`
}

// MandateLimit is a per-method cap on a single mandate debit (minor units).
type MandateLimit struct {
	Method    string `json:"method"`
	Currency  string `json:"currency"`
	MaxAmount int64  `json:"max_amount"`
}

// CheckoutHosts are the origins (https://host, or https://*.host) the hosted
// payment page may load from or send the buyer to while this connector's
// checkout runs, for both its test and live endpoints. They feed the
// Content-Security-Policy of /pay, /l and /s. Leave it nil for a connector
// that only redirects: its page then stays on the hub's own origin. The
// script and form URLs of the NextAction itself are allowed on the page's
// policy without being listed here, but NextAction.Allowed still requires the
// host in Script, Form or Redirect: the hub refuses a checkout that sends the
// buyer anywhere else.
type CheckoutHosts struct {
	Script  []string `json:"script,omitempty"`  // script-src: the provider SDK
	Frame   []string `json:"frame,omitempty"`   // frame-src: the checkout frames the SDK opens
	Form    []string `json:"form,omitempty"`    // form-action: where a form_post goes
	Connect []string `json:"connect,omitempty"` // connect-src: the SDK's own API calls
	Img     []string `json:"img,omitempty"`     // img-src: logos and icons the SDK shows
	Style   []string `json:"style,omitempty"`   // style-src: stylesheets the SDK loads
	// Redirect lists where a redirect action may send the buyer (the provider's
	// hosted checkout page). It is not part of the page policy: a redirect
	// leaves the page.
	Redirect []string `json:"redirect,omitempty"`
	// Self is the hub's own origin (http allowed), for a built-in connector whose
	// checkout is a page of the hub (the simulator). It is never read from a
	// remote connector or an account config.
	Self string `json:"-"`
}

// CheckoutHoster is implemented by a connector whose checkout hosts depend on
// its account (a remote connector's config, Zoho's hosted checkout URL). The
// hub then checks next actions against it instead of Info.CheckoutHosts.
type CheckoutHoster interface {
	CheckoutHosts() CheckoutHosts
}

// Info describes a connector.
type Info struct {
	Name         string       `json:"name"`
	Version      string       `json:"version"`
	DisplayName  string       `json:"display_name"`
	Capabilities []Capability `json:"capabilities"`
	// ReportsPaymentRisk says FetchPayment fills PaymentSnapshot.Risk, so Paymux
	// fetches each settled payment once to collect it.
	ReportsPaymentRisk bool `json:"reports_payment_risk,omitempty"`
	// StoreBilled says the connector collects in an app store (App Store, Google
	// Play): the store, not Paymux, starts every purchase. Paymux never starts a
	// checkout with it, so routing leaves its accounts out of payments and
	// subscriptions.
	StoreBilled bool `json:"store_billed,omitempty"`
	// Manual says no provider is behind the connector: an operator records the
	// money (a bank account). Paymux never routes a checkout or subscription to
	// it, and sends it no refunds. Unlike StoreBilled, its payments are invoiced.
	Manual bool `json:"manual,omitempty"`
	// WebhookEvents is the exact provider event set the connector consumes.
	// The dashboard shows it for manual setup, and a WebhookConfigurator should
	// subscribe to the same set.
	WebhookEvents []string        `json:"webhook_events,omitempty"`
	ConfigSchema  json.RawMessage `json:"config_schema"`
	Currencies    []string        `json:"currencies"`
	// CheckoutHosts is what the hosted payment page must allow for this
	// connector's SDK or form post; see CheckoutHosts.
	CheckoutHosts *CheckoutHosts `json:"checkout_hosts,omitempty"`
	// SubscriptionCurrencies are the currencies the connector can bill a
	// subscription in, when that is fewer than Currencies (Razorpay takes many
	// currencies for one-time payments but subscriptions only in INR). Empty means
	// the same as Currencies. Routing never sends a subscription in another
	// currency to the connector, so the customer is not left at a checkout that
	// fails.
	SubscriptionCurrencies []string `json:"subscription_currencies,omitempty"`
	// SubscriptionFixedMethods are the payment methods whose provider-managed
	// subscriptions keep their plan: the provider refuses UpdateSubscriptionAmount
	// for them (Razorpay: cards, seen live, and UPI), so the only way to change the
	// amount is to cancel and start a new subscription. Paymux refuses the change
	// up front, and a dashboard can hide the button (CanChangeSubscriptionAmount).
	SubscriptionFixedMethods []string      `json:"subscription_fixed_methods,omitempty"`
	Methods                  []string      `json:"methods"`
	MerchantOfRecord         bool          `json:"merchant_of_record"`
	SubscriptionModes        []BillingMode `json:"subscription_modes"`
	PreDebitPerAttempt       bool          `json:"pre_debit_per_attempt"`
	// PreDebitMinHours is the least time the provider wants between a pre-debit
	// notice and the debit it announces, when that is longer than the RBI's 24
	// hours (PayU asks for 48 for cards and most UPI AutoPay mandates). 0 means 24.
	PreDebitMinHours int `json:"pre_debit_min_hours,omitempty"`
	// DenyPrivateNetwork asks the host to build this connector's HTTP client
	// with HTTPOptions.DenyPrivate (no loopback, private or link-local targets,
	// no redirects), unless the account config sets "allow_insecure": true.
	// For connectors that call a URL an operator configures.
	DenyPrivateNetwork bool           `json:"deny_private_network,omitempty"`
	MandateLimits      []MandateLimit `json:"mandate_limits"`
	// MandateSetupAmount is what a mandate registration debits when no real
	// charge is due yet (a trial): the provider's minimal or verification
	// amount, in minor units. 0 means the provider default of 100 (Rs 1).
	MandateSetupAmount int64 `json:"mandate_setup_amount,omitempty"`
	// MinChargeMinor is the smallest amount the provider will charge, by
	// upper-case currency, in minor units (its documented minimum). A currency
	// that is missing has a minimum of one minor unit. Paymux never asks for
	// less: a prorated renewal that would fall under it carries the credit
	// forward, and a prorated extra charge under it waits for the next renewal.
	MinChargeMinor map[string]int64 `json:"min_charge_minor,omitempty"`
	// MinRefundMinor is the smallest partial refund the provider accepts, by
	// upper-case currency, in minor units. A missing currency has a minimum of
	// one minor unit. This can differ from MinChargeMinor.
	MinRefundMinor map[string]int64 `json:"min_refund_minor,omitempty"`
	// RefundsVerificationDebit says the provider reverses that verification
	// debit by itself. When false, Paymux refunds it (initiated_by=system,
	// reason=mandate_verification).
	RefundsVerificationDebit bool      `json:"refunds_verification_debit,omitempty"`
	RateLimit                RateLimit `json:"rate_limit"`
	// TestOnly marks a connector that only makes sense in test mode (a
	// simulator): Paymux refuses to link it to a live-mode account.
	TestOnly bool `json:"test_only,omitempty"`
}

// CanChangeSubscriptionAmount reports whether a provider-managed subscription
// paid by method can have its amount changed. An unknown (empty) method may.
func (i Info) CanChangeSubscriptionAmount(method string) bool {
	return method == "" || !slices.Contains(i.SubscriptionFixedMethods, method)
}

// Has reports whether the capability is declared.
func (i Info) Has(c Capability) bool {
	for _, x := range i.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

// Customer is the buyer data a connector may prefill.
type Customer struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
}

// CheckoutRequest asks a connector to start a payment attempt.
type CheckoutRequest struct {
	PaymentID   string            `json:"payment_id"`
	AttemptID   string            `json:"attempt_id"`
	AppID       string            `json:"app_id"`
	ProviderRef string            `json:"provider_ref"`
	Amount      int64             `json:"amount"` // minor units
	Currency    string            `json:"currency"`
	Description string            `json:"description,omitempty"`
	Customer    Customer          `json:"customer"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// Require3DS asks for a 3D Secure challenge before the card is charged:
	// the buyer opened the checkout from a VPN, proxy or Tor IP, or from
	// another country than the billing address. A connector
	// that cannot ask for one ignores it.
	Require3DS bool `json:"require_3ds,omitempty"`
}

// NextActionKind says how the pay page continues.
type NextActionKind string

// NextAction kinds (spec 6.2).
const (
	ActionRedirect NextActionKind = "redirect"
	ActionFormPost NextActionKind = "form_post"
	ActionSDK      NextActionKind = "sdk"
)

// NextAction is what the pay page must do next.
type NextAction struct {
	Kind NextActionKind `json:"kind"`
	// URL is the redirect target (redirect) or form action (form_post).
	URL string `json:"url,omitempty"`
	// Fields are the form_post fields.
	Fields map[string]string `json:"fields,omitempty"`
	// ScriptURL and Options are used by sdk.
	ScriptURL string         `json:"script_url,omitempty"`
	Options   map[string]any `json:"options,omitempty"`
}

// Valid reports whether the action has the fields its kind requires.
func (n NextAction) Valid() bool {
	switch n.Kind {
	case ActionRedirect:
		return n.URL != ""
	case ActionFormPost:
		return n.URL != "" && len(n.Fields) > 0
	case ActionSDK:
		return n.ScriptURL != "" && len(n.Options) > 0
	}
	return false
}

// CheckoutResult is the outcome of CreateCheckout.
type CheckoutResult struct {
	ProviderOrderID string     `json:"provider_order_id,omitempty"`
	NextAction      NextAction `json:"next_action"`
	ExpiresAt       int64      `json:"expires_at,omitempty"` // unix ms
}

// ReturnRequest is the customer's browser coming back from the provider.
type ReturnRequest struct {
	ProviderRef string              `json:"provider_ref"`
	Method      string              `json:"method"`
	Query       map[string][]string `json:"query,omitempty"`
	Form        map[string][]string `json:"form,omitempty"`
	Headers     map[string][]string `json:"headers,omitempty"`
	Body        []byte              `json:"body,omitempty"`
}

// Param returns the first form or query value for key.
func (r ReturnRequest) Param(key string) string {
	if v := r.Form[key]; len(v) > 0 {
		return v[0]
	}
	if v := r.Query[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// ReturnResult carries the provider ids proven by the return signature.
type ReturnResult struct {
	ProviderRef       string `json:"provider_ref"`
	ProviderOrderID   string `json:"provider_order_id,omitempty"`
	ProviderPaymentID string `json:"provider_payment_id,omitempty"`
}

// WebhookRequest is an inbound provider webhook.
type WebhookRequest struct {
	Method     string              `json:"method"`
	Headers    map[string][]string `json:"headers"`
	Query      map[string][]string `json:"query,omitempty"`
	Body       []byte              `json:"body"`
	ReceivedAt int64               `json:"received_at"` // unix ms
}

// Header returns the first value of a header, case-insensitively.
func (w WebhookRequest) Header(name string) string {
	for k, v := range w.Headers {
		if len(v) > 0 && strings.EqualFold(k, name) {
			return v[0]
		}
	}
	return ""
}

// NotificationKind classifies what a webhook is about.
type NotificationKind string

// Notification kinds.
const (
	NotifyPayment      NotificationKind = "payment"
	NotifyRefund       NotificationKind = "refund"
	NotifyDispute      NotificationKind = "dispute"
	NotifyMandate      NotificationKind = "mandate"
	NotifySubscription NotificationKind = "subscription"
	// NotifyPayout is a payout changing state (processed, failed, reversed). Like
	// every notification it is a hint: Paymux fetches the payout with FetchPayout
	// and applies that.
	NotifyPayout NotificationKind = "payout"
)

// Notification is one normalized fact extracted from a webhook.
type Notification struct {
	Kind         NotificationKind      `json:"kind"`
	EventID      string                `json:"event_id"`
	EventType    string                `json:"event_type"` // raw provider event name
	OccurredAt   int64                 `json:"occurred_at,omitempty"`
	Payment      *PaymentSnapshot      `json:"payment,omitempty"`
	Refund       *RefundSnapshot       `json:"refund,omitempty"`
	Dispute      *DisputeSnapshot      `json:"dispute,omitempty"`
	Mandate      *MandateSnapshot      `json:"mandate,omitempty"`
	Subscription *SubscriptionSnapshot `json:"subscription,omitempty"`
	Payout       *PayoutSnapshot       `json:"payout,omitempty"`
}

// OAuthResult is what exchanging a grant code returned.
type OAuthResult struct {
	// RefreshToken is the long-lived token to store. It is a secret.
	RefreshToken string `json:"refresh_token"`
	// Scopes are the scopes the provider granted.
	Scopes []string `json:"scopes,omitempty"`
	// ExpiresIn is the lifetime in seconds of the access token that came with it.
	ExpiresIn int64 `json:"expires_in,omitempty"`
	// ConfigPatch holds the config fields to set on the account (the connector
	// names them: its refresh token field, the data centre it was authorised
	// in, the scopes). They are merged into the stored config and sealed.
	ConfigPatch map[string]any `json:"config_patch,omitempty"`
}

// PaymentRef identifies a payment at the provider. At least one id must be set.
type PaymentRef struct {
	ProviderRef       string `json:"provider_ref,omitempty"`
	ProviderOrderID   string `json:"provider_order_id,omitempty"`
	ProviderPaymentID string `json:"provider_payment_id,omitempty"`
	// Closed says that the payment takes no more money: it is paid, canceled,
	// expired or held for a decision. A connector whose FetchPayment itself takes
	// the money of an approved checkout must then only read.
	Closed bool `json:"closed,omitempty"`
}

// PaymentStatus is the SDK-level payment status.
type PaymentStatus string

// Payment statuses.
const (
	PaymentCreated        PaymentStatus = "created"
	PaymentRequiresAction PaymentStatus = "requires_action"
	PaymentProcessing     PaymentStatus = "processing"
	PaymentAuthorized     PaymentStatus = "authorized"
	PaymentSucceeded      PaymentStatus = "succeeded"
	PaymentFailed         PaymentStatus = "failed"
	PaymentCanceled       PaymentStatus = "canceled"
	PaymentExpired        PaymentStatus = "expired"
)

// Valid reports whether s is a known status.
func (s PaymentStatus) Valid() bool {
	switch s {
	case PaymentCreated, PaymentRequiresAction, PaymentProcessing, PaymentAuthorized,
		PaymentSucceeded, PaymentFailed, PaymentCanceled, PaymentExpired:
		return true
	}
	return false
}

// PaymentSnapshot is the provider's view of a payment.
type PaymentSnapshot struct {
	ProviderRef       string `json:"provider_ref,omitempty"`
	ProviderOrderID   string `json:"provider_order_id,omitempty"`
	ProviderPaymentID string `json:"provider_payment_id,omitempty"`
	// SubscriptionID is the provider subscription a payment belongs to (a
	// provider-managed renewal), empty for one-time payments.
	SubscriptionID string               `json:"subscription_id,omitempty"`
	Status         PaymentStatus        `json:"status"`
	RawStatus      string               `json:"raw_status"`
	Amount         int64                `json:"amount"`
	Currency       string               `json:"currency"`
	Method         string               `json:"method,omitempty"`
	MethodDetails  PaymentMethodDetails `json:"method_details,omitempty"`
	Risk           PaymentRisk          `json:"risk,omitempty"`
	// Fee is the provider's fee on the payment, as far as it says at the
	// time; zero when it does not. A settlement report later gives the exact
	// fee. Tax means different things to different providers (the tax on the
	// fee, or the buyer's sales tax), so Paymux does not read it as a fee.
	Fee int64 `json:"fee,omitempty"`
	Tax int64 `json:"tax,omitempty"`
	// FeeCurrency is the currency of Fee when the provider charges it in
	// another one than the payment's; empty when it is the same.
	FeeCurrency string `json:"fee_currency,omitempty"`
	// Net is what the account keeps of the payment after the provider's
	// fees, when the provider says; zero when it does not.
	Net int64 `json:"net,omitempty"`
	// USDAmount is what the provider says Amount was worth in USD (cents) when
	// it was charged; zero when it does not say. It is shown, never booked.
	USDAmount      int64  `json:"usd_amount,omitempty"`
	AmountRefunded int64  `json:"amount_refunded,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
	ErrorMessage   string `json:"error_message,omitempty"`
	CreatedAt      int64  `json:"created_at,omitempty"` // unix ms
	// TryID identifies one go at paying when a provider retries within one
	// provider payment id. Empty means ProviderPaymentID identifies the try.
	TryID string `json:"try_id,omitempty"`
	// ThreeDS is the outcome of 3D Secure, one of the ThreeDS values. Empty
	// means the provider reported nothing, which is not a failure.
	ThreeDS string `json:"three_d_secure_status,omitempty"`
	// CaptureBy is when the provider captures or drops a held authorization on
	// its own unless Paymux captures or voids it first (unix ms); 0 when the
	// payment is not held or the provider names no time. See Capturer.
	CaptureBy int64 `json:"capture_by,omitempty"`
}

// Outcomes of 3D Secure on a try. NotVerified means the provider says it was
// not verified without saying it failed.
const (
	ThreeDSPassed      = "passed"
	ThreeDSFailed      = "failed"
	ThreeDSNotVerified = "not_verified"
)

// PaymentMethodDetails is the non-sensitive payment instrument information a
// provider exposes. It deliberately excludes full account numbers, card
// expiry, CVV, authentication data, fingerprints and reusable tokens.
type PaymentMethodDetails struct {
	Card   *CardDetails `json:"card,omitempty"`
	Bank   string       `json:"bank,omitempty"`
	Wallet string       `json:"wallet,omitempty"`
	UPI    *UPIDetails  `json:"upi,omitempty"`
}

// Empty reports whether the provider supplied any safe instrument details.
func (d PaymentMethodDetails) Empty() bool {
	return d.Card == nil && d.Bank == "" && d.Wallet == "" && d.UPI == nil
}

// Results of a PaymentRisk check. A provider's other results are kept as text.
const (
	CheckMatch   = "match"
	CheckNoMatch = "no_match"
)

// PaymentRisk is the provider's fraud review of one payment, for display to
// the merchant. A check holds the outcome only, never the value checked: no
// CVV, and no card or authentication data.
type PaymentRisk struct {
	Score     *int   `json:"score,omitempty"` // 0 (safest) to 100, nil until scored
	IPAddress string `json:"ip_address,omitempty"`
	// City, Region, Country (ISO 3166-1 alpha-2) and PostalCode are the
	// card's billing address as the buyer entered it at the provider's
	// checkout, not the IP's location.
	City              string `json:"city,omitempty"`
	Region            string `json:"region,omitempty"`
	Country           string `json:"country,omitempty"`
	PostalCode        string `json:"postal_code,omitempty"`
	AddressCheck      string `json:"address_check,omitempty"`
	PostalCheck       string `json:"postal_check,omitempty"`
	CVVCheck          string `json:"cvv_check,omitempty"`
	ThreeDSecure      *bool  `json:"three_d_secure,omitempty"`
	AuthorizationCode string `json:"authorization_code,omitempty"`
}

// Empty reports whether r holds nothing worth showing. An unverified 3-D Secure
// flag alone does not count: providers send it for every payment.
func (r PaymentRisk) Empty() bool {
	return r.Score == nil && r.IPAddress == "" && r.City == "" && r.Region == "" && r.Country == "" && r.PostalCode == "" &&
		r.AddressCheck == "" && r.PostalCheck == "" && r.CVVCheck == "" && r.AuthorizationCode == "" &&
		(r.ThreeDSecure == nil || !*r.ThreeDSecure)
}

// Merge returns r updated with the fields next carries, so a later partial
// report never erases what an earlier one said.
func (r PaymentRisk) Merge(next PaymentRisk) PaymentRisk {
	if next.Score != nil {
		r.Score = next.Score
	}
	if next.ThreeDSecure != nil {
		r.ThreeDSecure = next.ThreeDSecure
	}
	for _, f := range []struct {
		to   *string
		from string
	}{
		{&r.IPAddress, next.IPAddress}, {&r.City, next.City}, {&r.Region, next.Region}, {&r.Country, next.Country}, {&r.PostalCode, next.PostalCode},
		{&r.AddressCheck, next.AddressCheck}, {&r.PostalCheck, next.PostalCheck}, {&r.CVVCheck, next.CVVCheck},
		{&r.AuthorizationCode, next.AuthorizationCode},
	} {
		if f.from != "" {
			*f.to = f.from
		}
	}
	return r
}

// CardDetails contains only display-safe card attributes.
type CardDetails struct {
	Last4         string `json:"last4,omitempty"`
	Network       string `json:"network,omitempty"`
	Funding       string `json:"funding,omitempty"`
	Issuer        string `json:"issuer,omitempty"`
	Country       string `json:"country,omitempty"`
	International *bool  `json:"international,omitempty"`
	EMI           *bool  `json:"emi,omitempty"`
	SubType       string `json:"sub_type,omitempty"`
	// Name is the name on the card, only where the provider reports exactly
	// that. It is personal data and must stay out of logs.
	Name string `json:"name,omitempty"`
}

// UPIDetails avoids retaining a payer's VPA while preserving useful routing
// information.
type UPIDetails struct {
	PayerAccountType string `json:"payer_account_type,omitempty"`
}

// RefundStatus is the SDK-level refund status.
type RefundStatus string

// Refund statuses.
const (
	RefundPending   RefundStatus = "pending"
	RefundSucceeded RefundStatus = "succeeded"
	RefundFailed    RefundStatus = "failed"
)

// Valid reports whether s is a known status.
func (s RefundStatus) Valid() bool {
	return s == RefundPending || s == RefundSucceeded || s == RefundFailed
}

// RefundRequest asks the provider to refund a payment.
type RefundRequest struct {
	ProviderRef       string `json:"provider_ref"` // refund idempotency token
	ProviderPaymentID string `json:"provider_payment_id"`
	Amount            int64  `json:"amount"`
	Currency          string `json:"currency"`
	Reason            string `json:"reason,omitempty"`
}

// RefundRef identifies a refund at the provider.
type RefundRef struct {
	ProviderRef       string `json:"provider_ref,omitempty"`
	ProviderRefundID  string `json:"provider_refund_id,omitempty"`
	ProviderPaymentID string `json:"provider_payment_id,omitempty"`
}

// RefundSnapshot is the provider's view of a refund.
type RefundSnapshot struct {
	ProviderRef       string       `json:"provider_ref,omitempty"`
	ProviderRefundID  string       `json:"provider_refund_id"`
	ProviderPaymentID string       `json:"provider_payment_id"`
	Status            RefundStatus `json:"status"`
	RawStatus         string       `json:"raw_status"`
	Amount            int64        `json:"amount"`
	Currency          string       `json:"currency"`
	CreatedAt         int64        `json:"created_at,omitempty"`
}

// DisputeStatus is the SDK-level dispute status.
type DisputeStatus string

// Dispute statuses.
const (
	DisputeNeedsResponse DisputeStatus = "needs_response"
	DisputeUnderReview   DisputeStatus = "under_review"
	DisputeWon           DisputeStatus = "won"
	DisputeLost          DisputeStatus = "lost"
	DisputeAccepted      DisputeStatus = "accepted"
	DisputeClosed        DisputeStatus = "closed"
)

// Valid reports whether s is a known status.
func (s DisputeStatus) Valid() bool {
	switch s {
	case DisputeNeedsResponse, DisputeUnderReview, DisputeWon, DisputeLost, DisputeAccepted, DisputeClosed:
		return true
	}
	return false
}

// DisputeRef identifies a dispute at the provider.
type DisputeRef struct {
	ProviderDisputeID string `json:"provider_dispute_id"`
}

// DisputeSnapshot is the provider's view of a dispute.
type DisputeSnapshot struct {
	ProviderDisputeID string        `json:"provider_dispute_id"`
	ProviderPaymentID string        `json:"provider_payment_id"`
	Status            DisputeStatus `json:"status"`
	RawStatus         string        `json:"raw_status"`
	Phase             string        `json:"phase,omitempty"`
	Reason            string        `json:"reason,omitempty"`
	Amount            int64         `json:"amount"`
	Currency          string        `json:"currency"`
	DueBy             int64         `json:"due_by,omitempty"` // unix ms
	CreatedAt         int64         `json:"created_at,omitempty"`
}

// Evidence is dispute evidence to submit.
type Evidence struct {
	Text  string            `json:"text,omitempty"`
	Files map[string][]byte `json:"files,omitempty"` // type -> content
}

// SettlementSnapshot is one provider settlement.
type SettlementSnapshot struct {
	ProviderSettlementID string `json:"provider_settlement_id"`
	Amount               int64  `json:"amount"`
	Fees                 int64  `json:"fees"`
	Tax                  int64  `json:"tax"`
	Currency             string `json:"currency"`
	Status               string `json:"status"`
	UTR                  string `json:"utr,omitempty"`
	SettledAt            int64  `json:"settled_at,omitempty"`
	// Items are the lines of the settlement: per-payment fees and the GST on
	// them, which Paymux attaches to its attempts.
	Items []SettlementItem `json:"items,omitempty"`
}

// SettlementItem is one line of a settlement.
type SettlementItem struct {
	Kind              string `json:"kind"` // payment | refund | adjustment
	ProviderPaymentID string `json:"provider_payment_id,omitempty"`
	ProviderRefundID  string `json:"provider_refund_id,omitempty"`
	Amount            int64  `json:"amount"` // gross, minor units; negative for refunds
	Fee               int64  `json:"fee"`
	Tax               int64  `json:"tax"` // GST charged on the fee
}

// SubscriptionRequest creates a provider-managed subscription checkout.
type SubscriptionRequest struct {
	SubscriptionID string            `json:"subscription_id"`
	ProviderRef    string            `json:"provider_ref"`
	Amount         int64             `json:"amount"`
	Currency       string            `json:"currency"`
	Interval       string            `json:"interval"` // day|week|month|year
	IntervalCount  int               `json:"interval_count"`
	TotalCount     int               `json:"total_count,omitempty"`
	StartAt        int64             `json:"start_at,omitempty"`
	Description    string            `json:"description,omitempty"`
	Customer       Customer          `json:"customer"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// SubscriptionRef identifies a subscription at the provider.
type SubscriptionRef struct {
	ProviderSubscriptionID string `json:"provider_subscription_id"`
}

// SubscriptionSnapshot is the provider's view of a subscription.
type SubscriptionSnapshot struct {
	ProviderSubscriptionID string `json:"provider_subscription_id"`
	// ProviderRef is the subscription's provider_ref, when the provider hands
	// it back (for example from checkout metadata). It lets a notification
	// about a subscription the provider created after the checkout (Whop
	// memberships) be linked to its Paymux subscription.
	ProviderRef        string `json:"provider_ref,omitempty"`
	Status             string `json:"status"`
	RawStatus          string `json:"raw_status"`
	Amount             int64  `json:"amount"`
	Currency           string `json:"currency"`
	CurrentPeriodStart int64  `json:"current_period_start,omitempty"`
	CurrentPeriodEnd   int64  `json:"current_period_end,omitempty"`
	// CancelAtPeriodEnd is whether the subscription will stop at the end of
	// the period (auto-renew switched off). Nil means unknown: left unchanged.
	CancelAtPeriodEnd *bool `json:"cancel_at_period_end,omitempty"`
	// Details are provider facts shown to apps; the keys are the connector's.
	// When non-nil they replace what was stored.
	Details map[string]string `json:"details,omitempty"`
}

// MandateRequest creates a merchant-triggered mandate checkout.
type MandateRequest struct {
	MandateID   string `json:"mandate_id"`
	ProviderRef string `json:"provider_ref"`
	// Amount is what the registration transaction debits (with the customer's
	// authentication): the first period's amount, or Info.MandateSetupAmount for
	// a trial. Every later debit is merchant-triggered with a prior notice.
	Amount     int64    `json:"amount"`
	MaxAmount  int64    `json:"max_amount"`
	Currency   string   `json:"currency"`
	Method     string   `json:"method,omitempty"`
	ValidUntil int64    `json:"valid_until,omitempty"`
	Customer   Customer `json:"customer"`
}

// MandateRef identifies a mandate at the provider.
type MandateRef struct {
	ProviderMandateID string `json:"provider_mandate_id"`
}

// MandateSnapshot is the provider's view of a mandate.
type MandateSnapshot struct {
	ProviderMandateID string `json:"provider_mandate_id"`
	Status            string `json:"status"` // pending|active|revoked|expired|failed
	RawStatus         string `json:"raw_status"`
	MaxAmount         int64  `json:"max_amount"`
	Currency          string `json:"currency"`
	Method            string `json:"method,omitempty"`
	ValidUntil        int64  `json:"valid_until,omitempty"`
	// SetupPayment is the registration transaction, when the provider reports
	// it with the mandate: its success is the first period's payment.
	SetupPayment *PaymentSnapshot `json:"setup_payment,omitempty"`
}

// PreDebitRequest announces an upcoming mandate debit.
type PreDebitRequest struct {
	Mandate     MandateRef `json:"mandate"`
	ProviderRef string     `json:"provider_ref"`
	Amount      int64      `json:"amount"`
	Currency    string     `json:"currency"`
	DebitDate   int64      `json:"debit_date"` // unix ms
}

// ChargeRequest debits a mandate. ProviderRef is the idempotency token.
type ChargeRequest struct {
	Mandate     MandateRef `json:"mandate"`
	ProviderRef string     `json:"provider_ref"`
	Amount      int64      `json:"amount"`
	Currency    string     `json:"currency"`
}

// TimeRange is a half-open [From, To) range in unix ms.
type TimeRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// Cursor is an opaque pagination token; empty means start.
type Cursor string

// Page is one page of results.
type Page[T any] struct {
	Items []T    `json:"items"`
	Next  Cursor `json:"next,omitempty"`
}

// PayoutStatus is the SDK's view of a payout (money sent out to a beneficiary).
type PayoutStatus string

// Payout statuses. Unknown provider statuses map to PayoutProcessing: a payout
// is never reported failed (and so never retried) unless the provider says so.
const (
	PayoutPending    PayoutStatus = "pending"    // accepted, not yet sent to the rail
	PayoutProcessing PayoutStatus = "processing" // on its way
	PayoutSucceeded  PayoutStatus = "succeeded"  // the beneficiary has the money
	PayoutFailed     PayoutStatus = "failed"     // it will not arrive; the money stays with the merchant
	PayoutReversed   PayoutStatus = "reversed"   // it arrived and then came back
)

// Beneficiary is who a payout is sent to. Which fields are needed depends on
// the rail: AccountNumber and IFSC for a bank transfer, UPI for a UPI payout.
// These are personal data: they are stored encrypted and never logged.
type Beneficiary struct {
	Name          string `json:"name"`
	AccountNumber string `json:"account_number,omitempty"`
	IFSC          string `json:"ifsc,omitempty"`
	UPI           string `json:"upi,omitempty"`
	Email         string `json:"email,omitempty"`
	Phone         string `json:"phone,omitempty"`
}

// PayoutRequest asks a connector to send money out.
type PayoutRequest struct {
	// ProviderRef is the payout's unique reference. It is the idempotency
	// token: a connector must send it to the provider, so that repeating the
	// request (after a timeout, say) never pays twice.
	ProviderRef string      `json:"provider_ref"`
	Amount      int64       `json:"amount"`
	Currency    string      `json:"currency"`
	Beneficiary Beneficiary `json:"beneficiary"`
	Narration   string      `json:"narration,omitempty"`
}

// PayoutRef identifies a payout at the provider; either id is enough.
type PayoutRef struct {
	ProviderRef      string `json:"provider_ref,omitempty"`
	ProviderPayoutID string `json:"provider_payout_id,omitempty"`
}

// PayoutSnapshot is the provider's view of a payout.
type PayoutSnapshot struct {
	ProviderRef      string       `json:"provider_ref,omitempty"`
	ProviderPayoutID string       `json:"provider_payout_id"`
	Status           PayoutStatus `json:"status"`
	RawStatus        string       `json:"raw_status"`
	Amount           int64        `json:"amount"`
	Currency         string       `json:"currency"`
	// UTR is the bank's reference of a completed transfer.
	UTR          string `json:"utr,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	CreatedAt    int64  `json:"created_at,omitempty"`
}

// FeeKind says what a provider fee was charged for.
type FeeKind string

// Fee kinds.
const (
	FeePayment FeeKind = "payment" // processing the payment
	FeeRefund  FeeKind = "refund"  // refunding it
	FeeDispute FeeKind = "dispute" // a chargeback, dispute alert or representment
	FeeOther   FeeKind = "other"
)

// FeeLine is one fee the provider charged the account for a payment, as its
// own books show it.
type FeeLine struct {
	Kind FeeKind `json:"kind"`
	// Code is the provider's name for the fee; Label a readable one.
	Code  string `json:"code"`
	Label string `json:"label,omitempty"`
	// Amount is in minor units of Currency: positive when charged, negative
	// when the provider gave it back.
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	// SourceID is the provider's id of what it was charged on: the payment,
	// a refund or a dispute.
	SourceID string `json:"source_id,omitempty"`
	At       int64  `json:"at,omitempty"` // unix ms
}
