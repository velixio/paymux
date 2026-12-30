package dashboard

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// glanceView is the row of tiles at the top of the payment page.
type glanceView struct {
	LastFailure, LastFailureTone string
	Tries, TriesTone             string
	RiskText, RiskTone           string
	Webhooks, WebhooksTone       string
	Received                     string
	// PaidWith is the instrument of the try that paid, or else of the latest
	// try; PaidWithNote its 3D Secure result.
	PaidWith, PaidWithNote string
	// WebhooksFailing counts deliveries that failed and can be retried.
	WebhooksFailing int
}

// timelineItem is one step of the payment's timeline: what happened, a
// detail, and who did it. System rows stay hidden until "All events" is
// opened.
type timelineItem struct {
	Kind, At, Title, Meta, By, Tone string
	// Icon names the step's symbol in the page's icon sprite.
	Icon   string
	System bool
	Try    *tryRow
	Refund *refundRow
	// Group holds the declined tries a "declines" row stands for.
	Group []timelineItem

	when time.Time
}

// webhookRow is one event the payment sent to the app's endpoints.
type webhookRow struct {
	At string
	*webhookGroup
}

// tryRow is one go at the provider. Fields the provider did not send stay empty.
type tryRow struct {
	Card, Bank, Name, ThreeDS, ThreeDSTone    string
	Declined                                  bool
	FailureCode, Provider, OrderID, PaymentID string
	AttemptID, ProviderRef, Status, Method    string
	TryID                                     string
	MethodMeta                                string
	// Reason is the provider's own words for a failed try, shown under it.
	Reason    string
	Duplicate bool
	Risk      *riskView
}

// webhookGroup is one event and where it went. SendCount is what "Redeliver to
// all" will send right now.
type webhookGroup struct {
	EventID, EventType string
	Targets            []webhookTarget
	SendCount          int
	// Failing opens the group on the page; Summary stands for it when closed.
	Failing bool
	Summary string
	Tone    string
}

type webhookTarget struct {
	DeliveryID, Endpoint, Result, Tone, NextTry, Error string
	New, CanRetry                                      bool

	// history marks a delivery to an endpoint that can no longer be sent to.
	history    bool
	endpointID string
}

// timelineData is everything the page's timeline and tiles are built from.
type timelineData struct {
	Payment    store.Payment
	Attempts   []store.Attempt
	Tries      []store.ProviderPaymentAttempt
	Ledger     []store.LedgerEntry
	Refunds    []store.Refund
	Events     []store.EventRow
	Deliveries []store.DeliveryListRow
	// Targets holds outbound.ResendTargets of each event, by event ID.
	Targets map[string][]outbound.ResendTarget
	// Provider names provider accounts, by account ID.
	Provider map[string]string
	// ProviderBrand is the provider's own name ("Whop"), by account ID.
	ProviderBrand map[string]string
	// Audit is the audit log of the payment (rows whose target is its ID).
	// Users names dashboard users, by user ID; nil when the viewer may not
	// read the audit log, and then a user reads as unknownActor.
	Audit   []store.AuditRow
	Users   map[string]string
	FmtTime func(time.Time) string
}

const (
	toneNone = "none"
	tonePass = "pass"
	toneFail = "fail"
	toneWarn = "warn"
)

// unknownActor reads for a user the viewer may not name.
const unknownActor = "a team member"

// who names an actor of the audit log for the "by" of a timeline row.
func (in timelineData) who(actorType, actorID string) string {
	switch actorType {
	case "user":
		if email := in.Users[actorID]; email != "" {
			return email
		}
		if in.Users != nil && actorID != "" {
			return actorID
		}
		return unknownActor
	case "api_key":
		return "your app (API)"
	}
	return "system"
}

// refundBy names who started a refund.
func (in timelineData) refundBy(rf store.Refund) string {
	switch rf.InitiatedBy {
	case "dashboard":
		return in.who("user", rf.Actor)
	case "mcp":
		if u := in.who("user", rf.Actor); u != unknownActor {
			return "via MCP (" + u + ")"
		}
		return "via MCP"
	case "api":
		return "your app (API)"
	case "provider":
		return "the provider's dashboard"
	}
	return "system"
}

