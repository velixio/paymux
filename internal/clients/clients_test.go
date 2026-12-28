package clients_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/velixio/paymux/connectors/bank"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/clients"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/tax"
	"github.com/velixio/paymux/pkg/connector"
)

var ctx = context.Background()

func init() {
	for _, info := range []connector.Info{{Name: "clcard"}, {Name: "clmor", MerchantOfRecord: true}} {
		info.Version, info.DisplayName = "1", info.Name
		connector.Register(info.Name, func(json.RawMessage, connector.Deps) (connector.Connector, error) { return nil, errors.New("not used") }, info)
	}
}

type outbox struct {
	mu   sync.Mutex
	from []string
	sent []notify.Message
}

type mailer struct {
	o    *outbox
	from string
}

func (m mailer) Send(_ context.Context, msg notify.Message) error {
	m.o.mu.Lock()
	defer m.o.mu.Unlock()
	m.o.from, m.o.sent = append(m.o.from, m.from), append(m.o.sent, msg)
	return nil
}

type alertLog struct{ got []notify.Alert }

func (a *alertLog) Raise(_ context.Context, al notify.Alert) error {
	a.got = append(a.got, al)
	return nil
}

type env struct {
	t       *testing.T
	db      *store.DB
	core    *core.Service
	set     *settings.Service
	inv     *invoice.Service
	svc     *clients.Service
	senders *clients.Senders
	box     *secrets.Box
	alerts  *alertLog
	out     *outbox
	now     time.Time
}

func (e *env) write(f func(tx store.Tx) error) {
	e.t.Helper()
	if err := e.db.Write(ctx, f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(query string, args ...any) (n int) {
	e.t.Helper()
	if err := e.db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// newEnv is one invoicing app with a bank account, a card provider and a
// merchant of record, at 10:00 IST on 5 January 2027.
func newEnv(t *testing.T, db *store.DB) *env {
	t.Helper()
	box, err := secrets.NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: db, box: box, alerts: &alertLog{}, out: &outbox{}, now: time.Date(2027, 1, 5, 10, 0, 0, 0, tax.IST)}
	clock := func() time.Time { return e.now }
	set, q := settings.New(db), jobs.New(db, jobs.Options{})
	e.set = set
	emit := events.EmitterFunc(func(context.Context, store.Tx, events.Event) error { return nil })
	e.senders = &clients.Senders{DB: db, Box: box, Default: mailer{e.out, "server"}, HasDefault: true,
		New: func(c notify.SMTPConfig) notify.Mailer { return mailer{e.out, c.From + "|" + c.Password} }}
	e.inv = invoice.New(invoice.Options{Box: box, DB: db, Settings: set, Jobs: q, Emitter: emit, Mailer: mailer{e.out, "server"}, BaseURL: "https://pay.example.com",
		Now: clock, Senders: e.senders})
	e.core = core.NewService(core.Options{DB: db, Settings: set, Jobs: q, Emitter: emit, Now: clock, OnPaymentSucceeded: e.inv.OnPaymentSucceeded,
		OnPaymentCanceled: e.inv.OnPaymentCanceled, OnRefundSucceeded: e.inv.OnRefundSucceeded})
	e.inv.SetPayPage(e.core.OpenPayPage)
	e.svc = clients.New(clients.Options{DB: db, Core: e.core, Invoice: e.inv, Senders: e.senders, Alerts: e.alerts, Now: clock})
	e.write(func(tx store.Tx) error {
		if err := store.SeedOrg(ctx, tx, "Paymux", e.now); err != nil {
			return err
		}
		if err := store.InsertApp(ctx, tx, store.App{ID: "app_1", OrgID: store.DefaultOrgID, Name: "Notes", Slug: "notes", DefaultReturnURL: "https://app.example.com", CreatedAt: e.now}); err != nil {
			return err
		}
		for id, conn := range map[string]string{"pa_bank": "bank", "pa_card": "clcard", "pa_mor": "clmor"} {
			enc, err := box.Seal([]byte(`{"account_name":"Acme","bank_name":"Sample Bank","account_number":"001234567890","ifsc":"SMPL0001234"}`), secrets.AADProviderConfig(id))
			if err != nil {
				return err
			}
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: conn, Name: id,
				Status: "active", ConfigEnc: enc, CreatedAt: e.now}); err != nil {
				return err
			}
			if err := store.LinkAppProviderAccount(ctx, tx, "app_1", id); err != nil {
				return err
			}
		}
		if err := store.InsertTaxEntity(ctx, tx, store.TaxEntity{ID: "te_1", OrgID: store.DefaultOrgID, LegalName: "Acme Pvt Ltd", GSTIN: "27AAPFU0939F1ZV", PAN: "AAPFU0939F",
			Address: "1 MG Road, Mumbai", StateCode: "27", InvoicePrefix: "INV", CreditNotePrefix: "CN", SignatoryName: "A. Rao", CreatedAt: e.now, UpdatedAt: e.now}); err != nil {
			return err
		}
		return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: "app_1", TaxEntityID: "te_1", IssueInvoices: true, SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true}, e.now)
	})
	if err := set.SeedOrg(ctx, store.DefaultOrgID); err != nil {
		t.Fatal(err)
	}
	return e
}

