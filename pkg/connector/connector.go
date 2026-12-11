package connector

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Connector is the required interface.
type Connector interface {
	Info() Info
	CreateCheckout(ctx context.Context, req CheckoutRequest) (CheckoutResult, error)
	HandleReturn(ctx context.Context, req ReturnRequest) (ReturnResult, error)
	VerifyWebhook(ctx context.Context, req WebhookRequest) error
	ParseWebhook(ctx context.Context, req WebhookRequest) ([]Notification, error)
	FetchPayment(ctx context.Context, ref PaymentRef) (PaymentSnapshot, error)
}

// Refunder is optional (CapRefund).
type Refunder interface {
	Refund(ctx context.Context, req RefundRequest) (RefundSnapshot, error)
	FetchRefund(ctx context.Context, ref RefundRef) (RefundSnapshot, error)
}

// DisputeReader is optional (CapDisputeRead).
type DisputeReader interface {
	ListDisputes(ctx context.Context, tr TimeRange, cur Cursor) (Page[DisputeSnapshot], error)
	FetchDispute(ctx context.Context, ref DisputeRef) (DisputeSnapshot, error)
}

// DisputeResponder is optional (CapDisputeRespond).
type DisputeResponder interface {
	AcceptDispute(ctx context.Context, ref DisputeRef) error
	SubmitEvidence(ctx context.Context, ref DisputeRef, ev Evidence) error
}

// Lister is optional (CapList).
type Lister interface {
	ListPayments(ctx context.Context, tr TimeRange, cur Cursor) (Page[PaymentSnapshot], error)
	ListRefunds(ctx context.Context, tr TimeRange, cur Cursor) (Page[RefundSnapshot], error)
}

// Settler is optional (CapSettle).
type Settler interface {
	ListSettlements(ctx context.Context, tr TimeRange) ([]SettlementSnapshot, error)
}

// FeeLister is optional (CapFees): every fee the provider charged for a
// payment, refund and dispute fees included. ref names one provider-side
// payment (ProviderPaymentID).
type FeeLister interface {
	ListPaymentFees(ctx context.Context, ref PaymentRef) ([]FeeLine, error)
}

// Canceler is optional (CapCancel).
type Canceler interface {
	CancelCheckout(ctx context.Context, ref PaymentRef) error
}

// WebhookEventIDer is optional. The inbound handler needs a webhook's event id
// on every delivery, before anything is stored, and it must do so without
// calling the provider (a flood of forged deliveries would otherwise use up the
// account's rate limit with the provider). A connector whose ParseWebhook can
// reach the provider for some events (PayU confirms an unsigned mandate notice by
// reading the mandate back) implements this to name the event from the request
// alone: the same id ParseWebhook reports, derived deterministically from the
// body. ok is false for a delivery the connector does not name this way, and the
// caller then parses it.
type WebhookEventIDer interface {
	WebhookEventID(req WebhookRequest) (id string, ok bool)
}

// EventBackfiller is optional. It lets the host recover webhooks that were
// never delivered: BackfillEvents returns the provider's own record of every
// notification sent in the window since..until, each as a request that
// VerifyWebhook accepts exactly like a live delivery. The host asks for small
// windows (a day at most) one after the other. Overlaps with live deliveries
// are harmless: the host deduplicates on the event id.
type EventBackfiller interface {
	BackfillEvents(ctx context.Context, since, until time.Time) ([]WebhookRequest, error)
}

// SubscriptionManager is optional, for provider_managed billing
// (CapSubscriptionManager). Razorpay and Whop implement it.
type SubscriptionManager interface {
	CreateSubscriptionCheckout(ctx context.Context, req SubscriptionRequest) (CheckoutResult, error)
	FetchSubscription(ctx context.Context, ref SubscriptionRef) (SubscriptionSnapshot, error)
	CancelSubscription(ctx context.Context, ref SubscriptionRef, atPeriodEnd bool) error
	UpdateSubscriptionAmount(ctx context.Context, ref SubscriptionRef, amount int64) error
}

