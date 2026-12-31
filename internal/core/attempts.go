package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

// Payment flags set by the state machine.
const (
	FlagDuplicateSuccess = "duplicate_success"
	FlagLateSuccess      = "late_success"
)

// MaxAttempts bounds the attempts of one payment. Each attempt is a checkout
// created at a provider, and the pay page makes one whenever the customer asks
// to try again: without a bound, anyone holding the pay link could create rows
// and provider calls at will.
const MaxAttempts = 30

// CreateAttempt records a new try of a payment at a provider account (status
// created). Attempts are refused on canceled and expired payments, and once the
// payment has MaxAttempts; a new attempt on a succeeded payment is allowed
// because a customer can pay twice, which ApplyAttemptSnapshot then handles as
// a double success.
func (s *Service) CreateAttempt(ctx context.Context, paymentID, providerAccountID string) (store.Attempt, error) {
	// The pre-charge rules read and may look IPs up, so they run before the
	// payment lock is taken.
	if p, err := s.GetPaymentByID(ctx, paymentID); err == nil {
		if Blocked(p) && !s.cryptoPassesBlock(ctx, p, providerAccountID) {
			return store.Attempt{}, newErr(ErrBlocked, "fraud protection refused this payment before any charge")
		}
		if block := s.prechargeCheck(ctx, p, providerAccountID); block.Flag != "" {
			s.recordPrechargeBlock(ctx, p.ID, block)
			return store.Attempt{}, &Error{Kind: ErrBlocked, Reason: BlockReason(block.Flag),
				Message: fmt.Sprintf("fraud protection refused this payment before any charge (%s)", block.Flag)}
		}
	}
	var a store.Attempt
	err := s.db.Write(ctx, func(tx store.Tx) error {
		p, err := store.GetPaymentForUpdate(ctx, tx, paymentID)
		if err != nil {
			return mapStoreErr(err, "payment")
		}
		switch state.PaymentStatus(p.Status) {
		case state.PaymentCanceled, state.PaymentExpired:
			return newErr(ErrInvalidState, "a payment that is %s cannot take new attempts", p.Status)
		}
		if why, err := refusedForCardTesting(ctx, tx, p, providerAccountID); err != nil {
			return err
		} else if why != "" {
			return &Error{Kind: ErrBlocked, Reason: "too_many_declines", Message: why}
		}
		// Counted under the payment lock, so concurrent requests cannot pass together.
		if prior, err := store.ListAttempts(ctx, tx, p.ID); err != nil {
			return err
		} else if len(prior) >= MaxAttempts {
			return newErr(ErrInvalidState, "the payment has had %d attempts; no more can be started", len(prior))
		}
		pa, err := store.GetProviderAccount(ctx, tx, providerAccountID)
		if err != nil {
			return mapStoreErr(err, "provider account")
		}
		if pa.Mode != p.Mode || pa.OrgID != p.OrgID {
			return newErr(ErrInvalid, "provider account is in another mode")
		}
		ttl, err := s.policy(ctx, tx, p.AppID, "attempt_ttl")
		if err != nil {
			return err
		}
		var minutes int64
		if err := ttl.Decode(&minutes); err != nil {
			return err
		}
		now := s.nowUTC()
		a = store.Attempt{ID: ids.New("att"), OrgID: p.OrgID, Mode: p.Mode, PaymentID: p.ID, ProviderAccountID: pa.ID,
			ProviderRef: ids.ProviderRef(), Status: string(state.AttemptCreated), FinishBy: now.Add(time.Duration(minutes) * time.Minute),
			CreatedAt: now, UpdatedAt: now}
		return store.InsertAttempt(ctx, tx, a)
	})
	return a, err
}

