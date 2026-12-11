package httpapi_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/pkg/connector"
)

// storeFake is a store connector: the signed transactions it accepts are
// "tx-ok" (token-1), "tx-bad" (not genuine) and "tx-env" (another environment).
type storeFake struct{ mandateFake }

func (storeFake) Info() connector.Info {
	return connector.Info{Name: "appstore", Version: "1", DisplayName: "App Store", Currencies: []string{"USD"}, StoreBilled: true,
		SubscriptionModes: []connector.BillingMode{connector.ProviderManaged}}
}

func (storeFake) ImportTransaction(_ context.Context, signed string) (connector.ImportedTransaction, error) {
	switch signed {
	case "tx-bad":
		return connector.ImportedTransaction{}, connector.ErrInvalidSignature
	case "tx-down":
		return connector.ImportedTransaction{}, connector.ErrTemporary
	case "tx-env":
		return connector.ImportedTransaction{}, connector.ErrEnvironmentMismatch
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return connector.ImportedTransaction{AccountToken: "TOKEN-1", Interval: "month", IntervalCount: 1, ProductID: "pro.monthly",
		Subscription: connector.SubscriptionSnapshot{ProviderSubscriptionID: "orig-1", Status: "active", Amount: 999, Currency: "USD",
			CurrentPeriodStart: start.UnixMilli(), CurrentPeriodEnd: start.AddDate(0, 1, 0).UnixMilli(),
			Details: map[string]string{"product_id": "pro.monthly", "transaction_id": "2000000000001"}}}, nil
}

func (storeFake) FetchSubscription(context.Context, connector.SubscriptionRef) (connector.SubscriptionSnapshot, error) {
	return connector.SubscriptionSnapshot{}, connector.ErrNotFound
}
func (storeFake) CreateSubscriptionCheckout(context.Context, connector.SubscriptionRequest) (connector.CheckoutResult, error) {
	return connector.CheckoutResult{}, connector.ErrUnsupported
}
func (storeFake) CancelSubscription(context.Context, connector.SubscriptionRef, bool) error {
	return connector.ErrUnsupported
}
func (storeFake) UpdateSubscriptionAmount(context.Context, connector.SubscriptionRef, int64) error {
	return connector.ErrUnsupported
}

func TestImportEndpoint(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		f := newSubFixtureWith(t, db, func(context.Context, string) (connector.Connector, error) { return storeFake{}, nil })
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: "pa_store", OrgID: store.DefaultOrgID, Mode: "test",
				Connector: "appstore", Name: "iOS", Status: "active", EnabledPurposes: []string{"subscription"}, CreatedAt: time.Now()}); err != nil {
				return err
			}
			return store.LinkAppProviderAccount(ctx, tx, f.app.TwinID, "pa_store")
		})
		if err != nil {
			t.Fatal(err)
		}
		body := func(signed, token, ref string) map[string]any {
			return map[string]any{"connector": "appstore", "signed_transaction": signed, "store_account_token": token,
				"customer": map[string]any{"external_ref": ref, "email": ref + "@example.com"}}
		}

		r := f.do("POST", "/v1/subscriptions/import", f.testKey, body("tx-ok", "token-1", "u1"), "Idempotency-Key", "imp-1")
		if r.status != 201 {
			t.Fatalf("import: %d %s", r.status, r.raw)
		}
		sub := r.json(t)
		id := sub["id"].(string)
		info, _ := sub["provider_info"].(map[string]any)
		if sub["object"] != "subscription" || sub["status"] != "active" || sub["billing_mode"] != "provider_managed" || sub["amount"] != float64(999) ||
			sub["interval"] != "month" || info["app_account_token"] != "TOKEN-1" || info["transaction_id"] != "2000000000001" || sub["checkout_url"] != nil {
			t.Fatalf("subscription %v", sub)
		}
		if strings.Contains(string(r.raw), "tx-ok") {
			t.Error("the signed transaction is echoed")
		}

		// The same request again replays; the same purchase under a new key is 200.
		if again := f.do("POST", "/v1/subscriptions/import", f.testKey, body("tx-ok", "token-1", "u1"), "Idempotency-Key", "imp-1"); again.status != 201 || again.header.Get("Idempotent-Replay") != "true" {
			t.Errorf("replay: %d %s", again.status, again.raw)
		}
		if again := f.do("POST", "/v1/subscriptions/import", f.testKey, body("tx-ok", "TOKEN-1", "u1"), "Idempotency-Key", "imp-2"); again.status != 200 || again.json(t)["id"] != id {
			t.Errorf("already attached to the same customer: %d %s", again.status, again.raw)
		}
		if n := f.count("SELECT COUNT(*) FROM subscriptions"); n != 1 {
			t.Errorf("%d subscriptions", n)
		}

		cases := []struct {
			name   string
			body   map[string]any
			status int
			typ    string
		}{
			{"another customer", body("tx-ok", "token-1", "u2"), 409, "already_attached"},
			{"another account's token", body("tx-ok", "token-2", "u1"), 422, "account_mismatch"},
			{"not genuine", body("tx-bad", "token-1", "u1"), 422, "invalid_transaction"},
			{"another environment", body("tx-env", "token-1", "u1"), 422, "environment_mismatch"},
			{"the store is down", body("tx-down", "token-1", "u1"), 502, "provider_unavailable"},
			{"no token", body("tx-ok", "", "u1"), 400, "invalid_request"},
			{"no customer reference", body("tx-ok", "token-1", ""), 400, "invalid_request"},
			{"no account for the mode", body("tx-ok", "token-1", "u1"), 422, "no_route"},
		}
		for _, c := range cases {
			key := f.testKey
			if c.typ == "no_route" {
				key = f.liveKey
			}
			if r := f.do("POST", "/v1/subscriptions/import", key, c.body); r.status != c.status || r.errType(t) != c.typ {
				t.Errorf("%s: %d %s", c.name, r.status, r.raw)
			}
		}

		if n := f.count("SELECT COUNT(*) FROM audit_log WHERE action = 'subscription.import' AND actor_type = 'api_key' AND target = ?", id); n != 2 {
			t.Errorf("%d import audit entries for the subscription, want 2 (the import and its refresh)", n)
		}

		// The scope: payments:write is not enough.
		noScope := f.scopedKey("live", authz.ScopePaymentsWrite)
		if r := f.do("POST", "/v1/subscriptions/import", noScope, body("tx-ok", "token-1", "u1")); r.status != 403 || r.errType(t) != "insufficient_scope" {
			t.Errorf("without subscriptions:write: %d %s", r.status, r.raw)
		}
		if r := f.do("POST", "/v1/subscriptions/import", "", body("tx-ok", "token-1", "u1")); r.status != 401 {
			t.Errorf("unauthenticated: %d", r.status)
		}
	})
}

