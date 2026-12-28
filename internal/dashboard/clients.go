package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/clients"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

// clientsView is the data of the customer, new invoice, email sender and
// payout voucher pages.
type clientsView struct {
	CanEdit bool
	// customers
	Rows []clientRow
	New  bool
	ID   string
	// The customer as saved, whatever the form below holds.
	AppName, AccountName, Email string
	DueDays                     int
	Accounts                    []appOpt // one per app and bank account; the ID names both, as in bankFormView
	States                      []appOpt
	F                           clientForm
	Invoices                    []clientInvoice
	Monthly                     []monthlyRow
	M                           monthlyForm
	// new invoice
	Order orderForm
	Today string
	// email senders
	Senders    []senderRow
	SenderApps []senderApp
	S          senderForm
	Default    bool
	// payout vouchers
	Vouchers []voucherRow
	V        voucherForm
}

type clientRow struct{ ID, Name, Email, App, Account, Country string }

type clientForm struct {
	Account, Name, Email, Country, StateCode, GSTIN, LegalName, Line1, Line2, City, PostalCode, DueDays string
	PayOnline                                                                                           bool
}

type clientInvoice struct{ Number, Href, Date, DueOn, Total, Status string }

type monthlyRow struct {
	ID, Amount, Description, Next, Last, End string
	Day                                      int
	Paused                                   bool
}

type monthlyForm struct{ Account, Amount, Currency, Description, Day, StartOn, EndOn string }

type orderForm struct{ Account, Amount, Currency, Description, OrderRef, DueOn string }

type senderRow struct{ ID, From, Host, Username, Apps string }

type senderApp struct{ ID, Name, Sender string }

type senderForm struct{ ID, From, Host, Port, Username string }

type voucherRow struct {
	ID, Number, ReceivedOn, Payer, Reference, Net, Invoices string
	Void                                                    bool
}

type voucherForm struct {
	Entity, ReceivedOn, Payer, PayerAddress, Reference, BankRef, Currency, Gross, Refunds, Fees, InvoiceFrom, InvoiceTo string
}

func (d *Dashboard) routesClients() {
	if d.o.Clients == nil {
		return
	}
	m := d.mux
	m.HandleFunc("GET "+prefix+"/customers", d.authed(authz.PaymentRead, d.customersPage))
	m.HandleFunc("GET "+prefix+"/customers/new", d.authed(authz.PaymentCreate, d.customerNew))
	m.HandleFunc("POST "+prefix+"/customers", d.authed(authz.PaymentCreate, d.readsPayments(d.customerCreate)))
	m.HandleFunc("GET "+prefix+"/customers/{id}", d.authed(authz.PaymentRead, d.customerPage))
	m.HandleFunc("POST "+prefix+"/customers/{id}", d.authed(authz.PaymentCreate, d.readsPayments(d.customerUpdate)))
	m.HandleFunc("POST "+prefix+"/customers/{id}/monthly", d.authed(authz.PaymentCreate, d.readsPayments(d.monthlyCreate)))
	m.HandleFunc("POST "+prefix+"/customers/{id}/monthly/{schedule}", d.authed(authz.PaymentCreate, d.readsPayments(d.monthlyPause)))
	m.HandleFunc("GET "+prefix+"/invoices/new", d.authed(authz.PaymentCreate, d.readsPayments(d.orderPage)))
	m.HandleFunc("POST "+prefix+"/invoices/new", d.authed(authz.PaymentCreate, d.readsPayments(d.orderSubmit)))

	m.HandleFunc("GET "+prefix+"/email-senders", d.authed(authz.SettingsRead, d.orgWide(d.sendersPage)))
	m.HandleFunc("POST "+prefix+"/email-senders", d.authed(authz.SettingsWrite, d.orgWide(d.recent(d.senderSave))))
	m.HandleFunc("POST "+prefix+"/email-senders/apps", d.authed(authz.SettingsWrite, d.orgWide(d.recent(d.senderApps))))
	m.HandleFunc("POST "+prefix+"/email-senders/{id}/test", d.authed(authz.SettingsWrite, d.orgWide(d.recent(d.senderTest))))

	m.HandleFunc("GET "+prefix+"/payout-vouchers", d.authed(authz.PaymentRead, d.orgWide(d.vouchersPage)))
	m.HandleFunc("POST "+prefix+"/payout-vouchers", d.authed(authz.SettingsWrite, d.orgWide(d.voucherCreate)))
	m.HandleFunc("GET "+prefix+"/payout-vouchers/{id}/pdf", d.authed(authz.PaymentRead, d.orgWide(d.voucherPDF)))
	m.HandleFunc("POST "+prefix+"/payout-vouchers/{id}/void", d.authed(authz.SettingsWrite, d.orgWide(d.voucherVoid)))
}

