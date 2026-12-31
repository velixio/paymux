package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/velixio/paymux/internal/iprep"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	maxAmount        = int64(1) << 50 // far above any real payment, far below overflow
	maxMetadataKeys  = 20
	maxMetadataKey   = 40
	maxMetadataValue = 500
	maxText          = 1000
	defaultPageSize  = 20
	maxPageSize      = 100
)

// CustomerInput describes the payer; it is upserted by ExternalRef.
type CustomerInput struct {
	ExternalRef, Name, Email, Phone string
	Billing                         store.Billing
}

// PaymentLinkKey is the metadata key that names the payment link a payment came
// from. Only payment links set it; see CreatePaymentInput.PaymentLinkID.
const PaymentLinkKey = "payment_link_id"

// CreatePaymentInput is the input of CreatePayment. Amount is in minor units.
type CreatePaymentInput struct {
	Scope       Scope
	Kind        string // default one_time
	Amount      int64
	Currency    string
	OrderRef    string
	Description string
	Customer    *CustomerInput
	Metadata    map[string]string
	ReturnURL   string // default: the app's default_return_url
	// Country and AllowedConnectors feed routing (section 8).
	Country           string
	AllowedConnectors []string
	// BuyerIP is the buyer's IP as the app saw it at its own order page,
	// for the IP review rules. "" when unknown; a private address is ignored.
	BuyerIP string
	// PaymentLinkID is the payment link the payment comes from. Metadata may name
	// a link (PaymentLinkKey) only when it is this one, so the key can be trusted.
	PaymentLinkID string
	customerID    string // a stored customer of the app, in place of Customer
}

// CreatedPayment is the result of CreatePayment. ClientSecret is shown once;
// only its hash is stored.
type CreatedPayment struct {
	Payment      store.Payment
	ClientSecret string
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func newClientSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("core: entropy source failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// ClientSecretMatches reports whether secret is the payment's client secret,
// ignoring expiry (so a page can tell "expired" from "wrong link").
func ClientSecretMatches(p store.Payment, secret string) bool {
	return subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(p.ClientSecretHash)) == 1
}

// VerifyClientSecret reports whether secret is the payment's client secret
// and the payment has not passed expires_at.
func VerifyClientSecret(p store.Payment, secret string, now time.Time) bool {
	return ClientSecretMatches(p, secret) && !now.After(p.ExpiresAt)
}

// GetApp returns an app by id (for branding on the pay pages).
func (s *Service) GetApp(ctx context.Context, id string) (store.App, error) {
	var a store.App
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		a, err = store.GetApp(ctx, q, id)
		return
	})
	return a, mapStoreErr(err, "app")
}

// ValidateCreatePaymentInput validates and normalizes a payment before any
// database or provider side effect.
func ValidateCreatePaymentInput(in *CreatePaymentInput) error {
	if err := in.Scope.validate(); err != nil {
		return err
	}
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	if _, err := money.Exponent(in.Currency); err != nil {
		return newErr(ErrInvalid, "currency %q is not a supported ISO 4217 code", in.Currency)
	}
	if in.Amount <= 0 || in.Amount > maxAmount {
		return newErr(ErrInvalid, "amount must be a positive integer in minor units")
	}
	if in.Kind == "" {
		in.Kind = "one_time"
	}
	if !slices.Contains([]string{"one_time", "renewal", "mandate_setup"}, in.Kind) {
		return newErr(ErrInvalid, "unknown kind %q", in.Kind)
	}
	if len(in.OrderRef) > 255 || len(in.Description) > maxText {
		return newErr(ErrInvalid, "order_ref (max 255) or description (max 1000) too long")
	}
	if len(in.Metadata) > maxMetadataKeys {
		return newErr(ErrInvalid, "metadata may have at most %d keys", maxMetadataKeys)
	}
	for k, v := range in.Metadata {
		if k == "" || len(k) > maxMetadataKey || len(v) > maxMetadataValue {
			return newErr(ErrInvalid, "metadata keys are 1-%d chars and values at most %d", maxMetadataKey, maxMetadataValue)
		}
	}
	if id, ok := in.Metadata[PaymentLinkKey]; ok && (id == "" || id != in.PaymentLinkID) {
		return newErr(ErrInvalid, "metadata key %q is reserved for payment links", PaymentLinkKey)
	}
	if in.ReturnURL != "" {
		if !validURL(in.ReturnURL) {
			return newErr(ErrInvalid, "return_url must be an absolute http(s) URL")
		}
	}
	if c := in.Customer; c != nil {
		if len(c.Name) > 200 || len(c.Phone) > 32 || len(c.ExternalRef) > 255 {
			return newErr(ErrInvalid, "customer name, phone or external_ref too long")
		}
		if c.Email != "" && (len(c.Email) > 254 || !strings.Contains(c.Email, "@") || strings.ContainsAny(c.Email, " \t\r\n")) {
			return newErr(ErrInvalid, "customer email is not valid")
		}
	}
	return nil
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http")
}