// reviewWhy says in words why a payment went to review. reason is the
// payment.needs_review event's reason, usually one of core's review flags.
func reviewWhy(reason string) string {
	switch reason {
	case "vpn":
		return "Paid from, or checkout opened from, a VPN, proxy or Tor IP"
	case "ip_mismatch":
		return "Paid from an IP that never opened checkout"
	case "country_mismatch":
		return "IP country differs from the billing country"
	case "address_mismatch":
		return "Card billing country differs from the billing address"
	case "declined_cards":
		return "Other cards were declined before this one paid"
	case "card_testing":
		return "Card testing: several cards were declined on it"
	case "customer_blocked":
		return "The customer is blocked"
	case "refund_history":
		return "This customer or email has refunded or disputed payments before"
	case "capture_refused":
		return "The provider refused the capture"
	case "":
		return ""
	}
	return humanWords(reason)
}

// eventSteps names the events that are a step of the payment's life; others
// show only under "All events" unless they sent a webhook.
var eventSteps = map[string]struct{ title, tone string }{
	"payment.processing":         {"Processing", toneNone},
	"payment.requires_action":    {"Waiting for the buyer", toneNone},
	"payment.succeeded":          {"Succeeded", tonePass},
	"payment.needs_review":       {"Under review", toneWarn},
	"payment.failed":             {"Failed", toneFail},
	"payment.canceled":           {"Canceled", toneNone},
	"payment.expired":            {"Expired", toneNone},
	"payment.risk_blocked":       {"Blocked before charge", toneFail},
	"payment.card_testing":       {"Stopped for card testing", toneFail},
	"payment.duplicate_success":  {"Paid twice", toneWarn},
	"payment.duplicate_refunded": {"Extra payment refunded", toneNone},
}

// auditSteps names what an operator (or Paymux) did to the payment.
var auditSteps = map[string]struct{ title, tone string }{
	"payment.approve":           {"Approved", tonePass},
	"payment.approve_requested": {"Approved, waiting for the provider to confirm the capture", tonePass},
	"payment.reject":            {"Rejected and voided", toneFail},
	"payment.cancel":            {"Canceled", toneNone},
	"payment.fraud_mark":        {"Tagged as fraud", toneFail},
	"payment.fraud_unmark":      {"Fraud tag removed", toneNone},
	"payment.risk_block":        {"Blocked before charge", toneFail},
	"payment.risk_allow":        {"Checkout allowed", tonePass},
}

// eventReason reads the reason an event's data gives, "" when none.
func eventReason(data []byte) string {
	var d struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(data, &d)
	return d.Reason
}

