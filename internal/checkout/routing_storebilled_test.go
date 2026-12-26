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

const (
	storeBilledName = "storebilled-test"
	manualName      = "manual-test"
)

var registerStoreBilled, registerTestOnlyFallback sync.Once

// A store-billed connector (the store starts every purchase) is never offered a
// Paymux checkout: not by a rule that names it, and not by the test-mode
// fallback either.
func TestStoreBilledAccountsAreNeverRouted(t *testing.T) { neverRouted(t, storeBilledName) }

// Nor is a manual one (a bank account), whose money an operator records.
func TestManualAccountsAreNeverRouted(t *testing.T) { neverRouted(t, manualName) }

func neverRouted(t *testing.T, storeBilledName string) {
	registerStoreBilled.Do(func() {
		factory, info, _ := connector.Lookup(fakeconn.Register("sbbase").Name)
		manual := info
		info.StoreBilled, manual.Manual = true, true
		connector.Register("storebilled-test", factory, info)
		connector.Register(manualName, factory, manual)
	})
	each(t, func(t *testing.T, e *env) {
		// The org catch-all names the store-billed connector too; the app rule below does the same.
		e.routeFake(`{"name":"sb","when":{},"action":{"kind":"route","targets":[{"connector":"` + storeBilledName + `"}]}}`)
		rule := `{"rules":[{"name":"x","when":{},"action":{"kind":"route","targets":[{"connector":"` + storeBilledName + `"}]}}]}`
		// Live and test are separate apps.
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			return store.InsertApp(ctx, tx, store.App{ID: "app_live", OrgID: store.DefaultOrgID, Name: "L", Slug: "l", Mode: "live", CreatedAt: e.clk.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"test", "live"} {
			appID := map[string]string{"test": "app_1", "live": "app_live"}[mode]
			// First only the org catch-all routes to it (the app has no rules), then an app rule does too.
			if err := e.set.SetApp(ctx, audit.System, store.DefaultOrgID, appID, "routing", json.RawMessage(`{"rules":[]}`)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.conns.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{Connector: storeBilledName, Name: "sb-" + mode,
				Mode: mode, Config: json.RawMessage(fakeconn.ValidConfig), AppID: appID}); err != nil {
				t.Fatal(err)
			}
			scope := core.Scope{AppID: appID, Mode: mode}
			if _, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: scope, Amount: 100, Currency: "USD"}); !errors.Is(err, core.ErrNoRoute) {
				t.Errorf("%s mode: an org catch-all must not route to a store-billed account: %v", mode, err)
			}
			if err := e.set.SetApp(ctx, audit.System, store.DefaultOrgID, appID, "routing", json.RawMessage(rule)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: scope, Amount: 100, Currency: "USD"}); !errors.Is(err, core.ErrNoRoute) {
				t.Errorf("%s mode: a store-billed account must not be routed: %v", mode, err)
			}
		}
	})
}

// The test-mode fallback takes the app's accounts of test-only connectors when
// no rule routed anywhere. A store-billed one is left out; the control (the same
// connector without StoreBilled) does fall back, so the check is not vacuous.
func TestStoreBilledAccountsAreNotTheTestModeFallback(t *testing.T) {
	register := func(storeBilled bool) string {
		factory, info, _ := connector.Lookup(fakeconn.Register("tofb").Name)
		info.TestOnly, info.StoreBilled = true, storeBilled
		name := "testonly-fallback-ctl"
		if storeBilled {
			name = "testonly-fallback-sb"
		}
		connector.Register(name, factory, info)
		return name
	}
	var ctl, sb string
	registerTestOnlyFallback.Do(func() { ctl, sb = register(false), register(true) })
	if ctl == "" {
		ctl, sb = "testonly-fallback-ctl", "testonly-fallback-sb"
	}
	each(t, func(t *testing.T, e *env) {
		// Nothing routes anywhere: the only target has no account.
		e.routeFake(`{"name":"none","when":{},"action":{"kind":"route","targets":[{"connector":"razorpay"}]}}`)
		link := func(name string) {
			if _, err := e.conns.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{Connector: name, Name: name,
				Mode: "test", Config: json.RawMessage(fakeconn.ValidConfig), AppID: "app_1"}); err != nil {
				t.Fatal(err)
			}
		}
		pay := func() error {
			_, err := e.core.CreatePayment(ctx, core.CreatePaymentInput{Scope: e.scope, Amount: 100, Currency: "USD"})
			return err
		}
		link(sb)
		if err := pay(); !errors.Is(err, core.ErrNoRoute) {
			t.Errorf("a store-billed test-only account must not be the fallback: %v", err)
		}
		link(ctl)
		if err := pay(); err != nil {
			t.Errorf("control: a test-only account must be the fallback: %v", err)
		}
	})
}
