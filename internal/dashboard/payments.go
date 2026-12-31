package dashboard

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/connectors/simulator"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

type payRow struct {
	ID, App, Status, StatusClass, Amount, Customer, OrderRef, Created string
	// DefaultAmount is Amount in the default currency, "" when it is in it.
	DefaultAmount, DefaultNote                              string
	Provider, ProviderKey, ProviderMark, Method, MethodMeta string
	Attempts                                                int
	Risk                                                    *riskView
	Fraud                                                   bool
	// Held says the money is only authorized; HeldBy is when the provider acts
	// on it on its own ("" when unknown).
	Held   bool
	HeldBy string
	// Proxy is "VPN", "Proxy" or "Tor" when the IP lookup says an IP that
	// opened the checkout is one, else "".
	Proxy string
	// Flag is the country flag of the first checkout IP the lookup placed,
	// shown from creation until the card's billing country replaces it.
	Flag, FlagTitle string
	// Card is the country that issued the card, checked against the IP and
	// order countries; nil when unknown.
	Card *cardCountryView
}

type payFilter struct{ App, Status, Q, From, To, Currency, Country, Tag string }

// tagOption is a flag the payments list filters on.
type tagOption struct{ Value, Label string }

// payTags are the flags the payments list filters on, fraud first.
var payTags = []tagOption{
	{core.FlagFraud, "Fraud"}, {core.FlagRiskBlocked, "Blocked before charge"}, {core.FlagCardTesting, "Card testing"}, {core.FlagDeclinedCards, "Declined cards"},
	{core.FlagCustomerBlocked, "Blocked customer"}, {core.FlagRefundHistory, "Refund history"}, {core.FlagVPN, "VPN"}, {core.FlagIPMismatch, "IP mismatch"}, {core.FlagAddressMismatch, "Address mismatch"}, {core.FlagCountryMismatch, "IP country mismatch"},
	{core.FlagHeld, "Held"}, {core.FlagApproveOnCapture, "Approved, capture pending"}, {core.FlagRejected, "Rejected"}, {"late_success", "Late success"}, {"amount_mismatch", "Amount mismatch"}, {"duplicate_success", "Duplicate"},
}

type customerDetail struct {
	ExternalRef, Name, Email, Phone                                      string
	LegalName, GSTIN, Line1, Line2, City, StateCode, PostalCode, Country string
	HasBilling                                                           bool
	// Address is the billing address in at most two lines.
	Address []string
	// Blocked says why the customer is blocked from paying, "" when not.
	Blocked, BlockedAt string
	// CanBlock shows the block or unblock button, which posts to PaymentID.
	CanBlock  bool
	PaymentID string
}

type refundRow struct{ ID, Amount, Status, Reason, InitiatedBy, Actor, Created string }

type deliveryRow struct {
	ID, EventType, Endpoint, Status, LastError, At string
	Attempts, LastStatus                           int
}

type attemptOpt struct{ ID, Label string }

type payDetail struct {
	ID, App, AppID, Mode, Status, StatusClass, Amount, Received, Refunded, OrderRef, Description, Created string
	Currency                                                                                              string
	Customer                                                                                              *customerDetail
	Glance                                                                                                glanceView
	Timeline                                                                                              []timelineItem
	RiskPanel                                                                                             *riskView
	Network                                                                                               *networkView
	CryptoInvoices                                                                                        []cryptoInvoiceRow
	NoTries                                                                                               bool
	Flags                                                                                                 []string
	Pickable                                                                                              []attemptOpt
	CanRefund, CanReplay, CanSync, CanApprove, CanBlock                                                   bool
	// Held says the money is only authorized (Approve captures it, Reject
	// voids it); HeldBy is when the provider acts on its own.
	Held, CanReject bool
	HeldBy          string
	// Fraud says the payment is tagged fraud; CanTagFraud shows the button.
	Fraud, CanTagFraud bool
	// CanAllow shows the button that lets a payment refused by a pre-charge
	// rule be paid.
	CanAllow bool
	// RefundNonce is the single-use key of the refund form on this page.
	RefundNonce string
	// SimAttempts are the captured attempts on a test-mode simulator account,
	// the ones a dispute can be simulated on.
	SimAttempts []attemptOpt
	CanSimulate bool
	// Money is the breakdown of what came in and what the provider kept.
	Money moneyView
	// Alerts are what needs a look first: a review, a block, a failure,
	// failing webhooks.
	Alerts []alertView
	// Webhooks are the events sent to the app's endpoints.
	Webhooks []webhookRow
	// CustomerFlag is the customer's billing country flag, titled by name.
	CustomerFlag, CustomerFlagTitle string
	// Card is the country that issued the card, checked against the IP and
	// order countries; nil when unknown.
	Card *cardCountryView
	// Others are the customer's other payments, newest first. OthersHref
	// lists them all when there are more than shown.
	Others     []otherPayment
	OthersHref string
	// Bank is set for a bank transfer an operator records.
	Bank *bankPanel
	// Docs are the invoices and credit notes issued for the payment.
	Docs []docLink
}

// moneyView is the payment's money: Fee, FeeTax and Net are "" while
// unknown; FeeNote says where the fee comes from, or why there is none.
type moneyView struct {
	Amount, Received, Refunded, Fee, FeeTax, Net, FeeNote string
	ShowReceived, ShowRefunded                            bool
	// FeeGroups, when the provider itemizes its fees, replace Fee and FeeTax:
	// processing, refund and dispute fees, each with its lines. Net is then
	// what the payment left in the account: received less refunds and fees.
	FeeGroups   []feeGroup
	NetNegative bool
	// DefaultNote says where the default-currency figures come from.
	DefaultNote string
	inDefault   map[string]string // by the formatted amount
}

// Less is Show for an amount taken off.
func (m moneyView) Less(amount string) dualAmount {
	out := dualAmount{Paid: "-" + amount}
	if v := m.inDefault[amount]; v != "" {
		if rest, approx := strings.CutPrefix(v, "≈ "); approx {
			out.Default = "≈ -" + rest
		} else {
			out.Default = "-" + v
		}
	}
	return out
}

// Show pairs one of the view's amounts with its default-currency figure.
func (m moneyView) Show(amount string) dualAmount {
	return dualAmount{Paid: amount, Default: m.inDefault[amount]}
}

// feeGroup is the provider's fees of one kind on the payment.
type feeGroup struct {
	Label, Total string
	Lines        []feeRow
	total        int64 // minor units, as Total
}

type feeRow struct {
	Label, Amount, Title string
	amount               int64 // minor units, as Amount
}

// feeGroupLabels orders and names the kinds of itemized fees.
var feeGroupLabels = []struct{ kind, label string }{
	{"payment", "Processing fees"}, {"refund", "Refund fees"}, {"dispute", "Dispute fees"}, {"other", "Other fees"},
}

// alertView is a banner at the top of the page. Kind places its buttons.
type alertView struct{ Kind, Tone, Title, Text string }

// otherPayment is a line of the customer's other payments.
type otherPayment struct{ ID, Amount, Status, StatusClass, At string }

// otherPaymentsShown is how many of the customer's other payments the page lists.
const otherPaymentsShown = 6