// MandateManager is optional, for merchant_triggered billing
// (CapMandateManager; PayU and Zoho). ChargeMandate must pass
// ChargeRequest.ProviderRef to the
// provider as the idempotency token.
type MandateManager interface {
	CreateMandateCheckout(ctx context.Context, req MandateRequest) (CheckoutResult, error)
	FetchMandate(ctx context.Context, ref MandateRef) (MandateSnapshot, error)
	NotifyPreDebit(ctx context.Context, req PreDebitRequest) error
	ChargeMandate(ctx context.Context, req ChargeRequest) (PaymentSnapshot, error)
	RevokeMandate(ctx context.Context, ref MandateRef) error
}

// Payouter is optional, for sending money out (CapPayout). CreatePayout must
// pass PayoutRequest.ProviderRef to the provider as the idempotency token: the
// same request repeated returns the same payout and never pays twice. A
// request the provider cannot take (a bad beneficiary, an amount over a limit)
// is an error; one it has taken is a snapshot, whatever its status.
type Payouter interface {
	CreatePayout(ctx context.Context, req PayoutRequest) (PayoutSnapshot, error)
	FetchPayout(ctx context.Context, ref PayoutRef) (PayoutSnapshot, error)
}

// ConnectionTester is optional. The dashboard's "Test" button asks it whether
// the account's credentials work, with a real, authenticated, read-only call
// that changes nothing and needs only the permissions the connector already
// uses. Without it Paymux asks FetchPayment about a payment that cannot exist
// and takes ErrNotFound as "the credentials were accepted", which only works
// for a connector that can look a payment up by Paymux's reference alone;
// Stripe, Zoho and Whop cannot (they would fail before any request is made), so
// they implement this.
//
// TestConnection returns nil when the provider accepted the credentials, an
// error wrapping ErrInvalidCredentials when it rejected them, and any other
// error when the result is inconclusive (network, rate limit, outage). The text
// of an ErrInvalidCredentials error is shown to the operator, so it should say
// what is wrong and what to do: "not connected yet", "this token is for the
// sandbox, not for the live host".
type ConnectionTester interface {
	TestConnection(ctx context.Context) error
}

// ModeChecker is optional. A connector whose account config says which system
// it talks to (the App Store's Production or Sandbox) implements it so Paymux
// can refuse an account whose mode ("test" or "live") does not match. It is
// asked when an account is created or its config changes; the error text is
// shown to the operator.
type ModeChecker interface {
	CheckMode(mode string) error
}

// TransactionImporter is optional. A store connector (the App Store) whose
// purchases start on the buyer's device implements it so the app's backend can
// hand Paymux a signed transaction to attach. ImportTransaction verifies the
// signed transaction, reads the provider's current state of its subscription
// and returns both. A transaction that is not genuine, or is for another app,
// wraps ErrInvalidSignature or ErrRejected; one for another environment (a
// Sandbox purchase on a Production account) wraps ErrEnvironmentMismatch.
// The signed transaction must never appear in an error.
type TransactionImporter interface {
	ImportTransaction(ctx context.Context, signed string) (ImportedTransaction, error)
}

// ImportedTransaction is what ImportTransaction learned. Payment is the
// purchase charge (zero value when nothing was charged, a free trial).
type ImportedTransaction struct {
	Subscription SubscriptionSnapshot
	Payment      PaymentSnapshot
	// AccountToken is the buyer's account token the app put on the purchase.
	AccountToken  string
	Interval      string // day | week | month | year
	IntervalCount int
	ProductID     string
}

// ProviderWebhookConfig describes the inbound endpoint Paymux wants a
// provider to call. Event selection and provider API details belong to the
// connector.
type ProviderWebhookConfig struct {
	URL string
}

// ProviderWebhookResult is returned after a provider webhook was created or
// updated. Secret is set only when the provider generated a new signing
// secret; the hub stores it immediately and never renders it.
type ProviderWebhookResult struct {
	Secret  string
	Created bool
}

// WebhookConfigurator is optional (CapWebhookConfig). It lets the dashboard's
// Configure webhook button create or update the provider-side endpoint. A
// connector must make repeated calls safe and subscribe to every event its
// ParseWebhook implementation understands.
type WebhookConfigurator interface {
	ConfigureWebhook(ctx context.Context, cfg ProviderWebhookConfig) (ProviderWebhookResult, error)
}