func customer() store.Customer {
	return store.Customer{AppID: "app_1", Mode: "live", Name: "Client Ltd", Email: "accounts@example.com", BankAccountID: "pa_bank", DueDays: 15,
		Billing: store.Billing{Country: "IN", StateCode: "27", Line1: "5 FC Road", City: "Pune", PostalCode: "411004"}}
}

func (e *env) client(edit ...func(*store.Customer)) string {
	e.t.Helper()
	c := customer()
	for _, f := range edit {
		f(&c)
	}
	id, err := e.svc.SaveCustomer(ctx, audit.System, c)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func order(id string) clients.Order {
	return clients.Order{CustomerID: id, AppID: "app_1", Mode: "live", Amount: 118000, Currency: "INR", Description: "Support"}
}

func TestSaveCustomer(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		for name, f := range map[string]func(*store.Customer){
			"no email":            func(c *store.Customer) { c.Email = "" },
			"bad email":           func(c *store.Customer) { c.Email = "x" },
			"no country":          func(c *store.Customer) { c.Billing.Country = "" },
			"no state":            func(c *store.Customer) { c.Billing.StateCode = "" },
			"bad GSTIN":           func(c *store.Customer) { c.Billing.GSTIN = "27ABC" },
			"no address abroad":   func(c *store.Customer) { c.Billing = store.Billing{Country: "US"} },
			"a card account":      func(c *store.Customer) { c.BankAccountID = "pa_card" },
			"another mode":        func(c *store.Customer) { c.Mode = "test" },
			"days out of range":   func(c *store.Customer) { c.DueDays = 181 },
			"an unknown customer": func(c *store.Customer) { c.ID = "cus_none" },
		} {
			c := customer()
			f(&c)
			if _, err := e.svc.SaveCustomer(ctx, audit.System, c); !errors.Is(err, clients.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n := e.count("SELECT COUNT(*) FROM customers"); n != 0 {
			t.Fatalf("%d customers left by refusals", n)
		}
		id := e.client()
		c := customer()
		c.ID, c.Name, c.PayOnline, c.Billing.City = id, "Client LLP", true, "Mumbai"
		if _, err := e.svc.SaveCustomer(ctx, audit.System, c); err != nil {
			t.Fatal(err)
		}
		var got store.Customer
		_ = db.Read(ctx, func(q store.Querier) (err error) { got, err = store.GetCustomer(ctx, q, id); return })
		if got.Name != "Client LLP" || !got.PayOnline || !got.Managed || got.DueDays != 15 || got.Billing.City != "Mumbai" {
			t.Fatalf("%+v", got)
		}
		if n := e.count("SELECT COUNT(*) FROM audit_log WHERE target = ? AND (before LIKE '%accounts@%' OR after LIKE '%accounts@%')", id); n != 0 {
			t.Error("the audit log holds the customer's email")
		}
	})
}

func TestIssue(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		id := e.client()
		p, err := e.svc.Issue(ctx, audit.System, order(id))
		if err != nil {
			t.Fatal(err)
		}
		if n := e.count("SELECT COUNT(*) FROM invoices WHERE payment_id = ? AND due_on = '2027-01-20'", p.ID); n != 1 {
			t.Fatalf("%d invoices due in 15 days", n)
		}
		if _, err := e.core.OpenPayPage(ctx, p.ID); err == nil {
			t.Error("a bank-only invoice opened a pay page")
		}
		// A second click.
		if _, err := e.svc.Issue(ctx, audit.System, order(id)); !errors.Is(err, clients.ErrInvalid) {
			t.Errorf("the same again: %v", err)
		}
		e.now = e.now.Add(3 * time.Minute)
		if _, err := e.svc.Issue(ctx, audit.System, order(id)); err != nil {
			t.Errorf("the same later: %v", err)
		}
		for name, f := range map[string]func(*clients.Order){
			"no description": func(o *clients.Order) { o.Description = " " },
			"unknown buyer":  func(o *clients.Order) { o.CustomerID = "cus_x" },
			"a card account": func(o *clients.Order) { o.BankAccountID = "pa_card" },
			"another app":    func(o *clients.Order) { o.AppID = "app_2" },
		} {
			o := order(id)
			f(&o)
			if _, err := e.svc.Issue(ctx, audit.System, o); !errors.Is(err, clients.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n := e.count("SELECT COUNT(*) FROM payments"); n != 2 {
			t.Errorf("%d payments", n)
		}
	})
}

// A merchant of record would invoice the buyer itself, so it is never offered.
func TestPayOnlineLeavesOutTheMerchantOfRecord(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, err := e.svc.Issue(ctx, audit.System, order(e.client(func(c *store.Customer) { c.PayOnline = true })))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(p.AllowedConnectors, ","); got != "bank,clcard" {
			t.Errorf("connectors %s", got)
		}
		if _, err := e.core.OpenPayPage(ctx, p.ID); err != nil {
			t.Errorf("pay page: %v", err)
		}
	})
}