// Snapshot is the authoritative provider state of one attempt, as fetched by a
// connector. Amount and Currency are what the provider says it received and
// are required when Status is captured.
type Snapshot struct {
	Status                      state.AttemptStatus
	Amount                      int64
	Currency                    string
	Method, ProviderPaymentID   string
	MethodDetails               connector.PaymentMethodDetails
	Risk                        connector.PaymentRisk
	ProviderOrderID             string
	FailureCode, FailureMessage string
	// TryID, RawStatus, ThreeDS and ProviderCreatedAt describe this go at paying
	// for the try history. They do not affect the attempt.
	TryID, RawStatus, ThreeDS string
	ProviderCreatedAt         time.Time
	// Holdable marks a snapshot from a connector that holds payments as an
	// authorization Paymux captures or voids (connector.Capturer): an
	// authorized one is then decided by Paymux (see holdStep). CaptureBy is
	// when the provider acts on the hold itself (unix ms). Voided marks the
	// failed snapshot of a hold that was released, which is not a declined card.
	Holdable, Voided bool
	CaptureBy        int64
	// Fee and Net are the provider's fee and what the account keeps, as the
	// provider reports them with the payment; zero when it does not say.
	Fee, Net int64
	// FeeCurrency is the currency of Fee; empty when it is the payment's.
	FeeCurrency string
	// USDAmount is what the provider says Amount was worth in USD; zero when
	// it does not say.
	USDAmount int64
	// receipt is set when an operator recorded the money (MarkBankReceived).
	receipt *bankReceipt
}

// ApplyResult reports what ApplyAttemptSnapshot did. Changed is false when
// the snapshot was stale or a repeat and nothing was written.
type ApplyResult struct {
	Payment store.Payment
	Attempt store.Attempt
	Changed bool
	// CaptureDue says the authorization passed Paymux's checks: the caller
	// captures it at the provider and applies the captured snapshot. VoidDue
	// says the authorization is not wanted (its payment is canceled or already
	// paid) and must be voided. Both are repeated on every snapshot until it
	// settles, so a failed capture or void is retried by the poller.
	CaptureDue, VoidDue bool
}

// paymentEventFor maps an attempt status to the payment-level event it implies.
// ok is false when the status implies none.
func paymentEventFor(snap Snapshot, p store.Payment, otherOpen bool) (state.PaymentEvent, bool) {
	switch snap.Status {
	case state.AttemptPending:
		return state.EvRequiresAction, true
	case state.AttemptAuthorized:
		return state.EvProcessing, true
	case state.AttemptCaptured:
		if snap.Amount != p.Amount || snap.Currency != p.Currency {
			return state.EvSucceededMismatch, true
		}
		return state.EvSucceeded, true
	case state.AttemptFailed:
		// One failed try does not fail the payment while another is open.
		return state.EvFailed, !otherOpen
	}
	return "", false
}

func addFlag(p *store.Payment, f string) {
	if !p.HasFlag(f) {
		p.Flags = append(p.Flags, f)
	}
}

func validateSnapshot(snap *Snapshot) error {
	snap.MethodDetails = safeMethodDetails(snap.MethodDetails)
	snap.Risk = safeRisk(snap.Risk)
	if !slices.Contains(state.AllAttemptStatuses, snap.Status) {
		return newErr(ErrInvalid, "unknown attempt status %q", snap.Status)
	}
	if snap.Status == state.AttemptCaptured {
		snap.Currency = strings.ToUpper(snap.Currency)
		if _, err := money.Exponent(snap.Currency); err != nil {
			return newErr(ErrInvalid, "a captured snapshot needs a valid currency")
		}
		if snap.Amount <= 0 || snap.Amount > maxAmount {
			return newErr(ErrInvalid, "a captured snapshot needs a positive amount")
		}
	}
	return nil
}

