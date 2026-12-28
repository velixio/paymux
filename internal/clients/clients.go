package clients

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/billingform"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector"
)

// ErrInvalid is wrapped by every refusal whose text is for the operator.
var ErrInvalid = errors.New("invalid")

type refusal string

func (r refusal) Error() string        { return string(r) }
func (r refusal) Is(target error) bool { return target == ErrInvalid }

func invalid(format string, a ...any) error { return refusal(fmt.Sprintf(format, a...)) }

// Alerter raises ops alerts (*notify.Alerts).
type Alerter interface {
	Raise(ctx context.Context, al notify.Alert) error
}

// Options configures a Service.
type Options struct {
	DB      *store.DB
	Core    *core.Service
	Invoice *invoice.Service
	Senders *Senders
	Alerts  Alerter
	Now     func() time.Time
}

// Service invoices kept customers.
type Service struct {
	db      *store.DB
	core    *core.Service
	inv     *invoice.Service
	senders *Senders
	alerts  Alerter
	now     func() time.Time
}

// New builds a Service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{db: o.DB, core: o.Core, inv: o.Invoice, senders: o.Senders, alerts: o.Alerts, now: o.Now}
}

func (s *Service) today() string { return s.now().In(tax.IST).Format("2006-01-02") }

const (
	maxDueDays = 180
	// sameWithin is how soon an identical invoice is taken for a second click.
	sameWithin = 2 * time.Minute
)

// SaveCustomer adds a kept customer (ID "") or changes one. The caller has
// checked that the actor may act on c.AppID.
func (s *Service) SaveCustomer(ctx context.Context, actor audit.Actor, c store.Customer) (string, error) {
	b := c.Billing
	form := url.Values{"name": {c.Name}, "email": {c.Email}, "country": {b.Country}, "state_code": {b.StateCode}, "gstin": {b.GSTIN},
		"legal_name": {b.LegalName}, "line1": {b.Line1}, "postal_code": {b.PostalCode}}
	in, problem := billingform.Parse(form, "", billingform.Need{StateRequired: true, AddressRequired: true, CountryRequired: true})
	in.Billing.Line2, in.Billing.City = strings.TrimSpace(b.Line2), strings.TrimSpace(b.City)
	switch {
	case problem != "":
		return "", invalid("%s", billingform.OperatorProblem(problem))
	case in.Email == "":
		return "", invalid("enter the customer's email: invoices are sent there")
	case in.Billing.Line1 == "":
		return "", invalid("enter the customer's address: it is printed on the invoice")
	case len(in.Billing.Line2) > 200 || len(in.Billing.City) > 100:
		return "", invalid("the address is too long")
	case c.DueDays < 0 || c.DueDays > maxDueDays:
		return "", invalid("the days to pay must be between 0 and %d", maxDueDays)
	}
	c.Name, c.Email, c.Billing = in.Name, in.Email, in.Billing
	err := s.db.Write(ctx, func(tx store.Tx) error {
		app, err := store.GetApp(ctx, tx, c.AppID)
		if err != nil {
			return invalid("choose the app the customer buys from")
		}
		c.OrgID = app.OrgID
		if _, err := bankAccount(ctx, tx, c.AppID, c.Mode, c.BankAccountID); err != nil {
			return err
		}
		now, action := s.now(), "customer.update"
		var before any
		if c.ID == "" {
			c.ID, action = ids.New("cus"), "customer.create"
			if _, err := store.UpsertCustomer(ctx, tx, c, now); err != nil {
				return err
			}
		} else {
			old, err := kept(ctx, tx, c.ID, c.AppID, c.Mode)
			if err != nil {
				return err
			}
			before = view(old)
			if err := store.UpdateCustomer(ctx, tx, c, now); err != nil {
				return err
			}
		}
		if err := store.SetCustomerTerms(ctx, tx, c, now); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: c.OrgID, Actor: actor, Action: action, Target: c.ID, Before: before, After: view(c)})
	})
	return c.ID, err
}

// view is what the audit log keeps of a customer: terms, not contact details.
func view(c store.Customer) map[string]any {
	return map[string]any{"app": c.AppID, "country": c.Billing.Country, "state": c.Billing.StateCode, "bank_account": c.BankAccountID, "due_days": c.DueDays, "pay_online": c.PayOnline}
}