// readsPayments refuses a custom role that was given the action without
// payment.read: these pages show customers.
func (d *Dashboard) readsPayments(h authedHandler) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, s *session) {
		if !s.can(authz.PaymentRead) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h(w, r, s)
	}
}

// refused is the text of an error the operator can act on, "" for any other.
func refused(err error) string {
	if errors.Is(err, clients.ErrInvalid) || errors.Is(err, core.ErrInvalid) || errors.Is(err, core.ErrCurrencyNotAccepted) || errors.Is(err, invoice.ErrInvalid) {
		return sentence(strings.TrimSuffix(strings.TrimPrefix(err.Error(), "invalid: "), "."))
	}
	return ""
}

func (d *Dashboard) clientsShell(r *http.Request, s *session, active, title string) view {
	v := d.shell(r, s, active, title)
	v.Clients = &clientsView{CanEdit: s.can(authz.PaymentCreate), Today: d.today()}
	return v
}

// ---- customers ----

func (d *Dashboard) customersPage(w http.ResponseWriter, r *http.Request, s *session) {
	v := d.clientsShell(r, s, "customers", "Customers")
	rows, err := d.clientRows(r, s)
	if err != nil {
		d.fail(w, err)
		return
	}
	v.Clients.Rows = rows
	d.render(w, http.StatusOK, "dash_customers", v)
}

func (d *Dashboard) clientRows(r *http.Request, s *session) ([]clientRow, error) {
	ctx, mode := r.Context(), d.mode(r, s)
	org, err := d.orgID(ctx)
	if err != nil {
		return nil, err
	}
	var out []clientRow
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		out = nil
		apps, err := store.ListAppsInMode(ctx, q, org, mode)
		if err != nil {
			return err
		}
		for _, a := range s.visibleApps(apps) {
			names := map[string]string{}
			accounts, err := store.ListAppProviderAccounts(ctx, q, a.ID, mode)
			if err != nil {
				return err
			}
			for _, pa := range accounts {
				names[pa.ID] = pa.Name
			}
			list, err := store.ManagedCustomers(ctx, q, a.ID, mode)
			if err != nil {
				return err
			}
			for _, c := range list {
				out = append(out, clientRow{ID: c.ID, Name: c.Name, Email: c.Email, App: a.Name, Account: names[c.BankAccountID], Country: c.Billing.Country})
			}
		}
		return nil
	})
	return out, err
}

// client loads the kept customer of a page, or answers the request itself.
func (d *Dashboard) client(w http.ResponseWriter, r *http.Request, s *session, id string) (store.Customer, bool) {
	var c store.Customer
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) { c, err = store.GetCustomer(r.Context(), q, id); return })
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && (!c.Managed || !d.inOrg(r.Context(), c.OrgID) || !s.seesApp(c.AppID) || c.Mode != d.mode(r, s)):
		http.NotFound(w, r)
	case err != nil:
		d.fail(w, err)
	default:
		return c, true
	}
	return c, false
}

func (d *Dashboard) customerNew(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderCustomer(w, r, s, http.StatusOK, store.Customer{}, clientForm{Country: "IN", DueDays: "15"}, monthlyForm{}, "")
}

func (d *Dashboard) customerPage(w http.ResponseWriter, r *http.Request, s *session) {
	if c, ok := d.client(w, r, s, r.PathValue("id")); ok {
		d.renderCustomer(w, r, s, http.StatusOK, c, formOf(c), d.newMonthly(r.Context(), c), "")
	}
}

