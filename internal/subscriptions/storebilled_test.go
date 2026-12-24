package subscriptions_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
	"github.com/velixio/paymux/pkg/connector"
)

// storeBilledConn is a provider-managed connector that bills in an app store.
type storeBilledConn struct {
	managedConn
	manual bool // a bank account instead
}

func (c storeBilledConn) Info() connector.Info {
	i := c.managedConn.Info()
	i.StoreBilled, i.Manual = !c.manual, c.manual
	return i
}

// A store-billed account, even one routed to by name and able to bill the
// subscription, is never chosen: the store starts those purchases.
func TestStoreBilledAccountsAreNotChosenForSubscriptions(t *testing.T) {
	notChosenForSubscriptions(t, "storebilled-test", false)
}

func TestManualAccountsAreNotChosenForSubscriptions(t *testing.T) {
	notChosenForSubscriptions(t, "manual-test", true)
}

func notChosenForSubscriptions(t *testing.T, name string, manual bool) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, t0)
		if _, _, ok := connector.Lookup(name); !ok {
			connector.Register(name, func(json.RawMessage, connector.Deps) (connector.Connector, error) {
				return nil, errors.New("not built")
			},
				storeBilledConn{managedConn{base{name: name, modes: managedMod, r: e.r}}, manual}.Info())
		}
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_sb", OrgID: store.DefaultOrgID, Mode: "live",
				Connector: name, Name: "pa_sb", Status: "active", CreatedAt: t0}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE provider_accounts SET enabled_purposes = '["one_time","subscription"]', accepted_currencies = '["INR"]' WHERE id = 'pa_sb'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO app_provider_accounts (app_id, provider_account_id) VALUES ('app_1', 'pa_sb')")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		// A service whose connectors include the store-billed account.
		s := subscriptions.New(subscriptions.Options{DB: db, Core: e.core, Settings: e.set, Jobs: e.q, BaseURL: "https://pay.example.com",
			Mailer: e.mailer, CSRFKey: []byte("0123456789abcdef0123456789abcdef"), Now: e.clock, Alerts: e.alerts,
			Emitter: events.EmitterFunc(func(context.Context, store.Tx, events.Event) error { return nil }),
			Connectors: subscriptions.ConnectorsFunc(func(_ context.Context, id string) (connector.Connector, error) {
				if id == "pa_sb" {
					return storeBilledConn{managedConn{base{name: name, modes: managedMod, r: e.r}}, manual}, nil
				}
				return nil, fmt.Errorf("no connector for %s", id)
			})})
		e.routeTo(name)
		in := subscriptions.CreateInput{Scope: e.scope, Customer: customer, Amount: 49900, Currency: "INR", Interval: "month", Description: "Pro"}
		if _, err := s.Create(ctx, in); !errors.Is(err, subscriptions.ErrNoRoute) {
			t.Errorf("a store-billed account was chosen for a subscription: %v", err)
		}
	})
}