func kept(ctx context.Context, q store.Queryer, id, appID, mode string) (store.Customer, error) {
	c, err := store.GetCustomer(ctx, q, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (!c.Managed || c.AppID != appID || c.Mode != mode) {
		return store.Customer{}, invalid("choose a customer from the list")
	}
	return c, err
}

// bankAccount is an active bank account linked to the app.
func bankAccount(ctx context.Context, q store.Queryer, appID, mode, id string) (store.ProviderAccount, error) {
	accounts, err := store.ListAppProviderAccounts(ctx, q, appID, mode)
	if err != nil {
		return store.ProviderAccount{}, err
	}
	for _, a := range accounts {
		if a.ID == id && manual(a.Connector) && a.Status == "active" {
			return a, nil
		}
	}
	return store.ProviderAccount{}, invalid("choose an active bank account linked to the app")
}

func manual(name string) bool {
	_, info, ok := connector.Lookup(name)
	return ok && info.Manual
}

// Order is an invoice to issue.
type Order struct {
	CustomerID, AppID, Mode string
	BankAccountID           string // "" is the customer's own
	Amount                  int64  // GST included
	Currency, Description   string
	OrderRef                string
	DueOn                   string // IST day; "" counts the customer's days from today
}

// Issue creates the payment of o and its invoice, and queues the email.
func (s *Service) Issue(ctx context.Context, actor audit.Actor, o Order) (store.Payment, error) {
	return s.issue(ctx, actor, o, nil)
}

func (s *Service) issue(ctx context.Context, actor audit.Actor, o Order, before core.PaymentHook) (store.Payment, error) {
	var c store.Customer
	var online []string
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		if c, err = kept(ctx, q, o.CustomerID, o.AppID, o.Mode); err != nil {
			return err
		}
		if o.BankAccountID == "" {
			o.BankAccountID = c.BankAccountID
		}
		if _, err = bankAccount(ctx, q, o.AppID, o.Mode, o.BankAccountID); err != nil || !c.PayOnline {
			return err
		}
		online, err = onlineConnectors(ctx, q, o.AppID, o.Mode)
		return err
	})
	if err != nil {
		return store.Payment{}, err
	}
	if strings.TrimSpace(o.Description) == "" {
		return store.Payment{}, invalid("describe what the invoice is for: it is printed on it")
	}
	// The same buyer details a checkout of this size would ask for.
	need := billingform.NeedFor("state_required", true, o.Currency, o.Amount, c, true)
	if need.Show {
		return store.Payment{}, invalid("the customer's state or address is missing, and an invoice of this size needs it: complete the customer first")
	}
	if o.DueOn == "" {
		o.DueOn = s.now().In(tax.IST).AddDate(0, 0, c.DueDays).Format("2006-01-02")
	}
	invoiceIt := s.inv.IssueUpFront(o.DueOn)
	return s.core.CreateBankPayment(ctx, core.BankPaymentInput{Scope: core.Scope{AppID: o.AppID, Mode: o.Mode}, Actor: actor,
		ProviderAccountID: o.BankAccountID, CustomerID: c.ID, Amount: o.Amount, Currency: o.Currency, OrderRef: o.OrderRef,
		Description: strings.TrimSpace(o.Description), Online: online,
		Then: func(ctx context.Context, tx store.Tx, p store.Payment, a store.Attempt) error {
			if before != nil {
				if err := before(ctx, tx, p, a); err != nil {
					return err
				}
			}
			if err := invoiceIt(ctx, tx, p, a); err != nil {
				return err
			}
			// Checked last: issuing holds the number series, so of two clicks at
			// once the second sees the first.
			same, err := store.SamePaymentSince(ctx, tx, p, s.now().Add(-sameWithin))
			if err == nil && same && before == nil {
				err = invalid("the same invoice was issued a moment ago: it is under the customer. To issue another one, wait two minutes")
			}
			return err
		}})
}

// onlineConnectors are the connectors of the app a client may pay an invoice
// with. One that sells as merchant of record would invoice the buyer itself.
func onlineConnectors(ctx context.Context, q store.Queryer, appID, mode string) ([]string, error) {
	accounts, err := store.ListAppProviderAccounts(ctx, q, appID, mode)
	if err != nil {
		return nil, err
	}
	var out, never []string
	for _, a := range accounts {
		_, info, ok := connector.Lookup(a.Connector)
		if !ok || info.Manual || a.Status != "active" {
			continue
		}
		if info.StoreBilled || !a.NotMerchantOfRecord && (a.MerchantOfRecord || info.MerchantOfRecord) {
			never = append(never, a.Connector)
		} else if !slices.Contains(out, a.Connector) {
			out = append(out, a.Connector)
		}
	}
	return slices.DeleteFunc(out, func(c string) bool { return slices.Contains(never, c) }), nil
}