// allTries is every try in time order, plus a stand-in for each attempt with an
// outcome but no try: a checkout error, or a payment from before tries were kept.
func allTries(in timelineData) []store.ProviderPaymentAttempt {
	out := append([]store.ProviderPaymentAttempt(nil), in.Tries...)
	hasTry := map[string]bool{}
	for _, t := range in.Tries {
		hasTry[t.AttemptID] = true
	}
	for _, a := range in.Attempts {
		if hasTry[a.ID] {
			continue
		}
		switch a.Status {
		case string(state.AttemptFailed), string(state.AttemptCaptured), string(state.AttemptAuthorized):
		default:
			continue
		}
		at := a.UpdatedAt
		if at.IsZero() {
			at = a.CreatedAt
		}
		out = append(out, store.ProviderPaymentAttempt{ProviderAccountID: a.ProviderAccountID, ProviderPaymentID: a.ProviderPaymentID,
			AttemptID: a.ID, ProviderOrderID: a.ProviderOrderID, Status: a.Status, Method: a.Method, FailureCode: a.FailureCode,
			FailureMessage: a.FailureMessage, CreatedAt: at, MethodDetails: a.MethodDetails, RiskDetails: a.RiskDetails})
	}
	// The table keeps some providers' own wording; everything here reads meaning.
	for i := range out {
		out[i].Status = string(state.TryStatus(out[i].Status))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// noTries reports that nobody has tried to pay: a checkout alone is not a try.
func noTries(in timelineData) bool { return len(allTries(in)) == 0 }

// shownFailureCode drops the code ToSnapshot fills in from the status, which
// says nothing beyond "it failed".
func shownFailureCode(code string) string {
	if code == string(state.AttemptFailed) {
		return ""
	}
	return code
}

const noReason = "No reason given"

func tryFailureReason(t store.ProviderPaymentAttempt) string {
	if t.FailureMessage != "" {
		return t.FailureMessage
	}
	if t.ThreeDS == connector.ThreeDSFailed {
		return "3D Secure failed"
	}
	if code := shownFailureCode(t.FailureCode); code != "" {
		return humanWords(code)
	}
	return noReason
}

func humanWords(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func methodLabel(method string) string {
	switch method {
	case "":
		return ""
	case "upi":
		return "UPI"
	case "emi":
		return "EMI"
	}
	return humanWords(method)
}

// tryInstrument reads what was paid with: what we have, or just the method.
func tryInstrument(method, details string) (card, bank, name string) {
	var d connector.PaymentMethodDetails
	if json.Unmarshal([]byte(details), &d) != nil {
		return methodLabel(method), "", ""
	}
	if c := d.Card; c != nil {
		card = humanWords(c.Network)
		if c.Last4 != "" {
			card = strings.TrimSpace(card + " •••• " + c.Last4)
		}
		if card == "" {
			card = "Card"
		}
		return card, c.Issuer, c.Name
	}
	if d.Wallet != "" {
		return d.Wallet, d.Bank, ""
	}
	return methodLabel(method), d.Bank, ""
}

func (in timelineData) providerName(accountID string) string {
	if name := in.Provider[accountID]; name != "" {
		return name
	}
	return accountID
}

// authorizedLabel words an authorized try. The bank has approved it and no money
// has moved, which "Authorized" alone does not say. Paymux captures only a hold
// with a deadline (Payment.CaptureBy); any other is the provider's to finish.
func (in timelineData) authorizedLabel(accountID string) string {
	switch state.PaymentStatus(in.Payment.Status) {
	case state.PaymentSucceeded: // paid, by another try or by a report still to come
		return "Authorized"
	case state.PaymentNeedsReview:
		return "Authorized, not charged yet"
	case state.PaymentCreated, state.PaymentRequiresAction, state.PaymentProcessing:
		if in.Payment.CaptureBy > 0 {
			return "Authorized, not charged yet"
		}
		return "Authorized, not charged yet, waiting for " + firstNonEmpty(in.ProviderBrand[accountID], in.providerName(accountID))
	}
	return "Authorized, not charged"
}

func (in timelineData) tryItem(t store.ProviderPaymentAttempt) timelineItem {
	row := &tryRow{FailureCode: shownFailureCode(t.FailureCode), Provider: in.providerName(t.ProviderAccountID),
		OrderID: t.ProviderOrderID, PaymentID: t.ProviderPaymentID, AttemptID: t.AttemptID,
		Risk: tryRiskView(t.RiskDetails, t.Status, t.ThreeDS)}
	row.Card, row.Bank, row.Name = tryInstrument(t.Method, t.MethodDetails)
	row.Status, row.Method, row.TryID = t.Status, t.Method, t.TryID
	_, row.MethodMeta = paymentMethodSummary(store.Attempt{MethodDetails: t.MethodDetails})
	for _, a := range in.Attempts {
		if a.ID == t.AttemptID {
			row.ProviderRef, row.Duplicate = a.ProviderRef, a.Duplicate
		}
	}
	switch t.ThreeDS {
	case connector.ThreeDSPassed:
		row.ThreeDS, row.ThreeDSTone = "3D Secure", tonePass
	case connector.ThreeDSFailed:
		row.ThreeDS, row.ThreeDSTone = "3D Secure", toneFail
	case connector.ThreeDSNotVerified:
		row.ThreeDS, row.ThreeDSTone = "3D Secure not verified", toneNone
	}
	// The provider charged (or declined) it; an operator's approval of a held
	// payment is its own row.
	item := timelineItem{Kind: "try", At: in.FmtTime(t.CreatedAt), Try: row, By: row.Provider, when: t.CreatedAt, Tone: toneNone}
	switch t.Status {
	case string(state.AttemptFailed):
		item.Tone = toneFail
		// Only a provider's stated reason makes it a decline: a failure we know
		// nothing about, or an error before the bank, must not read as one.
		row.Declined = t.ThreeDS != connector.ThreeDSFailed && t.FailureCode != "checkout_error" &&
			(t.FailureMessage != "" || row.FailureCode != "")
		// The title stays short; the provider's sentence goes on a line of its own.
		switch reason := tryFailureReason(t); {
		case t.ThreeDS == connector.ThreeDSFailed:
			item.Title = "3D Secure failed"
		case row.Declined:
			item.Title, row.Reason = "Declined", reason
		default:
			item.Title = "Payment failed"
			if reason != noReason {
				row.Reason = reason
			}
		}
	case string(state.AttemptCaptured):
		item.Title, item.Tone = "Captured", tonePass
	case string(state.AttemptAuthorized):
		item.Title, item.Tone = in.authorizedLabel(t.ProviderAccountID), tonePass
		row.Status = strings.ToLower(item.Title[:1]) + item.Title[1:]
	default:
		item.Title = "In progress"
		if attemptDisplayStatus(store.Attempt{Status: t.Status}, in.Payment) == "expired" {
			item.Title, row.Status = "Expired", "expired"
		}
	}
	return item
}

// endpointLabel names an endpoint by its host. The rest of its URL can hold a
// secret, and this page doesn't need settings access to read.
func endpointLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "Endpoint"
	}
	return u.Host
}

// urlPastHost matches a URL, capturing the scheme and host to keep of it.
var urlPastHost = regexp.MustCompile(`(https?://)(?:[^\s"'/?#@]*@)?([^\s"'/?#]*)[^\s"']*`)

func (in timelineData) targetRow(t outbound.ResendTarget) webhookTarget {
	row := webhookTarget{DeliveryID: t.DeliveryID, Endpoint: endpointLabel(t.URL), Error: urlPastHost.ReplaceAllString(t.LastError, "$1$2"), New: t.New, Tone: toneNone, endpointID: t.EndpointID}
	failedBefore := t.LastStatus != 0 || t.LastError != ""
	switch {
	case t.New:
		row.Result = "Not sent"
	case t.InFlight:
		row.Result = "Sending"
	case t.Status == "delivered":
		row.Tone, row.Result = tonePass, statusOr(t.LastStatus, "Delivered")
	case t.Status == "pending" && !failedBefore:
		row.Result = "Queued"
	default:
		row.Tone, row.Result, row.CanRetry = toneFail, statusOr(t.LastStatus, "Failed"), true
		if t.Status == "pending" {
			row.NextTry = in.FmtTime(t.NextAttemptAt)
		}
	}
	return row
}

func statusOr(status int, fallback string) string {
	if status == 0 {
		return fallback
	}
	return fmt.Sprintf("%d", status)
}

// webhookRows lists where an event went: the endpoints it can be sent to now,
// then deliveries to endpoints since disabled or deleted, which stay on record.
func (in timelineData) webhookRows(eventID string) []webhookTarget {
	var rows []webhookTarget
	current := map[string]bool{}
	for _, t := range in.Targets[eventID] {
		current[t.EndpointID] = true
		rows = append(rows, in.targetRow(t))
	}
	for _, d := range in.Deliveries {
		if d.EventID != eventID || current[d.EndpointID] {
			continue
		}
		row := in.targetRow(outbound.ResendTarget{DeliveryID: d.DeliveryID, EndpointID: d.EndpointID, URL: d.EndpointURL, Status: d.Status, LastStatus: d.LastStatus, LastError: d.LastError})
		row.CanRetry, row.NextTry, row.history = false, "", true
		rows = append(rows, row)
	}
	return nameSharedHosts(rows)
}

// nameSharedHosts adds the endpoint's id where a host alone can't tell two apart.
func nameSharedHosts(rows []webhookTarget) []webhookTarget {
	first, shared := map[string]string{}, map[string]bool{}
	for _, r := range rows {
		if id, seen := first[r.Endpoint]; !seen {
			first[r.Endpoint] = r.endpointID
		} else if id != r.endpointID {
			shared[r.Endpoint] = true
		}
	}
	for i := range rows {
		if shared[rows[i].Endpoint] {
			rows[i].Endpoint += " (" + rows[i].endpointID + ")"
		}
	}
	return rows
}

// hookGroup is where event ev went, nil when it went nowhere.
func (in timelineData) hookGroup(ev store.EventRow) *webhookGroup {
	rows := in.webhookRows(ev.ID)
	if len(rows) == 0 {
		return nil
	}
	group := &webhookGroup{EventID: ev.ID, EventType: ev.Type, Targets: rows, Tone: toneNone}
	for _, t := range in.Targets[ev.ID] {
		if !t.InFlight {
			group.SendCount++
		}
	}
	var failing, delivered, added, other int
	for _, r := range rows {
		switch {
		case r.New:
			added++
		case r.Tone == toneFail && !r.history:
			failing++
		case r.Tone == tonePass:
			delivered++
		default:
			other++
		}
	}
	var parts []string
	for _, c := range []struct {
		n    int
		text string
	}{{failing, "failing"}, {delivered, "delivered"}, {added, "not sent"}, {other, "other"}} {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c.n, c.text))
		}
	}
	group.Summary, group.Failing = strings.Join(parts, " · "), failing > 0
	switch {
	case failing > 0:
		group.Tone = toneFail
	case delivered > 0:
		group.Tone = tonePass
	}
	return group
}