// CheckRoute reports whether a payment like req could be taken now, as
// CreatePayment does. Without a router there is nothing to check.
func (s *Service) CheckRoute(ctx context.Context, q store.Queryer, req RouteRequest) error {
	if s.router == nil {
		return nil
	}
	return s.router.CheckRoute(ctx, q, req)
}

// CreatePayment validates the input, sets expires_at from the payment_ttl
// setting, stores the payment (status created) with the hash of a fresh
// client secret, and emits payment.created.
func (s *Service) CreatePayment(ctx context.Context, in CreatePaymentInput) (CreatedPayment, error) {
	if err := ValidateCreatePaymentInput(&in); err != nil {
		return CreatedPayment{}, err
	}
	secret := newClientSecret()
	var p store.Payment
	err := s.db.Write(ctx, func(tx store.Tx) (err error) {
		p, err = s.createPaymentTx(ctx, tx, in, secret, 0)
		return err
	})
	if err != nil {
		return CreatedPayment{}, err
	}
	return CreatedPayment{Payment: p, ClientSecret: secret}, nil
}

// createPaymentTx stores a validated payment and emits payment.created. With a
// ttl the payment is one an operator records by hand: it lives that long and
// needs no route to a provider. With 0 the payment_ttl setting applies.
func (s *Service) createPaymentTx(ctx context.Context, tx store.Tx, in CreatePaymentInput, secret string, ttl time.Duration) (store.Payment, error) {
	var p store.Payment
	app, err := store.GetApp(ctx, tx, in.Scope.AppID)
	if err != nil {
		return p, mapStoreErr(err, "app")
	}
	if len(app.AcceptedCurrencies) > 0 && !slices.Contains(app.AcceptedCurrencies, strings.ToUpper(in.Currency)) {
		return p, newErr(ErrCurrencyNotAccepted, "this app does not accept %s payments", in.Currency)
	}
	var buyer store.Billing
	if in.Customer != nil {
		buyer = in.Customer.Billing
	}
	manual := ttl > 0
	// With tax-exclusive pricing the amount given is the taxable value. An
	// operator gives what the buyer sends, tax included.
	if !manual {
		if in.Amount, err = s.chargeAmount(ctx, tx, app.ID, in.Currency, in.Amount, buyer); err != nil {
			return p, err
		}
	}
	if s.router != nil && !manual {
		err := s.router.CheckRoute(ctx, tx, RouteRequest{Scope: in.Scope, Currency: in.Currency, Country: in.Country,
			Amount: in.Amount, Purpose: "one_time", Metadata: in.Metadata, AllowedConnectors: in.AllowedConnectors})
		if err != nil {
			return p, err
		}
	}
	if !manual {
		v, err := s.policy(ctx, tx, app.ID, "payment_ttl")
		if err != nil {
			return p, err
		}
		var minutes int64
		if err := v.Decode(&minutes); err != nil {
			return p, err
		}
		ttl = time.Duration(minutes) * time.Minute
	}
	now := s.nowUTC()
	p = store.Payment{
		ID: ids.Payment(), OrgID: app.OrgID, AppID: app.ID, Mode: in.Scope.Mode, Kind: in.Kind, Amount: in.Amount,
		Currency: in.Currency, Status: string(state.PaymentCreated), OrderRef: in.OrderRef, Description: in.Description,
		Metadata: in.Metadata, ReturnURL: in.ReturnURL, ClientSecretHash: hashSecret(secret),
		ExpiresAt: now.Add(ttl), Version: 1, CreatedAt: now, UpdatedAt: now,
		AllowedConnectors: in.AllowedConnectors, Country: in.Country,
	}
	if p.ReturnURL == "" {
		p.ReturnURL = app.DefaultReturnURL
	}
	if c := in.Customer; c != nil {
		p.CustomerID, err = store.UpsertCustomer(ctx, tx, store.Customer{ID: ids.New("cus"), OrgID: app.OrgID,
			AppID: app.ID, Mode: in.Scope.Mode, ExternalRef: c.ExternalRef, Name: c.Name, Email: c.Email,
			Phone: c.Phone, Billing: c.Billing}, now)
		if err != nil {
			return p, err
		}
	}
	if in.customerID != "" {
		c, err := store.GetCustomer(ctx, tx, in.customerID)
		if err != nil {
			return p, mapStoreErr(err, "customer")
		}
		if c.AppID != app.ID || c.Mode != in.Scope.Mode {
			return p, newErr(ErrNotFound, "customer not found")
		}
		p.CustomerID, p.Country = c.ID, firstSet(p.Country, c.Billing.Country)
	}
	if err := store.InsertPayment(ctx, tx, p); err != nil {
		return p, err
	}
	if iprep.Public(in.BuyerIP) {
		ip, _ := netip.ParseAddr(in.BuyerIP)
		if err := store.NoteCheckoutIP(ctx, tx, p.ID, ip.Unmap().String(), store.CheckoutIPApp, now); err != nil {
			return p, err
		}
	}
	return p, s.emitPayment(ctx, tx, "payment.created", p, "", "")
}

