package invoice_test

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// newClientEnv is newBankEnv with full details on pa_bank (pa_bank2 has only
// its last four digits) and one managed customer, cus_client.
func newClientEnv(t *testing.T, db *store.DB) *env {
	t.Helper()
	e := newBankEnv(t, db)
	box, err := secrets.NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx store.Tx) error {
		for id, cfg := range map[string]string{
			"pa_bank":  `{"account_name":"Acme Notes Pvt Ltd","bank_name":"Sample Bank","account_number":"001234567890","ifsc":"SMPL0001234"}`,
			"pa_bank2": `{"account_name":"Acme Notes Pvt Ltd","bank_name":"Sample Bank","last4":"1234"}`,
		} {
			enc, err := box.Seal([]byte(cfg), secrets.AADProviderConfig(id))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE provider_accounts SET config_enc = ? WHERE id = ?", enc, id); err != nil {
				return err
			}
		}
		c := store.Customer{ID: "cus_client", OrgID: store.DefaultOrgID, AppID: "app_1", Mode: "live", Name: "Client Ltd", Email: "accounts@example.com",
			Billing: store.Billing{StateCode: "27", Country: "IN", Line1: "5 FC Road", City: "Pune", PostalCode: "411004"}, BankAccountID: "pa_bank", DueDays: 15}
		if _, err := store.UpsertCustomer(ctx, tx, c, e.now); err != nil {
			return err
		}
		return store.SetCustomerTerms(ctx, tx, c, e.now)
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) invoiceClient(account, due string) (store.Payment, error) {
	return e.core.CreateBankPayment(ctx, core.BankPaymentInput{Scope: e.scope, Actor: operator, ProviderAccountID: account, CustomerID: "cus_client",
		Amount: 118000, Currency: "INR", Description: "Support, October 2026", Then: e.inv.IssueUpFront(due)})
}

func TestUpFrontInvoiceIsTheOnlyOne(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newClientEnv(t, db)
		p, err := e.invoiceClient("pa_bank", "2026-11-01")
		if err != nil {
			t.Fatal(err)
		}
		invs := e.invoices(p.ID)
		if len(invs) != 1 || invs[0].Total != 118000 || invs[0].Taxable != 100000 || invs[0].DueOn != "2026-11-01" {
			t.Fatalf("invoices before payment: %+v", invs)
		}
		var to struct {
			AccountNumber string `json:"account_number"`
		}
		if err := json.Unmarshal(invs[0].PayTo, &to); err != nil || to.AccountNumber != "001234567890" {
			t.Fatalf("pay_to %s: %v", invs[0].PayTo, err)
		}

		// 100 days later it still waits for the money.
		e.setNow(e.now.Add(100 * 24 * time.Hour))
		if _, err := e.core.ExpireDue(ctx, 100); err != nil {
			t.Fatal(err)
		}
		r := e.receipt(p, 118000, "UTR-1")
		if _, err := e.core.MarkBankReceived(ctx, r); err != nil {
			t.Fatal(err)
		}
		if after := e.invoices(p.ID); len(after) != 1 || after[0].Number != invs[0].Number {
			t.Fatalf("invoices after payment: %+v", after)
		}
	})
}

func TestCancelingAnUnpaidInvoiceCreditsIt(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newClientEnv(t, db)
		p, err := e.invoiceClient("pa_bank", "2026-11-01")
		if err != nil {
			t.Fatal(err)
		}
		for range 2 { // the second changes nothing
			if _, err := e.core.CancelPayment(ctx, e.scope, operator, p.ID); err != nil {
				t.Fatal(err)
			}
		}
		if cns := e.creditNotes(p.ID); len(cns) != 1 || cns[0].Total != 118000 {
			t.Fatalf("credit notes: %+v", cns)
		}
	})
}

func TestUpFrontInvoiceRefusals(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newClientEnv(t, db)
		for name, in := range map[string][2]string{
			"only the last four digits": {"pa_bank2", "2026-11-01"},
			"due before it is issued":   {"pa_bank", "2026-10-16"},
			"not a date":                {"pa_bank", "soon"},
		} {
			if _, err := e.invoiceClient(in[0], in[1]); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if n := e.countRows("SELECT COUNT(*) FROM payments") + e.countRows("SELECT COUNT(*) FROM invoices"); n != 0 {
			t.Errorf("%d rows left behind by refusals", n)
		}
	})
}

// A dollar export with no tax does not wait for the day's rupee rate: the
// client gets the PDF at once.
func TestUpFrontInvoiceIsMailedWithItsPDF(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newClientEnv(t, db)
		e.setDelivery("paymux")
		err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE customers SET billing_country = 'US', billing_state_code = NULL WHERE id = 'cus_client'")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.core.CreateBankPayment(ctx, core.BankPaymentInput{Scope: e.scope, Actor: operator, ProviderAccountID: "pa_bank", CustomerID: "cus_client",
			Amount: 770000, Currency: "USD", Then: e.inv.IssueUpFront("2026-11-01")})
		if err != nil {
			t.Fatal(err)
		}
		e.runJobs()
		inv := only(t, e, p.ID)
		if inv.PDFBlobID == "" || inv.SupplyType != "export_lut" {
			t.Fatalf("pdf %q, supply %s", inv.PDFBlobID, inv.SupplyType)
		}
		if e.mailer.count() != 1 || len(e.mailer.sent[0].Attachments) != 1 {
			t.Fatalf("mails: %d", e.mailer.count())
		}
		if _, err := e.core.CancelPayment(ctx, e.scope, operator, p.ID); err != nil {
			t.Fatal(err)
		}
		e.runJobs()
		if cns := e.creditNotes(p.ID); len(cns) != 1 || cns[0].PDFBlobID == "" {
			t.Fatalf("credit notes: %+v", cns)
		}
	})
}