func formOf(c store.Customer) clientForm {
	b := c.Billing
	return clientForm{Account: c.AppID + "|" + c.BankAccountID, Name: c.Name, Email: c.Email, Country: b.Country, StateCode: b.StateCode, GSTIN: b.GSTIN,
		LegalName: b.LegalName, Line1: b.Line1, Line2: b.Line2, City: b.City, PostalCode: b.PostalCode, DueDays: strconv.Itoa(c.DueDays), PayOnline: c.PayOnline}
}

func (d *Dashboard) newMonthly(ctx context.Context, c store.Customer) monthlyForm {
	return monthlyForm{Account: c.AppID + "|" + c.BankAccountID, Currency: d.usualCurrency(ctx, c), Day: "1", StartOn: d.today()}
}

// usualCurrency is the currency a new invoice of c starts with: rupees in
// India and dollars abroad, unless the customer's bank account takes neither.
func (d *Dashboard) usualCurrency(ctx context.Context, c store.Customer) string {
	cur := "USD"
	if c.Billing.Country == "IN" {
		cur = "INR"
	}
	var pa store.ProviderAccount
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { pa, err = store.GetProviderAccount(ctx, q, c.BankAccountID); return })
	if err == nil && len(pa.AcceptedCurrencies) > 0 && !slices.Contains(pa.AcceptedCurrencies, cur) {
		return pa.AcceptedCurrencies[0]
	}
	return cur
}

// renderCustomer shows the page of c, or the form of a new one when c is zero.
func (d *Dashboard) renderCustomer(w http.ResponseWriter, r *http.Request, s *session, status int, c store.Customer, f clientForm, m monthlyForm, errMsg string) {
	ctx := r.Context()
	accounts, err := d.bankAccounts(r, s, false)
	if err != nil {
		d.fail(w, err)
		return
	}
	title := "New customer"
	if c.ID != "" {
		title = c.Name
	}
	v := d.clientsShell(r, s, "customers", title)
	cv := v.Clients
	cv.New, cv.ID, cv.States, cv.F, cv.M, v.Error = c.ID == "", c.ID, stateOptions(), f, m, errMsg
	cv.Accounts = accounts
	if c.ID != "" {
		cv.Accounts = accountsOf(accounts, c.AppID) // a customer stays with its app
		var app store.App
		var invoices []store.Invoice
		var monthly []store.InvoiceSchedule
		credited := map[string]bool{}
		paid := map[string]string{}
		err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
			if app, err = store.GetApp(ctx, q, c.AppID); err != nil {
				return err
			}
			if invoices, err = store.CustomerInvoices(ctx, q, c.ID); err != nil {
				return err
			}
			for _, i := range invoices {
				p, err := store.GetPayment(ctx, q, i.PaymentID)
				if err != nil {
					return err
				}
				paid[i.ID] = invoiceState(i, p, d.today())
				notes, err := store.CreditNotesForInvoice(ctx, q, i.ID)
				if err != nil {
					return err
				}
				var sum int64
				for _, n := range notes {
					sum += n.Total
				}
				credited[i.ID] = sum >= i.Total && i.Total > 0
			}
			monthly, err = store.CustomerInvoiceSchedules(ctx, q, c.ID)
			return err
		})
		if err != nil {
			d.fail(w, err)
			return
		}
		cv.AppName, cv.Email, cv.DueDays = app.Name, c.Email, c.DueDays
		for _, a := range cv.Accounts {
			if a.ID == c.AppID+"|"+c.BankAccountID {
				cv.AccountName = strings.TrimPrefix(a.Name, app.Name+" - ")
			}
		}
		for _, i := range invoices {
			st := paid[i.ID]
			if credited[i.ID] {
				st = "credited"
			}
			cv.Invoices = append(cv.Invoices, clientInvoice{Number: i.Number, Href: prefix + "/invoices/" + i.ID, Date: i.IssuedAt.In(tax.IST).Format("2006-01-02"),
				DueOn: i.DueOn, Total: fmtMoney(i.Total, i.Currency), Status: st})
		}
		for _, sc := range monthly {
			cv.Monthly = append(cv.Monthly, monthlyRow{ID: sc.ID, Amount: fmtMoney(sc.Amount, sc.Currency), Description: sc.Description, Day: sc.Day,
				Next: clients.NextIssue(sc, d.o.Now()), Last: sc.LastMonth, End: sc.EndOn, Paused: sc.Paused})
		}
	}
	d.render(w, status, "dash_customer", v)
}