// OAuthConnector is optional, for providers whose credentials come from an
// OAuth authorization (CapOAuth; Zoho Payments). It lets the dashboard offer a
// "Connect" button: the operator registers the redirect URI with the provider,
// pastes the client id and secret, is sent to the provider to approve, and the
// refresh token that comes back is stored in the account's config, so nobody
// copies a grant code by hand.
//
// The methods are called on an instance built from the account's current
// config, which may lack the refresh token (an account that is not connected
// yet must still be constructible; its API calls then fail with
// ErrInvalidCredentials saying it is not connected). cfg is that config, with
// the client id and secret the operator just entered. A connector must never
// call a host that came from outside: where the provider names its own
// accounts server on the callback (OAuthCallbackConfig), only hosts of the
// provider's published list are accepted.
type OAuthConnector interface {
	// OAuthDefaultScopes are the scopes to ask for when the operator chooses none.
	OAuthDefaultScopes(cfg json.RawMessage) []string
	// OAuthAuthorizeURL is the provider's authorization page for the client in
	// cfg, returning to redirectURI with state.
	OAuthAuthorizeURL(cfg json.RawMessage, redirectURI, state string, scopes []string) (string, error)
	// OAuthCallbackConfig returns cfg adjusted to what the provider reported on
	// the callback (the data centre the account lives in, say), or an error when
	// that is not acceptable. params are the callback's query parameters.
	OAuthCallbackConfig(cfg json.RawMessage, params url.Values) (json.RawMessage, error)
	// OAuthExchange trades a grant code for tokens. An empty redirectURI is a
	// code from a self client (no redirect). It returns an error, and never a
	// partial result, when the provider does not return a refresh token.
	OAuthExchange(ctx context.Context, cfg json.RawMessage, redirectURI, code string) (OAuthResult, error)
}

// URLs builds the URLs a connector hands to the provider.
type URLs interface {
	// ReturnURL is the customer return URL for an attempt's provider_ref.
	ReturnURL(providerRef string) string
	// WebhookURL is the inbound webhook URL for this account.
	WebhookURL() string
}

// Deps is everything a connector may use besides its config.
type Deps struct {
	HTTP   *http.Client
	KV     KV
	Clock  func() time.Time
	Logger *slog.Logger
	URLs   URLs
}

// Now returns the injected clock time, or the wall clock if unset.
func (d Deps) Now() time.Time {
	if d.Clock != nil {
		return d.Clock()
	}
	return time.Now()
}

// Factory builds a connector from its account config.
type Factory func(cfg json.RawMessage, deps Deps) (Connector, error)

// Capturer is optional (CapCapture): the connector's payments can be held as a
// card authorization and then captured or voided on Paymux's word. A held
// payment reports PaymentAuthorized, with PaymentSnapshot.CaptureBy set when
// the provider captures (or drops) the hold on its own at a known time.
//
// Capture collects the held amount in full; Void releases the hold so the
// buyer is never charged. Both answer the payment as it now stands; a provider
// that confirms a void later may answer it still authorized, and a later
// snapshot reports it canceled.
type Capturer interface {
	Capture(ctx context.Context, ref PaymentRef) (PaymentSnapshot, error)
	Void(ctx context.Context, ref PaymentRef) (PaymentSnapshot, error)
}

// CheckoutCloser is implemented by connectors whose checkout stays payable
// after a payment: a hosted link that takes card after card until it is
// closed. CloseCheckout makes the checkout ref.ProviderOrderID take no new
// payment; payments made on it keep working (capture, void, refund, lookup).
// It is idempotent: a checkout already closed, or one the provider no longer
// knows, is no error.
type CheckoutCloser interface {
	CloseCheckout(ctx context.Context, ref PaymentRef) error
}

// HoldState is whether a provider account holds every new payment for
// Paymux's decision (HoldManager).
type HoldState struct {
	// On is true when new payments are authorized without capture.
	On bool `json:"on"`
	// Detail says what was found, for the dashboard (the provider rule's id,
	// or why holding is off).
	Detail string `json:"detail,omitempty"`
}

// HoldManager is optional, for a Capturer whose provider decides per account
// whether payments are held (Whop's payment rules). SetHold turns holding of
// every new payment on or off; HoldState reads it back so Paymux can tell when
// someone changed it at the provider.
type HoldManager interface {
	SetHold(ctx context.Context, on bool) (HoldState, error)
	HoldState(ctx context.Context) (HoldState, error)
}