// parseDay parses YYYY-MM-DD in the dashboard's time zone.
func (d *Dashboard) parseDay(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02", s, d.location())
}

func (d *Dashboard) paymentsPage(w http.ResponseWriter, r *http.Request, s *session) {
	qv := r.URL.Query()
	f := payFilter{App: qv.Get("app"), Status: qv.Get("status"), Q: strings.TrimSpace(qv.Get("q")), From: qv.Get("from"), To: qv.Get("to"),
		Currency: strings.ToUpper(strings.TrimSpace(qv.Get("currency"))), Country: strings.TrimSpace(qv.Get("country")), Tag: qv.Get("tag")}
	if f.Tag != "" && !slices.ContainsFunc(payTags, func(t tagOption) bool { return t.Value == f.Tag }) {
		badRequest(w, "unknown tag")
		return
	}
	if !strings.EqualFold(f.Country, "Unknown") {
		f.Country = strings.ToUpper(f.Country)
	} else {
		f.Country = "Unknown"
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	sf := store.PaymentFilter{OrgID: org, AppID: f.App, Mode: d.mode(r, s), Status: f.Status, Search: f.Q,
		Currency: f.Currency, Country: f.Country, Flag: f.Tag, AppIDs: s.appIDs()}
	if f.Currency != "" && len(f.Currency) != 3 {
		badRequest(w, "currency must be a three-letter code")
		return
	}
	if f.Country != "" && f.Country != "Unknown" && len(f.Country) != 2 {
		badRequest(w, "country must be a two-letter code or Unknown")
		return
	}
	if f.Status != "" {
		known := false
		for _, st := range state.AllPaymentStatuses {
			known = known || string(st) == f.Status
		}
		if !known {
			badRequest(w, "unknown status")
			return
		}
	}
	if f.From != "" {
		t, err := d.parseDay(f.From)
		if err != nil {
			badRequest(w, "from must be a date like 2026-10-01")
			return
		}
		sf.From = t
	}
	if f.To != "" {
		t, err := d.parseDay(f.To)
		if err != nil {
			badRequest(w, "to must be a date like 2026-10-01")
			return
		}
		sf.To = t.AddDate(0, 0, 1) // the "to" day is included
	}
	after := qv.Get("after")

	var rows []store.Payment
	var apps []store.App
	var accounts []store.ProviderAccountInfo
	var attempts []store.Attempt
	var inDefault *defaultMoney
	var providerAttemptCounts map[string]int
	err = d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		if apps, err = store.ListAppsInMode(r.Context(), q, org, d.mode(r, s)); err != nil {
			return err
		}
		apps = s.visibleApps(apps)
		if rows, err = store.SearchPayments(r.Context(), q, sf, after, d.o.PageSize+1); err != nil {
			return err
		}
		visible := rows
		if len(visible) > d.o.PageSize {
			visible = visible[:d.o.PageSize]
		}
		ids := make([]string, len(visible))
		for i := range visible {
			ids[i] = visible[i].ID
		}
		if attempts, err = store.ListAttemptsForPayments(r.Context(), q, ids); err != nil {
			return err
		}
		if inDefault, err = newDefaultMoney(r.Context(), q, org, d.location(), visible...); err != nil {
			return err
		}
		if providerAttemptCounts, err = store.CountProviderPaymentAttemptsForPayments(r.Context(), q, ids); err != nil {
			return err
		}
		accounts, err = store.ListProviderAccounts(r.Context(), q, org, d.mode(r, s))
		return err
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	names := map[string]string{}
	accountConnectors := map[string]string{}
	attemptsByPayment := map[string][]store.Attempt{}
	v := d.shell(r, s, "payments", "Payments")
	for _, a := range apps {
		names[a.ID] = a.Name
		v.AppOpts = append(v.AppOpts, appOpt{ID: a.ID, Name: a.Name})
	}
	for _, account := range accounts {
		accountConnectors[account.ID] = account.Connector
	}
	for _, attempt := range attempts {
		attemptsByPayment[attempt.PaymentID] = append(attemptsByPayment[attempt.PaymentID], attempt)
	}
	hasMore := len(rows) > d.o.PageSize
	if hasMore {
		rows = rows[:d.o.PageSize]
	}
	for _, p := range rows {
		status, statusClass := paymentDisplayStatus(p, d.o.Now())
		row := payRow{Fraud: p.HasFlag(core.FlagFraud), Held: core.Held(p), HeldBy: d.heldBy(p), ID: p.ID, App: names[p.AppID], Status: status, StatusClass: statusClass, Amount: fmtMoney(p.Amount, p.Currency), OrderRef: p.OrderRef,
			Created: d.fmtTime(p.CreatedAt)}
		paymentAttempts := attemptsByPayment[p.ID]
		if rate := inDefault.of(p, paymentAttempts); rate != nil {
			row.DefaultAmount, row.DefaultNote = rate.show(p.Amount), rate.Note
		}
		row.Attempts = providerAttemptCounts[p.ID]
		if row.Attempts == 0 {
			row.Attempts = triedAttempts(paymentAttempts)
		}
		if selected, ok := paymentListAttempt(p, paymentAttempts); ok {
			connectorName := accountConnectors[selected.ProviderAccountID]
			row.ProviderKey = connectorName
			row.ProviderMark = paymentProviderMark(connectorName)
			if _, info, found := connector.Lookup(connectorName); found {
				row.Provider = info.DisplayName
			} else {
				row.Provider = connectorName
			}
			row.Method, row.MethodMeta = paymentListMethod(selected)
			if row.Risk = paymentRiskView(selected); row.Risk != nil {
				row.Risk.DialogID = "risk-review-" + p.ID
				row.Risk.Provider = row.Provider
			}
		}
		ips, infos, ipErr := d.o.Core.CheckoutIPs(r.Context(), p.ID)
		if selected, ok := paymentListAttempt(p, paymentAttempts); ok {
			row.Card = cardCountry(selected, ips, infos, p.Country)
		}
		if ipErr == nil {
			row.Proxy = checkoutProxy(ips, infos)
			if row.Risk == nil || row.Risk.Flag == "" {
				row.Flag, row.FlagTitle = checkoutFlag(ips, infos)
			}
		}
		if p.CustomerID != "" {
			_ = d.o.DB.Read(r.Context(), func(q store.Querier) error {
				if c, err := store.GetCustomer(r.Context(), q, p.CustomerID); err == nil {
					row.Customer = c.Email
				}
				return nil
			})
		}
		v.Rows = append(v.Rows, row)
	}
	v.Filter, v.Tags, v.CanManage = f, payTags, s.can(authz.PaymentCreate)
	for _, st := range state.AllPaymentStatuses {
		v.Statuses = append(v.Statuses, string(st))
	}
	next := url.Values{}
	for k, val := range map[string]string{"app": f.App, "status": f.Status, "q": f.Q, "from": f.From, "to": f.To,
		"currency": f.Currency, "country": f.Country, "tag": f.Tag} {
		if val != "" {
			next.Set(k, val)
		}
	}
	v.DatePresets = datePresets(prefix+"/payments", next, d.o.Now(), d.location())
	if hasMore {
		next.Set("after", rows[len(rows)-1].ID)
		v.NextURL = prefix + "/payments?" + next.Encode()
	}
	d.render(w, http.StatusOK, "dash_payments", v)
}

// checkoutProxy names the worst mask ("VPN", "Proxy", "Tor") any IP that
// opened the checkout wears, as the IP lookup said, or "" when none does.
func checkoutProxy(ips []store.CheckoutIP, infos map[string]iprep.Info) string {
	for _, c := range ips {
		if kind := infos[c.IP].Kind(); kind != "" {
			return kind
		}
	}
	return ""
}

// checkoutFlag is the flag of the first IP that opened the checkout whose
// country the IP lookup knows, with a title naming it; "" when none is known.
func checkoutFlag(ips []store.CheckoutIP, infos map[string]iprep.Info) (flag, title string) {
	for _, c := range ips {
		if flag, name := countryFlag(infos[c.IP].Country); flag != "" {
			return flag, "Buyer IP in " + name
		}
	}
	return "", ""
}

func paymentProviderMark(name string) string {
	marks := map[string]string{
		"bank":      "BK",
		"cashfree":  "CF",
		"paddle":    "PD",
		"paypal":    "PP",
		"payu":      "PU",
		"razorpay":  "RZ",
		"remote":    "RM",
		"simulator": "SM",
		"stripe":    "ST",
		"whop":      "WH",
		"zoho":      "ZH",
	}
	if mark := marks[name]; mark != "" {
		return mark
	}
	name = strings.ToUpper(name)
	if len(name) > 2 {
		return name[:2]
	}
	return name
}

// paymentListAttempt chooses the attempt that best explains the payment. A
// captured non-duplicate attempt is authoritative for succeeded payments;
// otherwise the newest attempt describes what the customer sees now.
func paymentListAttempt(p store.Payment, attempts []store.Attempt) (store.Attempt, bool) {
	if p.Status == string(state.PaymentSucceeded) {
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].Status == string(state.AttemptCaptured) && !attempts[i].Duplicate {
				return attempts[i], true
			}
		}
	}
	if len(attempts) == 0 {
		return store.Attempt{}, false
	}
	return attempts[len(attempts)-1], true
}