// invoiceState words where the money of an invoice stands.
func invoiceState(i store.Invoice, p store.Payment, today string) string {
	switch {
	case p.AmountReceived > 0:
		return "paid"
	case p.Status == "canceled":
		return "canceled"
	case i.DueOn != "" && i.DueOn < today:
		return "overdue"
	}
	return "unpaid"
}

func accountsOf(all []appOpt, appID string) []appOpt {
	return slices.DeleteFunc(slices.Clone(all), func(a appOpt) bool { return !strings.HasPrefix(a.ID, appID+"|") })
}

// pickedAccount splits an app and bank account choice the user may make.
func (d *Dashboard) pickedAccount(r *http.Request, s *session, choice string) (appID, accountID string, ok bool, err error) {
	accounts, err := d.bankAccounts(r, s, false)
	if err != nil {
		return "", "", false, err
	}
	appID, accountID, _ = strings.Cut(choice, "|")
	return appID, accountID, slices.ContainsFunc(accounts, func(a appOpt) bool { return a.ID == choice }), nil
}

func (d *Dashboard) customerCreate(w http.ResponseWriter, r *http.Request, s *session) {
	d.saveCustomer(w, r, s, store.Customer{})
}

func (d *Dashboard) customerUpdate(w http.ResponseWriter, r *http.Request, s *session) {
	if c, ok := d.client(w, r, s, r.PathValue("id")); ok {
		d.saveCustomer(w, r, s, c)
	}
}