func safeMethodDetails(in connector.PaymentMethodDetails) connector.PaymentMethodDetails {
	out := connector.PaymentMethodDetails{Bank: safeInstrumentText(in.Bank, 100), Wallet: safeInstrumentText(in.Wallet, 100)}
	if in.UPI != nil {
		if value := safeInstrumentText(in.UPI.PayerAccountType, 50); value != "" {
			out.UPI = &connector.UPIDetails{PayerAccountType: value}
		}
	}
	if in.Card != nil {
		c := *in.Card
		c.Last4 = safeLast4(c.Last4)
		c.Network = safeInstrumentText(c.Network, 64)
		c.Funding = safeInstrumentText(c.Funding, 32)
		c.Issuer = safeInstrumentText(c.Issuer, 100)
		c.SubType = safeInstrumentText(c.SubType, 32)
		c.Country = safeCountry(c.Country)
		c.Name = safeInstrumentText(c.Name, 100)
		if c.Name != "" || c.Last4 != "" || c.Network != "" || c.Funding != "" || c.Issuer != "" || c.Country != "" ||
			c.International != nil || c.EMI != nil || c.SubType != "" {
			out.Card = &c
		}
	}
	return out
}

// safeRisk drops any risk value that is out of range or malformed.
func safeRisk(in connector.PaymentRisk) connector.PaymentRisk {
	out := connector.PaymentRisk{
		City:              safeInstrumentText(in.City, 100),
		Region:            safeInstrumentText(in.Region, 100),
		Country:           safeCountry(in.Country),
		PostalCode:        safeInstrumentText(in.PostalCode, 20),
		AddressCheck:      safeInstrumentText(in.AddressCheck, 32),
		PostalCheck:       safeInstrumentText(in.PostalCheck, 32),
		CVVCheck:          safeInstrumentText(in.CVVCheck, 32),
		ThreeDSecure:      in.ThreeDSecure,
		AuthorizationCode: safeInstrumentText(in.AuthorizationCode, 32),
	}
	if in.Score != nil && *in.Score >= 0 && *in.Score <= 100 {
		out.Score = in.Score
	}
	if addr, err := netip.ParseAddr(strings.TrimSpace(in.IPAddress)); err == nil {
		out.IPAddress = addr.String()
	}
	return out
}

// mergedRisk folds next into the stored risk JSON. changed is false when that
// would write nothing new.
func mergedRisk(stored string, next connector.PaymentRisk) (raw string, changed bool) {
	var current connector.PaymentRisk
	if stored != "" {
		if err := json.Unmarshal([]byte(stored), &current); err != nil {
			current = connector.PaymentRisk{}
		}
	}
	merged := current.Merge(next)
	if merged.Empty() {
		return stored, false
	}
	before, errBefore := json.Marshal(current)
	after, errAfter := json.Marshal(merged)
	if errBefore != nil || errAfter != nil || string(before) == string(after) {
		return stored, false
	}
	return string(after), true
}

func safeCountry(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if len(value) != 2 || value[0] < 'A' || value[0] > 'Z' || value[1] < 'A' || value[1] > 'Z' {
		return ""
	}
	return value
}

func safeInstrumentText(value string, max int) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > max || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return ""
	}
	return value
}

func safeLast4(value string) string {
	if len(value) != 4 {
		return ""
	}
	for i := range value {
		if value[i] < '0' || value[i] > '9' {
			return ""
		}
	}
	return value
}

