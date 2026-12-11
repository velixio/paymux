package appstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/connectors/appstore/appstoretest"
	"github.com/velixio/paymux/pkg/connector"
)

const (
	testBundle = "com.example.app"
	testApple  = int64(1234567890)
	origTxn    = "1000000000001"
	txnID      = "2000000000001"
)

var testNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

type fixture struct {
	t     *testing.T
	chain *appstoretest.Chain
	key   *ecdsa.PrivateKey
	srv   *httptest.Server
	conn  *Connector
	mu    sync.Mutex
	auths []string
	// handler answers API calls other than the auth recording.
	handler http.HandlerFunc
}

func pkcs8PEM(t *testing.T, k *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func configJSON(t *testing.T, key *ecdsa.PrivateKey, env string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"environment": env, "bundle_id": testBundle, "app_apple_id": testApple,
		"issuer_id": "issuer-1", "key_id": "KEY123", "private_key": pkcs8PEM(t, key),
		"products": `{"pro.monthly":{"interval":"month","interval_count":1}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newFixture(t *testing.T, env string) *fixture {
	t.Helper()
	f := &fixture{t: t, chain: appstoretest.NewChain(t)}
	var err error
	if f.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if f.handler == nil {
			http.NotFound(w, r)
			return
		}
		f.handler(w, r)
	}))
	t.Cleanup(f.srv.Close)
	restore := UseTestEnvironment(f.chain.Roots(), f.srv.URL)
	t.Cleanup(restore)
	deps := connector.Deps{HTTP: f.srv.Client(), Clock: func() time.Time { return testNow }}
	c, err := New(configJSON(t, f.key, env), deps)
	if err != nil {
		t.Fatal(err)
	}
	f.conn = c.(*Connector)
	return f
}

func ms(t time.Time) int64 { return t.UnixMilli() }

// txPayload is a signedTransactionInfo payload.
func txPayload(over map[string]any) map[string]any {
	m := map[string]any{
		"transactionId": txnID, "originalTransactionId": origTxn, "bundleId": testBundle,
		"productId": "pro.monthly", "purchaseDate": ms(testNow), "expiresDate": ms(testNow.AddDate(0, 1, 0)),
		"price": 9990, "currency": "USD", "environment": "Sandbox", "type": "Auto-Renewable Subscription",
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

func renewalPayload(over map[string]any) map[string]any {
	m := map[string]any{"originalTransactionId": origTxn, "autoRenewStatus": 1, "autoRenewProductId": "pro.monthly", "environment": "Sandbox"}
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

type notif struct {
	typ, sub    string
	uuid        string
	dataStatus  int
	tx, renewal map[string]any
	data        map[string]any // overrides for the data object
	noTx        bool
}

// signed returns the webhook request carrying n.
func (f *fixture) signed(n notif) connector.WebhookRequest {
	f.t.Helper()
	if n.uuid == "" {
		n.uuid = "uuid-1"
	}
	data := map[string]any{"environment": "Sandbox", "bundleId": testBundle, "appAppleId": testApple}
	if n.dataStatus != 0 {
		data["status"] = n.dataStatus
	}
	if !n.noTx {
		data["signedTransactionInfo"] = f.chain.Sign(f.t, txPayload(n.tx))
		data["signedRenewalInfo"] = f.chain.Sign(f.t, renewalPayload(n.renewal))
	}
	for k, v := range n.data {
		if v == nil {
			delete(data, k)
		} else {
			data[k] = v
		}
	}
	p := map[string]any{"notificationType": n.typ, "notificationUUID": n.uuid, "version": "2.0", "signedDate": ms(testNow), "data": data}
	if n.sub != "" {
		p["subtype"] = n.sub
	}
	body, err := json.Marshal(map[string]string{"signedPayload": f.chain.Sign(f.t, p)})
	if err != nil {
		f.t.Fatal(err)
	}
	return connector.WebhookRequest{Method: "POST", Body: body}
}

func TestConfigSchemaAndInfo(t *testing.T) {
	_, got, ok := connector.Lookup("appstore")
	if !ok {
		t.Fatal("appstore is not registered")
	}
	if got.DisplayName != "App Store" || len(got.SubscriptionModes) != 1 || got.SubscriptionModes[0] != connector.ProviderManaged {
		t.Errorf("DisplayName=%q SubscriptionModes=%v", got.DisplayName, got.SubscriptionModes)
	}
	if !got.StoreBilled || !got.MerchantOfRecord {
		t.Errorf("StoreBilled=%v MerchantOfRecord=%v, want both true", got.StoreBilled, got.MerchantOfRecord)
	}
	var sch struct {
		Properties map[string]struct {
			Type    string   `json:"type"`
			Enum    []string `json:"enum"`
			XSecret bool     `json:"x-secret"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(got.ConfigSchema, &sch); err != nil {
		t.Fatal(err)
	}
	want := []string{"environment", "bundle_id", "app_apple_id", "issuer_id", "key_id", "private_key", "products"}
	if len(sch.Properties) != len(want) {
		t.Fatalf("schema has %d properties, want %d", len(sch.Properties), len(want))
	}
	for _, k := range want {
		p, ok := sch.Properties[k]
		if !ok {
			t.Fatalf("schema lacks %q", k)
		}
		if p.XSecret != (k == "private_key") {
			t.Errorf("%s x-secret = %v", k, p.XSecret)
		}
	}
	if e := sch.Properties["environment"].Enum; len(e) != 2 || e[0] != "Production" || e[1] != "Sandbox" {
		t.Errorf("environment enum = %v", e)
	}
	// The order of the properties in the schema text is the form's order.
	last := -1
	for _, k := range want {
		i := strings.Index(string(got.ConfigSchema), `"`+k+`":`)
		if i <= last {
			t.Errorf("property %s is out of order", k)
		}
		last = i
	}
}

func TestModeMustMatchEnvironment(t *testing.T) {
	cases := []struct {
		env, mode string
		bad       bool
	}{{"Production", "test", true}, {"Sandbox", "live", true}, {"Sandbox", "test", false}, {"Production", "live", false}}
	for _, tc := range cases {
		f := newFixture(t, tc.env)
		err := f.conn.CheckMode(tc.mode)
		if (err != nil) != tc.bad {
			t.Errorf("%s account in %s mode: err = %v, want error = %v", tc.env, tc.mode, err, tc.bad)
		}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	good := configJSON(t, key, "Sandbox")
	var m map[string]any
	_ = json.Unmarshal(good, &m)
	for name, mut := range map[string]func(){
		"environment": func() { m["environment"] = "Staging" },
		"pem":         func() { m["private_key"] = "not a key SECRETVALUE" },
		"products":    func() { m["products"] = `{"x":{"interval":"fortnight","interval_count":1}}` },
	} {
		mm := map[string]any{}
		for k, v := range m {
			mm[k] = v
		}
		old := m
		m = mm
		mut()
		raw, _ := json.Marshal(m)
		m = old
		_, err := New(raw, connector.Deps{})
		if err == nil {
			t.Errorf("%s: want an error", name)
		} else if strings.Contains(err.Error(), "SECRETVALUE") {
			t.Errorf("%s: error quotes the key: %v", name, err)
		}
	}
}

func b64(s string) []byte {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestAPIJWT(t *testing.T) {
	f := newFixture(t, "Sandbox")
	f.handler = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }
	ctx := context.Background()
	for range 2 {
		if err := f.conn.apiGet(ctx, "/inApps/v1/anything", nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.auths) != 2 || f.auths[0] != f.auths[1] {
		t.Fatalf("want two calls with one token, got %v", f.auths)
	}
	tok, ok := strings.CutPrefix(f.auths[0], "Bearer ")
	if !ok {
		t.Fatalf("Authorization = %q", f.auths[0])
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	var hdr struct{ Alg, Kid, Typ string }
	var cl struct {
		Iss, Aud, Bid string
		Iat, Exp      int64
	}
	if err := json.Unmarshal(b64(parts[0]), &hdr); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b64(parts[1]), &cl); err != nil {
		t.Fatal(err)
	}
	if hdr.Alg != "ES256" || hdr.Kid != "KEY123" || hdr.Typ != "JWT" {
		t.Errorf("header %+v", hdr)
	}
	if cl.Iss != "issuer-1" || cl.Aud != "appstoreconnect-v1" || cl.Bid != testBundle || cl.Exp-cl.Iat != 1200 || cl.Iat != testNow.Unix() {
		t.Errorf("claims %+v", cl)
	}
	sig := b64(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&f.key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("token signature does not verify with the key's public half")
	}
}

func TestAPIErrorsAreTyped(t *testing.T) {
	f := newFixture(t, "Sandbox")
	var status int
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errorCode":4040010,"errorMessage":"nope"}`))
	}
	for st, want := range map[int]error{401: connector.ErrInvalidCredentials, 404: connector.ErrNotFound, 400: connector.ErrRejected, 503: connector.ErrTemporary} {
		status = st
		if err := f.conn.apiGet(context.Background(), "/x", nil); !errors.Is(err, want) {
			t.Errorf("status %d: %v, want %v", st, err, want)
		}
	}
	status = 429
	var rl connector.ErrRateLimited
	if err := f.conn.apiGet(context.Background(), "/x", nil); !errors.As(err, &rl) {
		t.Errorf("429: %v", err)
	}
}

func TestTestConnection(t *testing.T) {
	f := newFixture(t, "Sandbox")
	var method, path string
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"testNotificationToken":"tok"}`))
	}
	if err := f.conn.TestConnection(context.Background()); err != nil {
		t.Fatal(err)
	}
	if method != "POST" || path != "/inApps/v1/notifications/test" {
		t.Errorf("%s %s", method, path)
	}
	f.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }
	if err := f.conn.TestConnection(context.Background()); !errors.Is(err, connector.ErrInvalidCredentials) {
		t.Errorf("401: %v", err)
	}
}

func TestVerifyWebhookAcceptsAGenuineNotification(t *testing.T) {
	f := newFixture(t, "Sandbox")
	if err := f.conn.VerifyWebhook(context.Background(), f.signed(notif{typ: "DID_RENEW"})); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyWebhookRejectsOtherBundleAndEnvironment(t *testing.T) {
	f := newFixture(t, "Sandbox")
	other := appstoretest.NewChain(t)
	forged := &fixture{t: t, chain: other}
	cases := map[string]connector.WebhookRequest{
		"other bundle":      f.signed(notif{typ: "DID_RENEW", data: map[string]any{"bundleId": "com.other.app"}}),
		"other environment": f.signed(notif{typ: "DID_RENEW", data: map[string]any{"environment": "Production"}}),
		"unknown root":      forged.signed(notif{typ: "DID_RENEW"}),
		"not json":          {Body: []byte("nope")},
		"no signed payload": {Body: []byte(`{}`)},
		"garbage payload":   {Body: []byte(`{"signedPayload":"a.b.c"}`)},
	}
	for name, req := range cases {
		if err := f.conn.VerifyWebhook(context.Background(), req); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: err = %v, want ErrInvalidSignature", name, err)
		}
	}
	// A bad nested transaction is a bad signature too.
	req := f.signed(notif{typ: "DID_RENEW", data: map[string]any{"signedTransactionInfo": "x.y.z"}})
	if err := f.conn.VerifyWebhook(context.Background(), req); !errors.Is(err, connector.ErrInvalidSignature) {
		t.Errorf("bad nested JWS: %v", err)
	}
	// appAppleId in the notification is fine when the config says nothing about it.
	f.conn.cfg.AppAppleID = 0
	if err := f.conn.VerifyWebhook(context.Background(), f.signed(notif{typ: "DID_RENEW", data: map[string]any{"appAppleId": 42}})); err != nil {
		t.Errorf("app id unset in config: %v", err)
	}
}

// Apple leaves appAppleId out of Sandbox notifications, so the check applies to
// Production only.
func TestAppAppleIDIsCheckedInProductionOnly(t *testing.T) {
	ctx := context.Background()
	sb := newFixture(t, "Sandbox") // the config carries app_apple_id
	for name, over := range map[string]map[string]any{"absent": {"appAppleId": nil}, "other": {"appAppleId": 42}} {
		if err := sb.conn.VerifyWebhook(ctx, sb.signed(notif{typ: "DID_RENEW", data: over})); err != nil {
			t.Errorf("sandbox, appAppleId %s: %v", name, err)
		}
	}
	prod := newFixture(t, "Production")
	prodData := func(over map[string]any) map[string]any {
		return asMap(map[string]any{"environment": "Production"}, over)
	}
	if err := prod.conn.VerifyWebhook(ctx, prod.signed(notif{typ: "DID_RENEW", data: prodData(nil)})); err != nil {
		t.Errorf("production, matching id: %v", err)
	}
	for name, over := range map[string]map[string]any{"absent": {"appAppleId": nil}, "other": {"appAppleId": 42}} {
		if err := prod.conn.VerifyWebhook(ctx, prod.signed(notif{typ: "DID_RENEW", data: prodData(over)})); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("production, appAppleId %s: err = %v, want ErrInvalidSignature", name, err)
		}
	}
}

func asMap(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for _, m := range []map[string]any{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func TestWebhookEventIDIsNotificationUUID(t *testing.T) {
	f := newFixture(t, "Sandbox")
	id, ok := f.conn.WebhookEventID(f.signed(notif{typ: "DID_RENEW", uuid: "9f0e-uuid"}))
	if !ok || id != "9f0e-uuid" {
		t.Errorf("id = %q ok = %v", id, ok)
	}
	if _, ok := f.conn.WebhookEventID(connector.WebhookRequest{Body: []byte("nope")}); ok {
		t.Error("a body without a payload must not name an event")
	}
	notes, err := f.conn.ParseWebhook(context.Background(), f.signed(notif{typ: "DID_RENEW", uuid: "9f0e-uuid"}))
	if err != nil || len(notes) != 1 || notes[0].EventID != "9f0e-uuid" {
		t.Errorf("ParseWebhook: %+v %v", notes, err)
	}
}

func TestParseMapsEveryNotificationType(t *testing.T) {
	f := newFixture(t, "Sandbox")
	grace := ms(testNow.AddDate(0, 0, 16))
	tr, fa := true, false
	cases := []struct {
		name    string
		n       notif
		status  string
		cancel  *bool
		payment bool
		details map[string]string // keys that must be present with these values
		absent  []string
	}{
		{"SUBSCRIBED/INITIAL_BUY", notif{typ: "SUBSCRIBED", sub: "INITIAL_BUY"}, "active", &fa, true, map[string]string{"auto_renew": "true"}, []string{"grace_until", "end_reason", "offer"}},
		{"SUBSCRIBED/RESUBSCRIBE", notif{typ: "SUBSCRIBED", sub: "RESUBSCRIBE"}, "active", &fa, true, nil, nil},
		{"SUBSCRIBED free trial", notif{typ: "SUBSCRIBED", sub: "INITIAL_BUY", tx: map[string]any{"offerType": 1, "offerDiscountType": "FREE_TRIAL", "price": nil}}, "active", &fa, false, map[string]string{"offer": "free_trial"}, nil},
		{"DID_RENEW", notif{typ: "DID_RENEW"}, "active", &fa, true, nil, nil},
		{"DID_RENEW/BILLING_RECOVERY", notif{typ: "DID_RENEW", sub: "BILLING_RECOVERY"}, "active", &fa, true, nil, nil},
		{"DID_FAIL_TO_RENEW/GRACE_PERIOD", notif{typ: "DID_FAIL_TO_RENEW", sub: "GRACE_PERIOD", renewal: map[string]any{"gracePeriodExpiresDate": grace, "isInBillingRetryPeriod": true}}, "past_due", &fa, false, map[string]string{"grace_until": itoa(grace)}, nil},
		{"DID_FAIL_TO_RENEW", notif{typ: "DID_FAIL_TO_RENEW", renewal: map[string]any{"isInBillingRetryPeriod": true}}, "past_due", &fa, false, nil, []string{"grace_until"}},
		{"GRACE_PERIOD_EXPIRED", notif{typ: "GRACE_PERIOD_EXPIRED"}, "past_due", &fa, false, nil, []string{"grace_until"}},
		{"EXPIRED/VOLUNTARY", notif{typ: "EXPIRED", sub: "VOLUNTARY", renewal: map[string]any{"autoRenewStatus": 0}}, "ended", &tr, false, map[string]string{"end_reason": "voluntary", "auto_renew": "false"}, nil},
		{"EXPIRED/BILLING_RETRY", notif{typ: "EXPIRED", sub: "BILLING_RETRY"}, "ended", &fa, false, map[string]string{"end_reason": "billing_error"}, nil},
		{"EXPIRED/PRICE_INCREASE", notif{typ: "EXPIRED", sub: "PRICE_INCREASE"}, "ended", &fa, false, map[string]string{"end_reason": "price_increase"}, nil},
		{"EXPIRED/PRODUCT_NOT_FOR_SALE", notif{typ: "EXPIRED", sub: "PRODUCT_NOT_FOR_SALE"}, "ended", &fa, false, map[string]string{"end_reason": "product_unavailable"}, nil},
		{"AUTO_RENEW_DISABLED", notif{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_DISABLED", renewal: map[string]any{"autoRenewStatus": 0}}, "", &tr, false, map[string]string{"auto_renew": "false"}, nil},
		{"AUTO_RENEW_ENABLED", notif{typ: "DID_CHANGE_RENEWAL_STATUS", sub: "AUTO_RENEW_ENABLED"}, "", &fa, false, map[string]string{"auto_renew": "true"}, nil},
		{"REFUND", notif{typ: "REFUND", tx: map[string]any{"revocationDate": ms(testNow), "revocationReason": 0}}, "ended", &fa, false, map[string]string{"end_reason": "refunded"}, nil},
		{"REVOKE", notif{typ: "REVOKE"}, "ended", &fa, false, map[string]string{"end_reason": "revoked"}, nil},
		{"REFUND_REVERSED", notif{typ: "REFUND_REVERSED", dataStatus: 1}, "active", &fa, false, nil, []string{"end_reason"}},
		{"DID_CHANGE_RENEWAL_PREF", notif{typ: "DID_CHANGE_RENEWAL_PREF", sub: "UPGRADE", dataStatus: 1}, "active", &fa, false, nil, nil},
		{"OFFER_REDEEMED", notif{typ: "OFFER_REDEEMED", dataStatus: 1}, "active", &fa, false, nil, nil},
		{"PRICE_INCREASE", notif{typ: "PRICE_INCREASE", dataStatus: 3}, "past_due", &fa, false, nil, nil},
		{"RENEWAL_EXTENDED", notif{typ: "RENEWAL_EXTENDED", dataStatus: 1}, "active", &fa, false, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := f.signed(tc.n)
			if err := f.conn.VerifyWebhook(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			notes, err := f.conn.ParseWebhook(context.Background(), req)
			wantNotes := 1
			if tc.n.typ == "REFUND" || tc.n.typ == "REVOKE" {
				wantNotes = 2
			}
			if err != nil || len(notes) != wantNotes {
				t.Fatalf("notes=%+v err=%v", notes, err)
			}
			if wantNotes == 2 {
				r := notes[1].Refund
				if notes[1].Kind != connector.NotifyRefund || r == nil || r.ProviderRefundID != "refund:"+txnID || r.ProviderPaymentID != txnID ||
					r.Status != connector.RefundSucceeded || r.Amount != 999 || r.Currency != "USD" {
					t.Errorf("refund notification %+v", notes[1])
				}
			}
			n := notes[0]
			wantType := tc.n.typ
			if tc.n.sub != "" {
				wantType += "/" + tc.n.sub
			}
			if n.Kind != connector.NotifySubscription || n.EventType != wantType || n.OccurredAt != ms(testNow) {
				t.Errorf("kind=%s type=%q at=%d", n.Kind, n.EventType, n.OccurredAt)
			}
			s := n.Subscription
			if s == nil {
				t.Fatal("no subscription")
			}
			if s.ProviderSubscriptionID != origTxn || s.Status != tc.status || s.RawStatus != wantType {
				t.Errorf("id=%q status=%q raw=%q", s.ProviderSubscriptionID, s.Status, s.RawStatus)
			}
			if s.CancelAtPeriodEnd == nil || *s.CancelAtPeriodEnd != *tc.cancel {
				t.Errorf("CancelAtPeriodEnd = %v, want %v", s.CancelAtPeriodEnd, *tc.cancel)
			}
			if s.Amount != 999 && tc.n.tx == nil || s.Currency != "USD" && tc.n.tx == nil {
				t.Errorf("amount %d %s", s.Amount, s.Currency)
			}
			if s.CurrentPeriodStart != ms(testNow) || s.CurrentPeriodEnd != ms(testNow.AddDate(0, 1, 0)) {
				t.Errorf("period %d-%d", s.CurrentPeriodStart, s.CurrentPeriodEnd)
			}
			for k, v := range map[string]string{"original_transaction_id": origTxn, "transaction_id": txnID, "product_id": "pro.monthly", "environment": "Sandbox"} {
				if s.Details[k] != v {
					t.Errorf("details[%s] = %q, want %q", k, s.Details[k], v)
				}
			}
			for k, v := range tc.details {
				if s.Details[k] != v {
					t.Errorf("details[%s] = %q, want %q", k, s.Details[k], v)
				}
			}
			for _, k := range tc.absent {
				if _, ok := s.Details[k]; ok {
					t.Errorf("details has %s", k)
				}
			}
			if (n.Payment != nil) != tc.payment {
				t.Fatalf("payment = %+v, want set = %v", n.Payment, tc.payment)
			}
			if p := n.Payment; p != nil {
				if p.ProviderPaymentID != txnID || p.Status != connector.PaymentSucceeded || p.Amount != 999 || p.Currency != "USD" || p.SubscriptionID != origTxn {
					t.Errorf("payment %+v", p)
				}
			}
		})
	}
}

func TestIgnoredNotificationsReturnNothing(t *testing.T) {
	f := newFixture(t, "Sandbox")
	for name, n := range map[string]notif{
		"unknown type":    {typ: "SOMETHING_NEW"},
		"one time charge": {typ: "ONE_TIME_CHARGE"},
		"consumable":      {typ: "DID_RENEW", tx: map[string]any{"type": "Consumable"}},
		"non-consumable":  {typ: "REFUND", tx: map[string]any{"type": "Non-Consumable"}},
		"non-renewing":    {typ: "SUBSCRIBED", tx: map[string]any{"type": "Non-Renewing Subscription"}},
		"unknown, no tx":  {typ: "CONSUMPTION_REQUEST", noTx: true},
	} {
		req := f.signed(n)
		if err := f.conn.VerifyWebhook(context.Background(), req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		notes, err := f.conn.ParseWebhook(context.Background(), req)
		if err != nil || len(notes) != 0 {
			t.Errorf("%s: notes=%+v err=%v", name, notes, err)
		}
	}
}

// otherSigned signs a payload with no data object.
func (f *fixture) otherSigned(p map[string]any) connector.WebhookRequest {
	body, err := json.Marshal(map[string]string{"signedPayload": f.chain.Sign(f.t, p)})
	if err != nil {
		f.t.Fatal(err)
	}
	return connector.WebhookRequest{Body: body}
}

func TestSummaryAndExternalTokenAreVerifiedAndIgnored(t *testing.T) {
	f := newFixture(t, "Sandbox")
	ok := map[string]connector.WebhookRequest{
		"summary": f.otherSigned(map[string]any{"notificationType": "RENEWAL_EXTENSION", "subtype": "SUMMARY", "notificationUUID": "u",
			"summary": map[string]any{"environment": "Sandbox", "bundleId": testBundle, "appAppleId": testApple}}),
		"external token": f.otherSigned(map[string]any{"notificationType": "EXTERNAL_PURCHASE_TOKEN", "notificationUUID": "u",
			"externalPurchaseToken": map[string]any{"bundleId": testBundle, "appAppleId": testApple}}),
	}
	for name, req := range ok {
		if err := f.conn.VerifyWebhook(context.Background(), req); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if notes, err := f.conn.ParseWebhook(context.Background(), req); err != nil || len(notes) != 0 {
			t.Errorf("%s: notes=%+v err=%v", name, notes, err)
		}
	}
	bad := map[string]connector.WebhookRequest{
		"summary other bundle": f.otherSigned(map[string]any{"notificationType": "RENEWAL_EXTENSION", "notificationUUID": "u",
			"summary": map[string]any{"environment": "Sandbox", "bundleId": "com.other"}}),
		"summary other environment": f.otherSigned(map[string]any{"notificationType": "RENEWAL_EXTENSION", "notificationUUID": "u",
			"summary": map[string]any{"environment": "Production", "bundleId": testBundle}}),
		"token other bundle": f.otherSigned(map[string]any{"notificationType": "EXTERNAL_PURCHASE_TOKEN", "notificationUUID": "u",
			"externalPurchaseToken": map[string]any{"bundleId": "com.other"}}),
		"nothing":       f.otherSigned(map[string]any{"notificationType": "RENEWAL_EXTENSION", "notificationUUID": "u"}),
		"TEST, no data": f.otherSigned(map[string]any{"notificationType": "TEST", "notificationUUID": "u"}),
		"TEST, summary": f.otherSigned(map[string]any{"notificationType": "TEST", "notificationUUID": "u", "summary": map[string]any{"bundleId": testBundle}}),
	}
	for name, req := range bad {
		if err := f.conn.VerifyWebhook(context.Background(), req); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTestNotificationChecksBundleAndEnvironment(t *testing.T) {
	f := newFixture(t, "Sandbox")
	for name, d := range map[string]map[string]any{"bundle": {"bundleId": "com.other"}, "environment": {"environment": "Production"}} {
		req := f.signed(notif{typ: "TEST", noTx: true, data: d})
		if err := f.conn.VerifyWebhook(context.Background(), req); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNestedTransactionMustBeForThisApp(t *testing.T) {
	f := newFixture(t, "Sandbox")
	for name, over := range map[string]map[string]any{"other bundle": {"bundleId": "com.other"}, "no bundle": {"bundleId": nil}} {
		req := f.signed(notif{typ: "DID_RENEW", tx: over})
		if err := f.conn.VerifyWebhook(context.Background(), req); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFetchesCheckTheSignedTransaction(t *testing.T) {
	f := newFixture(t, "Sandbox")
	ctx := context.Background()
	sub := func(over map[string]any) error {
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"lastTransactions": []any{
				map[string]any{"status": 1, "originalTransactionId": origTxn, "signedTransactionInfo": f.chain.Sign(t, txPayload(over))}}}}})
		}
		_, err := f.conn.FetchSubscription(ctx, connector.SubscriptionRef{ProviderSubscriptionID: origTxn})
		return err
	}
	pay := func(over map[string]any) error {
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{"signedTransactionInfo": f.chain.Sign(t, txPayload(over))})
		}
		_, err := f.conn.FetchPayment(ctx, connector.PaymentRef{ProviderPaymentID: txnID})
		return err
	}
	if err := sub(nil); err != nil {
		t.Fatal(err)
	}
	if err := pay(nil); err != nil {
		t.Fatal(err)
	}
	for name, over := range map[string]map[string]any{
		"other bundle": {"bundleId": "com.other"}, "other environment": {"environment": "Production"}, "no bundle": {"bundleId": nil},
	} {
		if sub(over) == nil {
			t.Errorf("FetchSubscription accepted %s", name)
		}
		if pay(over) == nil {
			t.Errorf("FetchPayment accepted %s", name)
		}
	}
	// The signed ids decide, not the unsigned ones.
	if err := sub(map[string]any{"originalTransactionId": "9999"}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("signed original id differs: %v", err)
	}
	if err := pay(map[string]any{"transactionId": "9999"}); err == nil {
		t.Error("FetchPayment accepted another transaction")
	}
}

func itoa(n int64) string { return big.NewInt(n).String() }

func TestTestNotificationReturnsNothing(t *testing.T) {
	f := newFixture(t, "Sandbox")
	req := f.signed(notif{typ: "TEST", noTx: true})
	if err := f.conn.VerifyWebhook(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	notes, err := f.conn.ParseWebhook(context.Background(), req)
	if err != nil || len(notes) != 0 {
		t.Errorf("notes=%+v err=%v", notes, err)
	}
}

func TestFetchSubscriptionUsesStatusAPI(t *testing.T) {
	f := newFixture(t, "Sandbox")
	grace := ms(testNow.AddDate(0, 0, 16))
	cases := []struct {
		status  int
		want    string
		reason  string
		renewal map[string]any
		grace   string
	}{
		{1, "active", "", nil, ""},
		{2, "ended", "billing_error", map[string]any{"expirationIntent": 2}, ""},
		{3, "past_due", "", map[string]any{"isInBillingRetryPeriod": true}, ""},
		{4, "past_due", "", map[string]any{"gracePeriodExpiresDate": grace}, itoa(grace)},
		{5, "ended", "revoked", nil, ""},
	}
	for _, tc := range cases {
		var path string
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_ = json.NewEncoder(w).Encode(map[string]any{
				"environment": "Sandbox", "bundleId": testBundle, "appAppleId": testApple,
				"data": []any{map[string]any{"subscriptionGroupIdentifier": "g1", "lastTransactions": []any{
					map[string]any{"status": 1, "originalTransactionId": "other", "signedTransactionInfo": "bad.bad.bad"},
					map[string]any{"status": tc.status, "originalTransactionId": origTxn,
						"signedTransactionInfo": f.chain.Sign(t, txPayload(nil)),
						"signedRenewalInfo":     f.chain.Sign(t, renewalPayload(tc.renewal))},
				}}},
			})
		}
		s, err := f.conn.FetchSubscription(context.Background(), connector.SubscriptionRef{ProviderSubscriptionID: origTxn})
		if err != nil {
			t.Fatalf("status %d: %v", tc.status, err)
		}
		if path != "/inApps/v1/subscriptions/"+origTxn {
			t.Errorf("path %s", path)
		}
		if s.Status != tc.want || s.RawStatus != itoa(int64(tc.status)) || s.ProviderSubscriptionID != origTxn || s.Amount != 999 {
			t.Errorf("status %d: %+v", tc.status, s)
		}
		if s.Details["end_reason"] != tc.reason || s.Details["grace_until"] != tc.grace || s.Details["transaction_id"] != txnID {
			t.Errorf("status %d details %v", tc.status, s.Details)
		}
	}
	// Missing or forged entries.
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"lastTransactions": []any{
			map[string]any{"status": 1, "originalTransactionId": "zzz", "signedTransactionInfo": f.chain.Sign(t, txPayload(map[string]any{"originalTransactionId": "zzz"}))}}}}})
	}
	if _, err := f.conn.FetchSubscription(context.Background(), connector.SubscriptionRef{ProviderSubscriptionID: origTxn}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("no match: %v", err)
	}
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"lastTransactions": []any{
			map[string]any{"status": 1, "originalTransactionId": origTxn, "signedTransactionInfo": "a.b.c"}}}}})
	}
	if _, err := f.conn.FetchSubscription(context.Background(), connector.SubscriptionRef{ProviderSubscriptionID: origTxn}); !errors.Is(err, connector.ErrInvalidSignature) {
		t.Errorf("forged: %v", err)
	}
}

func TestFetchPayment(t *testing.T) {
	f := newFixture(t, "Sandbox")
	for _, revoked := range []bool{false, true} {
		over := map[string]any{}
		if revoked {
			over["revocationDate"] = ms(testNow)
		}
		var path string
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_ = json.NewEncoder(w).Encode(map[string]string{"signedTransactionInfo": f.chain.Sign(t, txPayload(over))})
		}
		p, err := f.conn.FetchPayment(context.Background(), connector.PaymentRef{ProviderPaymentID: txnID})
		if err != nil {
			t.Fatal(err)
		}
		if path != "/inApps/v1/transactions/"+txnID || p.ProviderPaymentID != txnID || p.Status != connector.PaymentSucceeded || p.Amount != 999 || p.Currency != "USD" {
			t.Errorf("path=%s payment=%+v", path, p)
		}
		if revoked && (p.RawStatus != "refunded" || p.AmountRefunded != 999) {
			t.Errorf("revoked: raw=%q refunded=%d", p.RawStatus, p.AmountRefunded)
		}
		if !revoked && (p.RawStatus != "succeeded" || p.AmountRefunded != 0) {
			t.Errorf("raw=%q refunded=%d", p.RawStatus, p.AmountRefunded)
		}
	}
}

func TestFetchRefund(t *testing.T) {
	f := newFixture(t, "Sandbox")
	for _, revoked := range []bool{false, true} {
		over := map[string]any{}
		if revoked {
			over["revocationDate"] = ms(testNow)
		}
		f.handler = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{"signedTransactionInfo": f.chain.Sign(t, txPayload(over))})
		}
		r, err := f.conn.FetchRefund(context.Background(), connector.RefundRef{ProviderRefundID: "refund:" + txnID, ProviderPaymentID: txnID})
		if !revoked {
			if !errors.Is(err, connector.ErrNotFound) {
				t.Errorf("a transaction that was not revoked: %+v %v", r, err)
			}
			continue
		}
		if err != nil || r.ProviderRefundID != "refund:"+txnID || r.ProviderPaymentID != txnID || r.Status != connector.RefundSucceeded ||
			r.Amount != 999 || r.Currency != "USD" {
			t.Errorf("refund %+v err %v", r, err)
		}
	}
	var nr connector.ErrNotRefundable
	if _, err := f.conn.Refund(context.Background(), connector.RefundRequest{}); !errors.As(err, &nr) {
		t.Errorf("Refund: %v", err)
	}
	if _, err := f.conn.FetchRefund(context.Background(), connector.RefundRef{ProviderRefundID: "re_x", ProviderPaymentID: txnID}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("a refund id that is not ours: %v", err)
	}
}

func TestPriceConversion(t *testing.T) {
	cases := []struct {
		milli    int64
		currency string
		want     int64
	}{
		{9990, "USD", 999}, {1200000, "JPY", 1200}, {499000, "INR", 49900},
		{9995, "USD", 1000},       // half rounds up
		{9994, "USD", 999},        // below half rounds down
		{1234567, "KWD", 1234567}, // three decimals: milliunits are minor units
		{0, "USD", 0},
	}
	for _, tc := range cases {
		got, err := toMinor(tc.milli, tc.currency)
		if err != nil || got != tc.want {
			t.Errorf("toMinor(%d, %s) = %d, %v; want %d", tc.milli, tc.currency, got, err, tc.want)
		}
	}
	if _, err := toMinor(1000, "XXX"); err == nil {
		t.Error("unknown currency must fail")
	}
}

func TestUnsupportedOperations(t *testing.T) {
	f := newFixture(t, "Sandbox")
	ctx := context.Background()
	ref := connector.SubscriptionRef{ProviderSubscriptionID: origTxn}
	checks := map[string]error{
		"CancelSubscription":         f.conn.CancelSubscription(ctx, ref, true),
		"UpdateSubscriptionAmount":   f.conn.UpdateSubscriptionAmount(ctx, ref, 100),
		"CreateSubscriptionCheckout": second(f.conn.CreateSubscriptionCheckout(ctx, connector.SubscriptionRequest{})),
		"CreateCheckout":             second(f.conn.CreateCheckout(ctx, connector.CheckoutRequest{})),
		"HandleReturn":               second(f.conn.HandleReturn(ctx, connector.ReturnRequest{})),
	}
	for name, err := range checks {
		if !errors.Is(err, connector.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", name, err)
		}
	}
}

func second[T any](_ T, err error) error { return err }