func (d *Dashboard) saveCustomer(w http.ResponseWriter, r *http.Request, s *session, old store.Customer) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := clientForm{Account: get("account"), Name: get("name"), Email: get("email"), Country: get("country"), StateCode: get("state_code"),
		GSTIN: strings.ToUpper(get("gstin")), LegalName: get("legal_name"), Line1: get("line1"), Line2: get("line2"), City: get("city"),
		PostalCode: get("postal_code"), DueDays: get("due_days"), PayOnline: get("pay_online") != ""}
	again := func(msg string) {
		m := monthlyForm{}
		if old.ID != "" {
			m = d.newMonthly(r.Context(), old)
		}
		d.renderCustomer(w, r, s, http.StatusBadRequest, old, f, m, msg)
	}
	appID, accountID, ok, err := d.pickedAccount(r, s, f.Account)
	if err != nil {
		d.fail(w, err)
		return
	}
	if !ok || old.ID != "" && appID != old.AppID {
		again("Choose the bank account the customer pays into.")
		return
	}
	days, err := strconv.Atoi(f.DueDays)
	if err != nil {
		again("Enter the days to pay as a number, such as 15.")
		return
	}
	id, err := d.o.Clients.SaveCustomer(r.Context(), s.auditActor(), store.Customer{ID: old.ID, AppID: appID, Mode: d.mode(r, s), Name: f.Name, Email: f.Email,
		Billing: store.Billing{Country: f.Country, StateCode: f.StateCode, GSTIN: f.GSTIN, LegalName: f.LegalName, Line1: f.Line1, Line2: f.Line2,
			City: f.City, PostalCode: f.PostalCode}, BankAccountID: accountID, DueDays: days, PayOnline: f.PayOnline})
	if msg := refused(err); msg != "" {
		again(msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/customers/"+id, http.StatusSeeOther)
}

// ---- monthly invoices ----

func (d *Dashboard) monthlyCreate(w http.ResponseWriter, r *http.Request, s *session) {
	c, ok := d.client(w, r, s, r.PathValue("id"))
	if !ok {
		return
	}
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := monthlyForm{Account: get("account"), Amount: get("amount"), Currency: get("currency"), Description: get("description"), Day: get("day"),
		StartOn: get("start_on"), EndOn: get("end_on")}
	again := func(msg string) { d.renderCustomer(w, r, s, http.StatusBadRequest, c, formOf(c), f, msg) }
	appID, accountID, _ := strings.Cut(f.Account, "|")
	amount, err := majorToMinor(f.Amount, f.Currency)
	if err != nil || amount <= 0 {
		again("The amount must be a positive number such as 499 or 1,499.50.")
		return
	}
	day, err := strconv.Atoi(f.Day)
	if err != nil || appID != c.AppID {
		again("Choose the bank account and the day of the month.")
		return
	}
	_, err = d.o.Clients.AddSchedule(r.Context(), s.auditActor(), store.InvoiceSchedule{AppID: c.AppID, Mode: c.Mode, CustomerID: c.ID, BankAccountID: accountID,
		Amount: amount, Currency: f.Currency, Description: f.Description, Day: day, StartOn: f.StartOn, EndOn: f.EndOn})
	if msg := refused(err); msg != "" {
		again(msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/customers/"+c.ID, http.StatusSeeOther)
}

func (d *Dashboard) monthlyPause(w http.ResponseWriter, r *http.Request, s *session) {
	c, ok := d.client(w, r, s, r.PathValue("id"))
	if !ok {
		return
	}
	var sc store.InvoiceSchedule
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		sc, err = store.GetInvoiceSchedule(r.Context(), q, r.PathValue("schedule"))
		return
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && sc.CustomerID != c.ID {
		http.NotFound(w, r)
		return
	}
	if err == nil {
		err = d.o.Clients.PauseSchedule(r.Context(), s.auditActor(), sc.ID, r.PostForm.Get("paused") == "1")
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/customers/"+c.ID, http.StatusSeeOther)
}

// ---- new invoice ----

func (d *Dashboard) orderPage(w http.ResponseWriter, r *http.Request, s *session) {
	id := r.URL.Query().Get("customer")
	if id == "" {
		v := d.clientsShell(r, s, "invoices", "New invoice")
		rows, err := d.clientRows(r, s)
		if err != nil {
			d.fail(w, err)
			return
		}
		v.Clients.Rows = rows
		d.render(w, http.StatusOK, "dash_invoice_new", v)
		return
	}
	if c, ok := d.client(w, r, s, id); ok {
		d.renderOrder(w, r, s, http.StatusOK, c, orderForm{Account: c.AppID + "|" + c.BankAccountID, Currency: d.usualCurrency(r.Context(), c),
			DueOn: d.o.Now().In(tax.IST).AddDate(0, 0, c.DueDays).Format("2006-01-02")}, "")
	}
}

func (d *Dashboard) renderOrder(w http.ResponseWriter, r *http.Request, s *session, status int, c store.Customer, f orderForm, errMsg string) {
	accounts, err := d.bankAccounts(r, s, false)
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.clientsShell(r, s, "invoices", "New invoice")
	v.Clients.ID, v.Clients.F, v.Clients.Order, v.Clients.Accounts, v.Error = c.ID, formOf(c), f, accountsOf(accounts, c.AppID), errMsg
	d.render(w, status, "dash_invoice_new", v)
}

func (d *Dashboard) orderSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	c, ok := d.client(w, r, s, get("customer"))
	if !ok {
		return
	}
	f := orderForm{Account: get("account"), Amount: get("amount"), Currency: get("currency"), Description: get("description"), OrderRef: get("order_ref"), DueOn: get("due_on")}
	again := func(msg string) { d.renderOrder(w, r, s, http.StatusBadRequest, c, f, msg) }
	appID, accountID, _ := strings.Cut(f.Account, "|")
	if appID != c.AppID || accountID == "" {
		again("Choose the bank account the customer pays into.")
		return
	}
	amount, err := majorToMinor(f.Amount, f.Currency)
	if err != nil || amount <= 0 {
		again("The amount must be a positive number such as 499 or 1,499.50.")
		return
	}
	p, err := d.o.Clients.Issue(r.Context(), s.auditActor(), clients.Order{CustomerID: c.ID, AppID: c.AppID, Mode: c.Mode, BankAccountID: accountID,
		Amount: amount, Currency: f.Currency, Description: f.Description, OrderRef: f.OrderRef, DueOn: f.DueOn})
	if msg := refused(err); msg != "" {
		again(msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	docs, err := d.paymentDocuments(r.Context(), p.ID)
	if err != nil || len(docs) == 0 {
		http.Redirect(w, r, prefix+"/payments/"+p.ID, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, docs[0].Href, http.StatusSeeOther)
}

// ---- email senders ----

func (d *Dashboard) sendersPage(w http.ResponseWriter, r *http.Request, s *session) {
	f := senderForm{Port: "587"}
	if id := r.URL.Query().Get("edit"); id != "" {
		m, ok := d.sender(w, r, id)
		if !ok {
			return
		}
		f = senderForm{ID: m.ID, From: m.From, Host: m.Host, Port: strconv.Itoa(m.Port), Username: m.Username}
	}
	d.renderSenders(w, r, s, http.StatusOK, f, "", "")
}

func (d *Dashboard) renderSenders(w http.ResponseWriter, r *http.Request, s *session, status int, f senderForm, notice, errMsg string) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.clientsShell(r, s, "email-senders", "Email senders")
	cv := v.Clients
	cv.S, cv.CanEdit, cv.Default, v.Notice, v.Error = f, s.can(authz.SettingsWrite), d.o.Clients.HasDefaultSender(), notice, errMsg
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		cv.Senders, cv.SenderApps = nil, nil
		list, err := store.ListMailSenders(ctx, q, org)
		if err != nil {
			return err
		}
		apps, err := store.ListApps(ctx, q, org)
		if err != nil {
			return err
		}
		used := map[string][]string{}
		for _, a := range apps {
			m, err := store.AppMailSender(ctx, q, a.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			used[m.ID] = append(used[m.ID], a.Name)
			cv.SenderApps = append(cv.SenderApps, senderApp{ID: a.ID, Name: a.Name, Sender: m.ID})
		}
		for _, m := range list {
			cv.Senders = append(cv.Senders, senderRow{ID: m.ID, From: m.From, Host: fmt.Sprintf("%s:%d", m.Host, m.Port), Username: m.Username, Apps: strings.Join(used[m.ID], ", ")})
		}
		return nil
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	d.render(w, status, "dash_email_senders", v)
}

// sender loads one of the org's senders, or answers the request itself.
func (d *Dashboard) sender(w http.ResponseWriter, r *http.Request, id string) (store.MailSender, bool) {
	var m store.MailSender
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) { m, err = store.GetMailSender(r.Context(), q, id); return })
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && !d.inOrg(r.Context(), m.OrgID):
		http.NotFound(w, r)
	case err != nil:
		d.fail(w, err)
	default:
		return m, true
	}
	return m, false
}

func (d *Dashboard) senderSave(w http.ResponseWriter, r *http.Request, s *session) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := senderForm{ID: get("id"), From: get("from"), Host: get("host"), Port: get("port"), Username: get("username")}
	port, _ := strconv.Atoi(f.Port)
	_, err := d.o.Clients.SaveSender(r.Context(), s.auditActor(), clients.SenderInput{ID: f.ID, From: f.From, Host: f.Host, Port: port, Username: f.Username,
		Password: r.PostForm.Get("password")})
	d.senderDone(w, r, s, f, err)
}

func (d *Dashboard) senderDone(w http.ResponseWriter, r *http.Request, s *session, f senderForm, err error) {
	if msg := refused(err); msg != "" {
		d.renderSenders(w, r, s, http.StatusBadRequest, f, "", msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/email-senders", http.StatusSeeOther)
}

func (d *Dashboard) senderApps(w http.ResponseWriter, r *http.Request, s *session) {
	d.senderDone(w, r, s, senderForm{Port: "587"}, d.o.Clients.SetAppSender(r.Context(), s.auditActor(), r.PostForm.Get("app"), r.PostForm.Get("sender")))
}

func (d *Dashboard) senderTest(w http.ResponseWriter, r *http.Request, s *session) {
	if _, ok := d.sender(w, r, r.PathValue("id")); !ok {
		return
	}
	// Only to the signed-in user: the button is not a way to mail anybody.
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := d.o.Clients.TestSender(ctx, r.PathValue("id"), s.User.Email)
	if err != nil {
		d.senderDone(w, r, s, senderForm{Port: "587"}, err)
		return
	}
	d.renderSenders(w, r, s, http.StatusOK, senderForm{Port: "587"}, "Test sent to "+s.User.Email+".", "")
}

// ---- payout vouchers ----

func (d *Dashboard) vouchersPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderVouchers(w, r, s, http.StatusOK, voucherForm{Currency: "USD", ReceivedOn: d.today()}, "")
}

func (d *Dashboard) renderVouchers(w http.ResponseWriter, r *http.Request, s *session, status int, f voucherForm, errMsg string) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.clientsShell(r, s, "payout-vouchers", "Payout vouchers")
	v.Clients.V, v.Clients.CanEdit, v.Error = f, s.can(authz.SettingsWrite), errMsg
	if v.Entities, err = d.entityOpts(r, s); err != nil {
		d.fail(w, err)
		return
	}
	var list []store.PayoutVoucher
	if err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		list, err = store.ListPayoutVouchers(ctx, q, org, d.mode(r, s))
		return
	}); err != nil {
		d.fail(w, err)
		return
	}
	for _, p := range list {
		v.Clients.Vouchers = append(v.Clients.Vouchers, voucherRow{ID: p.ID, Number: p.Number, ReceivedOn: p.ReceivedOn, Payer: p.Payer, Reference: p.Reference,
			Net: fmtMoney(p.Net, p.Currency), Invoices: p.InvoiceFrom + " to " + p.InvoiceTo, Void: !p.VoidedAt.IsZero()})
	}
	d.render(w, status, "dash_payout_vouchers", v)
}

