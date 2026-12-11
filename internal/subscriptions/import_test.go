package subscriptions_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
)

const asToken = "6F1C2D3E-0000-4000-8000-000000000001"

func (w *asWorld) importIn(tx map[string]any, token, ref string) subscriptions.ImportInput {
	return subscriptions.ImportInput{Scope: core.Scope{AppID: asApp, Mode: "test"}, Connector: "appstore",
		Signed: w.chain.Sign(w.t, asTx(tx)), AccountToken: token, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: "key_1"},
		Customer: &core.CustomerInput{ExternalRef: ref, Email: ref + "@example.com", Name: "Asha"}}
}

func purchase(over map[string]any) map[string]any {
	return asPayload(map[string]any{"appAccountToken": asToken}, over)
}

func TestImportCreatesOneSubscription(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		// The token matches case-insensitively.
		sub, created, err := w.subs.Import(ctx, w.importIn(purchase(nil), strings.ToLower(asToken), "u1"))
		if err != nil || !created {
			t.Fatalf("import: created=%v err=%v", created, err)
		}
		if sub.Status != "active" || sub.BillingMode != "provider_managed" || sub.ProviderAccountID != w.pa || sub.ProviderSubscriptionID != asOrig ||
			sub.Amount != 999 || sub.Currency != "USD" || sub.Interval != "month" || sub.IntervalCount != 1 ||
			!sub.CurrentPeriodEnd.Equal(asNow.AddDate(0, 1, 0)) || !sub.ExpiresAt.Equal(sub.CurrentPeriodEnd) || sub.ProviderRef == "" || sub.CheckoutTokenHash == "" {
			t.Fatalf("subscription %+v", sub)
		}
		if sub.ProviderInfo["app_account_token"] != asToken || sub.ProviderInfo["product_id"] != "pro.monthly" || sub.ProviderInfo["original_transaction_id"] != asOrig {
			t.Fatalf("provider info %v", sub.ProviderInfo)
		}
		pays := w.payments(sub.ID)
		if len(pays) != 1 || pays[0].Kind != "renewal" || pays[0].Status != "succeeded" || pays[0].Amount != 999 {
			t.Fatalf("payments %+v", pays)
		}
		if w.eventCount("subscription.created") != 1 || w.eventCount("subscription.activated") != 1 || w.eventCount("subscription.updated") != 0 {
			t.Fatalf("events %v", w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM invoices"); n != 0 {
			t.Errorf("%d invoices for an App Store payment", n)
		}

		again, created, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil || created || again.ID != sub.ID {
			t.Fatalf("second import: id %s (want %s) created=%v err=%v", again.ID, sub.ID, created, err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 1 {
			t.Errorf("%d subscriptions", n)
		}
		if n := len(w.payments(sub.ID)); n != 1 {
			t.Errorf("%d payments after the second import", n)
		}
		if w.eventCount("subscription.created") != 1 || w.eventCount("subscription.updated") != 0 {
			t.Errorf("events %v", w.events)
		}
	})
}

func TestImportRefusesAnotherAccountsToken(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		_, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), "00000000-0000-4000-8000-00000000ffff", "u1"))
		if !errors.Is(err, subscriptions.ErrAccountMismatch) {
			t.Fatalf("err %v, want ErrAccountMismatch", err)
		}
		// A purchase made without a token cannot be claimed by sending one either.
		_, _, err = w.subs.Import(ctx, w.importIn(asPayload(nil, map[string]any{"appAccountToken": nil}), asToken, "u1"))
		if !errors.Is(err, subscriptions.ErrAccountMismatch) {
			t.Fatalf("tokenless purchase: err %v, want ErrAccountMismatch", err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 0 {
			t.Errorf("%d subscriptions", n)
		}
		if n := w.count("SELECT COUNT(*) FROM customers WHERE external_ref = 'u1'"); n != 0 {
			t.Errorf("%d customers", n)
		}
	})
}

func TestImportRefusesAlreadyAttachedToAnotherCustomer(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		sub, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u2"))
		if !errors.Is(err, subscriptions.ErrAlreadyAttached) {
			t.Fatalf("err %v, want ErrAlreadyAttached", err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 1 {
			t.Errorf("%d subscriptions", n)
		}
		if got := w.sub(sub.ID); got.CustomerID != sub.CustomerID {
			t.Errorf("subscription moved to customer %s", got.CustomerID)
		}
	})
}

