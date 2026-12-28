package dashboard

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	_ "github.com/velixio/paymux/connectors/bank"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// bankAccount adds a live bank account linked to the apps.
func (e *env) bankAccount(id string, apps ...store.App) {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: "bank",
			Name: "Main bank", Status: "active", CreatedAt: e.clk.Now()}); err != nil {
			return err
		}
		for _, a := range apps {
			if err := store.LinkAppProviderAccount(ctx, tx, a.ID, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// createBank creates a waiting bank payment that has no invoice yet, as earlier
// versions recorded them, and returns its id.
func (e *env) createBank(app store.App) string {
	e.t.Helper()
	p, err := e.core.CreateBankPayment(ctx, core.BankPaymentInput{Scope: core.Scope{AppID: app.ID, Mode: "live"}, Actor: audit.Actor{Type: audit.ActorUser, ID: "usr_test"},
		ProviderAccountID: "pa_bank", Amount: 118000, Currency: "INR", OrderRef: "PO-7", Description: "Annual plan", Country: "IN",
		Customer: &core.CustomerInput{Name: "Asha Rao", Email: "asha@example.com", Billing: store.Billing{Country: "IN", StateCode: "27"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	return p.ID
}

func (e *env) istToday() string {
	return e.clk.Now().In(time.FixedZone("IST", 19800)).Format("2006-01-02")
}

func TestBankTransferEndToEnd(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) { o.PaymentSync = &paymentSyncStub{} })
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.bankAccount("pa_bank", app)
		op := e.roleClient("operator")
		// A bank transfer starts from an invoice; there is no form of its own.
		if r, _ := e.get(op, "/dashboard/payments/bank-transfer"); r.StatusCode != 404 {
			t.Errorf("the old form: %d", r.StatusCode)
		}

		id := e.createBank(app)
		page := "/dashboard/payments/" + id
		body := e.pageOK(op, page)
		tok := csrfOf(t, body)
		has(t, body, id, "PO-7", "Mark received", `action="`+page+`/bank-received"`, `name="received_amount" value="1180.00"`, `value="`+e.istToday()+`"`)
		lacks(t, body, page+"/bank-refund", page+"/refund", page+"/sync", "tried to pay yet")
		if n := len(e.invoicesOf(id)); n != 0 {
			t.Fatalf("%d invoices before the money came", n)
		}

		r, body := e.post(op, page+"/bank-received", url.Values{"received_amount": {"1180.00"}, "received_on": {e.istToday()}, "received_utr": {"utr 123"}, "csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != page {
			t.Fatalf("received: %d\n%s", r.StatusCode, body)
		}
		inv := e.invoicesOf(id)
		if len(inv) != 1 || inv[0].PaymentRef != "UTR123" {
			t.Fatalf("invoices %+v", inv)
		}
		body = e.pageOK(op, page)
		has(t, body, inv[0].Number, "/dashboard/invoices/"+inv[0].ID, "UTR123", `action="`+page+`/bank-refund"`, "Record refund")
		lacks(t, body, page+"/bank-received", `action="`+page+`/refund"`, "Fee not reported")

		r, body = e.post(op, page+"/bank-refund", url.Values{"refund_amount": {"180"}, "refund_utr": {"R1"}, "refund_reason": {"Returned"}, "csrf": {tok}})
		if r.StatusCode != 303 {
			t.Fatalf("refund: %d\n%s", r.StatusCode, body)
		}
		cns := e.creditNotesOf(id)
		if len(cns) != 1 || cns[0].Total != 18000 {
			t.Fatalf("credit notes %+v", cns)
		}
		has(t, e.pageOK(op, page), cns[0].Number, "/dashboard/credit-notes/"+cns[0].ID)

		// Over what is left: refused, and what was typed stays.
		r, body = e.post(op, page+"/bank-refund", url.Values{"refund_amount": {"1000.01"}, "refund_utr": {"R2"}, "csrf": {tok}})
		if r.StatusCode != 400 || len(e.creditNotesOf(id)) != 1 {
			t.Errorf("over-refund: %d", r.StatusCode)
		}
		has(t, body, `value="1000.01"`, `value="R2"`)
	})
}

func TestBankTransferUTRAlreadyRecorded(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.bankAccount("pa_bank", app)
		op := e.roleClient("operator")
		one, two := e.createBank(app), e.createBank(app)
		tok := csrfOf(t, e.pageOK(op, "/dashboard/payments/"+two))
		form := url.Values{"received_amount": {"1180.00"}, "received_on": {"2027-01-02"}, "received_utr": {"UTR123"}, "csrf": {tok}}
		if r, body := e.post(op, "/dashboard/payments/"+one+"/bank-received", form); r.StatusCode != 303 {
			t.Fatalf("first: %d\n%s", r.StatusCode, body)
		}
		r, body := e.post(op, "/dashboard/payments/"+two+"/bank-received", form)
		if r.StatusCode != 400 || len(e.invoicesOf(two)) != 0 {
			t.Errorf("second: %d, %d invoices", r.StatusCode, len(e.invoicesOf(two)))
		}
		has(t, body, "This UTR is already recorded on another payment.", `value="UTR123"`, `value="2027-01-02"`, `value="1180.00"`)

		for name, change := range map[string][2]string{"amount": {"received_amount", "abc"}, "date": {"received_on", "2099-01-01"}, "UTR": {"received_utr", ""}} {
			bad := url.Values{"received_amount": {"1180.00"}, "received_on": {"2027-01-02"}, "received_utr": {"UTR9"}, "csrf": {tok}}
			bad.Set(change[0], change[1])
			if r, _ := e.post(op, "/dashboard/payments/"+two+"/bank-received", bad); r.StatusCode != 400 || e.getPayment(two).Status != "created" {
				t.Errorf("bad %s: %d", name, r.StatusCode)
			}
		}
	})
}

// A payment entered by mistake can be canceled while nothing was received.
func TestBankTransferCancel(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.bankAccount("pa_bank", app)
		op := e.roleClient("operator")
		id := e.createBank(app)
		page := "/dashboard/payments/" + id
		body := e.pageOK(op, page)
		tok := csrfOf(t, body)
		has(t, body, `action="`+page+`/bank-cancel"`)
		// Another amount says what to do and records nothing.
		r, body := e.post(op, page+"/bank-received", url.Values{"received_amount": {"118"}, "received_on": {"2027-01-02"}, "received_utr": {"UTR123"}, "csrf": {tok}})
		if r.StatusCode != 400 || e.getPayment(id).Status != "created" {
			t.Errorf("another amount: %d, %s", r.StatusCode, e.getPayment(id).Status)
		}
		has(t, body, "1180.00 INR", `value="118"`)

		viewer := e.roleClient("viewer")
		vtok := csrfOf(t, e.pageOK(viewer, page))
		if r, _ := e.post(viewer, page+"/bank-cancel", url.Values{"csrf": {vtok}}); r.StatusCode != 403 || e.getPayment(id).Status != "created" {
			t.Errorf("viewer: %d", r.StatusCode)
		}
		if r, _ := e.post(op, page+"/bank-cancel", url.Values{"csrf": {tok}}); r.StatusCode != 303 || e.getPayment(id).Status != "canceled" {
			t.Errorf("cancel: %d, %s", r.StatusCode, e.getPayment(id).Status)
		}
		lacks(t, e.pageOK(op, page), "bank-received", "bank-cancel")
		card := e.pay(app, 11800, "INR", intraB2C)
		if r, _ := e.post(op, "/dashboard/payments/"+card.ID+"/bank-cancel", url.Values{"csrf": {tok}}); r.StatusCode != 404 {
			t.Errorf("a card payment: %d", r.StatusCode)
		}
	})
}

