package invoice_test

import (
	"encoding/json"
	"errors"

	"github.com/velixio/paymux/pkg/connector"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// Whether the provider sells as merchant of record is a fact of the account
// (stored when it was created), not only of the connector's registry entry.
func TestNoInvoiceForAnAccountThatIsMerchantOfRecord(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, _ := e.pay(118000, "INR", intraB2C, "pa_dynmor")
		if n := len(e.invoices(p.ID)); n != 0 {
			t.Errorf("a merchant-of-record account got %d invoices", n)
		}
		p2, _ := e.pay(118000, "INR", intraB2C, "pa_1")
		if n := len(e.invoices(p2.ID)); n != 1 {
			t.Errorf("an ordinary account got %d invoices", n)
		}
	})
}

// The operator can mark an account of a merchant-of-record connector as not
// merchant of record; its payments then get GST invoices.
func TestNotMerchantOfRecordAccountIsInvoiced(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p, _ := e.pay(118000, "INR", intraB2C, "pa_mor_off")
		if n := len(e.invoices(p.ID)); n != 1 {
			t.Errorf("an account marked not merchant of record got %d invoices", n)
		}
		p2, _ := e.pay(118000, "INR", intraB2C, "pa_mor")
		if n := len(e.invoices(p2.ID)); n != 0 {
			t.Errorf("a merchant-of-record account got %d invoices", n)
		}
	})
}

// An app store bills and invoices the buyer itself: no GST invoice, whatever the
// account's not-merchant-of-record override says.
func TestNoInvoiceForAStoreBilledAccountEvenWithTheOverride(t *testing.T) {
	const name = "storebilled-inv"
	if _, _, ok := connector.Lookup(name); !ok {
		connector.Register(name, func(json.RawMessage, connector.Deps) (connector.Connector, error) {
			return nil, errors.New("not built")
		}, connector.Info{Name: name, StoreBilled: true})
	}
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		err := db.Write(ctx, func(tx store.Tx) error {
			return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_store", OrgID: store.DefaultOrgID, Mode: "live", Connector: name,
				Name: "Store", Status: "active", NotMerchantOfRecord: true, CreatedAt: e.now})
		})
		if err != nil {
			t.Fatal(err)
		}
		p, _ := e.pay(118000, "INR", intraB2C, "pa_store")
		if n := len(e.invoices(p.ID)); n != 0 {
			t.Errorf("a store-billed account with the override got %d invoices", n)
		}
	})
}