// eventItem is the row of an event: a step of the payment's life, or,
// hidden under "All events", any other event.
func (in timelineData) eventItem(ev store.EventRow) timelineItem {
	item := timelineItem{Kind: "event", At: in.FmtTime(ev.CreatedAt), Title: ev.Type, Tone: toneNone, System: true, when: ev.CreatedAt}
	step, ok := eventSteps[ev.Type]
	if !ok {
		if ev.ObjectType != "payment" {
			item.Meta = strings.TrimSpace(ev.ObjectType + " " + ev.ObjectID)
		}
		return item
	}
	item.Title, item.Tone, item.System = step.title, step.tone, false
	switch ev.Type {
	case "payment.needs_review", "payment.risk_blocked", "payment.card_testing":
		item.Meta, item.By = reviewWhy(eventReason(ev.Data)), "system"
	}
	return item
}

// buildWebhooks lists the events that went to endpoints, in time order.
func buildWebhooks(in timelineData) []webhookRow {
	var out []webhookRow
	for _, ev := range in.Events {
		if g := in.hookGroup(ev); g != nil {
			out = append(out, webhookRow{At: in.FmtTime(ev.CreatedAt), webhookGroup: g})
		}
	}
	return out
}

// buildTimeline merges everything that happened to the payment in time order.
// Webhooks are listed apart (buildWebhooks).
func buildTimeline(in timelineData) []timelineItem {
	p := in.Payment
	created := timelineItem{Kind: "created", At: in.FmtTime(p.CreatedAt), Title: "Created", Tone: toneNone, when: p.CreatedAt}
	if p.Kind == "renewal" {
		created.Meta, created.By = "Subscription renewal", "system"
	}
	items := []timelineItem{created}
	for _, a := range in.Attempts {
		// We only know a checkout was created, not that anyone opened it, and a
		// subscription's renewal has no checkout at all.
		title := "Checkout started"
		if p.SubscriptionID != "" {
			title = "Charge started"
		}
		items = append(items, timelineItem{Kind: "checkout", At: in.FmtTime(a.CreatedAt), Title: title, Meta: in.providerName(a.ProviderAccountID), Tone: toneNone, when: a.CreatedAt})
	}
	for _, t := range allTries(in) {
		items = append(items, in.tryItem(t))
	}
	for _, rf := range in.Refunds {
		tone := toneNone
		switch rf.Status {
		case string(state.RefundSucceeded):
			tone = tonePass
		case string(state.RefundFailed):
			tone = toneFail
		}
		meta := humanWords(rf.Status)
		if rf.Reason != "" {
			meta += " · " + rf.Reason
		}
		items = append(items, timelineItem{Kind: "refund", At: in.FmtTime(rf.CreatedAt), Title: "Refund " + fmtMoney(rf.Amount, rf.Currency), Meta: meta,
			By: in.refundBy(rf), Tone: tone, when: rf.CreatedAt,
			Refund: &refundRow{ID: rf.ID, Amount: fmtMoney(rf.Amount, rf.Currency), Status: rf.Status, Reason: rf.Reason, InitiatedBy: rf.InitiatedBy, Actor: rf.Actor, Created: in.FmtTime(rf.CreatedAt)}})
	}
	for _, a := range in.Audit {
		step, ok := auditSteps[a.Action]
		if !ok {
			continue
		}
		items = append(items, timelineItem{Kind: "action", At: in.FmtTime(a.At), Title: step.title, By: in.who(a.ActorType, a.ActorID), Tone: step.tone, when: a.At})
	}
	for _, ev := range in.Events {
		// Created and each refund have their own row already.
		if ev.Type == "payment.created" || ev.ObjectType == "refund" && in.hasRefund(ev.ObjectID) {
			continue
		}
		items = append(items, in.eventItem(ev))
	}
	for _, l := range in.Ledger {
		items = append(items, timelineItem{Kind: "ledger", At: in.FmtTime(l.OccurredAt), Title: humanWords(l.Kind), Meta: fmtMoney(l.Amount, l.Currency), Tone: toneNone, System: true, when: l.OccurredAt})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].when.Before(items[j].when) })
	items = collapseDeclines(items)
	for i := range items {
		items[i].Icon = stepIcon(items[i])
	}
	return items
}