// The import is gated exactly like creating a subscription: the route's scope
// (subscriptions:write) and then the permission it implies (payment.create).
func TestImportIsGatedLikeCreateSubscription(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		f := newSubFixtureWith(t, db, func(context.Context, string) (connector.Connector, error) { return storeFake{}, nil })
		keys := map[string]struct {
			key     string
			allowed bool
		}{
			"unrestricted":        {f.liveKey, true},
			"subscriptions:write": {f.scopedKey("live", authz.ScopeSubscriptionsWrite), true},
			"payments:write":      {f.scopedKey("live", authz.ScopePaymentsWrite), false},
			"subscriptions:read":  {f.scopedKey("live", authz.ScopeSubscriptionsRead), false},
			"refunds:write":       {f.scopedKey("live", authz.ScopeRefundsWrite), false},
		}
		for name, k := range keys {
			create := f.do("POST", "/v1/subscriptions", k.key, map[string]any{})
			imp := f.do("POST", "/v1/subscriptions/import", k.key, map[string]any{})
			if create.status != imp.status || create.errType(t) != imp.errType(t) {
				t.Errorf("%s: create answers %d %s, import %d %s", name, create.status, create.errType(t), imp.status, imp.errType(t))
			}
			if denied := imp.status == 403; denied == k.allowed {
				t.Errorf("%s: import answered %d, allowed=%v", name, imp.status, k.allowed)
			}
		}
	})
}