func TestMonthly(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		id := e.client()
		m := store.InvoiceSchedule{AppID: "app_1", Mode: "live", CustomerID: id, Amount: 118000, Currency: "INR", Description: "Support, {month}", Day: 10}
		for name, f := range map[string]func(*store.InvoiceSchedule){
			"day 31":   func(s *store.InvoiceSchedule) { s.Day = 31 },
			"past":     func(s *store.InvoiceSchedule) { s.StartOn = "2027-01-04" },
			"reversed": func(s *store.InvoiceSchedule) { s.EndOn = "2027-01-04" },
			"zero":     func(s *store.InvoiceSchedule) { s.Amount = 0 },
			"currency": func(s *store.InvoiceSchedule) { s.Currency = "XXQ" },
		} {
			bad := m
			f(&bad)
			if _, err := e.svc.AddSchedule(ctx, audit.System, bad); !errors.Is(err, clients.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		sid, err := e.svc.AddSchedule(ctx, audit.System, m)
		if err != nil {
			t.Fatal(err)
		}
		due := func(at time.Time, want int) {
			t.Helper()
			e.now = at
			if n, err := e.svc.IssueDue(ctx); err != nil || n != want {
				t.Errorf("%s: %d issued, want %d (%v)", at.Format(time.RFC3339), n, want, err)
			}
		}
		day := func(m time.Month, d, h int) time.Time { return time.Date(2027, m, d, h, 0, 0, 0, tax.IST) }
		due(day(1, 9, 12), 0)
		due(day(1, 10, 8), 0) // not before nine
		due(day(1, 10, 9), 1)
		due(day(1, 10, 10), 0)
		if n := e.count("SELECT COUNT(*) FROM payments WHERE description = 'Support, January 2027'"); n != 1 {
			t.Errorf("%d for January", n)
		}
		// The hub was down from before 10 February to 2 March.
		due(day(3, 2, 9), 1)
		if n := e.count("SELECT COUNT(*) FROM payments WHERE description = 'Support, February 2027'"); n != 1 {
			t.Errorf("%d for February", n)
		}
		// Paused over March: not caught up on.
		if err := e.svc.PauseSchedule(ctx, audit.System, sid, true); err != nil {
			t.Fatal(err)
		}
		due(day(3, 20, 9), 0)
		if err := e.svc.PauseSchedule(ctx, audit.System, sid, false); err != nil {
			t.Fatal(err)
		}
		due(day(3, 20, 10), 0)
		var sc store.InvoiceSchedule
		_ = db.Read(ctx, func(q store.Querier) (err error) { sc, err = store.GetInvoiceSchedule(ctx, q, sid); return })
		if next := clients.NextIssue(sc, e.now); next != "2027-04-10" {
			t.Errorf("next %q", next)
		}
		// One that cannot be issued is alerted, and issued once it can be.
		e.write(func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE app_tax_profiles SET issue_invoices = 0")
			return err
		})
		due(day(4, 10, 9), 0)
		if len(e.alerts.got) != 1 || e.alerts.got[0].Kind != clients.AlertMonthlyFailed {
			t.Errorf("alerts %+v", e.alerts.got)
		}
		e.write(func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE app_tax_profiles SET issue_invoices = 1")
			return err
		})
		due(day(4, 10, 11), 1)
		if a, b := e.count("SELECT COUNT(*) FROM invoices"), e.count("SELECT COUNT(*) FROM payments"); a != 3 || b != 3 {
			t.Errorf("%d invoices, %d payments", a, b)
		}
	})
}

// Two identical schedules both issue: only a person's second click is refused.
func TestMonthlyTwins(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		id := e.client()
		for range 2 {
			if _, err := e.svc.AddSchedule(ctx, audit.System, store.InvoiceSchedule{AppID: "app_1", Mode: "live", CustomerID: id, Amount: 118000, Currency: "INR", Description: "Seat", Day: 5}); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := e.svc.IssueDue(ctx); n != 2 || err != nil {
			t.Errorf("%d %v", n, err)
		}
	})
}