// declineRun is how many declined tries in a row become one row.
const declineRun = 3

// collapseDeclines folds each run of declineRun or more declined tries, card
// testing as a rule, into one row that lists them.
func collapseDeclines(items []timelineItem) []timelineItem {
	declined := func(it timelineItem) bool { return it.Kind == "try" && it.Tone == toneFail }
	out := items[:0:0]
	for i := 0; i < len(items); {
		j := i
		for j < len(items) && declined(items[j]) {
			j++
		}
		if j-i < declineRun {
			if j == i {
				j++
			}
			out = append(out, items[i:j]...)
			i = j
			continue
		}
		run := append([]timelineItem(nil), items[i:j]...)
		cards := map[string]bool{}
		for _, it := range run {
			if it.Try.Card != "" {
				cards[it.Try.Card] = true
			}
		}
		title := fmt.Sprintf("%d tries declined", len(run))
		if len(cards) > 1 {
			title = fmt.Sprintf("%d cards declined", len(cards))
		}
		out = append(out, timelineItem{Kind: "declines", At: run[0].At, Title: title, Tone: toneFail,
			Meta: "last " + run[len(run)-1].At, By: run[0].By, when: run[0].when, Group: run})
		i = j
	}
	return out
}

// stepIcon picks a timeline step's symbol from what happened.
func stepIcon(it timelineItem) string {
	switch it.Kind {
	case "created":
		return "receipt"
	case "checkout":
		return "cart"
	case "refund":
		return "undo"
	case "declines":
		return "ban"
	case "ledger":
		return "book"
	case "try":
		switch {
		case it.Title == "Authorized":
			return "lock"
		case it.Tone == tonePass:
			return "check"
		case it.Tone == toneFail:
			return "x"
		}
		return "card"
	}
	switch it.Title {
	case "Under review", "Paid twice":
		return "eye"
	case "Approved", "Checkout allowed":
		return "user-check"
	case "Tagged as fraud", "Fraud tag removed":
		return "flag"
	case "Blocked before charge", "Stopped for card testing", "Rejected and voided":
		return "ban"
	}
	switch it.Tone {
	case tonePass:
		return "check"
	case toneFail:
		return "x"
	}
	if it.Kind == "action" {
		return "user"
	}
	return "dot"
}

