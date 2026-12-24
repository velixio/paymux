package dashboard

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/billingform"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

// bankFormView is the Record bank transfer form as typed.
type bankFormView struct {
	Accounts []appOpt // one per app and bank account it is linked to; the ID names both
	States   []appOpt
	F        bankFormValues
}

type bankFormValues struct {
	Account, Name, Email, Country, StateCode, GSTIN, LegalName, Line1, City, PostalCode, Amount, Currency, OrderRef, Description string
}

// bankPanel is the bank transfer part of a payment page: what to record next.
type bankPanel struct {
	CanReceive, CanCancel, CanRefund, RefundOpen bool
	Today, Left                                  string
	// The two forms as typed, or their starting values.
	ReceivedAmount, ReceivedOn, ReceivedUTR string
	RefundAmount, RefundUTR, RefundReason   string
}

// docLink is an invoice or credit note issued for a payment.
type docLink struct{ Label, Number, Href string }

func (d *Dashboard) routesBankTransfer() {
	m := d.mux
	m.HandleFunc("GET "+prefix+"/payments/bank-transfer", d.authed(authz.PaymentCreate, d.bankTransferPage))
	m.HandleFunc("POST "+prefix+"/payments/bank-transfer", d.authed(authz.PaymentCreate, d.bankTransferCreate))
	m.HandleFunc("POST "+prefix+"/payments/{id}/bank-received", d.authed(authz.PaymentCreate, d.bankReceivedSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/bank-cancel", d.authed(authz.PaymentCancel, d.bankCancelSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/bank-refund", d.authed(authz.RefundCreate, d.bankRefundSubmit))
}

func isManual(name string) bool {
	_, info, ok := connector.Lookup(name)
	return ok && info.Manual
}

// bankAccounts lists the active bank accounts of the apps the user sees, in
// the session's mode.
func (d *Dashboard) bankAccounts(r *http.Request, s *session) ([]appOpt, error) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		return nil, err
	}
	var out []appOpt
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		out = nil
		apps, err := store.ListAppsInMode(ctx, q, org, d.mode(r, s))
		if err != nil {
			return err
		}
		for _, a := range s.visibleApps(apps) {
			accounts, err := store.ListAppProviderAccounts(ctx, q, a.ID, d.mode(r, s))
			if err != nil {
				return err
			}
			for _, pa := range accounts {
				if isManual(pa.Connector) && pa.Status == "active" {
					out = append(out, appOpt{ID: a.ID + "|" + pa.ID, Name: a.Name + " - " + pa.Name})
				}
			}
		}
		return nil
	})
	return out, err
}

func (d *Dashboard) bankTransferPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderBankTransfer(w, r, s, http.StatusOK, bankFormValues{Country: "IN", Currency: "INR"}, "")
}

func (d *Dashboard) renderBankTransfer(w http.ResponseWriter, r *http.Request, s *session, status int, f bankFormValues, errMsg string) {
	accounts, err := d.bankAccounts(r, s)
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "payments", "Record a bank transfer")
	v.Bank, v.Error = &bankFormView{Accounts: accounts, States: stateOptions(), F: f}, errMsg
	d.render(w, status, "dash_bank_transfer", v)
}

func (d *Dashboard) bankTransferCreate(w http.ResponseWriter, r *http.Request, s *session) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := bankFormValues{Account: get("account"), Name: get("name"), Email: get("email"), Country: strings.ToUpper(get("country")), StateCode: get("state_code"),
		GSTIN: strings.ToUpper(get("gstin")), LegalName: get("legal_name"), Line1: get("line1"), City: get("city"), PostalCode: get("postal_code"),
		Amount: get("amount"), Currency: strings.ToUpper(get("currency")), OrderRef: get("order_ref"), Description: get("description")}
	again := func(msg string) { d.renderBankTransfer(w, r, s, http.StatusBadRequest, f, msg) }

	accounts, err := d.bankAccounts(r, s)
	if err != nil {
		d.fail(w, err)
		return
	}
	appID, accountID, _ := strings.Cut(f.Account, "|")
	known := false
	for _, a := range accounts {
		known = known || a.ID == f.Account
	}
	if !known { // another app's account answers as a missing one
		http.NotFound(w, r)
		return
	}
	amount, err := majorToMinor(f.Amount, f.Currency)
	if err != nil || amount <= 0 {
		again("The amount must be a positive number such as 499 or 1,499.50, in a currency such as INR.")
		return
	}
	if len(f.City) > 100 {
		again("The city is too long.")
		return
	}
	// The invoice needs what a buyer is asked at checkout, by the same rules.
	need := billingform.NeedFor("state_required", true, f.Currency, amount, store.Customer{Billing: store.Billing{Country: f.Country}}, true)
	buyer, problem := billingform.Parse(r.PostForm, f.Currency, need)
	if problem != "" {
		again(bankBuyerProblem(problem))
		return
	}
	buyer.Billing.City = f.City
	p, err := d.o.Core.CreateBankPayment(r.Context(), core.BankPaymentInput{Scope: core.Scope{AppID: appID, Mode: d.mode(r, s)}, Actor: s.auditActor(),
		ProviderAccountID: accountID, Amount: amount, Currency: f.Currency, OrderRef: f.OrderRef, Description: f.Description,
		Customer: &core.CustomerInput{Name: buyer.Name, Email: buyer.Email, Billing: buyer.Billing}, Country: buyer.Billing.Country})
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrInvalid), errors.Is(err, core.ErrCurrencyNotAccepted):
		again(sentence(err.Error()))
	case errors.Is(err, core.ErrNotFound):
		http.NotFound(w, r)
	default:
		d.fail(w, err)
	}
}