func paymentListMethod(a store.Attempt) (string, string) {
	summary, meta := paymentMethodSummary(a)
	method := map[string]string{
		"card": "Card", "upi": "UPI", "netbanking": "Net banking", "wallet": "Wallet",
		"bank_transfer": "Bank transfer", "emi": "EMI", "paylater": "Pay later", "crypto": "Crypto",
	}[strings.ToLower(a.Method)]
	if method == "" {
		method = a.Method
	}
	switch strings.ToLower(a.Method) {
	case "card":
		if summary != "" {
			method = strings.ReplaceAll(summary, "•••• ", "")
		}
	case "upi", "netbanking", "wallet", "bank_transfer", "crypto":
		if summary != "" {
			if meta != "" {
				meta += " · "
			}
			meta += strings.ReplaceAll(summary, "_", " ")
		}
	default:
		if method == "" {
			method = summary
		}
	}
	return method, meta
}

func (d *Dashboard) paymentPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderPayment(w, r, s, http.StatusOK, "", "")
}

// renderPayment loads and renders one payment's page; a missing payment is a 404.
func (d *Dashboard) renderPayment(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg, notice string) {
	ctx := r.Context()
	id := r.PathValue("id")
	var (
		p                store.Payment
		app              store.App
		attempts         []store.Attempt
		providerAttempts []store.ProviderPaymentAttempt
		ledger           []store.LedgerEntry
		refunds          []store.Refund
		events           []store.EventRow
		dels             []store.DeliveryListRow
		accounts         []store.ProviderAccountInfo
		cust             store.Customer
		fees             []store.AttemptFee
		feeLines         []store.PaymentFee
		auditRows        []store.AuditRow
		others           []store.Payment
		inDefault        *defaultMoney
	)
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, id); err != nil {
			return err
		}
		if app, err = store.GetApp(ctx, q, p.AppID); err != nil {
			return err
		}
		if attempts, err = store.ListAttempts(ctx, q, id); err != nil {
			return err
		}
		if providerAttempts, err = store.ListProviderPaymentAttempts(ctx, q, id); err != nil {
			return err
		}
		if ledger, err = store.ListLedgerEntries(ctx, q, id); err != nil {
			return err
		}
		if refunds, err = store.ListRefunds(ctx, q, id); err != nil {
			return err
		}
		if events, err = store.ListPaymentEvents(ctx, q, id); err != nil {
			return err
		}
		if dels, err = store.ListPaymentDeliveries(ctx, q, id); err != nil {
			return err
		}
		if accounts, err = store.ListProviderAccounts(ctx, q, p.OrgID, p.Mode); err != nil {
			return err
		}
		if inDefault, err = newDefaultMoney(ctx, q, p.OrgID, d.location(), p); err != nil {
			return err
		}
		if fees, err = store.ListAttemptFees(ctx, q, id); err != nil {
			return err
		}
		if feeLines, err = store.ListPaymentFeeLines(ctx, q, id); err != nil {
			return err
		}
		if auditRows, err = store.SearchAudit(ctx, q, store.AuditFilter{OrgID: p.OrgID, Target: p.ID}, 100); err != nil {
			return err
		}
		if p.CustomerID != "" {
			if cust, err = store.GetCustomer(ctx, q, p.CustomerID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if others, err = store.ListCustomerPayments(ctx, q, p.OrgID, p.Mode, p.CustomerID, p.ID, otherPaymentsShown+1); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}

	provider := map[string]string{}
	connectorOf, brand := map[string]string{}, map[string]string{}
	for _, a := range accounts {
		provider[a.ID] = a.Name
		if !strings.Contains(strings.ToLower(a.Name), strings.ToLower(a.Connector)) {
			provider[a.ID] += " (" + a.Connector + ")"
		}
		connectorOf[a.ID] = a.Connector
		if _, info, ok := connector.Lookup(a.Connector); ok {
			brand[a.ID] = info.DisplayName
		}
	}
	displayStatus, statusClass := paymentDisplayStatus(p, d.o.Now())
	det := &payDetail{ID: p.ID, App: app.Name, AppID: app.ID, Mode: p.Mode, Status: displayStatus, StatusClass: statusClass, Currency: p.Currency,
		Amount: fmtMoney(p.Amount, p.Currency), Received: fmtMoney(p.AmountReceived, p.Currency), Refunded: fmtMoney(p.AmountRefunded, p.Currency),
		OrderRef: p.OrderRef, Description: p.Description, Created: d.fmtTime(p.CreatedAt), Flags: p.Flags,
		CanReplay: s.can(authz.WebhookReplay)}
	if cust.ID != "" {
		det.Customer = &customerDetail{ExternalRef: cust.ExternalRef, Name: cust.Name, Email: cust.Email, Phone: cust.Phone,
			LegalName: cust.Billing.LegalName, GSTIN: cust.Billing.GSTIN, Line1: cust.Billing.Line1, Line2: cust.Billing.Line2,
			City: cust.Billing.City, StateCode: cust.Billing.StateCode, PostalCode: cust.Billing.PostalCode, Country: cust.Billing.Country,
			Blocked: blockReasonLabel(cust), BlockedAt: blockedAt(d, cust),
			HasBilling: cust.Billing.Line1 != "" || cust.Billing.Line2 != "" || cust.Billing.City != "" || cust.Billing.StateCode != "" ||
				cust.Billing.PostalCode != "" || cust.Billing.Country != "",
			Address: addressLines(cust.Billing)}
		if strings.EqualFold(strings.TrimSpace(det.Customer.LegalName), strings.TrimSpace(det.Customer.Name)) {
			det.Customer.LegalName = ""
		}
	}
	activeRefunds := map[string]int64{}
	for _, rf := range refunds {
		if rf.Status == string(state.RefundPending) || rf.Status == string(state.RefundSucceeded) {
			activeRefunds[rf.AttemptID] += rf.Amount
		}
	}
	anyStore, synced := false, false
	for _, a := range attempts {
		name := provider[a.ProviderAccountID]
		if name == "" {
			name = a.ProviderAccountID
		}
		remaining := max(a.AmountReceived-activeRefunds[a.ID], 0)
		minimum := int64(1)
		storeBilled := false // the store refunds its own purchases
		if _, info, ok := connector.Lookup(connectorOf[a.ProviderAccountID]); ok {
			storeBilled = info.StoreBilled
			anyStore = anyStore || storeBilled
			minimum = max(info.MinRefundMinor[strings.ToUpper(a.CurrencyReceived)], minimum)
		}
		if isManual(connectorOf[a.ProviderAccountID]) { // the operator moves the money, and records it
			det.Bank = d.bankPanel(s, r.PostForm, p, a, remaining)
			continue
		}
		synced = true
		if a.Status == string(state.AttemptCaptured) && !a.Duplicate && remaining >= minimum && !storeBilled {
			det.Pickable = append(det.Pickable, attemptOpt{ID: a.ID, Label: a.ID + " - " + fmtMoney(remaining, a.CurrencyReceived) + " refundable via " + name})
		}
		if a.Status == string(state.AttemptCaptured) && !a.Duplicate && p.Mode == "test" && connectorOf[a.ProviderAccountID] == simulator.Name {
			det.SimAttempts = append(det.SimAttempts, attemptOpt{ID: a.ID, Label: a.ID + " - " + fmtMoney(a.AmountReceived, a.CurrencyReceived)})
		}
	}
	det.CanRefund = s.can(authz.RefundCreate) && len(det.Pickable) > 0
	det.CanSync = s.can(authz.PaymentCancel) && d.o.PaymentSync != nil && synced
	det.CanApprove = s.can(authz.PaymentCancel) && core.Approvable(p)
	det.Held, det.HeldBy = core.Held(p), d.heldBy(p)
	det.CanReject = det.Held && s.can(authz.PaymentCancel)
	det.Fraud, det.CanTagFraud = p.HasFlag(core.FlagFraud), s.can(authz.PaymentCancel)
	det.CanAllow = s.can(authz.PaymentCancel) && core.Blocked(p)
	det.CanBlock = s.can(authz.PaymentCancel) && cust.ID != ""
	if det.Customer != nil {
		det.Customer.CanBlock, det.Customer.PaymentID = det.CanBlock, p.ID
	}
	if det.CanRefund {
		det.RefundNonce = refundNonce(s, p.ID)
	}
	det.CanSimulate = s.can(authz.DisputeManage) && len(det.SimAttempts) > 0
	targets := make(map[string][]outbound.ResendTarget, len(events))
	for _, ev := range events {
		eventTargets, err := d.o.Outbound.ResendTargets(ctx, ev.ID)
		if err != nil {
			d.fail(w, err)
			return
		}
		// An endpoint this event never went to is only of use to someone who
		// can send to it. Its URL isn't payment data.
		for _, t := range eventTargets {
			if !t.New || det.CanReplay {
				targets[ev.ID] = append(targets[ev.ID], t)
			}
		}
	}
	var users map[string]string
	if s.can(authz.AuditRead) {
		if users, err = d.userEmails(ctx); err != nil {
			d.fail(w, err)
			return
		}
	}
	det.Money = d.paymentMoney(p, fees, feeLines, provider, inDefault.of(p, attempts))
	if anyStore { // the store reports no fee: the amount is what the customer paid
		det.Money.FeeNote = "Customer price; Apple's commission not shown"
	}
	if det.Bank != nil { // no provider will ever report one
		det.Money.FeeNote = ""
	}
	if det.Customer != nil {
		det.CustomerFlag, det.CustomerFlagTitle = countryFlag(cust.Billing.Country)
	}
	for i, o := range others {
		if i == otherPaymentsShown {
			det.OthersHref = "/dashboard/payments?q=" + url.QueryEscape(cust.Email)
			if cust.Email == "" {
				det.OthersHref = ""
			}
			break
		}
		label, class := paymentDisplayStatus(o, d.o.Now())
		det.Others = append(det.Others, otherPayment{ID: o.ID, Amount: fmtMoney(o.Amount, o.Currency), Status: label, StatusClass: class, At: d.fmtTimeShort(o.CreatedAt)})
	}
	timeline := timelineData{Payment: p, Attempts: attempts, Tries: providerAttempts, Ledger: ledger, Refunds: refunds,
		Events: events, Deliveries: dels, Targets: targets, Provider: provider, ProviderBrand: brand, Audit: auditRows, Users: users, FmtTime: d.fmtTimeStep}
	det.Glance, det.Timeline, det.Webhooks = buildGlance(timeline), buildTimeline(timeline), buildWebhooks(timeline)
	det.Alerts = paymentAlerts(p, events, det.Glance)
	det.RiskPanel, det.NoTries = buildRiskPanel(timeline), noTries(timeline) && det.Bank == nil
	if det.RiskPanel != nil {
		_, account := latestRisk(timeline)
		det.RiskPanel.Provider = connectorOf[account]
		if _, info, found := connector.Lookup(det.RiskPanel.Provider); found {
			det.RiskPanel.Provider = info.DisplayName
		}
	}
	paidFrom := ""
	if det.RiskPanel != nil {
		paidFrom = det.RiskPanel.IPAddress
		det.RiskPanel.AddressNote = addressNote(cust, latestRiskJSON(timeline))
	}
	if det.Network, err = d.buildNetwork(ctx, p.ID, paidFrom); err != nil {
		d.fail(w, err)
		return
	}
	if a, ok := paymentListAttempt(p, attempts); ok {
		ips, infos, err := d.o.Core.CheckoutIPs(ctx, p.ID)
		if err != nil {
			d.fail(w, err)
			return
		}
		det.Card = cardCountry(a, ips, infos, p.Country)
	}
	if det.CryptoInvoices, err = d.cryptoInvoices(ctx, p.ID); err != nil {
		d.fail(w, err)
		return
	}
	if det.Docs, err = d.paymentDocuments(ctx, p.ID); err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "payments", "Payment "+p.ID)
	v.Pay, v.Error, v.Notice = det, errMsg, notice
	d.render(w, status, "dash_payment", v)
}