func TestImportUnknownProduct(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		tx := purchase(map[string]any{"productId": "pro.unlisted"})
		w.truth(1, tx, nil)
		_, _, err := w.subs.Import(ctx, w.importIn(tx, asToken, "u1"))
		if !errors.Is(err, subscriptions.ErrInvalidTransaction) || !strings.Contains(err.Error(), "pro.unlisted") {
			t.Fatalf("err %v, want ErrInvalidTransaction naming the product", err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 0 {
			t.Errorf("%d subscriptions", n)
		}
	})
}

func TestImportWrongEnvironment(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		if _, err := w.conns.CreateAccount(ctx, audit.System, core.OrgScope{OrgID: store.DefaultOrgID}, connectors.CreateAccountInput{
			Connector: "appstore", Name: "ios live", Mode: "live", Config: asConfig(t, "Production"), Purposes: []string{"subscription"}, AppID: "app_1"}); err != nil {
			t.Fatal(err)
		}
		// A Sandbox transaction, a live key.
		in := w.importIn(purchase(nil), asToken, "u1")
		in.Scope = core.Scope{AppID: "app_1", Mode: "live"}
		_, _, err := w.subs.Import(ctx, in)
		if !errors.Is(err, subscriptions.ErrEnvironmentMismatch) {
			t.Fatalf("err %v, want ErrEnvironmentMismatch", err)
		}
		// And the other way round: a Production transaction, a test key.
		prod := purchase(map[string]any{"environment": "Production"})
		_, _, err = w.subs.Import(ctx, w.importIn(prod, asToken, "u1"))
		if !errors.Is(err, subscriptions.ErrEnvironmentMismatch) {
			t.Fatalf("Production transaction on a test key: err %v, want ErrEnvironmentMismatch", err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 0 {
			t.Errorf("%d subscriptions", n)
		}
	})
}

func TestImportNeedsAnAccount(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		in := w.importIn(purchase(nil), asToken, "u1")
		in.Scope = core.Scope{AppID: "app_1", Mode: "live"} // no account in live mode
		if _, _, err := w.subs.Import(ctx, in); !errors.Is(err, subscriptions.ErrNoRoute) {
			t.Fatalf("err %v, want ErrNoRoute", err)
		}
		in = w.importIn(purchase(nil), asToken, "u1")
		in.Signed = in.Signed[:len(in.Signed)-4] + "AAAA" // not genuine
		if _, _, err := w.subs.Import(ctx, in); !errors.Is(err, subscriptions.ErrInvalidTransaction) || strings.Contains(err.Error(), in.Signed) {
			t.Fatalf("err %v, want ErrInvalidTransaction", err)
		}
	})
}