func (d *Dashboard) voucherCreate(w http.ResponseWriter, r *http.Request, s *session) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := voucherForm{Entity: get("entity"), ReceivedOn: get("received_on"), Payer: get("payer"), PayerAddress: get("payer_address"), Reference: get("reference"),
		BankRef: get("bank_ref"), Currency: get("currency"), Gross: get("gross"), Refunds: get("refunds"), Fees: get("fees"),
		InvoiceFrom: get("invoice_from"), InvoiceTo: get("invoice_to")}
	again := func(msg string) { d.renderVouchers(w, r, s, http.StatusBadRequest, f, msg) }
	in := store.PayoutVoucher{Mode: d.mode(r, s), TaxEntityID: f.Entity, ReceivedOn: f.ReceivedOn, Payer: f.Payer, PayerAddress: f.PayerAddress,
		Reference: f.Reference, BankRef: f.BankRef, Currency: f.Currency, InvoiceFrom: f.InvoiceFrom, InvoiceTo: f.InvoiceTo}
	for _, a := range []struct {
		raw string
		dst *int64
	}{{f.Gross, &in.Gross}, {f.Refunds, &in.Refunds}, {f.Fees, &in.Fees}} {
		if a.raw == "" {
			continue
		}
		n, err := majorToMinor(a.raw, f.Currency)
		if err != nil {
			again("Enter the sales, refunds and fees as amounts such as 2,500.00.")
			return
		}
		*a.dst = n
	}
	_, err := d.o.Clients.AddVoucher(r.Context(), s.auditActor(), in)
	if msg := refused(err); msg != "" {
		again(msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/payout-vouchers", http.StatusSeeOther)
}

// voucher checks that the voucher of the request is the org's and of the mode
// shown, or answers the request itself.
func (d *Dashboard) voucher(w http.ResponseWriter, r *http.Request, s *session) (string, bool) {
	var v store.PayoutVoucher
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		v, err = store.GetPayoutVoucher(r.Context(), q, r.PathValue("id"))
		return
	})
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(r.Context(), v.OrgID) || v.Mode != d.mode(r, s)):
		http.NotFound(w, r)
	case err != nil:
		d.fail(w, err)
	default:
		return v.ID, true
	}
	return "", false
}

func (d *Dashboard) voucherPDF(w http.ResponseWriter, r *http.Request, s *session) {
	id, ok := d.voucher(w, r, s)
	if !ok {
		return
	}
	pdf, name, err := d.o.Clients.VoucherPDF(r.Context(), id)
	if err != nil {
		d.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+url.PathEscape(name)+`"`)
	_, _ = w.Write(pdf)
}

func (d *Dashboard) voucherVoid(w http.ResponseWriter, r *http.Request, s *session) {
	id, ok := d.voucher(w, r, s)
	if !ok {
		return
	}
	if err := d.o.Clients.VoidVoucher(r.Context(), s.auditActor(), id); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/payout-vouchers", http.StatusSeeOther)
}
