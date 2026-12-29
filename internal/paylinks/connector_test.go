package paylinks_test

import (
	"context"
	"errors"
	"testing"

	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/paylinks"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestLinkTiedToAProvider(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.scope.Mode = "live" // the app is a live one, and only such an account can be linked to it
		name := fakeconn.Register("tied").Name
		create := func(connector, currency string) (store.PaymentLink, error) {
			return e.links.Create(ctx, apiActor, paylinks.CreateInput{Scope: e.scope, Amount: 5850, Currency: currency, Connector: connector})
		}
		if _, err := create(name, "INR"); !errors.Is(err, paylinks.ErrInvalid) {
			t.Errorf("no account linked: %v", err)
		}
		if err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_tied", OrgID: store.DefaultOrgID, Mode: "live", Connector: name, Name: "x",
				ConfigEnc: []byte{1}, Status: "active", AcceptedCurrencies: []string{"INR"}, EnabledPurposes: []string{"one_time"}, CreatedAt: e.now}); err != nil {
				return err
			}
			return store.LinkAppProviderAccount(ctx, tx, "app_1", "pa_tied")
		}); err != nil {
			t.Fatal(err)
		}
		for what, in := range map[string][2]string{"currency": {name, "USD"}, "unknown provider": {"nope", "INR"}} {
			if _, err := create(in[0], in[1]); !errors.Is(err, paylinks.ErrInvalid) {
				t.Errorf("%s: %v", what, err)
			}
		}
		l, err := create(" "+name+" ", "INR")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := e.links.Open(context.Background(), l.Slug); err != nil || got.Connector != name || paylinks.ViewLink(got, "").Connector != name {
			t.Errorf("stored link %+v %v", got, err)
		}
		paid := func(l store.PaymentLink) []string {
			t.Helper()
			st, err := e.links.Start(ctx, l.Slug, paylinks.StartInput{Name: "Asha", Email: "asha@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			p, err := e.core.GetPaymentByID(ctx, st.PaymentID)
			if err != nil {
				t.Fatal(err)
			}
			return p.AllowedConnectors
		}
		if got := paid(l); len(got) != 1 || got[0] != name {
			t.Errorf("payment may use %v", got)
		}
		if got := paid(e.create(nil)); len(got) != 0 {
			t.Errorf("a link without a provider restricts its payment to %v", got)
		}
	})
}