func TestVouchers(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, err := e.svc.Issue(ctx, audit.System, order(e.client()))
		if err != nil {
			t.Fatal(err)
		}
		var number string
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT number FROM invoices WHERE payment_id = ?", p.ID).Scan(&number)
		})
		v := store.PayoutVoucher{Mode: "live", TaxEntityID: "te_1", ReceivedOn: "2027-01-04", Payer: "Example Payments Inc", Reference: "po_1", Currency: "USD",
			Gross: 250000, Refunds: 19900, Fees: 15326, InvoiceFrom: number, InvoiceTo: number}
		for name, f := range map[string]func(*store.PayoutVoucher){
			"no such invoice": func(v *store.PayoutVoucher) { v.InvoiceTo = "INV-9" },
			"future":          func(v *store.PayoutVoucher) { v.ReceivedOn = "2027-01-06" },
			"fees over sales": func(v *store.PayoutVoucher) { v.Fees = 300000 },
			"negative fees":   func(v *store.PayoutVoucher) { v.Fees = -1 },
			"no payer":        func(v *store.PayoutVoucher) { v.Payer = "" },
		} {
			bad := v
			f(&bad)
			if _, err := e.svc.AddVoucher(ctx, audit.System, bad); !errors.Is(err, clients.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		before := e.count("SELECT COALESCE(SUM(next_number), 0) FROM document_series")
		id, err := e.svc.AddVoucher(ctx, audit.System, v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AddVoucher(ctx, audit.System, v); !errors.Is(err, clients.ErrInvalid) {
			t.Errorf("the same payout again: %v", err)
		}
		pdf, name, err := e.svc.VoucherPDF(ctx, id)
		if err != nil || name != "PRV-27-0001.pdf" || !bytes.HasPrefix(pdf, []byte("%PDF")) {
			t.Errorf("pdf %s: %v", name, err)
		}
		if err := e.svc.VoidVoucher(ctx, audit.System, id); err != nil {
			t.Fatal(err)
		}
		again, err := e.svc.AddVoucher(ctx, audit.System, v)
		if err != nil {
			t.Fatal(err)
		}
		if _, name, _ := e.svc.VoucherPDF(ctx, again); name != "PRV-27-0002.pdf" {
			t.Errorf("a voided number was used again: %s", name)
		}
		if n := e.count("SELECT COALESCE(SUM(next_number), 0) FROM document_series"); n != before {
			t.Error("a voucher took an invoice number")
		}
	})
}

func TestSenders(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		in := clients.SenderInput{From: "Notes <notes@example.com>", Host: "smtp.example.com", Port: 587, Username: "notes", Password: "s3cret"}
		for name, f := range map[string]func(*clients.SenderInput){
			"no from":     func(s *clients.SenderInput) { s.From = "" },
			"port 465":    func(s *clients.SenderInput) { s.Port = 465 },
			"a URL":       func(s *clients.SenderInput) { s.Host = "https://smtp" },
			"no password": func(s *clients.SenderInput) { s.Password = "" },
		} {
			bad := in
			f(&bad)
			if _, err := e.svc.SaveSender(ctx, audit.System, bad); !errors.Is(err, clients.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		id, err := e.svc.SaveSender(ctx, audit.System, in)
		if err != nil {
			t.Fatal(err)
		}
		send := func() string {
			t.Helper()
			m, ok, err := e.senders.For(ctx, "app_1")
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			_ = m.Send(ctx, notify.Message{})
			return e.out.from[len(e.out.from)-1]
		}
		if got := send(); got != "server" {
			t.Errorf("without a choice: %s", got)
		}
		if err := e.svc.SetAppSender(ctx, audit.System, "app_1", id); err != nil {
			t.Fatal(err)
		}
		if got := send(); got != in.From+"|s3cret" {
			t.Errorf("sent from %s", got)
		}
		// A blank password keeps the stored one, but never for another server.
		in.ID, in.Password, in.From = id, "", "Billing <billing@example.com>"
		if _, err := e.svc.SaveSender(ctx, audit.System, in); err != nil {
			t.Fatal(err)
		}
		if got := send(); got != in.From+"|s3cret" {
			t.Errorf("after the edit: %s", got)
		}
		in.Host = "smtp.other.example"
		if _, err := e.svc.SaveSender(ctx, audit.System, in); !errors.Is(err, clients.ErrInvalid) {
			t.Errorf("another server kept the password: %v", err)
		}
		if n := e.count("SELECT COUNT(*) FROM audit_log WHERE after LIKE '%s3cret%'"); n != 0 {
			t.Error("the password is in the audit log")
		}
		if err := e.svc.SetAppSender(ctx, audit.System, "app_1", ""); err != nil {
			t.Fatal(err)
		}
		if got := send(); got != "server" {
			t.Errorf("after removing the choice: %s", got)
		}
	})
}