// emitPayment emits a payment.* event for p at its current version.
func (s *Service) emitPayment(ctx context.Context, tx store.Tx, typ string, p store.Payment, reason, attemptID string) error {
	if err := s.closeCheckoutsTx(ctx, tx, p); err != nil {
		return err
	}
	return s.emitter.Emit(ctx, tx, events.Event{OrgID: p.OrgID, AppID: p.AppID, Mode: p.Mode, Type: typ,
		ObjectType: "payment", ObjectID: p.ID, ObjectVersion: p.Version,
		Data: paymentEventData{PaymentView: ViewPayment(p), Reason: reason, AttemptID: attemptID}})
}

// emitPaymentFailed is emitPayment for payment.failed, naming the failure that
// caused it so a merchant need not fetch the payment to learn why.
func (s *Service) emitPaymentFailed(ctx context.Context, tx store.Tx, p store.Payment, reason, attemptID, failureCode, failureMessage string) error {
	return s.emitter.Emit(ctx, tx, events.Event{OrgID: p.OrgID, AppID: p.AppID, Mode: p.Mode, Type: "payment.failed",
		ObjectType: "payment", ObjectID: p.ID, ObjectVersion: p.Version,
		Data: paymentEventData{PaymentView: ViewPayment(p), Reason: reason, AttemptID: attemptID, FailureCode: failureCode, FailureMessage: failureMessage}})
}

// GetPayment returns a payment of the scope's app and mode.
func (s *Service) GetPayment(ctx context.Context, sc Scope, id string) (store.Payment, error) {
	if err := sc.validate(); err != nil {
		return store.Payment{}, err
	}
	var p store.Payment
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		p, err = store.GetPayment(ctx, q, id)
		return
	})
	if err != nil {
		return store.Payment{}, mapStoreErr(err, "payment")
	}
	if p.AppID != sc.AppID || p.Mode != sc.Mode {
		return store.Payment{}, newErr(ErrNotFound, "payment not found")
	}
	return p, nil
}

// PaymentAttempts lists the attempts of a payment of the scope's app and mode,
// oldest first, as the API shows them.
func (s *Service) PaymentAttempts(ctx context.Context, sc Scope, paymentID string) ([]AttemptView, error) {
	p, err := s.GetPayment(ctx, sc, paymentID)
	if err != nil {
		return nil, err
	}
	out := []AttemptView{}
	err = s.db.Read(ctx, func(q store.Querier) error {
		attempts, err := store.ListAttempts(ctx, q, p.ID)
		if err != nil {
			return err
		}
		rows, err := store.ListProviderPaymentAttempts(ctx, q, p.ID)
		if err != nil {
			return err
		}
		tries := map[string][]TryView{}
		for _, row := range rows {
			tries[row.AttemptID] = append(tries[row.AttemptID], viewTry(row))
		}
		connectors := map[string]string{}
		for _, a := range attempts {
			name, ok := connectors[a.ProviderAccountID]
			if !ok {
				if pa, err := store.GetProviderAccount(ctx, q, a.ProviderAccountID); err == nil {
					name = pa.Connector
				}
				connectors[a.ProviderAccountID] = name
			}
			attemptTries := tries[a.ID]
			if attemptTries == nil {
				attemptTries = []TryView{}
			}
			out = append(out, AttemptView{ID: a.ID, Status: a.Status, Provider: name, ProviderPaymentID: a.ProviderPaymentID, Method: a.Method,
				MethodDetails: methodDetails(a.MethodDetails),
				FailureCode:   a.FailureCode, FailureMessage: a.FailureMessage, CreatedAt: a.CreatedAt, Tries: attemptTries})
		}
		return nil
	})
	return out, err
}

