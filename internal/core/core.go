// Package core is the payments domain service: creating, reading, cancelling
// and refunding payments, and applying provider attempt snapshots through the
// state machines. Every state change runs in one store transaction that bumps
// the version, writes ledger entries, emits events and enqueues jobs.
package core

import (
	"context"
	"errors"
	"fmt"
	"github.com/velixio/paymux/internal/iprep"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
)

// Error kinds. Errors returned by Service wrap exactly one of these.
var (
	ErrInvalid       = errors.New("invalid request")
	ErrNotFound      = errors.New("not found")
	ErrInvalidState  = errors.New("invalid state")
	ErrNotRefundable = errors.New("not refundable")
	ErrRefundExceeds = errors.New("refund exceeds refundable balance")
	// ErrStoreRefund means the payment was collected by an app store, which
	// refunds its own purchases; a merchant cannot start one here.
	ErrStoreRefund = errors.New("refund made by the store")
	// ErrNoRoute means no provider account can take the payment.
	ErrNoRoute = errors.New("no route")
	// ErrCurrencyNotAccepted means a routing rule rejects the payment.
	ErrCurrencyNotAccepted = errors.New("currency not accepted")
	// ErrBlocked means fraud protection refused to start a checkout, before
	// any card was charged.
	ErrBlocked = errors.New("blocked by fraud protection")
)

// NewError builds a domain error of the given kind (for Router implementations).
func NewError(kind error, format string, a ...any) error { return newErr(kind, format, a...) }

// RouteRequest describes a payment to be routed (spec section 8).
type RouteRequest struct {
	Scope             Scope
	Currency, Country string
	Amount            int64
	Purpose           string // one_time | subscription
	Metadata          map[string]string
	AllowedConnectors []string
}

// Router validates at create time that a payment can be routed. It returns a
// domain error of kind ErrNoRoute or ErrCurrencyNotAccepted when it cannot.
type Router interface {
	CheckRoute(ctx context.Context, q store.Queryer, req RouteRequest) error
}

// Error is a typed domain error: Kind for matching with errors.Is, Message
// for humans (and the API).
type Error struct {
	Kind    error
	Message string
	// Reason is a buyer-safe cause for ErrBlocked (see BlockReason); "" otherwise.
	Reason string
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Kind }

// BlockedReason is the buyer-safe reason of an ErrBlocked error, or "".
func BlockedReason(err error) string {
	var ce *Error
	if errors.As(err, &ce) && errors.Is(ce.Kind, ErrBlocked) {
		return ce.Reason
	}
	return ""
}

func newErr(kind error, format string, a ...any) error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, a...)}
}

// mapStoreErr turns store.ErrNotFound into a domain ErrNotFound naming what.
func mapStoreErr(err error, what string) error {
	if errors.Is(err, store.ErrNotFound) {
		return newErr(ErrNotFound, "%s not found", what)
	}
	if errors.Is(err, store.ErrModeMismatch) {
		return newErr(ErrInvalid, "%s", modeMismatchText(err))
	}
	return err
}

// modeMismatchText explains a store.ErrModeMismatch to the caller.
func modeMismatchText(err error) string {
	return strings.TrimPrefix(err.Error(), store.ErrModeMismatch.Error()+": ") +
		"; live and test are separate apps, so use the app of that mode (its twin)"
}

// Scope is the tenant a call acts for: an app in one mode (derived from the
// API key). Reads outside the scope behave as not found.
type Scope struct {
	AppID string
	Mode  string // "test" | "live"
}

// Validate checks that the scope names an app and a mode.
func (s Scope) Validate() error { return s.validate() }

func (s Scope) validate() error {
	if s.AppID == "" || (s.Mode != "test" && s.Mode != "live") {
		return newErr(ErrInvalid, "scope needs an app and a mode of test or live")
	}
	return nil
}

// Enqueuer enqueues a job inside the caller's transaction (*jobs.Queue).
type Enqueuer interface {
	Enqueue(ctx context.Context, tx store.Tx, j jobs.Job) error
}

// Options configures a Service.
type Options struct {
	DB       *store.DB
	Settings *settings.Service
	Jobs     Enqueuer
	Router   Router // nil skips create-time routing validation
	// Alerts receives ops alerts (duplicate success, needs_review) after the
	// state change committed. Nil means none; a failing alert never undoes
	// the change.
	Alerts Alerter
	// Emitter receives domain events inside the state-changing transaction.
	// Nil means events are dropped (see NoopEmitter).
	Emitter events.Emitter
	Now     func() time.Time
	// OnPaymentSucceeded and OnRefundSucceeded are optional hooks (the GST
	// invoicing lane uses them). Nil means none.
	OnPaymentSucceeded PaymentHook
	// OnPaymentCanceled runs in the transaction that cancels a payment; an
	// invoice issued before the payment is credited there. Its attempt is empty.
	OnPaymentCanceled PaymentHook
	OnRefundSucceeded RefundHook
	// IPLookup tells a VPN, proxy or Tor IP and an IP's country, for the
	// review_vpn and review_ip_mismatch rules. Nil means no lookups.
	IPLookup iprep.Looker
}

