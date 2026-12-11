package checkout_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

const storeBilledName = "storebilled-test"

var registerStoreBilled sync.Once

// A store-billed connector (the store starts every purchase) is never offered a
// Paymux checkout: not by a rule that names it, and not by the test-mode
// fallback either.
func TestStoreBilledAccountsAreNeverRouted(t *testing.T) {
	registerStoreBilled.Do(func() {
		factory, info, _ := connector.Lookup(fakeconn.Register("sbbase").Name)
		info.StoreBilled = true
		connector.Register(storeBilledName, factory, info)
	})
	each(t, func(t *testing.T, e *env) {
		// Nothing but the store-billed connector is routed to.
		e.routeFake(`{"name":"none","when":{},"action":{"kind":"route","targets":[{"connector":"razorpay"}]}}`)
		rule := `{"rules":[{"name":"x","when":{},"action":{"kind":"route","targets":[{"connector":"` + storeBilledName + `"}]}}]}`
		// Live and test are separate apps.
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			return store.InsertApp(ctx, tx, store.App{ID: "app_live", OrgID: store.DefaultOrgID, Name: "L", Slug: "l", Mode: "live", CreatedAt: e.clk.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"test", "live"} {
			appID := map[string]string{"test": "app_1", "live": "app_live"}[mode]
			if err := e.set.SetApp(ctx, audit.System, store.DefaultOrgID, appID, "routing", json.RawMessage(rule)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.conns.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{Connector: storeBilledName, Name: "sb-" + mode,
				Mode: mode, Config: json.RawMessage(fakeconn.ValidConfig), AppID: appID}); err != nil {
				t.Fatal(err)
			}
			scope := core.Scope{AppID: appID, Mode: mode}
			if _, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: scope, Amount: 100, Currency: "USD"}); !errors.Is(err, core.ErrNoRoute) {
				t.Errorf("%s mode: a store-billed account must not be routed: %v", mode, err)
			}
		}
	})
}