// ApplyAttemptSnapshot moves an attempt, and through it its payment, to the
// provider state in snap. It is idempotent: stale and repeated snapshots
// change nothing. All effects (attempt and payment rows, version bump, ledger
// entries, events, refund and job for auto-refunds) commit in one transaction.
func (s *Service) ApplyAttemptSnapshot(ctx context.Context, attemptID string, snap Snapshot) (ApplyResult, error) {
	if err := validateSnapshot(&snap); err != nil {
		return ApplyResult{}, err
	}
	s.recordTry(ctx, attemptID, snap)
	hist := s.loadDeclineHistory(ctx, attemptID)
	ipc := s.loadIPCheck(ctx, attemptID, snap)
	var res ApplyResult
	var alerts []notify.Alert
	err := s.db.Write(ctx, func(tx store.Tx) error {
		res, alerts = ApplyResult{}, nil
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		p, err := store.GetPaymentForUpdate(ctx, tx, a.PaymentID)
		if err != nil {
			return mapStoreErr(err, "payment")
		}
		if a, err = store.GetAttempt(ctx, tx, attemptID); err != nil { // re-read under the payment lock
			return err
		}
		res.Payment, res.Attempt = p, a

		ao := state.AttemptNext(state.AttemptStatus(a.Status), snap.Status)
		if ao.Action == state.Apply && a.Status == string(state.AttemptFailed) && snap.Status == state.AttemptAuthorized &&
			(snap.ProviderPaymentID == "" || snap.ProviderPaymentID == a.ProviderPaymentID) {
			// Only another try reopens a failed attempt: the try that failed
			// reported authorized before it failed, and that report may arrive late.
			ao.Action = state.Ignore
		}
		switch ao.Action {
		case state.Reject:
			return newErr(ErrInvalidState, "attempt cannot move from %s to %s", a.Status, snap.Status)
		case state.Ignore:
			// A repeated provider snapshot may be richer than the webhook that
			// first settled the attempt, and a risk score often arrives after it.
			// Enrich display-safe details without replaying ledger entries, events
			// or payment transitions.
			enriched := false
			// A later try on a settled attempt (another card on a checkout the
			// provider keeps open) is in the try history; it must not overwrite
			// the details of the payment that settled the attempt.
			sameTry := snap.ProviderPaymentID == "" || a.ProviderPaymentID == "" || snap.ProviderPaymentID == a.ProviderPaymentID
			if sameTry && (a.MethodDetails == "" || a.MethodDetails == "{}") && !snap.MethodDetails.Empty() {
				raw, marshalErr := json.Marshal(snap.MethodDetails)
				if marshalErr != nil {
					return marshalErr
				}
				a.MethodDetails = string(raw)
				a.Method = firstNonEmpty(snap.Method, a.Method)
				enriched = true
			}
			// The card's issuing country can come only with a later look (a
			// webhook without the card's BIN, then a fetch).
			if raw, changed := withCardFilled(a.MethodDetails, snap.MethodDetails); sameTry && changed {
				a.MethodDetails = raw
				enriched = true
			}
			if raw, changed := mergedRisk(a.RiskDetails, snap.Risk); sameTry && changed {
				a.RiskDetails = raw
				enriched = true
			}
			// A provider often knows its fee only after the capture, so a later
			// look at the same paid try fills it in.
			if sameTry && a.Status == string(state.AttemptCaptured) && snap.Status == state.AttemptCaptured {
				if err := recordProviderMoney(ctx, tx, a.ID, snap); err != nil {
					return err
				}
			}
			if isDecline(snap) {
				if err := s.guardDeclines(ctx, tx, &p, a.ID, hist, &alerts); err != nil {
					return err
				}
				res.Payment = p
			}
			held, err := s.holdStep(ctx, tx, &p, a, snap, hist, ipc, &alerts, &res)
			if err != nil {
				return err
			}
			if held {
				res.Payment, res.Changed = p, true
			}
			if enriched {
				if err := store.UpdateAttempt(ctx, tx, a, s.nowUTC()); err != nil {
					return err
				}
				if err := s.markRiskCheckedIfScored(ctx, tx, a); err != nil {
					return err
				}
				res.Attempt, res.Changed = a, true
			}
			// A capture confirmed before (a webhook while the approval was
			// being written) still finishes an approval waiting for it.
			approved, err := s.finishPendingApproval(ctx, tx, &p, &alerts)
			if approved {
				res.Payment, res.Changed = p, true
			}
			return err
		}
		now := s.nowUTC()
		res.Changed = true

		attempts, err := store.ListAttempts(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		otherOpen, awaitsTransfer, otherAuthorized := false, false, false
		for _, o := range attempts {
			switch state.AttemptStatus(o.Status) {
			case state.AttemptCreated, state.AttemptPending, state.AttemptAuthorized:
				otherOpen = otherOpen || o.ID != a.ID
			}
			if o.ID != a.ID && o.Status == string(state.AttemptAuthorized) {
				otherAuthorized = true
			}
			if o.ID != a.ID && o.Status == string(state.AttemptCreated) && !awaitsTransfer {
				pa, err := store.GetProviderAccount(ctx, tx, o.ProviderAccountID)
				if err != nil {
					return err
				}
				awaitsTransfer = isManual(pa.Connector)
			}
		}

		a.Status = string(snap.Status)
		a.Method = firstNonEmpty(snap.Method, a.Method)
		if !snap.MethodDetails.Empty() {
			if raw, err := json.Marshal(snap.MethodDetails); err == nil {
				a.MethodDetails = string(raw)
			}
		}
		if snap.Status == state.AttemptCaptured && !snap.Risk.Empty() {
			// The risk of the try that paid, not a merge with declined tries before it.
			if raw, err := json.Marshal(snap.Risk); err == nil {
				a.RiskDetails = string(raw)
			}
		} else if raw, changed := mergedRisk(a.RiskDetails, snap.Risk); changed {
			a.RiskDetails = raw
		}
		a.ProviderPaymentID = firstNonEmpty(snap.ProviderPaymentID, a.ProviderPaymentID)
		a.ProviderOrderID = firstNonEmpty(snap.ProviderOrderID, a.ProviderOrderID)
		if snap.Status == state.AttemptFailed {
			a.FailureCode, a.FailureMessage = snap.FailureCode, snap.FailureMessage
		} else if snap.Status == state.AttemptAuthorized {
			a.FailureCode, a.FailureMessage = "", "" // another card was authorized after a decline
		}
		if snap.Status == state.AttemptCaptured {
			if err := recordProviderMoney(ctx, tx, a.ID, snap); err != nil {
				return err
			}
			a.AmountReceived, a.CurrencyReceived = snap.Amount, snap.Currency
			a.FailureCode, a.FailureMessage = "", ""
			paidAt := now
			if snap.receipt != nil {
				paidAt = snap.receipt.at // typed in later than the money came
			}
			if err := store.InsertLedgerEntry(ctx, tx, store.LedgerEntry{ID: ids.New("led"), OrgID: p.OrgID, Mode: p.Mode,
				Kind: "charge", Amount: snap.Amount, Currency: snap.Currency, PaymentID: p.ID, AttemptID: a.ID, OccurredAt: paidAt}); err != nil {
				return err
			}
		}

		if rc := snap.receipt; rc != nil {
			a.ReceivedOn = rc.receivedOn
			if err := audit.Record(ctx, tx, audit.Entry{OrgID: p.OrgID, Actor: rc.actor, Action: "payment.bank_received", Target: p.ID,
				After: map[string]any{"amount": snap.Amount, "currency": snap.Currency, "utr": snap.ProviderPaymentID, "received_on": rc.receivedOn}}); err != nil {
				return err
			}
		}

		prevStatus := p.Status
		ev, haveEvent := paymentEventFor(snap, p, otherOpen)
		if haveEvent {
			po := state.PaymentNext(state.PaymentStatus(p.Status), ev)
			// The risk rules are for buyers at a checkout; an operator vouches for a receipt.
			if po.Action == state.Apply && po.Next == state.PaymentSucceeded && snap.receipt == nil {
				reason, err := s.reviewReason(ctx, tx, p, snap, hist, ipc)
				if err != nil {
					return err
				}
				if reason != "" {
					po = state.PaymentOutcome{Action: state.Apply, Next: state.PaymentNeedsReview, Late: po.Late, Reason: reason}
				}
			}
			switch po.Action {
			case state.Apply:
				if err := s.applyPaymentTransition(ctx, tx, &p, a.ID, ev, po, snap, now, &alerts); err != nil {
					return err
				}
			case state.Duplicate:
				a.Duplicate = true
				if err := s.handleDuplicate(ctx, tx, &p, a, snap, now, &alerts); err != nil {
					return err
				}
			}
		}
		if snap.Status == state.AttemptFailed && p.Status == string(state.PaymentProcessing) && awaitsTransfer && !otherAuthorized {
			// An invoice the buyer tried to pay online: nothing is being processed
			// any more, and it is open again to a transfer, another try or a cancel.
			p.Status = string(state.PaymentRequiresAction)
			if err := store.UpdatePayment(ctx, tx, &p, now); err != nil {
				return err
			}
		}
		if isDecline(snap) {
			if err := s.guardDeclines(ctx, tx, &p, a.ID, hist, &alerts); err != nil {
				return err
			}
		}
		if _, err := s.holdStep(ctx, tx, &p, a, snap, hist, ipc, &alerts, &res); err != nil {
			return err
		}
		if err := store.UpdateAttempt(ctx, tx, a, now); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return errProviderPaymentBound
			}
			return err
		}
		if err := s.markRiskCheckedIfScored(ctx, tx, a); err != nil {
			return err
		}
		if s.onPaymentSucceeded != nil && prevStatus != string(state.PaymentSucceeded) &&
			p.Status == string(state.PaymentSucceeded) && !a.Duplicate {
			if err := s.onPaymentSucceeded(context.WithValue(ctx, alertSinkKey{}, &alerts), tx, p, a); err != nil {
				return err
			}
		}
		// The capture an operator's approval waited for: finish the approval.
		if _, err := s.finishPendingApproval(ctx, tx, &p, &alerts); err != nil {
			return err
		}
		res.Payment, res.Attempt = p, a
		return nil
	})
	if errors.Is(err, errProviderPaymentBound) {
		// Another attempt of the account settled this provider payment first, in
		// a transaction that committed after our read check. Nothing of ours was
		// written: the snapshot is not this attempt's, as when that check rejects it.
		slog.Warn("core: the provider payment already settles another attempt; snapshot ignored", "attempt", attemptID,
			"provider_payment", snap.ProviderPaymentID)
		return s.unchanged(ctx, attemptID)
	}
	if err == nil {
		s.raise(ctx, alerts)
	}
	return res, err
}