// GetAttempt returns an attempt by id.
func (s *Service) GetAttempt(ctx context.Context, id string) (store.Attempt, error) {
	var a store.Attempt
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		a, err = store.GetAttempt(ctx, q, id)
		return
	})
	return a, mapStoreErr(err, "attempt")
}

// ListParams selects a page of payments. After is the exclusive cursor (the
// NextCursor of the previous page).
type ListParams struct {
	Status string
	After  string
	Limit  int
}

// Page is one page of payments, newest first.
type Page struct {
	Payments   []store.Payment
	HasMore    bool
	NextCursor string
}

// ListPayments lists the scope's payments, newest first, with cursor paging.
func (s *Service) ListPayments(ctx context.Context, sc Scope, lp ListParams) (Page, error) {
	if err := sc.validate(); err != nil {
		return Page{}, err
	}
	if lp.Status != "" && !slices.Contains(state.AllPaymentStatuses, state.PaymentStatus(lp.Status)) {
		return Page{}, newErr(ErrInvalid, "unknown status %q", lp.Status)
	}
	if lp.Limit <= 0 {
		lp.Limit = defaultPageSize
	}
	lp.Limit = min(lp.Limit, maxPageSize)
	var rows []store.Payment
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		rows, err = store.ListPayments(ctx, q, sc.AppID, sc.Mode, lp.Status, lp.After, lp.Limit+1)
		return
	})
	if err != nil {
		return Page{}, err
	}
	page := Page{Payments: rows}
	if len(rows) > lp.Limit {
		page.Payments, page.HasMore = rows[:lp.Limit], true
		page.NextCursor = rows[lp.Limit-1].ID
	}
	return page, nil
}

// CancelPayment cancels a payment that has not been paid. Cancelling an
// already-canceled payment is a no-op; cancelling any other state is
// ErrInvalidState.
func (s *Service) CancelPayment(ctx context.Context, sc Scope, actor audit.Actor, id string) (store.Payment, error) {
	if err := sc.validate(); err != nil {
		return store.Payment{}, err
	}
	var p store.Payment
	err := s.db.Write(ctx, func(tx store.Tx) error {
		var err error
		if p, err = store.GetPaymentForUpdate(ctx, tx, id); err != nil {
			return mapStoreErr(err, "payment")
		}
		if p.AppID != sc.AppID || p.Mode != sc.Mode {
			return newErr(ErrNotFound, "payment not found")
		}
		from := state.PaymentStatus(p.Status)
		if from == state.PaymentFailed && slices.ContainsFunc(p.AllowedConnectors, isManual) {
			// An online try failed, but the bank transfer is still awaited.
			from = state.PaymentCreated
		}
		out := state.PaymentNext(from, state.EvCancel)
		switch out.Action {
		case state.Ignore:
			return nil
		case state.Apply:
		default:
			return newErr(ErrInvalidState, "a payment that is %s cannot be canceled", p.Status)
		}
		before := ViewPayment(p)
		p.Status = string(out.Next)
		if err := store.UpdatePayment(ctx, tx, &p, s.nowUTC()); err != nil {
			return err
		}
		if err := s.emitPayment(ctx, tx, "payment.canceled", p, "", ""); err != nil {
			return err
		}
		if err := s.canceled(ctx, tx, p); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: actor, Action: "payment.cancel",
			Target: p.ID, Before: before, After: ViewPayment(p)})
	})
	return p, err
}

// canceled runs the hook of a payment that was just canceled, which credits an
// invoice issued before payment. Every path that cancels calls it.
func (s *Service) canceled(ctx context.Context, tx store.Tx, p store.Payment) error {
	if s.onPaymentCanceled == nil {
		return nil
	}
	return s.onPaymentCanceled(ctx, tx, p, store.Attempt{})
}

// BillingInput is what the pay page collects about the payer.
type BillingInput struct {
	Name, Email, Phone string
	Billing            store.Billing
}