func (in timelineData) hasRefund(id string) bool {
	for _, rf := range in.Refunds {
		if rf.ID == id {
			return true
		}
	}
	return false
}

// latestRisk is the risk review of the latest try that has one, or, for
// payments recorded before tries kept risk, of the payment's attempt.
func latestRisk(in timelineData) (*riskView, string) {
	tries := allTries(in)
	for i := len(tries) - 1; i >= 0; i-- {
		if v := tryRiskView(tries[i].RiskDetails, tries[i].Status, tries[i].ThreeDS); v != nil {
			return v, tries[i].ProviderAccountID
		}
	}
	if a, ok := paymentListAttempt(in.Payment, in.Attempts); ok {
		return paymentRiskView(a), a.ProviderAccountID
	}
	return nil, ""
}

// buildRiskPanel is the Risk panel's view: the score belongs to the top tile
// only, and a review with nothing else to list has no panel.
func buildRiskPanel(in timelineData) *riskView {
	v, _ := latestRisk(in)
	if v == nil || len(v.Checks) == 0 && v.Location == "" && v.IPAddress == "" && v.AuthorizationCode == "" {
		return nil
	}
	v.Score = ""
	return v
}

func buildGlance(in timelineData) glanceView {
	p := in.Payment
	g := glanceView{Received: fmtMoney(p.AmountReceived, p.Currency), RiskText: "Not provided", RiskTone: toneNone}
	if v, _ := latestRisk(in); v != nil {
		g.RiskText, g.RiskTone = v.Score, v.Tone
	}

	var failed, paid, waiting, expired int
	lastStatus := ""
	tries := allTries(in)
	if t, ok := payingTry(tries); ok {
		card, bank, _ := tryInstrument(t.Method, t.MethodDetails)
		g.PaidWith, g.PaidWithNote = strings.TrimSpace(card+" "+bank), threeDSLabel(t.ThreeDS)
	}
	for _, t := range tries {
		lastStatus = t.Status
		switch t.Status {
		case string(state.AttemptFailed):
			failed++
			g.LastFailure = tryFailureReason(t)
		case string(state.AttemptCaptured):
			paid++
		default:
			if attemptDisplayStatus(store.Attempt{Status: t.Status}, p) == "expired" {
				expired++
			} else {
				waiting++
			}
		}
	}
	g.LastFailureTone = toneNone
	if lastStatus == string(state.AttemptFailed) && p.Status != string(state.PaymentSucceeded) {
		g.LastFailureTone = toneFail
	}
	var parts []string
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	if paid > 0 {
		parts = append(parts, fmt.Sprintf("%d paid", paid))
	}
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d in progress", waiting))
	}
	if expired > 0 {
		parts = append(parts, fmt.Sprintf("%d expired", expired))
	}
	g.Tries, g.TriesTone = strings.Join(parts, ", "), toneNone
	switch {
	case g.Tries == "":
		g.Tries = "None yet"
	case paid > 0:
		g.TriesTone = tonePass
	case failed > 0:
		g.TriesTone = toneFail
	}

	var failing, delivered, sending int
	for _, ev := range in.Events {
		for _, r := range in.webhookRows(ev.ID) {
			switch {
			case r.New:
			case r.Tone == tonePass:
				delivered++
			case r.Tone == toneFail && !r.history:
				failing++
			case r.Tone == toneNone && !r.history:
				sending++
			}
		}
	}
	g.WebhooksFailing = failing
	switch {
	case failing > 0:
		g.Webhooks, g.WebhooksTone = fmt.Sprintf("%d failing", failing), toneFail
	case sending > 0:
		g.Webhooks, g.WebhooksTone = "Sending", toneNone
	case delivered > 0:
		g.Webhooks, g.WebhooksTone = "All delivered", tonePass
	default:
		g.Webhooks, g.WebhooksTone = "None", toneNone
	}
	return g
}