// paymentSyncSubmit fetches every attempt of the payment from its provider.
// The checkout service deliberately uses each stored order/reference rather
// than a stale failed provider-payment id, allowing a successful retry on the
// same order to become authoritative.
func (d *Dashboard) paymentSyncSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	// Custom roles can be granted payment.cancel without payment.read. Never
	// render payment or customer details to a role that cannot read them.
	if !s.can(authz.PaymentRead) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	var (
		p        store.Payment
		attempts []store.Attempt
	)
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, id); err != nil {
			return err
		}
		attempts, err = store.ListAttempts(ctx, q, id)
		return err
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	switch err := d.syncFromProvider(ctx, p, attempts); {
	case errors.Is(err, errNoAttemptToSync):
		d.renderPayment(w, r, s, http.StatusBadRequest, "This payment has no provider attempt to sync.", "")
		return
	case err != nil:
		d.renderPayment(w, r, s, http.StatusBadGateway, "The latest status could not be fetched from the provider. Try again shortly.", "")
		return
	}
	if err := d.record(ctx, r, s, "payment.sync", p.ID, nil, map[string]any{"attempts": len(attempts)}); err != nil {
		d.fail(w, err)
		return
	}
	// Redirect to the exact pane URL so the dashboard runtime replaces its
	// cached payment detail immediately instead of waiting for a page reload.
	http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
}

