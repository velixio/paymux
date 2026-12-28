package dashboard

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// payableBank is bankAccount with the full details an invoice prints.
func (e *env) payableBank(id string, apps ...store.App) {
	e.t.Helper()
	e.bankAccount(id, apps...)
	enc, err := e.box.Seal([]byte(`{"account_name":"Acme","bank_name":"Sample Bank","account_number":"001234567890","ifsc":"SMPL0001234"}`), secrets.AADProviderConfig(id))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.db.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE provider_accounts SET config_enc = ? WHERE id = ?", enc, id)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

func customerForm(app store.App, tok string) url.Values {
	return url.Values{"account": {app.ID + "|pa_bank"}, "name": {"Client Ltd"}, "email": {"accounts@example.com"}, "country": {"IN"}, "state_code": {"27"},
		"line1": {"5 FC Road"}, "city": {"Pune"}, "postal_code": {"411004"}, "due_days": {"15"}, "csrf": {tok}}
}

func (e *env) createCustomer(c *http.Client, app store.App) string {
	e.t.Helper()
	r, body := e.post(c, "/dashboard/customers", customerForm(app, csrfOf(e.t, e.pageOK(c, "/dashboard/customers/new"))))
	id, ok := strings.CutPrefix(r.Header.Get("Location"), "/dashboard/customers/")
	if r.StatusCode != 303 || !ok {
		e.t.Fatalf("create: %d\n%s", r.StatusCode, body)
	}
	return id
}

const newBank = "/dashboard/payment-links/new?pay=bank"

func TestInvoiceACustomer(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.payableBank("pa_bank", app)
		op := e.roleClient("operator")
		has(t, e.pageOK(op, newBank), "Add the customer")
		id := e.createCustomer(op, app)
		page := "/dashboard/customers/" + id
		has(t, e.pageOK(op, "/dashboard/customers"), page, "Client Ltd", "Main bank")
		has(t, e.pageOK(op, "/dashboard/payments"), `href="/dashboard/payment-links/new"`)
		has(t, e.pageOK(op, newBank), `value="`+id+`"`)

		form := e.pageOK(op, newBank+"&customer="+id)
		has(t, form, `value="`+app.ID+`|pa_bank" selected`, `<option value="INR" selected>`, `<select class="field" name="currency"`)
		tok := csrfOf(t, form)
		in := url.Values{"customer": {id}, "account": {app.ID + "|pa_bank"}, "amount": {"1,180.00"}, "currency": {"INR"}, "description": {"Support"},
			"due_on": {"2099-01-01"}, "csrf": {tok}}
		bad := url.Values{}
		for k, v := range in {
			bad[k] = v
		}
		bad.Set("description", "")
		r, body := e.post(op, "/dashboard/payment-links/bank", bad)
		if r.StatusCode != 400 {
			t.Errorf("no description: %d", r.StatusCode)
		}
		has(t, body, `role="alert"`, `value="1,180.00"`)

		r, body = e.post(op, "/dashboard/payment-links/bank", in)
		to := r.Header.Get("Location")
		if r.StatusCode != 303 || !strings.HasPrefix(to, "/dashboard/invoices/inv_") {
			t.Fatalf("issue: %d %s\n%s", r.StatusCode, to, body)
		}
		has(t, e.pageOK(op, to), "2099-01-01", "unpaid")
		has(t, e.pageOK(op, page), to, "unpaid", "1180.00 INR")
		if r, _ := e.post(op, "/dashboard/payment-links/bank", in); r.StatusCode != 400 {
			t.Errorf("a second click: %d", r.StatusCode)
		}

		pid := ""
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT payment_id FROM invoices").Scan(&pid)
		})
		r, body = e.post(op, "/dashboard/payments/"+pid+"/bank-received", url.Values{"received_amount": {"1180"}, "received_on": {e.istToday()}, "received_utr": {"U1"}, "csrf": {tok}})
		if r.StatusCode != 303 || len(e.invoicesOf(pid)) != 1 {
			t.Fatalf("received: %d, %d invoices\n%s", r.StatusCode, len(e.invoicesOf(pid)), body)
		}
		lacks(t, e.pageOK(op, page), "unpaid")

		// A monthly invoice, paused and resumed.
		r, body = e.post(op, page+"/monthly", url.Values{"account": {app.ID + "|pa_bank"}, "amount": {"1180"}, "currency": {"INR"}, "description": {"Seat, {month}"},
			"day": {"28"}, "start_on": {e.istToday()}, "csrf": {tok}})
		if r.StatusCode != 303 {
			t.Fatalf("monthly: %d\n%s", r.StatusCode, body)
		}
		has(t, e.pageOK(op, page), "Seat, {month}", "Pause")
		sid := ""
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT id FROM invoice_schedules").Scan(&sid)
		})
		if r, _ := e.post(op, page+"/monthly/"+sid, url.Values{"paused": {"1"}, "csrf": {tok}}); r.StatusCode != 303 {
			t.Errorf("pause: %d", r.StatusCode)
		}
		has(t, e.pageOK(op, page), "Resume")

		// An account for euros only starts the invoice in euros.
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE provider_accounts SET accepted_currencies = '["EUR"]' WHERE id = 'pa_bank'`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		has(t, e.pageOK(op, newBank+"&customer="+id), `<option value="EUR" selected>`)
	})
}

// A client who opened a card payment must not take the Cancel button away.
func TestInvoiceCanBeCanceledAfterAnOnlineTry(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.payableBank("pa_bank", app)
		op := e.roleClient("operator")
		id := e.createBank(app)
		for _, st := range []string{"requires_action", "failed"} {
			if err := db.Write(ctx, func(tx store.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE payments SET status = ? WHERE id = ?", st, id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			has(t, e.pageOK(op, "/dashboard/payments/"+id), "/bank-cancel", "Mark received")
		}
	})
}

func TestCustomersStayWithTheirApp(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		other, _ := e.taxApp("beta", supplierGSTIN)
		e.payableBank("pa_bank", app, other)
		id := e.createCustomer(e.roleClient("operator"), app)
		page := "/dashboard/customers/" + id

		viewer := e.roleClient("viewer")
		vtok := csrfOf(t, e.pageOK(viewer, page))
		lacks(t, e.pageOK(viewer, page), "/dashboard/payment-links/new", "monthly\"")
		scoped := e.scopedTo("scoped@example.com", "operator", other.ID)
		stok := csrfOf(t, e.pageOK(scoped, "/dashboard/customers"))
		lacks(t, e.pageOK(scoped, "/dashboard/customers"), id)
		for _, c := range []struct {
			who  *http.Client
			tok  string
			path string
			want int
		}{
			{viewer, vtok, "/dashboard/customers", 403}, {viewer, vtok, page, 403}, {viewer, vtok, page + "/monthly", 403}, {viewer, vtok, "/dashboard/payment-links/bank", 403},
			{viewer, vtok, "/dashboard/email-senders", 403}, {viewer, vtok, "/dashboard/payout-vouchers", 403},
			{scoped, stok, page, 404}, {scoped, stok, page + "/monthly", 404}, {scoped, stok, "/dashboard/payment-links/bank", 404},
			{scoped, stok, "/dashboard/customers", 400}, // the app's account is not a choice they have
		} {
			f := customerForm(app, c.tok)
			f.Set("customer", id)
			if r, _ := e.post(c.who, c.path, f); r.StatusCode != c.want {
				t.Errorf("%s: %d want %d", c.path, r.StatusCode, c.want)
			}
		}
		if r, _ := e.get(scoped, page); r.StatusCode != 404 {
			t.Errorf("scoped page: %d", r.StatusCode)
		}
		// A buyer from a checkout is no kept customer.
		p := e.pay(app, 11800, "INR", intraB2C)
		if r, _ := e.get(viewer, "/dashboard/customers/"+p.CustomerID); r.StatusCode != 404 {
			t.Errorf("a checkout buyer: %d", r.StatusCode)
		}
	})
}

func TestEmailSendersPage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		admin := e.roleClient("admin")
		const page = "/dashboard/email-senders"
		tok := csrfOf(t, e.pageOK(admin, page))
		in := url.Values{"from": {"Notes <notes@example.com>"}, "host": {"smtp.example.com"}, "port": {"587"}, "username": {"notes"}, "password": {"s3cret"}, "csrf": {tok}}
		if r, body := e.post(admin, page, in); r.StatusCode != 303 {
			t.Fatalf("add: %d\n%s", r.StatusCode, body)
		}
		id := ""
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT id FROM mail_senders").Scan(&id)
		})
		if r, _ := e.post(admin, page+"/apps", url.Values{"app": {app.ID}, "sender": {id}, "csrf": {tok}}); r.StatusCode != 303 {
			t.Errorf("choose: %d", r.StatusCode)
		}
		body := e.pageOK(admin, page+"?edit="+id)
		has(t, body, "notes@example.com", "smtp.example.com:587")
		lacks(t, body, "s3cret")
		if r, _ := e.post(admin, page+"/"+id+"/test", url.Values{"csrf": {tok}}); r.StatusCode != 200 {
			t.Errorf("test: %d", r.StatusCode)
		}
		if n := len(e.mail.sent); n == 0 || e.mail.sent[n-1].To[0] != "admin@example.com" || e.mail.from[len(e.mail.from)-1] != in.Get("from") {
			t.Errorf("test mail: %+v from %v", e.mail.sent, e.mail.from)
		}
	})
}

func TestPayoutVouchersPage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, ent := e.taxApp("alpha", supplierGSTIN)
		number := e.invoicesOf(e.pay(app, 11800, "INR", intraB2C).ID)[0].Number
		admin := e.roleClient("admin")
		const page = "/dashboard/payout-vouchers"
		body := e.pageOK(admin, page)
		has(t, body, "It is not a tax invoice")
		in := url.Values{"entity": {ent.ID}, "received_on": {e.istToday()}, "payer": {"Example Payments Inc"}, "reference": {"po_1"}, "currency": {"USD"},
			"gross": {"2,500.00"}, "fees": {"100"}, "invoice_from": {number}, "invoice_to": {"NONE-1"}, "csrf": {csrfOf(t, body)}}
		r, body := e.post(admin, page, in)
		if r.StatusCode != 400 {
			t.Errorf("no such invoice: %d", r.StatusCode)
		}
		has(t, body, "There is no invoice NONE-1", `value="2,500.00"`)
		in.Set("invoice_to", number)
		if r, body = e.post(admin, page, in); r.StatusCode != 303 {
			t.Fatalf("create: %d\n%s", r.StatusCode, body)
		}
		has(t, e.pageOK(admin, page), "2400.00 USD", "po_1")
		id := ""
		_ = db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT id FROM payout_vouchers").Scan(&id)
		})
		if r, body := e.get(admin, page+"/"+id+"/pdf"); r.StatusCode != 200 || !strings.HasPrefix(body, "%PDF") {
			t.Errorf("pdf: %d", r.StatusCode)
		}
		if r, _ := e.post(admin, page+"/"+id+"/void", url.Values{"csrf": {in.Get("csrf")}}); r.StatusCode != 303 {
			t.Errorf("void: %d", r.StatusCode)
		}
		has(t, e.pageOK(admin, page), "void")
	})
}