func merge(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

// SetBilling stores billing details on the payment's customer, creating and
// linking the customer when the payment has none. Empty fields keep their
// stored value.
func (s *Service) SetBilling(ctx context.Context, paymentID string, in BillingInput) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		p, err := store.GetPaymentForUpdate(ctx, tx, paymentID)
		if err != nil {
			return mapStoreErr(err, "payment")
		}
		now := s.nowUTC()
		c := store.Customer{ID: ids.New("cus"), OrgID: p.OrgID, AppID: p.AppID, Mode: p.Mode}
		if p.CustomerID != "" {
			if c, err = store.GetCustomer(ctx, tx, p.CustomerID); err != nil {
				return mapStoreErr(err, "customer")
			}
		}
		mergeBilling(&c, in)
		if p.CustomerID != "" {
			if err := store.UpdateCustomer(ctx, tx, c, now); err != nil {
				return err
			}
			return store.KeepIndianAddress(ctx, tx, p.ID)
		}
		if _, err := store.UpsertCustomer(ctx, tx, c, now); err != nil {
			return err
		}
		if err := store.SetPaymentCustomer(ctx, tx, p.ID, c.ID, now); err != nil {
			return err
		}
		return store.KeepIndianAddress(ctx, tx, p.ID)
	})
}

func mergeBilling(c *store.Customer, in BillingInput) {
	merge(&c.Name, in.Name)
	merge(&c.Email, in.Email)
	merge(&c.Phone, in.Phone)
	b := &c.Billing
	merge(&b.LegalName, in.Billing.LegalName)
	merge(&b.GSTIN, in.Billing.GSTIN)
	merge(&b.Line1, in.Billing.Line1)
	merge(&b.Line2, in.Billing.Line2)
	merge(&b.City, in.Billing.City)
	merge(&b.StateCode, in.Billing.StateCode)
	merge(&b.PostalCode, in.Billing.PostalCode)
	merge(&b.Country, in.Billing.Country)
}

// SetCustomerBilling stores billing details on a customer (a subscription's
// buyer, who gave them on the hosted page). Empty fields keep their stored value.
// Every later invoice of the customer's subscriptions uses them.
func (s *Service) SetCustomerBilling(ctx context.Context, customerID string, in BillingInput) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		c, err := store.GetCustomer(ctx, tx, customerID)
		if err != nil {
			return mapStoreErr(err, "customer")
		}
		mergeBilling(&c, in)
		return store.UpdateCustomer(ctx, tx, c, s.nowUTC())
	})
}

// GetCustomer returns a customer by id.
func (s *Service) GetCustomer(ctx context.Context, id string) (store.Customer, error) {
	var c store.Customer
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		c, err = store.GetCustomer(ctx, q, id)
		return
	})
	return c, mapStoreErr(err, "customer")
}

// GetPaymentByID returns a payment without tenant scoping. It is for the
// pay and return pages, which authenticate with the client secret or a
// provider reference instead of an API key.
func (s *Service) GetPaymentByID(ctx context.Context, id string) (store.Payment, error) {
	var p store.Payment
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		p, err = store.GetPayment(ctx, q, id)
		return
	})
	return p, mapStoreErr(err, "payment")
}

// FirstPollDelay is how long after a checkout starts the provider is first
// asked about it, in case the customer pays and never comes back.
const FirstPollDelay = 2 * time.Minute

// RecordCheckoutAction stores everything a later reload of the pay page needs
// from CreateCheckout: the provider order id, the next action (JSON) and when
// that checkout expires.
func (s *Service) RecordCheckoutAction(ctx context.Context, attemptID, providerOrderID string, nextAction json.RawMessage, expiresAt time.Time) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		if _, err := store.GetAttempt(ctx, tx, attemptID); err != nil {
			return mapStoreErr(err, "attempt")
		}
		now := s.nowUTC()
		return store.SetAttemptCheckout(ctx, tx, attemptID, providerOrderID, string(nextAction), expiresAt, now, now.Add(FirstPollDelay))
	})
}

// LatestOpenAttempt returns the newest attempt of the payment that is still
// waiting for the customer and has a stored checkout, or ErrNotFound.
func (s *Service) LatestOpenAttempt(ctx context.Context, paymentID string) (store.Attempt, error) {
	var a store.Attempt
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		a, err = store.LatestOpenAttempt(ctx, q, paymentID)
		return
	})
	return a, mapStoreErr(err, "attempt")
}

// RecordCheckout stores the provider order id returned by CreateCheckout.
func (s *Service) RecordCheckout(ctx context.Context, attemptID, providerOrderID string) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		a.ProviderOrderID = providerOrderID
		return store.UpdateAttempt(ctx, tx, a, s.nowUTC())
	})
}

func firstSet(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