var errNoAttemptToSync = errors.New("dashboard: the payment has no provider attempt to sync")

// syncFromProvider fetches every attempt of p from its provider, then its
// fees. A failed fee read is logged only: the status is current and the next
// fee sync reads the fees again.
func (d *Dashboard) syncFromProvider(ctx context.Context, p store.Payment, attempts []store.Attempt) error {
	if d.o.PaymentSync == nil || len(attempts) == 0 {
		return errNoAttemptToSync
	}
	for _, attempt := range attempts {
		if _, err := d.o.PaymentSync.SyncAttemptLatest(ctx, attempt.ID); err != nil {
			d.o.Logger.Warn("dashboard: payment provider sync failed", "payment", p.ID, "attempt", attempt.ID, "err", err)
			return err
		}
	}
	if d.o.Fees != nil {
		if err := d.o.Fees.SyncPayment(ctx, p.ID); err != nil {
			d.o.Logger.Warn("dashboard: payment fee sync failed", "payment", p.ID, "err", err)
		}
	}
	return nil
}

// paymentDisplayStatus keeps the payment lifecycle state unchanged while
// making its financial outcome obvious in the dashboard. A succeeded charge
// remains succeeded in the API; successful refunds are separate resources.
func paymentDisplayStatus(p store.Payment, now time.Time) (label, class string) {
	switch {
	case p.HasFlag(core.FlagRefundedFull):
		return "refunded", "refunded"
	case p.HasFlag(core.FlagRefundedPartial):
		return "partially refunded", "partially-refunded"
	case p.Status == string(state.PaymentRequiresAction):
		return "Waiting for customer", p.Status
	case p.Status == string(state.PaymentCreated):
		return "Created", p.Status
	case p.Status == string(state.PaymentFailed):
		// The pay page refuses a payment past its expiry, so no retry is coming.
		if now.After(p.ExpiresAt) {
			return "Failed", p.Status
		}
		return "Ready to retry", p.Status
	default:
		return p.Status, p.Status
	}
}

// attemptDisplayStatus shows an unfinished attempt of a payment that has moved
// on as expired. The attempt itself stays open, so polling can still catch a
// late success.
func attemptDisplayStatus(a store.Attempt, p store.Payment) string {
	switch state.AttemptStatus(a.Status) {
	case state.AttemptCreated, state.AttemptPending:
		switch state.PaymentStatus(p.Status) {
		case state.PaymentCreated, state.PaymentRequiresAction, state.PaymentProcessing:
		default:
			return "expired"
		}
	}
	return a.Status
}

func paymentMethodSummary(a store.Attempt) (string, string) {
	var details connector.PaymentMethodDetails
	if json.Unmarshal([]byte(a.MethodDetails), &details) != nil {
		return "", ""
	}
	if c := details.Card; c != nil {
		summary := c.Network
		if c.Last4 != "" {
			if summary != "" {
				summary += " "
			}
			summary += "•••• " + c.Last4
		}
		parts := []string{}
		// The issuing country is shown as a flag (cardCountry), not here.
		for _, value := range []string{c.Funding, c.Issuer, c.SubType} {
			if value != "" {
				parts = append(parts, value)
			}
		}
		if c.International != nil {
			if *c.International {
				parts = append(parts, "international")
			} else {
				parts = append(parts, "domestic")
			}
		}
		if c.EMI != nil && *c.EMI {
			parts = append(parts, "EMI")
		}
		return summary, strings.Join(parts, " · ")
	}
	if details.Bank != "" {
		return details.Bank, ""
	}
	if details.Wallet != "" {
		return details.Wallet, ""
	}
	if details.UPI != nil {
		return details.UPI.PayerAccountType, ""
	}
	return "", ""
}

func (d *Dashboard) refundSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	var p store.Payment
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { p, err = store.GetPayment(ctx, q, r.PathValue("id")); return })
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	nonce := r.PostForm.Get("nonce")
	if !validRefundNonce(s, p.ID, nonce) {
		d.renderPayment(w, r, s, http.StatusBadRequest, "This refund form has expired. Check the refunds below, then try again.", "")
		return
	}
	var amount int64
	if raw := strings.TrimSpace(r.PostForm.Get("amount")); raw != "" {
		amount, err = money.ParseDecimal(raw, p.Currency)
		if err != nil || amount <= 0 {
			d.renderPayment(w, r, s, http.StatusBadRequest, "Enter the refund amount as a positive number like 25.50, or leave it blank to refund everything.", "")
			return
		}
	}
	_, err = d.o.Core.CreateRefund(ctx, core.CreateRefundInput{
		Scope: core.Scope{AppID: p.AppID, Mode: p.Mode}, Actor: s.auditActor(), InitiatedBy: "dashboard",
		PaymentID: p.ID, AttemptID: r.PostForm.Get("attempt_id"), Amount: amount, Reason: strings.TrimSpace(r.PostForm.Get("reason")),
		IdempotencyKey: nonce})
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, core.ErrConflict):
		d.renderPayment(w, r, s, http.StatusBadRequest, "This form was already used for a different refund. Check the refunds below, then try again.", "")
	case errors.Is(err, core.ErrInvalid), errors.Is(err, core.ErrNotRefundable), errors.Is(err, core.ErrStoreRefund), errors.Is(err, core.ErrRefundExceeds), errors.Is(err, core.ErrInvalidState):
		d.renderPayment(w, r, s, http.StatusBadRequest, err.Error(), "")
	default:
		d.fail(w, err)
	}
}

func (d *Dashboard) replaySubmit(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	id := r.PathValue("id")
	det, err := d.o.DB.GetDelivery(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, det.Event.OrgID) || !s.seesApp(det.Event.AppID)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.o.Outbound.ReplayDelivery(ctx, id); err != nil {
		if errors.Is(err, outbound.ErrDeliveryInFlight) {
			badRequest(w, "This webhook is being sent right now. Try again in a moment.")
			return
		}
		badRequest(w, err.Error())
		return
	}
	if err := d.record(ctx, r, s, "webhook.replay", id, nil, map[string]string{"event_id": det.Delivery.EventID, "endpoint_id": det.Delivery.EndpointID}); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, safeNext(r.PostForm.Get("next"), prefix+"/overview"), http.StatusSeeOther)
}