func TestImportThenRenewalBooksOnePaymentPerTransaction(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		sub, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil {
			t.Fatal(err)
		}
		if n := len(w.payments(sub.ID)); n != 1 {
			t.Fatalf("%d payments after the import", n)
		}

		// DID_RENEW with a second transaction.
		next := purchase(map[string]any{"purchaseDate": asNow.AddDate(0, 1, 0).UnixMilli(), "expiresDate": asNow.AddDate(0, 2, 0).UnixMilli()})
		w.truth(1, next, nil)
		renew := purchase(map[string]any{"transactionId": "2000000000003", "purchaseDate": asNow.AddDate(0, 1, 0).UnixMilli(), "expiresDate": asNow.AddDate(0, 2, 0).UnixMilli()})
		if code := w.post(w.pa, asNote{typ: "DID_RENEW", tx: renew}); code != 200 {
			t.Fatalf("code %d", code)
		}
		pays := w.payments(sub.ID)
		if len(pays) != 2 {
			t.Fatalf("%d payments after the renewal, want 2", len(pays))
		}
		got := w.sub(sub.ID)
		if got.Status != "active" || !got.CurrentPeriodEnd.Equal(asNow.AddDate(0, 2, 0)) || got.ProviderInfo["app_account_token"] != asToken {
			t.Fatalf("subscription %+v", got)
		}

		// DID_RENEW for the purchase transaction again books nothing.
		if code := w.post(w.pa, asNote{typ: "DID_RENEW", uuid: "uuid-2", tx: purchase(nil)}); code != 200 {
			t.Fatalf("code %d", code)
		}
		if n := len(w.payments(sub.ID)); n != 2 {
			t.Fatalf("%d payments after the purchase transaction came again, want 2", n)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestImportIsAudited(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		in := w.importIn(purchase(nil), asToken, "u1")
		sub, _, err := w.subs.Import(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		rows := func() (n int, actor, target, after string) {
			err := db.Read(ctx, func(q store.Querier) error {
				if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log WHERE action = 'subscription.import'").Scan(&n); err != nil {
					return err
				}
				return q.QueryRowContext(ctx, "SELECT actor_type || ':' || actor_id, target, after FROM audit_log WHERE action = 'subscription.import' ORDER BY at DESC, id LIMIT 1").Scan(&actor, &target, &after)
			})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		n, actor, target, after := rows()
		if n != 1 || actor != "api_key:key_1" || target != sub.ID || !strings.Contains(after, asOrig) {
			t.Fatalf("audit: %d rows, actor %s, target %s, after %s", n, actor, target, after)
		}
		for _, secret := range []string{asToken, strings.ToLower(asToken), in.Signed} {
			if strings.Contains(after, secret) {
				t.Fatalf("audit entry holds a secret: %s", after)
			}
		}
		// The refresh of an attached purchase is audited too.
		if _, _, err := w.subs.Import(ctx, in); err != nil {
			t.Fatal(err)
		}
		if n, _, _, _ := rows(); n != 2 {
			t.Fatalf("%d audit rows after the second import", n)
		}
		// A refusal creates no entry.
		bad := w.importIn(purchase(nil), "other-token", "u1")
		if _, _, err := w.subs.Import(ctx, bad); err == nil {
			t.Fatal("refusal expected")
		}
		if n, _, _, _ := rows(); n != 2 {
			t.Fatalf("%d audit rows after a refusal", n)
		}
	})
}

func TestImportRefusesAnotherAppSharingTheAccount(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		sub, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil {
			t.Fatal(err)
		}
		err = db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertApp(ctx, tx, store.App{ID: "app_b", OrgID: store.DefaultOrgID, Name: "B test", Slug: "b-test", Mode: "test", CreatedAt: asNow}); err != nil {
				return err
			}
			return store.LinkAppProviderAccount(ctx, tx, "app_b", w.pa)
		})
		if err != nil {
			t.Fatal(err)
		}
		in := w.importIn(purchase(nil), asToken, "u1") // the same customer reference, in app B
		in.Scope = core.Scope{AppID: "app_b", Mode: "test"}
		if got, _, err := w.subs.Import(ctx, in); !errors.Is(err, subscriptions.ErrAlreadyAttached) || got.ID != "" {
			t.Fatalf("app B: sub %q err %v, want ErrAlreadyAttached", got.ID, err)
		}
		if got := w.sub(sub.ID); got.AppID != asApp {
			t.Errorf("subscription moved to %s", got.AppID)
		}
	})
}

func TestImportEndedPurchaseStillBooksItsPayment(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		expired := map[string]any{"autoRenewStatus": 0, "expirationIntent": 1}
		w.truth(2, purchase(nil), expired)
		sub, created, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil || !created {
			t.Fatalf("created=%v err=%v", created, err)
		}
		if sub.Status != "ended" {
			t.Fatalf("status %s", sub.Status)
		}
		if pays := w.payments(sub.ID); len(pays) != 1 || pays[0].Status != "succeeded" || pays[0].Amount != 999 {
			t.Fatalf("payments %+v", pays)
		}
		if w.eventCount("subscription.created") != 1 || w.eventCount("subscription.ended") != 1 {
			t.Fatalf("events %v", w.events)
		}
	})
}

func TestImportAppleFailureIsNotAnInvalidTransaction(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		w.truth(1, purchase(nil), nil)
		for _, code := range []int{500, 403, 400} {
			w.mu.Lock()
			w.fail = code
			w.mu.Unlock()
			_, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
			if !errors.Is(err, subscriptions.ErrProviderUnavailable) || errors.Is(err, subscriptions.ErrInvalidTransaction) {
				t.Fatalf("Apple %d: err %v, want ErrProviderUnavailable", code, err)
			}
		}
		w.mu.Lock()
		w.fail = 404 // Apple does not know the subscription: the transaction is no good
		w.mu.Unlock()
		if _, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1")); !errors.Is(err, subscriptions.ErrInvalidTransaction) {
			t.Fatalf("Apple 404: err %v, want ErrInvalidTransaction", err)
		}
		if n := w.count("SELECT COUNT(*) FROM subscriptions"); n != 0 {
			t.Errorf("%d subscriptions", n)
		}
	})
}