// errProviderPaymentBound means the unique index on a captured attempt's
// provider payment refused the write.
var errProviderPaymentBound = errors.New("core: provider payment already bound to another attempt")

// unchanged reports an attempt and its payment as they are stored.
func (s *Service) unchanged(ctx context.Context, attemptID string) (ApplyResult, error) {
	var res ApplyResult
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		if res.Attempt, err = store.GetAttempt(ctx, q, attemptID); err != nil {
			return err
		}
		res.Payment, err = store.GetPayment(ctx, q, res.Attempt.PaymentID)
		return
	})
	return res, mapStoreErr(err, "attempt")
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// applyPaymentTransition writes an Apply outcome: status, amount received,
// flags, version bump and the matching payment.* event.
func (s *Service) applyPaymentTransition(ctx context.Context, tx store.Tx, p *store.Payment, attemptID string,
	ev state.PaymentEvent, po state.PaymentOutcome, snap Snapshot, now time.Time, alerts *[]notify.Alert) error {
	from := p.Status
	p.Status = string(po.Next)
	// The attempt row is written after this event, so carry its provider id here.
	if snap.ProviderPaymentID != "" && (p.ProviderPaymentID == "" || ev == state.EvSucceeded || ev == state.EvSucceededMismatch) {
		p.ProviderPaymentID = snap.ProviderPaymentID
	}
	if ev == state.EvSucceeded || ev == state.EvSucceededMismatch {
		p.AmountReceived = snap.Amount
	}
	// A provider may keep its checkout open after a decline that failed the
	// payment: a success there before the payment's expiry is not late.
	if po.Late && !(from == string(state.PaymentFailed) && now.Before(p.ExpiresAt)) {
		addFlag(p, FlagLateSuccess)
	}
	if po.Reason != "" {
		addFlag(p, po.Reason)
	}
	if err := store.UpdatePayment(ctx, tx, p, now); err != nil {
		return err
	}
	if po.Next == state.PaymentNeedsReview {
		sev, msg := notify.SeverityWarning, fmt.Sprintf("Payment %s needs review: the provider reports %d %s but %d %s was expected. Check it in the dashboard.",
			p.ID, snap.Amount, snap.Currency, p.Amount, p.Currency)
		switch po.Reason {
		case state.ReasonSuccessAfterCancel:
			sev, msg = notify.SeverityCritical, fmt.Sprintf("Payment %s was paid (%d %s) after the app canceled it. It needs review and is never refunded automatically.",
				p.ID, snap.Amount, snap.Currency)
		case FlagDeclinedCards, FlagCardTesting:
			msg = fmt.Sprintf("Payment %s was paid after several declined cards, a sign of card testing. Check the card tries, then approve it or refund it.", p.ID)
		case FlagCustomerBlocked:
			msg = fmt.Sprintf("Payment %s was paid by a blocked customer. Check it, then approve it or refund it.", p.ID)
		case FlagRefundHistory:
			msg = fmt.Sprintf("Payment %s was paid by a customer whose earlier payments were refunded or disputed. Check them, then approve it or refund it.", p.ID)
		}
		*alerts = append(*alerts, notify.Alert{Severity: sev, Kind: "payment.needs_review", Message: msg,
			Refs: map[string]string{"payment": p.ID, "attempt": attemptID, "app": p.AppID, "reason": po.Reason}})
	}
	if p.Status == string(state.PaymentFailed) {
		return s.emitPaymentFailed(ctx, tx, *p, po.Reason, attemptID, snap.FailureCode, snap.FailureMessage)
	}
	return s.emitPayment(ctx, tx, "payment."+p.Status, *p, po.Reason, attemptID)
}

