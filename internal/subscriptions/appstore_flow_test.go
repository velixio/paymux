package subscriptions_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/connectors/appstore"
	"github.com/velixio/paymux/connectors/appstore/appstoretest"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/checkout"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/inbound"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
	"github.com/velixio/paymux/internal/subscriptions"
	"github.com/velixio/paymux/pkg/connector"
)

const (
	asBundle = "com.example.app"
	asApple  = int64(1234567890)
	asOrig   = "1000000000001"
	asTxn    = "2000000000002"
	asApp    = "app_t"
)

var asNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

// asWorld is the hub wired around the real App Store connector: a signed
// notification is posted to /hooks/{pa}, the job queue runs, and Apple's API is
// a fake that answers what the test says is true.
type asWorld struct {
	t     *testing.T
	db    *store.DB
	chain *appstoretest.Chain
	conns *connectors.Service
	q     *jobs.Queue
	h     http.Handler
	api   *httptest.Server
	subs  *subscriptions.Service
	pa    string // test account (Sandbox)

	mu     sync.Mutex
	events []string
	fail   int            // when set, Apple's status API answers with this HTTP status
	status int            // Apple's subscription status number
	tx     map[string]any // overrides of Apple's transaction
	ren    map[string]any // overrides of Apple's renewal info
}