// stateOptions lists the GST states by name.
func stateOptions() []appOpt {
	var out []appOpt
	for code, name := range tax.StateCodes() {
		out = append(out, appOpt{ID: code, Name: name})
	}
	slices.SortFunc(out, func(a, b appOpt) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// bankBuyerProblem words a billing form problem for the operator, who types
// the buyer's details rather than their own.
func bankBuyerProblem(key string) string {
	switch strings.TrimPrefix(key, "billing.err.") {
	case "name":
		return "Enter the buyer's name."
	case "email":
		return "Enter a valid email address, or leave it empty."
	case "country", "country_required":
		return "Enter the buyer's country as two letters, such as IN or US."
	case "state_invalid", "state_required":
		return "Choose the buyer's state: it decides the GST on the invoice."
	case "gstin":
		return "That GSTIN is not valid."
	case "legal_name":
		return "Enter the legal name the GSTIN is registered to."
	case "gst_state":
		return "The GSTIN belongs to a different state than the one chosen."
	case "address":
		return "Enter the buyer's address: an invoice of this size needs it."
	case "pin":
		return "Enter the buyer's six-digit PIN code: an invoice of this size needs it."
	}
	return "One of the buyer's details is too long."
}

// sentence makes a core message read as one on a page.
func sentence(msg string) string {
	if msg == "" {
		return msg
	}
	_, n := utf8.DecodeRuneInString(msg)
	return strings.ToUpper(msg[:n]) + msg[n:] + "."
}

// bankPayment loads the payment of a bank form for a user who may see it, or
// answers the request itself.
func (d *Dashboard) bankPayment(w http.ResponseWriter, r *http.Request, s *session) (store.Payment, bool) {
	ctx := r.Context()
	// Custom roles can be granted these actions without payment.read. Never
	// render payment or customer details to a role that cannot read them.
	if !s.can(authz.PaymentRead) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return store.Payment{}, false
	}
	var p store.Payment
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { p, err = store.GetPayment(ctx, q, r.PathValue("id")); return })
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(ctx, p.OrgID) || !s.seesApp(p.AppID) || p.Mode != d.mode(r, s)):
		http.NotFound(w, r)
	case err != nil:
		d.fail(w, err)
	default:
		return p, true
	}
	return store.Payment{}, false
}

func (d *Dashboard) bankReceivedSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.bankPayment(w, r, s)
	if !ok {
		return
	}
	again := func(msg string) { d.renderPayment(w, r, s, http.StatusBadRequest, msg, "") }
	amount, err := majorToMinor(r.PostForm.Get("received_amount"), p.Currency)
	if err != nil || amount <= 0 {
		again("Enter the amount received as a positive number like 1,180.00.")
		return
	}
	_, err = d.o.Core.MarkBankReceived(r.Context(), core.BankReceipt{Scope: core.Scope{AppID: p.AppID, Mode: p.Mode}, Actor: s.auditActor(), PaymentID: p.ID,
		Amount: amount, UTR: r.PostForm.Get("received_utr"), ReceivedOn: strings.TrimSpace(r.PostForm.Get("received_on"))})
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrConflict):
		again("This UTR is already recorded on another payment.")
	case errors.Is(err, core.ErrInvalid), errors.Is(err, core.ErrInvalidState):
		again(sentence(err.Error()))
	default:
		d.fail(w, err)
	}
}