// handleDuplicate deals with a second successful attempt on a succeeded
// payment, following the duplicate_payment_action setting.
func (s *Service) handleDuplicate(ctx context.Context, tx store.Tx, p *store.Payment, extra store.Attempt, snap Snapshot, now time.Time, alerts *[]notify.Alert) error {
	addFlag(p, FlagDuplicateSuccess)
	if err := store.UpdatePayment(ctx, tx, p, now); err != nil {
		return err
	}
	v, err := s.policy(ctx, tx, p.AppID, "duplicate_payment_action")
	if err != nil {
		return err
	}
	var action string
	if err := json.Unmarshal(v.Raw, &action); err != nil {
		return err
	}
	pa, err := store.GetProviderAccount(ctx, tx, extra.ProviderAccountID)
	if err != nil {
		return err
	}
	// Paymux cannot send a bank transfer back: an operator does.
	if action == "auto_refund" && !isManual(pa.Connector) {
		// A full refund of the EXTRA attempt only. The duplicate is not a
		// supply, so it gets no invoice and its refund no credit note.
		_, err := s.insertRefund(ctx, tx, *p, extra, snap.Amount, "duplicate_payment", "system", "", audit.System)
		if err == nil {
			*alerts = append(*alerts, notify.Alert{Severity: notify.SeverityInfo, Kind: "payment.duplicate_refunded",
				Message: fmt.Sprintf("Payment %s was paid twice; the extra %d %s is being refunded automatically.", p.ID, snap.Amount, snap.Currency),
				Refs:    map[string]string{"payment": p.ID, "attempt": extra.ID, "app": p.AppID}})
		}
		return err
	}
	// An operator refunds the extra attempt from the dashboard.
	*alerts = append(*alerts, notify.Alert{Severity: notify.SeverityWarning, Kind: "payment.duplicate_success",
		Message: fmt.Sprintf("Payment %s was paid twice (extra %d %s). Refund the extra attempt from the dashboard.", p.ID, snap.Amount, snap.Currency),
		Refs:    map[string]string{"payment": p.ID, "attempt": extra.ID, "app": p.AppID}})
	return s.emitPayment(ctx, tx, "payment.needs_review", *p, FlagDuplicateSuccess, extra.ID)
}