// webhookResendSubmit sends one of this payment's past events again to the
// app's current endpoints, including any added after the event happened.
func (d *Dashboard) webhookResendSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	// Custom roles can be granted webhook.replay without payment.read. Never
	// render payment or customer details to a role that cannot read them.
	if !s.can(authz.PaymentRead) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var (
		p      store.Payment
		events []store.EventRow
	)
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, r.PathValue("id")); err != nil {
			return err
		}
		events, err = store.ListPaymentEvents(ctx, q, p.ID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	eventID := r.PostForm.Get("event_id")
	if !slices.ContainsFunc(events, func(e store.EventRow) bool { return e.ID == eventID }) {
		d.renderPayment(w, r, s, http.StatusBadRequest, "Choose one of this payment's events to send.", "")
		return
	}
	res, err := d.o.Outbound.ResendEvent(ctx, eventID)
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(ctx, r, s, "webhook.resend", eventID, nil, map[string]any{"payment_id": p.ID, "sent": res.Sent, "skipped": res.Skipped}); err != nil {
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", resendNotice(res))
}

func resendNotice(res outbound.ResendResult) string {
	var msg string
	switch res.Sent {
	case 0:
		msg = "Nothing was sent."
	case 1:
		msg = "Sent to 1 endpoint."
	default:
		msg = fmt.Sprintf("Sent to %d endpoints.", res.Sent)
	}
	if res.Skipped > 0 {
		msg += fmt.Sprintf(" Skipped %d being sent right now.", res.Skipped)
	} else if res.Sent == 0 {
		msg += " No enabled endpoint accepts this event."
	}
	return msg
}

// simulatorTarget finds the payment, the captured attempt and the simulator
// controller a "simulate ..." button acts on. It writes the error page itself.
func (d *Dashboard) simulatorTarget(w http.ResponseWriter, r *http.Request, s *session) (store.Payment, store.Attempt, simulator.Controller, bool) {
	ctx := r.Context()
	var (
		p        store.Payment
		attempts []store.Attempt
	)
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, r.PathValue("id")); err != nil {
			return err
		}
		attempts, err = store.ListAttempts(ctx, q, p.ID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return p, store.Attempt{}, nil, false
	}
	if err != nil {
		d.fail(w, err)
		return p, store.Attempt{}, nil, false
	}
	var att store.Attempt
	for _, a := range attempts {
		if a.ID == r.PostForm.Get("attempt_id") {
			att = a
		}
	}
	var ctl simulator.Controller
	if att.ID != "" && att.Status == string(state.AttemptCaptured) && p.Mode == "test" {
		if live, err := d.o.Connectors.Get(ctx, att.ProviderAccountID); err == nil {
			ctl, _ = live.Connector.(simulator.Controller)
		}
	}
	if ctl == nil {
		d.renderPayment(w, r, s, http.StatusBadRequest, "This only works on a captured test-mode payment made through the simulator.", "")
		return p, att, nil, false
	}
	return p, att, ctl, true
}

// simulateDispute opens a dispute on a test-mode payment made through the
// simulator connector. The simulator then sends its signed dispute.created
// webhook, so what appears is exactly what a real provider's dispute would
// produce.
func (d *Dashboard) simulateDispute(w http.ResponseWriter, r *http.Request, s *session) {
	p, att, ctl, ok := d.simulatorTarget(w, r, s)
	if !ok {
		return
	}
	reason := r.PostForm.Get("reason")
	switch reason {
	case "fraudulent", "product_not_received", "duplicate", "credit_not_processed":
	default:
		reason = "fraudulent"
	}
	snap, err := ctl.SimulateDispute(r.Context(), att.ProviderPaymentID, reason)
	if err != nil {
		d.renderPayment(w, r, s, http.StatusBadRequest, err.Error(), "")
		return
	}
	if err := d.record(r.Context(), r, s, "simulator.dispute", p.ID, nil, map[string]string{"dispute": snap.ProviderDisputeID, "reason": reason}); err != nil {
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Dispute simulated. It shows up under Disputes as soon as the simulator's webhook has been processed (a second or two).")
}

// simulateProviderRefund refunds a simulator payment "in the provider's own
// dashboard": Paymux did not ask for it, and learns of it from the webhook (or
// reconciliation), as it would for a refund made in Razorpay's dashboard.
func (d *Dashboard) simulateProviderRefund(w http.ResponseWriter, r *http.Request, s *session) {
	p, att, ctl, ok := d.simulatorTarget(w, r, s)
	if !ok {
		return
	}
	var amount int64
	if raw := strings.TrimSpace(r.PostForm.Get("amount")); raw != "" {
		var err error
		if amount, err = money.ParseDecimal(raw, p.Currency); err != nil || amount <= 0 {
			d.renderPayment(w, r, s, http.StatusBadRequest, "Enter the amount as a positive number like 25.50, or leave it blank to refund what is left.", "")
			return
		}
	}
	snap, err := ctl.SimulateProviderRefund(r.Context(), att.ProviderPaymentID, amount)
	if err != nil {
		d.renderPayment(w, r, s, http.StatusBadRequest, err.Error(), "")
		return
	}
	if err := d.record(r.Context(), r, s, "simulator.provider_refund", p.ID, nil, map[string]any{"refund": snap.ProviderRefundID, "amount": snap.Amount}); err != nil {
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Refund made at the simulated provider. Paymux books it as a provider refund once the webhook has been processed (a second or two).")
}

// refundNonce issues the key of one rendering of the refund form: a random
// value and its HMAC under the session's key, bound to the session and the
// payment. The form sends it back and it becomes the refund's idempotency key,
// so a resubmitted form replays the first refund.
func refundNonce(s *session, paymentID string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // the system's randomness failed; nothing safe can be done
	}
	rnd := base64.RawURLEncoding.EncodeToString(b[:])
	return rnd + "." + refundNonceMAC(s, paymentID, rnd)
}

func refundNonceMAC(s *session, paymentID, rnd string) string {
	m := hmac.New(sha256.New, s.CSRFKey)
	m.Write([]byte("refund-nonce:" + s.ID + ":" + paymentID + ":" + rnd))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func validRefundNonce(s *session, paymentID, nonce string) bool {
	rnd, mac, ok := strings.Cut(nonce, ".")
	return ok && rnd != "" && hmac.Equal([]byte(refundNonceMAC(s, paymentID, rnd)), []byte(mac))
}

// paymentWebhookSubmit queues a fresh snapshot without changing payment state.
func (d *Dashboard) paymentWebhookSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	noEndpoint := errors.New("no subscribed webhook endpoint")
	var p store.Payment
	err := d.o.DB.Write(ctx, func(tx store.Tx) error {
		var err error
		p, err = store.GetPaymentForUpdate(ctx, tx, r.PathValue("id"))
		if err != nil {
			return err
		}
		if !d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s) {
			return store.ErrNotFound
		}
		typ := "payment." + p.Status
		endpoints, err := d.o.DB.ListEnabledEndpoints(ctx, tx, p.AppID)
		if err != nil {
			return err
		}
		matched := false
		for _, ep := range endpoints {
			if ep.Mode == p.Mode && (len(ep.EventTypes) == 0 || slices.Contains(ep.EventTypes, typ)) {
				matched = true
				break
			}
		}
		if !matched {
			return noEndpoint
		}
		return d.o.Outbound.SendWebhook(ctx, tx, events.Event{OrgID: p.OrgID, AppID: p.AppID, Mode: p.Mode,
			Type: typ, ObjectType: "payment", ObjectID: p.ID, ObjectVersion: p.Version, Data: core.ViewPayment(p)})
	})
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, noEndpoint) {
		d.renderPayment(w, r, s, http.StatusBadRequest, "No enabled webhook endpoint subscribes to this payment status. Configure one in App → Webhooks first.", "")
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(ctx, r, s, "webhook.send_payment_status", p.ID, nil, map[string]any{"event_type": "payment." + p.Status, "version": p.Version}); err != nil {
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Status webhook queued. Check delivery results below.")
}

func blockReasonLabel(c store.Customer) string {
	switch {
	case c.BlockedAt.IsZero():
		return ""
	case c.BlockedReason == core.BlockReasonDeclinedCards:
		return "too many declined cards"
	default:
		return "by an operator"
	}
}

func blockedAt(d *Dashboard, c store.Customer) string {
	if c.BlockedAt.IsZero() {
		return ""
	}
	return d.fmtTime(c.BlockedAt)
}

// reviewedPayment loads the payment of a review action, or writes the
// response and reports false.
func (d *Dashboard) reviewedPayment(w http.ResponseWriter, r *http.Request, s *session) (store.Payment, bool) {
	// Custom roles can be granted payment.cancel without payment.read: never
	// act on, or render, a payment such a role cannot read.
	if !s.can(authz.PaymentRead) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return store.Payment{}, false
	}
	ctx := r.Context()
	var p store.Payment
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { p, err = store.GetPayment(ctx, q, r.PathValue("id")); return })
	if errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)) {
		http.NotFound(w, r)
		return store.Payment{}, false
	}
	if err != nil {
		d.fail(w, err)
		return store.Payment{}, false
	}
	return p, true
}