// latestRiskJSON is the stored risk JSON latestRisk shows, "" when none.
func latestRiskJSON(in timelineData) string {
	tries := allTries(in)
	for i := len(tries) - 1; i >= 0; i-- {
		if tryRiskView(tries[i].RiskDetails, tries[i].Status, tries[i].ThreeDS) != nil {
			return tries[i].RiskDetails
		}
	}
	if a, ok := paymentListAttempt(in.Payment, in.Attempts); ok {
		return a.RiskDetails
	}
	return ""
}

// threeDSLabel says how 3D Secure went, "" when the provider said nothing.
func threeDSLabel(v string) string {
	switch v {
	case connector.ThreeDSPassed:
		return "3D Secure passed"
	case connector.ThreeDSFailed:
		return "3D Secure failed"
	case connector.ThreeDSNotVerified:
		return "3D Secure not verified"
	}
	return ""
}

// payingTry is the latest try that paid (captured or authorized), or else
// the latest try.
func payingTry(tries []store.ProviderPaymentAttempt) (store.ProviderPaymentAttempt, bool) {
	for i := len(tries) - 1; i >= 0; i-- {
		if s := tries[i].Status; s == string(state.AttemptCaptured) || s == string(state.AttemptAuthorized) {
			return tries[i], true
		}
	}
	if len(tries) == 0 {
		return store.ProviderPaymentAttempt{}, false
	}
	return tries[len(tries)-1], true
}