// RecordAttemptRisk saves a risk review fetched for an attempt and marks the
// attempt checked, even when the review is empty. It touches nothing else: no
// status, ledger entry, event or payment transition.
func (s *Service) RecordAttemptRisk(ctx context.Context, attemptID string, risk connector.PaymentRisk) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		if raw, changed := mergedRisk(a.RiskDetails, safeRisk(risk)); changed {
			a.RiskDetails = raw
		}
		return store.SetAttemptRiskChecked(ctx, tx, a.ID, a.RiskDetails, s.nowUTC())
	})
}

// SaveAttemptUSD keeps what the provider says the attempt's payment was worth in
// USD, 0 when it names nothing. Nothing else of the attempt changes.
func (s *Service) SaveAttemptUSD(ctx context.Context, attemptID string, usd int64) error {
	return s.db.Write(ctx, func(tx store.Tx) error { return store.SetAttemptUSDAmount(ctx, tx, attemptID, max(usd, 0)) })
}

// SaveAttemptRisk saves a review fetched when a payment arrives. Without a score
// the attempt stays unchecked, so the backfill asks the provider again later.
func (s *Service) SaveAttemptRisk(ctx context.Context, attemptID string, risk connector.PaymentRisk) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		raw, changed := mergedRisk(a.RiskDetails, safeRisk(risk))
		if !changed {
			return nil
		}
		a.RiskDetails = raw
		if err := s.markRiskCheckedIfScored(ctx, tx, a); err != nil {
			return err
		}
		return store.SetAttemptRiskDetails(ctx, tx, a.ID, a.RiskDetails)
	})
}