// paymentApproveSubmit approves a payment held for a declined-cards review.
func (d *Dashboard) paymentApproveSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.reviewedPayment(w, r, s)
	if !ok {
		return
	}
	got, err := d.o.Core.ApproveReview(r.Context(), s.auditActor(), p.ID)
	if err != nil {
		if errors.Is(err, core.ErrInvalidState) {
			d.renderPayment(w, r, s, http.StatusConflict, "Not approved: "+err.Error()+".", "")
			return
		}
		d.fail(w, err)
		return
	}
	if core.ApprovalPending(got) {
		d.renderPayment(w, r, s, http.StatusOK, "", "Payment approved: the provider is still confirming the capture, and the payment succeeds as soon as it does. There is no need to approve it again.")
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Payment approved: it is now succeeded and your app was notified.")
}

// heldBy is when the provider captures or drops the held authorization of p
// on its own, "" when p is not held or the provider names no time.
func (d *Dashboard) heldBy(p store.Payment) string {
	if !core.Held(p) || p.CaptureBy <= 0 {
		return ""
	}
	return d.fmtTime(time.UnixMilli(p.CaptureBy))
}

// paymentRejectSubmit rejects a held payment: the provider releases the
// authorization and the buyer is never charged.
func (d *Dashboard) paymentRejectSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.reviewedPayment(w, r, s)
	if !ok {
		return
	}
	if _, err := d.o.Core.RejectReview(r.Context(), s.auditActor(), p.ID); err != nil {
		if errors.Is(err, core.ErrInvalidState) {
			d.renderPayment(w, r, s, http.StatusConflict, "Only a payment held with an authorized, uncaptured card can be rejected.", "")
			return
		}
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Payment rejected: the hold was released, so the buyer is not charged.")
}

// paymentFraudSubmit tags (fraud=1) or untags the payment as fraud.
func (d *Dashboard) paymentFraudSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.reviewedPayment(w, r, s)
	if !ok {
		return
	}
	fraud := r.PostFormValue("fraud") == "1"
	if _, err := d.o.Core.SetFraud(r.Context(), s.auditActor(), p.ID, fraud); err != nil {
		d.fail(w, err)
		return
	}
	notice := "Fraud tag removed."
	if fraud {
		notice = "Tagged as fraud. Refund it if it is not refunded yet, and block the customer if they should not pay again."
	}
	d.renderPayment(w, r, s, http.StatusOK, "", notice)
}

// paymentAllowSubmit lets a payment refused by a pre-charge rule be paid.
func (d *Dashboard) paymentAllowSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.reviewedPayment(w, r, s)
	if !ok {
		return
	}
	if _, err := d.o.Core.AllowCheckout(r.Context(), s.auditActor(), p.ID); err != nil {
		d.fail(w, err)
		return
	}
	d.renderPayment(w, r, s, http.StatusOK, "", "Allowed: the buyer can now pay this payment. The fraud protection rules no longer apply to it.")
}

// paymentCustomerBlockSubmit blocks (blocked=1) or unblocks the payment's customer.
func (d *Dashboard) paymentCustomerBlockSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.reviewedPayment(w, r, s)
	if !ok {
		return
	}
	if p.CustomerID == "" {
		d.renderPayment(w, r, s, http.StatusBadRequest, "This payment has no customer to block.", "")
		return
	}
	blocked := r.PostFormValue("blocked") == "1"
	if _, err := d.o.Core.SetCustomerBlocked(r.Context(), s.auditActor(), p.CustomerID, blocked); err != nil {
		d.fail(w, err)
		return
	}
	notice := "Customer unblocked: they can pay again."
	if blocked {
		notice = "Customer blocked: they cannot start a payment, and a payment of theirs that succeeds goes to review."
	}
	d.renderPayment(w, r, s, http.StatusOK, "", notice)
}

// addressNote says how the card billing address in the risk JSON differs from
// the customer's billing address sent with the order, or "" when it does not
// or cannot be compared.
func addressNote(c store.Customer, riskJSON string) string {
	var r connector.PaymentRisk
	if c.ID == "" || riskJSON == "" || json.Unmarshal([]byte(riskJSON), &r) != nil {
		return ""
	}
	if !core.AddressMismatch(c.Billing.Country, r.Country) {
		return ""
	}
	return "Order billed to " + strings.ToUpper(strings.TrimSpace(c.Billing.Country))
}

// fmtTimeStep is the time of a step on the payment timeline, to the second.
func (d *Dashboard) fmtTimeStep(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(d.location()).Format("Jan 2, 15:04:05")
}

// userEmails names the dashboard's users by ID.
func (d *Dashboard) userEmails(ctx context.Context) (map[string]string, error) {
	users, err := d.o.DB.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(users))
	for _, u := range users {
		out[u.ID] = u.Email
	}
	return out, nil
}