func TestBankTransferPermissions(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		other, _ := e.taxApp("beta", supplierGSTIN)
		e.bankAccount("pa_bank", app, other)
		id := e.createBank(app)
		page := "/dashboard/payments/" + id
		received := url.Values{"received_amount": {"1180.00"}, "received_on": {"2027-01-02"}, "received_utr": {"UTR123"}}
		refund := url.Values{"refund_amount": {"1"}, "refund_utr": {"R1"}}

		viewer := e.roleClient("viewer")
		body := e.pageOK(viewer, page)
		lacks(t, body, "bank-received", "bank-refund")
		tok := csrfOf(t, body)
		scoped := e.scopedTo("scoped@example.com", "operator", other.ID)
		stok := csrfOf(t, e.pageOK(scoped, "/dashboard/payments"))
		payments := e.count("SELECT COUNT(*) FROM payments")
		for _, c := range []struct {
			who  *http.Client
			tok  string
			path string
			form url.Values
			want int
		}{
			{viewer, tok, page + "/bank-received", received, 403}, {viewer, tok, page + "/bank-refund", refund, 403},
			{scoped, stok, page + "/bank-received", received, 404}, {scoped, stok, page + "/bank-refund", refund, 404},
		} {
			c.form.Set("csrf", c.tok)
			if r, _ := e.post(c.who, c.path, c.form); r.StatusCode != c.want {
				t.Errorf("%s: %d want %d", c.path, r.StatusCode, c.want)
			}
		}
		if n := e.count("SELECT COUNT(*) FROM payments"); n != payments || e.getPayment(id).Status != "created" {
			t.Error("a refused request changed something")
		}
	})
}

func TestBankTransferFormsOnlyOnBankPayments(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		p := e.pay(app, 11800, "INR", intraB2C)
		op := e.roleClient("operator")
		body := e.pageOK(op, "/dashboard/payments/"+p.ID)
		lacks(t, body, "bank-received", "bank-refund", "Mark received")
		has(t, body, e.invoicesOf(p.ID)[0].Number)
		if r, _ := e.post(op, "/dashboard/payments/"+p.ID+"/bank-received", url.Values{"received_amount": {"1"}, "received_on": {"2027-01-02"},
			"received_utr": {"U1"}, "csrf": {csrfOf(t, body)}}); r.StatusCode != 400 {
			t.Errorf("a card payment marked received: %d", r.StatusCode)
		}
	})
}

func TestBankAccountPageHasNoWebhook(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		e.bankAccount("pa_bank", app)
		lacks(t, e.pageOK(e.roleClient("admin"), "/dashboard/providers/pa_bank"), "provider-webhook-title", "Received webhooks")
	})
}