// SaveAttemptCardCountry fills in the attempt's card from details fetched
// after the payment arrived: the whole card when the attempt kept none, else
// its issuing country when the card has none. Nothing else of the attempt
// changes.
func (s *Service) SaveAttemptCardCountry(ctx context.Context, attemptID string, details connector.PaymentMethodDetails) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		a, err := store.GetAttempt(ctx, tx, attemptID)
		if err != nil {
			return mapStoreErr(err, "attempt")
		}
		raw, changed := withCardFilled(a.MethodDetails, details)
		if !changed {
			return nil
		}
		return store.SetAttemptMethodDetails(ctx, tx, a.ID, raw)
	})
}

// withCardFilled returns the stored method details with what fresh adds about
// the card, and whether that changed them: the whole card when none is stored
// (a wallet payment once kept none), else the issuing country when the stored
// card has none and fresh names a valid one.
func withCardFilled(stored string, fresh connector.PaymentMethodDetails) (string, bool) {
	card := safeMethodDetails(connector.PaymentMethodDetails{Card: fresh.Card}).Card
	if card == nil {
		return stored, false
	}
	var d connector.PaymentMethodDetails
	if strings.TrimSpace(stored) != "" && json.Unmarshal([]byte(stored), &d) != nil {
		return stored, false
	}
	switch {
	case d.Card == nil && d.Bank == "" && d.UPI == nil:
		d.Card = card
	case d.Card != nil && d.Card.Country == "" && card.Country != "":
		d.Card.Country = card.Country
	default:
		return stored, false
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return stored, false
	}
	return string(raw), true
}

// markRiskCheckedIfScored spares the backfill a fetch: the provider has already
// finished scoring this attempt.
func (s *Service) markRiskCheckedIfScored(ctx context.Context, tx store.Tx, a store.Attempt) error {
	var r connector.PaymentRisk
	if err := json.Unmarshal([]byte(a.RiskDetails), &r); err != nil || r.Score == nil {
		return nil
	}
	return store.SetAttemptRiskChecked(ctx, tx, a.ID, a.RiskDetails, s.nowUTC())
}

// recordProviderMoney keeps the USD worth and the fee a provider reported with
// a captured payment, unless it reported none. A settlement's fee, once attached, is
// exact and is kept instead.
func recordProviderMoney(ctx context.Context, tx store.Tx, attemptID string, snap Snapshot) error {
	if snap.USDAmount > 0 {
		if err := store.SetAttemptUSDAmount(ctx, tx, attemptID, snap.USDAmount); err != nil {
			return err
		}
	}
	// What a provider's amount includes (the buyer's tax, say) differs, so
	// the net is only what the provider states, never the amount less the fee.
	if snap.Fee <= 0 {
		return nil
	}
	return store.SetAttemptProviderFee(ctx, tx, attemptID, snap.Fee, snap.FeeCurrency, snap.Net)
}