// bankCancelSubmit cancels a bank payment nothing was received for: one entered
// by mistake, or for an amount the buyer did not send.
func (d *Dashboard) bankCancelSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.bankPayment(w, r, s)
	if !ok {
		return
	}
	bank := false
	err := d.o.DB.Read(r.Context(), func(q store.Querier) error {
		bank = false
		attempts, err := store.ListAttempts(r.Context(), q, p.ID)
		if err != nil {
			return err
		}
		for _, a := range attempts {
			pa, err := store.GetProviderAccount(r.Context(), q, a.ProviderAccountID)
			if err != nil {
				return err
			}
			bank = bank || isManual(pa.Connector)
		}
		return nil
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	if !bank {
		http.NotFound(w, r)
		return
	}
	_, err = d.o.Core.CancelPayment(r.Context(), core.Scope{AppID: p.AppID, Mode: p.Mode}, s.auditActor(), p.ID)
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrInvalidState):
		d.renderPayment(w, r, s, http.StatusBadRequest, sentence(err.Error()), "")
	default:
		d.fail(w, err)
	}
}

func (d *Dashboard) bankRefundSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	p, ok := d.bankPayment(w, r, s)
	if !ok {
		return
	}
	again := func(msg string) { d.renderPayment(w, r, s, http.StatusBadRequest, msg, "") }
	amount, err := majorToMinor(r.PostForm.Get("refund_amount"), p.Currency)
	if err != nil || amount <= 0 {
		again("Enter the amount sent back as a positive number like 180.00.")
		return
	}
	_, err = d.o.Core.RecordBankRefund(r.Context(), core.BankRefund{Scope: core.Scope{AppID: p.AppID, Mode: p.Mode}, Actor: s.auditActor(), PaymentID: p.ID,
		Amount: amount, UTR: r.PostForm.Get("refund_utr"), Reason: r.PostForm.Get("refund_reason")})
	switch {
	case err == nil:
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
	case errors.Is(err, core.ErrRefundExceeds):
		again("That is more than is left to refund on this payment.")
	case errors.Is(err, core.ErrNotRefundable):
		again("The money has not been received, so there is nothing to refund.")
	case errors.Is(err, core.ErrInvalid), errors.Is(err, core.ErrConflict), errors.Is(err, core.ErrInvalidState):
		again(sentence(err.Error()))
	default:
		d.fail(w, err)
	}
}

// bankPanel is what a payment page offers for the payment's bank transfer a:
// recording the money, or money sent back. left is what can still be refunded.
func (d *Dashboard) bankPanel(s *session, form url.Values, p store.Payment, a store.Attempt, left int64) *bankPanel {
	captured := a.Status == string(state.AttemptCaptured)
	b := &bankPanel{Today: d.o.Now().In(tax.IST).Format("2006-01-02"),
		CanReceive: !captured && p.Status != string(state.PaymentCanceled) && s.can(authz.PaymentCreate),
		CanCancel:  p.Status == string(state.PaymentCreated) && s.can(authz.PaymentCancel),
		CanRefund:  captured && left > 0 && s.can(authz.RefundCreate)}
	b.ReceivedAmount, b.ReceivedOn = plainMajor(p.Amount, p.Currency), b.Today
	if captured {
		b.Left = fmtMoney(left, a.CurrencyReceived)
	}
	if form.Has("received_utr") {
		b.ReceivedAmount, b.ReceivedOn, b.ReceivedUTR = form.Get("received_amount"), form.Get("received_on"), form.Get("received_utr")
	}
	if form.Has("refund_utr") {
		b.RefundOpen = true
		b.RefundAmount, b.RefundUTR, b.RefundReason = form.Get("refund_amount"), form.Get("refund_utr"), form.Get("refund_reason")
	}
	return b
}

// plainMajor is an amount as a form field takes it: "1180.00".
func plainMajor(minor int64, currency string) string {
	s, err := money.FormatDecimal(minor, currency)
	if err != nil {
		return ""
	}
	return s
}

// paymentDocuments links the invoices and credit notes of a payment.
func (d *Dashboard) paymentDocuments(ctx context.Context, paymentID string) ([]docLink, error) {
	var out []docLink
	err := d.o.DB.Read(ctx, func(q store.Querier) error {
		out = nil
		invoices, err := store.InvoicesForPayment(ctx, q, paymentID)
		if err != nil {
			return err
		}
		for _, i := range invoices {
			out = append(out, docLink{"Invoice", i.Number, prefix + "/invoices/" + i.ID})
		}
		notes, err := store.CreditNotesForPayment(ctx, q, paymentID)
		if err != nil {
			return err
		}
		for _, n := range notes {
			out = append(out, docLink{"Credit note", n.Number, prefix + "/credit-notes/" + n.ID})
		}
		return nil
	})
	return out, err
}
