package dashboard

import (
	"net/url"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestPaymentLinkFormOffersTheAppsProviders(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedTestApp("alpha")
		op := e.roleClient("operator")
		e.setMode(op, "test")
		lacks(t, e.pageOK(op, "/dashboard/payment-links/new"), `name="connector"`)

		name := fakeconn.Register("linkprov").Name
		if err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_link", OrgID: store.DefaultOrgID, Mode: "test", Connector: name, Name: "x",
				ConfigEnc: []byte{1}, Status: "active", AcceptedCurrencies: []string{"GBP"}, EnabledPurposes: []string{"one_time"}, CreatedAt: e.clk.Now()}); err != nil {
				return err
			}
			return store.LinkAppProviderAccount(ctx, tx, app.ID, "pa_link")
		}); err != nil {
			t.Fatal(err)
		}
		page := e.pageOK(op, "/dashboard/payment-links/new")
		has(t, page, `<option value="`+name+`"`)
		f := url.Values{"app": {app.ID}, "currency": {"INR"}, "amount": {"58.50"}, "connector": {name}, "csrf": {csrfOf(t, page)}}
		if r, out := e.post(op, "/dashboard/payment-links", f); r.StatusCode != 400 || !strings.Contains(out, "does not accept INR") || !strings.Contains(out, `value="`+name+`" selected`) {
			t.Errorf("wrong currency: %d", r.StatusCode)
		}
		f.Set("currency", "GBP")
		if r, out := e.post(op, "/dashboard/payment-links", f); r.StatusCode != 303 {
			t.Fatalf("create: %d %s", r.StatusCode, out)
		}
		has(t, e.pageOK(op, "/dashboard/payment-links"), "only")
		var ls []store.PaymentLink
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			ls, err = store.ListPaymentLinks(ctx, q, store.PaymentLinkFilter{OrgID: store.DefaultOrgID, Limit: 10})
			return
		})
		if len(ls) != 1 || ls[0].Connector != name {
			t.Errorf("links %+v", ls)
		}
	})
}