func asPayload(base, over map[string]any) map[string]any {
	m := map[string]any{}
	for k, v := range base {
		m[k] = v
	}
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

func asTx(over map[string]any) map[string]any {
	return asPayload(map[string]any{
		"transactionId": asTxn, "originalTransactionId": asOrig, "bundleId": asBundle, "productId": "pro.monthly",
		"purchaseDate": asNow.UnixMilli(), "expiresDate": asNow.AddDate(0, 1, 0).UnixMilli(),
		"price": 9990, "currency": "USD", "environment": "Sandbox", "type": "Auto-Renewable Subscription",
	}, over)
}

func asRen(over map[string]any) map[string]any {
	return asPayload(map[string]any{"originalTransactionId": asOrig, "autoRenewStatus": 1, "autoRenewProductId": "pro.monthly", "environment": "Sandbox"}, over)
}

func asConfig(t *testing.T, env string) json.RawMessage {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := json.Marshal(map[string]any{
		"environment": env, "bundle_id": asBundle, "app_apple_id": asApple, "issuer_id": "issuer", "key_id": "KEY",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"products":    `{"pro.monthly":{"interval":"month","interval_count":1}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newASWorld(t *testing.T, db *store.DB) *asWorld {
	t.Helper()
	seed := newEnv(t, db, asNow) // the org, app_1 and its tax entity
	w := &asWorld{t: t, db: db, chain: appstoretest.NewChain(t), status: 1}
	w.api = httptest.NewServer(http.HandlerFunc(w.serveAPI))
	t.Cleanup(w.api.Close)
	t.Cleanup(appstore.UseTestEnvironment(w.chain.Roots(), w.api.URL))

	box, err := secrets.NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return asNow }
	w.q = jobs.New(db, jobs.Options{Clock: clock, Logger: slog.New(slog.DiscardHandler)})
	w.conns = connectors.New(connectors.Options{DB: db, Box: box, BaseURL: mustURL("https://pay.example.com"), Now: clock, Logger: slog.New(slog.DiscardHandler)})
	emitter := events.EmitterFunc(func(_ context.Context, _ store.Tx, ev events.Event) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.events = append(w.events, ev.Type)
		return nil
	})
	svc := core.NewService(core.Options{DB: db, Settings: seed.set, Jobs: w.q, Emitter: emitter, Now: clock})
	subs := subscriptions.New(subscriptions.Options{DB: db, Core: svc, Settings: seed.set, Jobs: w.q, Emitter: emitter, BaseURL: "https://pay.example.com",
		Now: clock, Logger: slog.New(slog.DiscardHandler), CSRFKey: []byte("0123456789abcdef0123456789abcdef"),
		Connectors: subscriptions.ConnectorsFunc(func(ctx context.Context, id string) (connector.Connector, error) {
			live, err := w.conns.Get(ctx, id)
			return live.Connector, err
		})})
	w.subs = subs
	subs.RegisterJobs(w.q)
	flow := checkout.New(checkout.Options{DB: db, Core: svc, Conns: w.conns, Subs: subs, Now: clock, Logger: slog.New(slog.DiscardHandler)})
	if err := flow.Register(w.q); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /hooks/{provider_account_id}", inbound.New(inbound.Options{DB: db, Queue: w.q, Verifiers: w.conns.Verifiers(), Now: clock,
		Logger: slog.New(slog.DiscardHandler)}))
	w.h = mux

	if err := db.Write(ctx, func(tx store.Tx) error { // the test-mode twin of app_1
		if err := store.InsertApp(ctx, tx, store.App{ID: asApp, OrgID: store.DefaultOrgID, Name: "Voicestudio test", Slug: "vs-test", Mode: "test", CreatedAt: asNow}); err != nil {
			return err
		}
		return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: asApp, TaxEntityID: "te_1", IssueInvoices: true,
			SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true}, asNow)
	}); err != nil {
		t.Fatal(err)
	}
	pa, err := w.conns.CreateAccount(ctx, audit.System, core.OrgScope{OrgID: store.DefaultOrgID}, connectors.CreateAccountInput{
		Connector: "appstore", Name: "ios", Mode: "test", Config: asConfig(t, "Sandbox"), Purposes: []string{"subscription"}, AppID: asApp})
	if err != nil {
		t.Fatal(err)
	}
	w.pa = pa.ID
	return w
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

// serveAPI is Apple's server: the status of the subscription and one transaction.
func (w *asWorld) serveAPI(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	status, txo, reno, fail := w.status, w.tx, w.ren, w.fail
	w.mu.Unlock()
	if fail != 0 && strings.HasPrefix(r.URL.Path, "/inApps/v1/subscriptions/") {
		http.Error(rw, `{"errorCode":4030000,"errorMessage":"nope"}`, fail)
		return
	}
	switch r.URL.Path {
	case "/inApps/v1/subscriptions/" + asOrig:
		_ = json.NewEncoder(rw).Encode(map[string]any{"environment": "Sandbox", "bundleId": asBundle, "appAppleId": asApple,
			"data": []any{map[string]any{"subscriptionGroupIdentifier": "g1", "lastTransactions": []any{map[string]any{
				"status": status, "originalTransactionId": asOrig,
				"signedTransactionInfo": w.chain.Sign(w.t, asTx(txo)), "signedRenewalInfo": w.chain.Sign(w.t, asRen(reno))}}}}})
	default:
		// Any transaction id is answered with the current truth under that id.
		if id, ok := strings.CutPrefix(r.URL.Path, "/inApps/v1/transactions/"); ok && id != "" {
			_ = json.NewEncoder(rw).Encode(map[string]string{"signedTransactionInfo": w.chain.Sign(w.t, asTx(asPayload(txo, map[string]any{"transactionId": id})))})
			return
		}
		http.NotFound(rw, r)
	}
}

// truth sets what Apple's API answers from now on.
func (w *asWorld) truth(status int, tx, ren map[string]any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status, w.tx, w.ren = status, tx, ren
}

type asNote struct {
	typ, sub, uuid, env string
	tx, ren             map[string]any
}

// post sends a notification the way Apple does, signed by the test chain, and
// runs the jobs it caused.
func (w *asWorld) post(account string, n asNote) int {
	w.t.Helper()
	if n.uuid == "" {
		n.uuid = "uuid-1"
	}
	if n.env == "" {
		n.env = "Sandbox"
	}
	data := map[string]any{"environment": n.env, "bundleId": asBundle, "appAppleId": asApple,
		"signedTransactionInfo": w.chain.Sign(w.t, asTx(n.tx)), "signedRenewalInfo": w.chain.Sign(w.t, asRen(n.ren))}
	p := map[string]any{"notificationType": n.typ, "notificationUUID": n.uuid, "version": "2.0", "signedDate": asNow.UnixMilli(), "data": data}
	if n.sub != "" {
		p["subtype"] = n.sub
	}
	body, err := json.Marshal(map[string]string{"signedPayload": w.chain.Sign(w.t, p)})
	if err != nil {
		w.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/hooks/"+account, bytes.NewReader(body))
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	w.runJobs()
	return rec.Code
}

func (w *asWorld) runJobs() {
	w.t.Helper()
	for i := 0; i < 60; i++ {
		n, err := w.q.RunOnce(ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	w.t.Fatal("jobs keep coming")
}

func (w *asWorld) count(query string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.db.Read(ctx, func(q store.Querier) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *asWorld) eventCount(typ string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, e := range w.events {
		if e == typ {
			n++
		}
	}
	return n
}

// imported inserts an active App Store subscription the way the import (a later
// task) will, with the first period ending a month after asNow minus a month.
func (w *asWorld) imported() store.Subscription {
	w.t.Helper()
	cus := store.Customer{ID: ids.New("cus"), OrgID: store.DefaultOrgID, AppID: asApp, Mode: "test", ExternalRef: "u1", Name: "Asha", Email: "asha@example.com"}
	sub := store.Subscription{ID: ids.New("sub"), OrgID: store.DefaultOrgID, Mode: "test", AppID: asApp, Status: "active", BillingMode: "provider_managed",
		ProviderAccountID: w.pa, ProviderSubscriptionID: asOrig, Amount: 999, Currency: "USD", Interval: "month", IntervalCount: 1,
		AnchorAt: asNow.AddDate(0, -1, 0), CurrentPeriodStart: asNow.AddDate(0, -1, 0), CurrentPeriodEnd: asNow, RenewalsDone: 1,
		ProviderInfo: map[string]string{"original_transaction_id": asOrig, "product_id": "pro.monthly", "environment": "Sandbox", "auto_renew": "true"},
		Description:  "Pro", Version: 1, CreatedAt: asNow, UpdatedAt: asNow, ExpiresAt: asNow.AddDate(1, 0, 0)}
	err := w.db.Write(ctx, func(tx store.Tx) error {
		id, err := store.UpsertCustomer(ctx, tx, cus, asNow)
		if err != nil {
			return err
		}
		sub.CustomerID = id
		return store.InsertSubscription(ctx, tx, sub)
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return sub
}

func (w *asWorld) sub(id string) store.Subscription {
	w.t.Helper()
	var s store.Subscription
	if err := w.db.Read(ctx, func(q store.Querier) (err error) { s, err = store.GetSubscription(ctx, q, id); return }); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *asWorld) payments(subID string) []store.Payment {
	w.t.Helper()
	var out []store.Payment
	err := w.db.Read(ctx, func(q store.Querier) error {
		rows, err := q.QueryContext(ctx, "SELECT id FROM payments WHERE subscription_id = ? ORDER BY created_at, id", subID)
		if err != nil {
			return err
		}
		var pids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			pids = append(pids, id)
		}
		rows.Close()
		for _, id := range pids {
			p, err := store.GetPayment(ctx, q, id)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func TestAppStoreRenewalFlow(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		// App prices that exclude tax: an App Store sale must still not have GST added.
		if err := db.Write(ctx, func(tx store.Tx) error {
			return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: asApp, TaxEntityID: "te_1", IssueInvoices: true,
				SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: false}, asNow)
		}); err != nil {
			t.Fatal(err)
		}
		sub := w.imported()
		newEnd := asNow.AddDate(0, 1, 0)
		w.truth(1, nil, nil)
		if code := w.post(w.pa, asNote{typ: "DID_RENEW"}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if got.Status != "active" || !got.CurrentPeriodEnd.Equal(newEnd) {
			t.Fatalf("subscription %s, period end %v, want active until %v", got.Status, got.CurrentPeriodEnd, newEnd)
		}
		pays := w.payments(sub.ID)
		if len(pays) != 1 || pays[0].Kind != "renewal" || pays[0].Status != "succeeded" || pays[0].Amount != 999 || pays[0].AmountReceived != 999 {
			t.Fatalf("payments %+v", pays)
		}
		var attempts []store.Attempt
		if err := db.Read(ctx, func(q store.Querier) (err error) { attempts, err = store.ListAttempts(ctx, q, pays[0].ID); return }); err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].ProviderPaymentID != asTxn || attempts[0].ProviderAccountID != w.pa {
			t.Fatalf("attempts %+v", attempts)
		}
		if n := w.eventCount("subscription.updated"); n != 0 {
			t.Fatalf("%d subscription.updated events for a renewal: %v", n, w.events)
		}
		if got.RenewalsDone != 2 || w.eventCount("subscription.renewed") != 1 {
			t.Fatalf("renewals %d, events %v", got.RenewalsDone, w.events)
		}

		// The same notification delivered again.
		if code := w.post(w.pa, asNote{typ: "DID_RENEW"}); code != 200 {
			t.Fatalf("redelivery code %d", code)
		}
		if n := w.count("SELECT COUNT(*) FROM provider_events WHERE provider_account_id = ?", w.pa); n != 1 {
			t.Errorf("%d provider events", n)
		}
		if n := len(w.payments(sub.ID)); n != 1 {
			t.Errorf("%d payments", n)
		}
		if w.eventCount("subscription.renewed") != 1 {
			t.Errorf("events %v", w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestAppStoreExpiryAndAutoRenewOff(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		off := map[string]any{"autoRenewStatus": 0}
		w.truth(1, nil, off)
		if code := w.post(w.pa, asNote{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_DISABLED", ren: off}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if got.Status != "active" || !got.CancelAtPeriodEnd || got.ProviderInfo["auto_renew"] != "false" || w.eventCount("subscription.updated") != 1 {
			t.Fatalf("after auto-renew off: %+v events %v", got, w.events)
		}

		expired := map[string]any{"autoRenewStatus": 0, "expirationIntent": 1}
		w.truth(2, nil, expired)
		if code := w.post(w.pa, asNote{typ: "EXPIRED", sub: "VOLUNTARY", uuid: "uuid-2", ren: expired}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got = w.sub(sub.ID)
		if got.Status != "ended" || got.ProviderInfo["end_reason"] != "voluntary" || w.eventCount("subscription.ended") != 1 {
			t.Fatalf("after expiry: %+v events %v", got, w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestAppStoreGrace(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		grace := asNow.AddDate(0, 0, 16).UnixMilli()
		ren := map[string]any{"gracePeriodExpiresDate": grace, "isInBillingRetryPeriod": true}
		w.truth(4, nil, ren)
		if code := w.post(w.pa, asNote{typ: "DID_FAIL_TO_RENEW", sub: "GRACE_PERIOD", ren: ren}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if got.Status != "past_due" || got.ProviderInfo["grace_until"] != strconv.FormatInt(grace, 10) || w.eventCount("subscription.past_due") != 1 {
			t.Fatalf("subscription %+v events %v", got, w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

func TestAppStoreNotificationBeforeImport(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db) // no subscription imported
		w.truth(1, nil, nil)
		if code := w.post(w.pa, asNote{typ: "DID_RENEW"}); code != 200 {
			t.Fatalf("code %d", code)
		}
		var objs []store.UnknownObject
		if err := db.Read(ctx, func(q store.Querier) (err error) { objs, err = store.ListUnknownObjects(ctx, q, w.pa); return }); err != nil {
			t.Fatal(err)
		}
		if len(objs) != 1 || objs[0].Kind != "subscription" || objs[0].ProviderID != asOrig {
			t.Fatalf("unknown objects %+v", objs)
		}
		if n := w.count("SELECT COUNT(*) FROM provider_events WHERE provider_account_id = ? AND processed_at IS NOT NULL AND (error IS NULL OR error = '')", w.pa); n != 1 {
			t.Errorf("event not processed cleanly (%d)", n)
		}
		if n := w.count("SELECT COUNT(*) FROM payments"); n != 0 {
			t.Errorf("%d payments", n)
		}
	})
}

func TestAppStoreSandboxPayloadToLiveAccount(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		live, err := w.conns.CreateAccount(ctx, audit.System, core.OrgScope{OrgID: store.DefaultOrgID}, connectors.CreateAccountInput{
			Connector: "appstore", Name: "ios live", Mode: "live", Config: asConfig(t, "Production"), Purposes: []string{"subscription"}, AppID: "app_1"})
		if err != nil {
			t.Fatal(err)
		}
		// Control: a Production payload is not rejected for its environment, so the
		// 401 below is the environment check and nothing else.
		prod := map[string]any{"environment": "Production"}
		if code := w.post(live.ID, asNote{typ: "DID_RENEW", tx: prod, ren: prod, env: "Production", uuid: "uuid-prod"}); code != 200 {
			t.Fatalf("a Production payload to the live account: code %d", code)
		}
		if n := w.count("SELECT COUNT(*) FROM provider_events WHERE provider_account_id = ? AND verified = 1", live.ID); n != 1 {
			t.Fatalf("%d verified events for the Production payload", n)
		}
		if code := w.post(live.ID, asNote{typ: "DID_RENEW"}); code != 401 {
			t.Fatalf("code %d, want 401", code)
		}
		if n := w.count("SELECT COUNT(*) FROM provider_events WHERE provider_account_id = ? AND verified = 1", live.ID); n != 1 {
			t.Errorf("%d verified events, want only the control's", n)
		}
		if n := w.count("SELECT COUNT(*) FROM provider_events WHERE verified = 0"); n != 1 {
			t.Errorf("%d unverified events", n)
		}
	})
}

// refundWorld imports a purchase (and its payment) and makes Apple answer that
// the transaction was revoked.
func (w *asWorld) refundWorld(refund bool) store.Subscription {
	w.t.Helper()
	w.truth(1, purchase(nil), nil)
	sub, _, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
	if err != nil {
		w.t.Fatal(err)
	}
	revoked := purchase(map[string]any{"revocationDate": asNow.UnixMilli()})
	if refund {
		revoked["revocationReason"] = 0
	}
	w.truth(5, revoked, map[string]any{"autoRenewStatus": 0})
	return sub
}

func (w *asWorld) refundsOf(paymentID string) []store.Refund {
	w.t.Helper()
	var out []store.Refund
	if err := w.db.Read(ctx, func(q store.Querier) (err error) { out, err = store.ListRefunds(ctx, q, paymentID); return }); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func TestAppStoreRefundEndsAndBooksRefund(t *testing.T) {
	for _, tc := range []struct{ typ, reason string }{
		{"REFUND", "refunded"},
		{"REVOKE", "revoked"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
				w := newASWorld(t, db)
				sub := w.refundWorld(tc.typ == "REFUND")
				pay := w.payments(sub.ID)[0]
				note := purchase(map[string]any{"revocationDate": asNow.UnixMilli()})
				if tc.typ == "REFUND" {
					note["revocationReason"] = 0
				}
				if code := w.post(w.pa, asNote{typ: tc.typ, tx: note, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
					t.Fatalf("code %d", code)
				}
				got := w.sub(sub.ID)
				if got.Status != "ended" || got.ProviderInfo["end_reason"] != tc.reason {
					t.Fatalf("subscription %s end_reason %q, want ended/%s", got.Status, got.ProviderInfo["end_reason"], tc.reason)
				}
				refs := w.refundsOf(pay.ID)
				if len(refs) != 1 || refs[0].InitiatedBy != "provider" || refs[0].Status != "succeeded" || refs[0].Amount != 999 ||
					refs[0].Currency != "USD" || refs[0].ProviderRefundID != "refund:"+asTxn {
					t.Fatalf("refunds %+v", refs)
				}
				if w.eventCount("subscription.ended") != 1 || w.eventCount("refund.succeeded") != 1 {
					t.Fatalf("events %v", w.events)
				}
				if n := w.count("SELECT COUNT(*) FROM credit_notes"); n != 0 {
					t.Errorf("%d credit notes for an App Store refund", n)
				}
				if n := w.count("SELECT COUNT(*) FROM invoices"); n != 0 {
					t.Errorf("%d invoices", n)
				}

				// Delivered again (a new notification uuid): nothing more is booked.
				if code := w.post(w.pa, asNote{typ: tc.typ, uuid: "uuid-2", tx: note, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
					t.Fatalf("redelivery code %d", code)
				}
				if n := len(w.refundsOf(pay.ID)); n != 1 {
					t.Errorf("%d refunds after redelivery", n)
				}
				if w.eventCount("subscription.ended") != 1 || w.eventCount("refund.succeeded") != 1 {
					t.Errorf("events after redelivery %v", w.events)
				}
				if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
					t.Errorf("%d dead jobs", n)
				}
			})
		})
	}
}

func TestAppStoreRefundDoesNotAdvertiseRefund(t *testing.T) {
	_, info, ok := connector.Lookup("appstore")
	if !ok {
		t.Fatal("appstore is not registered")
	}
	for _, c := range info.Capabilities {
		if c == connector.CapRefund {
			t.Fatal("appstore advertises CapRefund")
		}
	}
}

func TestAppStoreRefundBeforeImportIsBookedByImport(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		revoked := purchase(map[string]any{"revocationDate": asNow.UnixMilli(), "revocationReason": 0})
		w.truth(5, revoked, map[string]any{"autoRenewStatus": 0})
		// Apple's REFUND arrives first: nothing of ours exists yet.
		if code := w.post(w.pa, asNote{typ: "REFUND", tx: revoked, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
			t.Fatalf("code %d", code)
		}
		if n := w.count("SELECT COUNT(*) FROM refunds"); n != 0 {
			t.Fatalf("%d refunds before the import", n)
		}
		sub, created, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1"))
		if err != nil || !created {
			t.Fatalf("import: created=%v err=%v", created, err)
		}
		pays := w.payments(sub.ID)
		if len(pays) != 1 {
			t.Fatalf("payments %+v", pays)
		}
		refs := w.refundsOf(pays[0].ID)
		if len(refs) != 1 || refs[0].InitiatedBy != "provider" || refs[0].Status != "succeeded" || refs[0].Amount != 999 || refs[0].ProviderRefundID != "refund:"+asTxn {
			t.Fatalf("refunds %+v", refs)
		}
		got := w.sub(sub.ID)
		if got.Status != "ended" || got.ProviderInfo["end_reason"] != "refunded" {
			t.Fatalf("subscription %s end_reason %q", got.Status, got.ProviderInfo["end_reason"])
		}
		if w.eventCount("refund.succeeded") != 1 || w.eventCount("subscription.ended") != 1 {
			t.Fatalf("events %v", w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM credit_notes") + w.count("SELECT COUNT(*) FROM invoices"); n != 0 {
			t.Errorf("%d invoice documents", n)
		}

		// Importing again, and the REFUND delivered late, add nothing.
		if _, created, err := w.subs.Import(ctx, w.importIn(purchase(nil), asToken, "u1")); err != nil || created {
			t.Fatalf("second import: created=%v err=%v", created, err)
		}
		if code := w.post(w.pa, asNote{typ: "REFUND", uuid: "uuid-2", tx: revoked, ren: map[string]any{"autoRenewStatus": 0}}); code != 200 {
			t.Fatalf("code %d", code)
		}
		if n := len(w.refundsOf(pays[0].ID)); n != 1 || w.eventCount("refund.succeeded") != 1 {
			t.Errorf("%d refunds, events %v", n, w.events)
		}
		if n := w.count("SELECT COUNT(*) FROM jobs WHERE state = 'dead'"); n != 0 {
			t.Errorf("%d dead jobs", n)
		}
	})
}

// A snapshot that flips cancel_at_period_end and moves only transaction_id in
// provider_info still announces the flip: the quiet transaction_id rule must
// not swallow another change.
func TestAppStoreTransactionIDMoveDoesNotSwallowCancelFlip(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		w := newASWorld(t, db)
		sub := w.imported()
		// The stored details already say auto-renew is off, so the snapshot's
		// details differ from them in transaction_id alone.
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE subscriptions SET provider_info = ? WHERE id = ?`,
				`{"original_transaction_id":"`+asOrig+`","product_id":"pro.monthly","environment":"Sandbox","auto_renew":"false"}`, sub.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		off := map[string]any{"autoRenewStatus": 0}
		w.truth(1, nil, off)
		if code := w.post(w.pa, asNote{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_DISABLED", ren: off}); code != 200 {
			t.Fatalf("code %d", code)
		}
		got := w.sub(sub.ID)
		if !got.CancelAtPeriodEnd || got.ProviderInfo["transaction_id"] == "" || w.eventCount("subscription.updated") != 1 {
			t.Fatalf("subscription %+v events %v", got, w.events)
		}
	})
}