// paymentMoney is the money panel. The fee is the settlement's where one
// lists the attempt, else what the provider reported with the payment. Fees in
// another currency than the payment's are shown in their own, with no net; only
// fees of one currency are added up, the payment's where there are any.
func (d *Dashboard) paymentMoney(p store.Payment, fees []store.AttemptFee, lines []store.PaymentFee, provider map[string]string, rate *paymentRate) moneyView {
	inDefault := map[string]string{}
	// show formats an amount and remembers what it is in the default currency.
	show := func(minor int64) string {
		s := fmtMoney(minor, p.Currency)
		if v := rate.show(minor); v != "" {
			inDefault[s] = v
		}
		return s
	}
	m := moneyView{inDefault: inDefault, Amount: show(p.Amount), Received: show(p.AmountReceived), Refunded: show(p.AmountRefunded),
		ShowReceived: p.AmountReceived != p.Amount, ShowRefunded: p.AmountRefunded > 0}
	if rate != nil {
		m.DefaultNote = rate.Note
	}
	if groups, total, cur, ok := itemizedFees(p, lines); ok {
		m.FeeGroups = groups
		m.FeeNote = "Itemized by " + cmp.Or(d.feeReporter(fees, lines, provider), "the provider")
		if cur == p.Currency {
			net := p.AmountReceived - p.AmountRefunded - total
			m.Net, m.NetNegative = show(net), net < 0
			for _, g := range groups {
				show(g.total)
				for _, l := range g.Lines {
					show(l.amount)
				}
			}
		} else {
			// Fees in another currency than the payment: no net without a rate.
			m.FeeNote += ", in " + cur
		}
		return m
	}
	var fee, tax, net int64
	var settled time.Time
	found, netKnown, allSettled := false, true, true
	var reporter string
	cur := ""
	for _, f := range fees {
		c := strings.ToUpper(cmp.Or(f.Currency, p.Currency))
		if strings.EqualFold(c, p.Currency) {
			cur = p.Currency
			break
		}
		cur = cmp.Or(cur, c)
	}
	for _, f := range fees {
		if !strings.EqualFold(cmp.Or(f.Currency, p.Currency), cur) {
			continue
		}
		found = true
		fee, tax, net = fee+f.Fee, tax+f.FeeTax, net+f.Net
		netKnown = netKnown && f.NetKnown
		if f.SettlementID == "" {
			allSettled, reporter = false, provider[f.ProviderAccountID]
		} else if f.SettledAt.After(settled) {
			settled = f.SettledAt
		}
	}
	switch {
	case !found && p.AmountReceived > 0:
		m.FeeNote = "Fee not reported yet"
	case !found:
	case allSettled:
		m.FeeNote = "Settled " + d.fmtTimeShort(settled)
	default:
		m.FeeNote = "Reported by " + cmp.Or(reporter, "the provider") + ", not yet settled"
	}
	if found && cur != p.Currency {
		m.Fee = fmtMoney(fee, cur)
		if tax > 0 {
			m.FeeTax = fmtMoney(tax, cur)
		}
		m.FeeNote += ", in " + cur
	} else if found {
		m.Fee = show(fee)
		if tax > 0 {
			m.FeeTax = show(tax)
		}
		if netKnown {
			m.Net = show(net)
		}
	}
	return m
}

// feeReporter names the provider account behind a payment's fee lines.
func (d *Dashboard) feeReporter(fees []store.AttemptFee, lines []store.PaymentFee, provider map[string]string) string {
	if len(lines) == 0 {
		return ""
	}
	for _, f := range fees {
		if f.AttemptID == lines[0].AttemptID {
			return provider[f.ProviderAccountID]
		}
	}
	if len(provider) == 1 {
		for _, n := range provider {
			return n
		}
	}
	return ""
}

// itemizedFees groups a payment's fee lines by kind and returns their total
// and currency: the payment's when any line is in it, else the one the
// provider books its fees in (Whop's are in USD whatever the buyer paid).
// ok is false when there are none.
func itemizedFees(p store.Payment, lines []store.PaymentFee) (groups []feeGroup, total int64, cur string, ok bool) {
	for _, l := range lines {
		if strings.EqualFold(l.Currency, p.Currency) {
			cur = p.Currency
			break
		}
		if cur == "" && l.Amount != 0 {
			cur = strings.ToUpper(l.Currency)
		}
	}
	sums := map[string]int64{}
	rows := map[string][]feeRow{}
	for _, l := range lines {
		if !strings.EqualFold(l.Currency, cur) || l.Amount == 0 {
			continue
		}
		kind := l.Kind
		if !slices.ContainsFunc(feeGroupLabels, func(g struct{ kind, label string }) bool { return g.kind == kind }) {
			kind = "other"
		}
		sums[kind] += l.Amount
		total += l.Amount
		rows[kind] = append(rows[kind], feeRow{Label: l.Label, Amount: fmtMoney(-l.Amount, cur), Title: l.Code, amount: -l.Amount})
		ok = true
	}
	for _, g := range feeGroupLabels {
		if len(rows[g.kind]) == 0 {
			continue
		}
		groups = append(groups, feeGroup{Label: g.label, Total: fmtMoney(-sums[g.kind], cur), Lines: rows[g.kind], total: -sums[g.kind]})
	}
	return groups, total, cur, ok
}

// paymentAlerts are the banners above the page: what needs a look first.
func paymentAlerts(p store.Payment, events []store.EventRow, g glanceView) []alertView {
	var out []alertView
	lastReason := func(typ string) string {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Type == typ {
				return reviewWhy(eventReason(events[i].Data))
			}
		}
		return ""
	}
	switch {
	case p.Status == string(state.PaymentNeedsReview):
		out = append(out, alertView{Kind: "review", Tone: toneWarn, Title: "Under review", Text: lastReason("payment.needs_review")})
	case core.Blocked(p):
		out = append(out, alertView{Kind: "blocked", Tone: toneFail, Title: "Blocked before charge", Text: lastReason("payment.risk_blocked")})
	case p.Status == string(state.PaymentFailed):
		out = append(out, alertView{Kind: "failed", Tone: toneFail, Title: "Payment failed", Text: g.LastFailure})
	}
	if g.WebhooksFailing > 0 {
		out = append(out, alertView{Kind: "webhooks", Tone: toneFail, Title: g.Webhooks + " webhook deliveries", Text: "your app missed the latest change"})
	}
	return out
}

// addressLines is a billing address as at most two lines: the street, then the
// city, state, postal code and country.
func addressLines(b store.Billing) []string {
	join := func(sep string, parts ...string) string {
		var kept []string
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, sep)
	}
	var out []string
	if street := join(", ", b.Line1, b.Line2); street != "" {
		out = append(out, street)
	}
	if place := join(", ", b.City, join(" ", b.StateCode, b.PostalCode), countryName(strings.TrimSpace(b.Country))); place != "" {
		out = append(out, place)
	}
	return out
}

// triedAttempts counts the attempts a buyer paid on or a provider settled,
// for providers that record no tries of their own. An attempt still created or
// pending is a checkout the buyer opened without trying a card: it is not a
// payment attempt yet.
func triedAttempts(atts []store.Attempt) int {
	n := 0
	for _, a := range atts {
		switch state.AttemptStatus(a.Status) {
		case state.AttemptCreated, state.AttemptPending:
		default:
			n++
		}
	}
	return n
}