// Alerter raises ops alerts (*notify.Alerts).
type Alerter interface {
	Raise(ctx context.Context, al notify.Alert) error
}

// raise delivers alerts after commit, ignoring delivery errors.
func (s *Service) raise(ctx context.Context, alerts []notify.Alert) {
	if s.alerts == nil {
		return
	}
	for _, al := range alerts {
		_ = s.alerts.Raise(ctx, al)
	}
}

// NoopEmitter drops events. It stands in until the outbound-webhooks lane
// provides the real emitter.
var NoopEmitter events.Emitter = events.EmitterFunc(func(context.Context, store.Tx, events.Event) error { return nil })

// PaymentHook runs inside the write transaction in which a payment became
// succeeded (never for a duplicate attempt). An error rolls the transition back.
type PaymentHook func(ctx context.Context, tx store.Tx, p store.Payment, a store.Attempt) error

// RefundHook runs inside the write transaction in which a refund became
// succeeded. An error rolls the transition back.
type RefundHook func(ctx context.Context, tx store.Tx, r store.Refund, p store.Payment, a store.Attempt) error

// Service implements the payments operations.
type Service struct {
	db       *store.DB
	settings *settings.Service
	jobs     Enqueuer
	router   Router
	alerts   Alerter
	emitter  events.Emitter
	now      func() time.Time

	onPaymentSucceeded PaymentHook
	onPaymentCanceled  PaymentHook
	onRefundSucceeded  RefundHook
	syncer             AttemptSyncer
	ipLookup           iprep.Looker
	holds              HoldSettler
}

// AttemptSyncer fetches an attempt's truth from its provider and applies it
// (*checkout.Service). Expiring a payment asks it first.
type AttemptSyncer interface {
	SyncAttempt(ctx context.Context, attemptID string) (ApplyResult, error)
}

// latestAttemptSyncer is optionally implemented by a provider flow that can
// reconcile retries made under one provider order.
type latestAttemptSyncer interface {
	SyncAttemptLatest(ctx context.Context, attemptID string) (ApplyResult, error)
}

// SetAttemptSyncer sets the syncer used before a payment is expired (call
// before serving).
func (s *Service) SetAttemptSyncer(a AttemptSyncer) { s.syncer = a }

// NewService builds a Service.
func NewService(o Options) *Service {
	if o.Emitter == nil {
		o.Emitter = NoopEmitter
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{db: o.DB, settings: o.Settings, jobs: o.Jobs, router: o.Router, alerts: o.Alerts, emitter: o.Emitter, now: o.Now,
		onPaymentSucceeded: o.OnPaymentSucceeded, onPaymentCanceled: o.OnPaymentCanceled, onRefundSucceeded: o.OnRefundSucceeded, ipLookup: o.IPLookup}
}

func (s *Service) nowUTC() time.Time { return s.now().UTC() }

// RefundSucceeded runs the OnRefundSucceeded hook for r. The code that moves a
// refund to succeeded calls it inside that same write transaction, after the
// refund row is updated. It is a no-op without a hook.
func (s *Service) RefundSucceeded(ctx context.Context, tx store.Tx, r store.Refund) error {
	if s.onRefundSucceeded == nil {
		return nil
	}
	p, err := store.GetPayment(ctx, tx, r.PaymentID)
	if err != nil {
		return mapStoreErr(err, "payment")
	}
	a, err := store.GetAttempt(ctx, tx, r.AttemptID)
	if err != nil {
		return mapStoreErr(err, "attempt")
	}
	return s.onRefundSucceeded(ctx, tx, r, p, a)
}

// policy reads a policy value for an app through the settings cache when the
// service has settings, else straight from q. Cached values may be a few
// seconds old; money-moving decisions that must not lag use ResolveWith.
func (s *Service) policy(ctx context.Context, q store.Queryer, appID, key string) (settings.Value, error) {
	if s.settings == nil {
		return settings.ResolveWith(ctx, q, appID, key)
	}
	return s.settings.ResolveCachedWith(ctx, q, appID, key)
}
