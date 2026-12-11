package dashboard

import (
	"context"
	"errors"
	_ "github.com/velixio/paymux/connectors/appstore"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/velixio/paymux/connectors/razorpay"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// roleClient seeds a user with the role and returns a logged-in client.
func (e *env) roleClient(role string) *http.Client {
	e.t.Helper()
	email := role + "@example.com"
	if _, err := e.db.UserByEmail(ctx, email); err == nil {
		e.t.Fatalf("%s already logged in", role)
	}
	_, secret := e.seedUser(email, role, true)
	c := e.client()
	e.login(c, email, secret)
	return c
}

func (e *env) seedApp(slug string) store.App {
	e.t.Helper()
	app, err := e.core.CreateApp(ctx, audit.System, core.OrgScope{OrgID: "org_default"}, core.CreateAppInput{Name: strings.ToUpper(slug[:1]) + slug[1:], Slug: slug})
	if err != nil {
		e.t.Fatal(err)
	}
	return app
}

// seedTestApp creates an app pair like seedApp and returns the test twin.
func (e *env) seedTestApp(slug string) store.App {
	e.t.Helper()
	live := e.seedApp(slug)
	var twin store.App
	if err := e.db.Read(ctx, func(q store.Querier) (err error) { twin, err = store.GetApp(ctx, q, live.TwinID); return }); err != nil {
		e.t.Fatal(err)
	}
	return twin
}

func (e *env) seedPayment(id, appID, mode, status, orderRef string, amount int64, created time.Time) store.Payment {
	e.t.Helper()
	p := store.Payment{ID: id, OrgID: store.DefaultOrgID, AppID: appID, Mode: mode, Kind: "one_time", Amount: amount, Currency: "INR",
		Status: status, OrderRef: orderRef, Metadata: map[string]string{}, ClientSecretHash: "h", ExpiresAt: created.Add(time.Hour),
		Version: 1, Flags: []string{}, CreatedAt: created, UpdatedAt: created}
	if status == "succeeded" {
		p.AmountReceived = amount
	}
	if err := e.db.Write(ctx, func(tx store.Tx) error { return store.InsertPayment(ctx, tx, p) }); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) seedAttempt(a store.Attempt) {
	e.t.Helper()
	a.OrgID, a.CreatedAt, a.UpdatedAt = store.DefaultOrgID, e.clk.Now(), e.clk.Now()
	if err := e.db.Write(ctx, func(tx store.Tx) error { return store.InsertAttempt(ctx, tx, a) }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pageOK(c *http.Client, path string) string {
	e.t.Helper()
	r, body := e.get(c, path)
	if r.StatusCode != 200 {
		e.t.Fatalf("GET %s = %d\n%s", path, r.StatusCode, body)
	}
	return body
}

func (e *env) setMode(c *http.Client, mode string) {
	e.t.Helper()
	tok := csrfOf(e.t, e.pageOK(c, "/dashboard/payments"))
	r, _ := e.post(c, "/dashboard/mode", url.Values{"mode": {mode}, "next": {"/dashboard/payments"}, "csrf": {tok}})
	if r.StatusCode != 303 {
		e.t.Fatalf("set mode: %d", r.StatusCode)
	}
}

func has(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("page lacks %q", w)
		}
	}
}

func lacks(t *testing.T, body string, nope ...string) {
	t.Helper()
	for _, w := range nope {
		if strings.Contains(body, w) {
			t.Errorf("page unexpectedly has %q", w)
		}
	}
}

func TestPaymentListFiltersModeAndPaging(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a, b := e.seedApp("alpha"), e.seedApp("beta")
		day := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
		e.seedPayment("pay_a1", a.ID, "test", "succeeded", "ORD-100", 1000, day)
		e.seedPayment("pay_a2", a.ID, "test", "failed", "ORD-200", 2000, day.Add(24*time.Hour))
		e.seedPayment("pay_a3", a.ID, "test", "succeeded", "ORD-300", 3000, day.Add(48*time.Hour))
		e.seedPayment("pay_b1", b.ID, "test", "succeeded", "ORD-400", 4000, day.Add(72*time.Hour))
		e.seedPayment("pay_l1", a.ID, "live", "succeeded", "ORD-LIVE", 5000, day)
		c := e.roleClient("viewer")

		// default mode is live
		body := e.pageOK(c, "/dashboard/payments")
		has(t, body, "href=\"/dashboard/payments/pay_l1\"", "ORD-LIVE")
		lacks(t, body, "href=\"/dashboard/payments/pay_a1\"", "href=\"/dashboard/payments/pay_b1\"")
		e.setMode(c, "test")
		body = e.pageOK(c, "/dashboard/payments")
		has(t, body, "href=\"/dashboard/payments/pay_b1\"", "href=\"/dashboard/payments/pay_a3\"") // newest two (page size 2)
		lacks(t, body, "href=\"/dashboard/payments/pay_a2\"", "href=\"/dashboard/payments/pay_l1\"")

		// cursor pagination keeps the filters
		m := regexpFind(t, `href="([^"]*after=pay_a3[^"]*)"`, body)
		m = strings.ReplaceAll(m, "&amp;", "&")
		body = e.pageOK(c, m)
		has(t, body, "href=\"/dashboard/payments/pay_a2\"", "href=\"/dashboard/payments/pay_a1\"")
		lacks(t, body, "href=\"/dashboard/payments/pay_b1\"", "href=\"/dashboard/payments/pay_a3\"", `class="next"`)

		// filters
		for name, c2 := range map[string]struct {
			query string
			want  []string
			not   []string
		}{
			"app":       {"?app=" + b.ID, []string{"href=\"/dashboard/payments/pay_b1\""}, []string{"href=\"/dashboard/payments/pay_a1\"", "href=\"/dashboard/payments/pay_a3\""}},
			"status":    {"?status=failed", []string{"href=\"/dashboard/payments/pay_a2\""}, []string{"href=\"/dashboard/payments/pay_a1\"", "href=\"/dashboard/payments/pay_b1\""}},
			"order ref": {"?q=ord-100", []string{"href=\"/dashboard/payments/pay_a1\""}, []string{"href=\"/dashboard/payments/pay_a2\""}},
			"id":        {"?q=pay_b1", []string{"href=\"/dashboard/payments/pay_b1\""}, []string{"href=\"/dashboard/payments/pay_a3\""}},
			"dates":     {"?from=2026-10-02&to=2026-10-03", []string{"href=\"/dashboard/payments/pay_a2\"", "href=\"/dashboard/payments/pay_a3\""}, []string{"href=\"/dashboard/payments/pay_a1\"", "href=\"/dashboard/payments/pay_b1\""}},
		} {
			body := e.pageOK(c, "/dashboard/payments"+c2.query)
			t.Log("filter case", name)
			has(t, body, c2.want...)
			lacks(t, body, c2.not...)
		}
		if r, _ := e.get(c, "/dashboard/payments?status=bogus"); r.StatusCode != 400 {
			t.Errorf("bad status: %d", r.StatusCode)
		}
		if r, _ := e.get(c, "/dashboard/payments?from=yesterday"); r.StatusCode != 400 {
			t.Errorf("bad date: %d", r.StatusCode)
		}
	})
}

func regexpFind(t *testing.T, pattern, s string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("no match for %s in page", pattern)
	}
	return m[1]
}

func TestModeToggleIsPerSessionAndUnforgeable(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		a := e.seedApp("alpha")
		e.seedPayment("pay_t", a.ID, "test", "succeeded", "T", 1, e.clk.Now())
		e.seedPayment("pay_l", a.ID, "live", "succeeded", "L", 1, e.clk.Now())
		c := e.roleClient("viewer")
		e.setMode(c, "test")
		body := e.pageOK(c, "/dashboard/payments")
		has(t, body, "pay_t")
		lacks(t, body, "pay_l")
		has(t, body, `name="mode" value="live"`) // offers the other mode

		// a forged cookie falls back to live
		c2 := e.roleClient("operator")
		u, _ := url.Parse(e.srv.URL)
		c2.Jar.SetCookies(u, []*http.Cookie{{Name: "pm_mode", Value: "test.forged", Path: "/dashboard"}})
		body = e.pageOK(c2, "/dashboard/payments")
		has(t, body, "pay_l")
		lacks(t, body, "pay_t")
		// so does the genuine cookie of another session
		for _, ck := range c.Jar.Cookies(u) {
			if ck.Name == "pm_mode" {
				c2.Jar.SetCookies(u, []*http.Cookie{{Name: "pm_mode", Value: ck.Value, Path: "/dashboard"}})
			}
		}
		body = e.pageOK(c2, "/dashboard/payments")
		lacks(t, body, "pay_t")

		// validation, CSRF and open-redirect protection
		tok := csrfOf(t, body)
		if r, _ := e.post(c2, "/dashboard/mode", url.Values{"mode": {"staging"}, "csrf": {tok}}); r.StatusCode != 400 {
			t.Errorf("bad mode: %d", r.StatusCode)
		}
		if r, _ := e.post(c2, "/dashboard/mode", url.Values{"mode": {"test"}}); r.StatusCode != 403 {
			t.Errorf("no csrf: %d", r.StatusCode)
		}
		r, _ := e.post(c2, "/dashboard/mode", url.Values{"mode": {"test"}, "next": {"https://evil.example/x"}, "csrf": {tok}})
		if r.StatusCode != 303 || strings.Contains(r.Header.Get("Location"), "evil") {
			t.Errorf("open redirect: %s", r.Header.Get("Location"))
		}
	})
}

// detailFixture builds a payment with attempts, ledger, a refund, an event and
// a delivered webhook.
type detailFixture struct {
	app  store.App
	pay  store.Payment
	sink *sink
}

type sink struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits int
}

type paymentSyncStub struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (s *paymentSyncStub) SyncAttemptLatest(_ context.Context, attemptID string) (core.ApplyResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, attemptID)
	return core.ApplyResult{}, s.err
}

func (s *paymentSyncStub) called() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (e *env) detailFixture() detailFixture {
	e.t.Helper()
	app := e.seedApp("alpha")
	p := e.seedPayment("pay_d1", app.ID, "live", "succeeded", "ORD-D1", 10000, e.clk.Now())
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.InsertProviderAccountInfo(ctx, tx, store.ProviderAccountInfo{ID: "pa_rzp", OrgID: store.DefaultOrgID, Mode: "live",
			Connector: "razorpay", Name: "Razorpay main", Status: "active", Currencies: []string{"INR"}, Purposes: []string{"one_time"}}, e.clk.Now())
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.seedAttempt(store.Attempt{ID: "att_fail", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp", ProviderRef: "pr_fail", ProviderOrderID: "order_F1",
		Status: "failed", Method: "card", MethodDetails: `{"card":{"last4":"5000","network":"American Express","funding":"credit","issuer":"AMEX","international":false,"emi":false,"sub_type":"consumer"}}`,
		FailureCode: "card_declined", FailureMessage: "Your card was declined"})
	e.seedAttempt(store.Attempt{ID: "att_ok", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp", ProviderRef: "pr_ok", ProviderOrderID: "order_OK",
		ProviderPaymentID: "pay_RZP_OK", Status: "captured", Method: "upi", MethodDetails: `{"upi":{"payer_account_type":"credit_card"}}`,
		AmountReceived: 10000, CurrencyReceived: "INR"})
	err = e.db.Write(ctx, func(tx store.Tx) error {
		if err := store.UpsertProviderPaymentAttempt(ctx, tx, store.ProviderPaymentAttempt{ProviderAccountID: "pa_rzp", ProviderPaymentID: "pay_RZP_FAILED",
			AttemptID: "att_ok", ProviderOrderID: "order_OK", Status: "failed", Method: "card", FailureCode: "BAD_REQUEST_ERROR",
			FailureMessage: "Payment failed", Amount: 10000, Currency: "INR", CreatedAt: e.clk.Now(), UpdatedAt: e.clk.Now()}); err != nil {
			return err
		}
		if err := store.UpsertProviderPaymentAttempt(ctx, tx, store.ProviderPaymentAttempt{ProviderAccountID: "pa_rzp", ProviderPaymentID: "pay_RZP_OK",
			AttemptID: "att_ok", ProviderOrderID: "order_OK", Status: "captured", Method: "upi", Amount: 10000, Currency: "INR",
			CreatedAt: e.clk.Now().Add(time.Second), UpdatedAt: e.clk.Now().Add(time.Second)}); err != nil {
			return err
		}
		customerID, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: "cus_detail", OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live",
			ExternalRef: "merchant-customer-1", Name: "Asha Rao", Email: "asha@example.com", Phone: "+919876543210",
			Billing: store.Billing{LegalName: "Asha Rao", GSTIN: "27ABCDE1234F1Z5", Line1: "10 Market Road", Line2: "Suite 2",
				City: "Mumbai", StateCode: "27", PostalCode: "400001", Country: "IN"}}, e.clk.Now())
		if err != nil {
			return err
		}
		if err := store.SetPaymentCustomer(ctx, tx, p.ID, customerID, e.clk.Now()); err != nil {
			return err
		}
		if err := store.InsertLedgerEntry(ctx, tx, store.LedgerEntry{ID: "led_1", OrgID: store.DefaultOrgID, Mode: "live", Kind: "charge",
			Amount: 10000, Currency: "INR", PaymentID: p.ID, OccurredAt: e.clk.Now()}); err != nil {
			return err
		}
		return store.InsertRefund(ctx, tx, store.Refund{ID: "ref_old", OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", PaymentID: p.ID, AttemptID: "att_ok",
			Amount: 1500, Currency: "INR", Status: "succeeded", Reason: "goodwill", ProviderRef: "pr_ref_old", InitiatedBy: "api", CreatedAt: e.clk.Now(), UpdatedAt: e.clk.Now()})
	})
	if err != nil {
		e.t.Fatal(err)
	}

	s := &sink{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.hits++
		s.mu.Unlock()
		w.WriteHeader(200)
	}))
	e.t.Cleanup(s.srv.Close)
	if _, _, err := e.out.CreateEndpoint(ctx, outbound.CreateEndpointInput{AppID: app.ID, URL: s.srv.URL}); err != nil {
		e.t.Fatal(err)
	}
	err = e.db.Write(ctx, func(tx store.Tx) error {
		return e.out.Emit(ctx, tx, events.Event{OrgID: store.DefaultOrgID, AppID: app.ID, Mode: "live", Type: "payment.succeeded",
			ObjectType: "payment", ObjectID: p.ID, ObjectVersion: 2, Data: map[string]any{"id": p.ID}})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.runJobs()
	return detailFixture{app: app, pay: p, sink: s}
}

func (e *env) runJobs() {
	e.t.Helper()
	for i := 0; i < 20; i++ {
		n, err := e.q.RunOnce(ctx)
		if err != nil {
			e.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func (s *sink) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.hits }

func TestPaymentDetailShowsTimeline(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		c := e.roleClient("viewer")
		list := e.pageOK(c, "/dashboard/payments")
		has(t, list, "class=\"provider-logo provider-logo-razorpay\"", "aria-label=\"Razorpay\"", "title=\"Razorpay\"", ">RZ</span>", "UPI", "credit card", "ORD-D1", "<td class=\"num\">2</td>")
		lacks(t, list, "Razorpay main", "Provider &amp; method")
		body := e.pageOK(c, "/dashboard/payments/"+f.pay.ID)
		has(t, body, "pay_d1", "ORD-D1", "100.00 INR", "succeeded",
			// customer and billing details
			"merchant-customer-1", "Asha Rao", "asha@example.com", "919876543210", "10 Market Road", "Mumbai", "400001", "27ABCDE1234F1Z5",
			// attempts
			"att_fail", "failed", "card_declined", "Your card was declined", "order_F1", "American Express", "•••• 5000", "credit · AMEX · consumer · domestic",
			"att_ok", "captured", "pay_RZP_OK", "order_OK", "upi", "Razorpay main",
			// every provider-side payment on the shared order
			"pay_RZP_FAILED", "BAD_REQUEST_ERROR", "Payment failed",
			// ledger
			"Charge", "100.00 INR",
			// refunds
			"Refund ref_old", "15.00 INR", "goodwill", "by your app (API)",
			// events and deliveries
			"payment.succeeded", strings.TrimPrefix(f.sink.srv.URL, "http://"), "1 delivered")
		// viewers get neither the refund form nor replay buttons
		lacks(t, body, `action="/dashboard/payments/pay_d1/refund"`, "/replay")

		if r, _ := e.get(c, "/dashboard/payments/pay_nope"); r.StatusCode != 404 {
			t.Errorf("missing payment: %d", r.StatusCode)
		}
		op := e.roleClient("operator")
		body = e.pageOK(op, "/dashboard/payments/"+f.pay.ID)
		has(t, body, `action="/dashboard/payments/pay_d1/refund"`, "/replay", "att_ok")
		// only captured, non-duplicate attempts can be picked for a refund
		opt := regexpFind(t, `(?s)(<select name="attempt_id".*?</select>)`, body)
		has(t, opt, "att_ok", "85.00 INR refundable")
		lacks(t, opt, "att_fail")
	})
}

func TestPaymentListMethodLabels(t *testing.T) {
	for name, tc := range map[string]struct {
		attempt          store.Attempt
		method, metadata string
	}{
		"card": {store.Attempt{Method: "card", MethodDetails: `{"card":{"last4":"5000","network":"American Express","funding":"credit","international":false}}`},
			"American Express 5000", "credit · domestic"},
		"upi":         {store.Attempt{Method: "upi", MethodDetails: `{"upi":{"payer_account_type":"credit_card"}}`}, "UPI", "credit card"},
		"net banking": {store.Attempt{Method: "netbanking", MethodDetails: `{"bank":"HDFC"}`}, "Net banking", "HDFC"},
		"wallet":      {store.Attempt{Method: "wallet", MethodDetails: `{"wallet":"Paytm"}`}, "Wallet", "Paytm"},
	} {
		t.Run(name, func(t *testing.T) {
			method, metadata := paymentListMethod(tc.attempt)
			if method != tc.method || metadata != tc.metadata {
				t.Fatalf("paymentListMethod() = %q, %q, want %q, %q", method, metadata, tc.method, tc.metadata)
			}
		})
	}
}

func TestPaymentDetailHidesRefundFormWhenFullyRefunded(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			return store.InsertRefund(ctx, tx, store.Refund{ID: "ref_rest", OrgID: store.DefaultOrgID, AppID: f.app.ID,
				Mode: "live", PaymentID: f.pay.ID, AttemptID: "att_ok", Amount: 8500, Currency: "INR", Status: "succeeded",
				ProviderRef: "pr_ref_rest", InitiatedBy: "api", CreatedAt: e.clk.Now(), UpdatedAt: e.clk.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		body := e.pageOK(e.roleClient("operator"), "/dashboard/payments/"+f.pay.ID)
		lacks(t, body, `action="/dashboard/payments/pay_d1/refund"`, "All remaining refundable funds", "refundable via")
	})
}

func TestPaymentDetailHidesRefundFormForStorePayments(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		op := e.roleClient("operator")
		if body := e.pageOK(op, "/dashboard/payments/"+f.pay.ID); !strings.Contains(body, `action="/dashboard/payments/pay_d1/refund"`) {
			t.Fatal("control: the Refund form is missing for a Razorpay payment")
		}
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE provider_accounts SET connector = 'appstore' WHERE id = 'pa_rzp'")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		body := e.pageOK(op, "/dashboard/payments/"+f.pay.ID)
		lacks(t, body, `action="/dashboard/payments/pay_d1/refund"`, "refundable via")
	})
}

func TestPaymentDetailHidesRefundRemainderBelowProviderMinimum(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		if err := e.db.Write(ctx, func(tx store.Tx) error {
			return store.InsertRefund(ctx, tx, store.Refund{ID: "ref_minimum", OrgID: store.DefaultOrgID, AppID: f.app.ID,
				Mode: "live", PaymentID: f.pay.ID, AttemptID: "att_ok", Amount: 8482, Currency: "INR", Status: "succeeded",
				ProviderRef: "pr_ref_minimum", InitiatedBy: "api", CreatedAt: e.clk.Now(), UpdatedAt: e.clk.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		body := e.pageOK(e.roleClient("operator"), "/dashboard/payments/"+f.pay.ID)
		lacks(t, body, `action="/dashboard/payments/pay_d1/refund"`, "0.18 INR refundable", "refundable via")
	})
}

func TestPaymentDetailCanSyncLatestStatusFromProvider(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		syncer := &paymentSyncStub{}
		e := newEnv(t, db, func(o *Options) { o.PaymentSync = syncer })
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_sync", app.ID, "live", "failed", "ORD-SYNC", 11800, e.clk.Now())
		e.seedAttempt(store.Attempt{ID: "att_sync", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_sync", ProviderOrderID: "order_sync", ProviderPaymentID: "pay_failed", Status: "failed"})
		path := "/dashboard/payments/" + p.ID
		if err := db.CreateRole(ctx, "sync-only", []string{string(authz.PaymentCancel), string(authz.SettingsRead)}, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		_, secret := e.seedUser("sync-only@example.com", "sync-only", true)
		syncOnly := e.client()
		e.login(syncOnly, "sync-only@example.com", secret)
		tok := e.authedCSRF(syncOnly)
		if r, _ := e.post(syncOnly, path+"/sync", url.Values{"csrf": {tok}}); r.StatusCode != http.StatusForbidden {
			t.Fatalf("sync-only role read payment: %d", r.StatusCode)
		}

		viewer := e.roleClient("viewer")
		body := e.pageOK(viewer, path)
		lacks(t, body, path+"/sync", "Sync from provider")
		tok = csrfOf(t, body)
		if r, _ := e.post(viewer, path+"/sync", url.Values{"csrf": {tok}}); r.StatusCode != http.StatusForbidden {
			t.Fatalf("viewer sync: %d", r.StatusCode)
		}

		op := e.roleClient("operator")
		body = e.pageOK(op, path)
		has(t, body, `action="`+path+`/sync"`, "Sync from provider")
		tok = csrfOf(t, body)
		r, responseBody := e.post(op, path+"/sync", url.Values{"csrf": {tok}})
		if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != path {
			t.Fatalf("sync: %d %s\n%s", r.StatusCode, r.Header.Get("Location"), responseBody)
		}
		if got := syncer.called(); len(got) != 1 || got[0] != "att_sync" {
			t.Fatalf("synced attempts = %v", got)
		}
		if n := auditCount(t, db, "payment.sync"); n != 1 {
			t.Fatalf("payment.sync audit count = %d, want 1", n)
		}

		syncer.mu.Lock()
		syncer.err = errors.New("provider unavailable")
		syncer.mu.Unlock()
		tok = csrfOf(t, e.pageOK(op, path))
		r, responseBody = e.post(op, path+"/sync", url.Values{"csrf": {tok}})
		if r.StatusCode != http.StatusBadGateway || !strings.Contains(responseBody, "could not be fetched") {
			t.Fatalf("failed sync: %d\n%s", r.StatusCode, responseBody)
		}
		if n := auditCount(t, db, "payment.sync"); n != 1 {
			t.Fatalf("failed sync wrote audit event: %d", n)
		}

		p2 := e.seedPayment("pay_sync_empty", app.ID, "live", "created", "ORD-EMPTY", 100, e.clk.Now())
		tok = csrfOf(t, e.pageOK(op, "/dashboard/payments/"+p2.ID))
		r, responseBody = e.post(op, "/dashboard/payments/"+p2.ID+"/sync", url.Values{"csrf": {tok}})
		if r.StatusCode != http.StatusBadRequest || !strings.Contains(responseBody, "no provider attempt") {
			t.Fatalf("sync without attempt: %d\n%s", r.StatusCode, responseBody)
		}
	})
}

func TestPaymentDisplayStatusShowsRefundOutcome(t *testing.T) {
	tests := []struct {
		name, status string
		flags        []string
		want, class  string
	}{
		{name: "ordinary success", status: "succeeded", want: "succeeded", class: "succeeded"},
		{name: "partial refund", status: "succeeded", flags: []string{core.FlagRefundedPartial}, want: "partially refunded", class: "partially-refunded"},
		{name: "full refund", status: "succeeded", flags: []string{core.FlagRefundedFull}, want: "refunded", class: "refunded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, class := paymentDisplayStatus(store.Payment{Status: tt.status, Flags: tt.flags}, time.Time{})
			if got != tt.want || class != tt.class {
				t.Fatalf("paymentDisplayStatus() = %q, %q; want %q, %q", got, class, tt.want, tt.class)
			}
		})
	}
}

func TestRefundFromDashboard(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		path := "/dashboard/payments/" + f.pay.ID + "/refund"

		viewer := e.roleClient("viewer")
		tok := csrfOf(t, e.pageOK(viewer, "/dashboard/payments/"+f.pay.ID))
		if r, _ := e.post(viewer, path, url.Values{"amount": {"1.00"}, "csrf": {tok}}); r.StatusCode != 403 {
			t.Fatalf("viewer refund: %d", r.StatusCode)
		}

		op := e.roleClient("operator")
		tok = csrfOf(t, e.pageOK(op, "/dashboard/payments/"+f.pay.ID))
		// every rendering of the form carries its own single-use nonce
		nonce := func() string { return nonceOf(t, e.pageOK(op, "/dashboard/payments/"+f.pay.ID)) }
		// partial refund of an explicit attempt
		r, body := e.post(op, path, url.Values{"amount": {"25.50"}, "reason": {"customer asked"}, "attempt_id": {"att_ok"}, "csrf": {tok}, "nonce": {nonce()}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/payments/pay_d1" {
			t.Fatalf("refund: %d %s\n%s", r.StatusCode, r.Header.Get("Location"), body)
		}
		var refunds []store.Refund
		_ = db.Read(ctx, func(q store.Querier) (err error) { refunds, err = store.ListRefunds(ctx, q, f.pay.ID); return })
		var mine store.Refund
		for _, rf := range refunds {
			if rf.ID != "ref_old" {
				mine = rf
			}
		}
		opID := "usr_operator"
		if mine.ID == "" || mine.Amount != 2550 || mine.InitiatedBy != "dashboard" || mine.Actor != opID || mine.Reason != "customer asked" ||
			mine.Status != "pending" || mine.AttemptID != "att_ok" {
			t.Fatalf("refund row %+v", mine)
		}
		// audited with the user as actor
		var aud []store.AuditRow
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			aud, err = store.ListAudit(ctx, q, store.DefaultOrgID, "refund.create", 10)
			return
		})
		if len(aud) != 1 || aud[0].ActorType != "user" || aud[0].ActorID != opID || aud[0].Target != mine.ID {
			t.Fatalf("audit %+v", aud)
		}
		for name, form := range map[string]url.Values{
			"not a number": {"amount": {"abc"}},
			"negative":     {"amount": {"-5"}},
			"too precise":  {"amount": {"1.005"}},
			"bad attempt":  {"amount": {"1.00"}, "attempt_id": {"att_nope"}},
		} {
			form.Set("csrf", tok)
			form.Set("nonce", nonce())
			if r, _ := e.post(op, path, form); r.StatusCode != 400 {
				t.Errorf("%s: %d", name, r.StatusCode)
			}
		}

		overRefundNonce := nonce()
		// blank amount refunds everything still refundable: 100.00 - 15.00 - 25.50 = 59.50
		r, _ = e.post(op, path, url.Values{"amount": {""}, "csrf": {tok}, "nonce": {nonce()}})
		if r.StatusCode != 303 {
			t.Fatalf("full refund: %d", r.StatusCode)
		}
		r, body = e.post(op, path, url.Values{"amount": {"1.00"}, "csrf": {tok}, "nonce": {overRefundNonce}})
		if r.StatusCode != 400 || !strings.Contains(body, "exceeds the refundable balance") {
			t.Fatalf("over-refund: %d\n%s", r.StatusCode, body)
		}
		_ = db.Read(ctx, func(q store.Querier) (err error) { refunds, err = store.ListRefunds(ctx, q, f.pay.ID); return })
		var sum int64
		for _, rf := range refunds {
			sum += rf.Amount
		}
		if sum != 10000 {
			t.Fatalf("refunded total %d, want 10000", sum)
		}
		// Nothing remains refundable, so the dashboard must not offer another refund.
		body = e.pageOK(op, "/dashboard/payments/"+f.pay.ID)
		lacks(t, body, `action="/dashboard/payments/pay_d1/refund"`, "All remaining refundable funds", "refundable via")
		if r, _ := e.post(op, "/dashboard/payments/pay_nope/refund", url.Values{"csrf": {tok}}); r.StatusCode != 404 {
			t.Errorf("unknown payment: %d", r.StatusCode)
		}
		if r, _ := e.post(op, path, url.Values{"amount": {"1.00"}}); r.StatusCode != 403 {
			t.Errorf("no csrf: %d", r.StatusCode)
		}
	})
}

func TestReplayDeliveryFromDashboard(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		if f.sink.count() != 1 {
			t.Fatalf("setup hits=%d", f.sink.count())
		}
		var delID string
		_ = db.Read(ctx, func(q store.Querier) error {
			rows, err := store.ListPaymentDeliveries(ctx, q, f.pay.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("deliveries %v %v", rows, err)
			}
			delID = rows[0].DeliveryID
			return nil
		})
		viewer := e.roleClient("viewer")
		vt := csrfOf(t, e.pageOK(viewer, "/dashboard/payments/"+f.pay.ID))
		if r, _ := e.post(viewer, "/dashboard/deliveries/"+delID+"/replay", url.Values{"csrf": {vt}}); r.StatusCode != 403 {
			t.Fatalf("viewer replay: %d", r.StatusCode)
		}

		op := e.roleClient("operator")
		body := e.pageOK(op, "/dashboard/payments/"+f.pay.ID)
		tok := csrfOf(t, body)
		// A delivered webhook goes again through Redeliver; Retry is for failed ones.
		has(t, body, `/webhooks/replay"`)
		lacks(t, body, `action="/dashboard/deliveries/`+delID+`/replay"`)
		r, _ := e.post(op, "/dashboard/deliveries/"+delID+"/replay", url.Values{"csrf": {tok}, "next": {"/dashboard/payments/" + f.pay.ID}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/payments/"+f.pay.ID {
			t.Fatalf("replay: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		e.runJobs()
		if f.sink.count() != 2 {
			t.Fatalf("hits after replay = %d", f.sink.count())
		}
		var aud []store.AuditRow
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			aud, err = store.ListAudit(ctx, q, store.DefaultOrgID, "webhook.replay", 10)
			return
		})
		if len(aud) != 1 || aud[0].ActorID != "usr_operator" || aud[0].Target != delID {
			t.Fatalf("audit %+v", aud)
		}
		if r, _ := e.post(op, "/dashboard/deliveries/whd_nope/replay", url.Values{"csrf": {tok}}); r.StatusCode != 404 {
			t.Errorf("unknown delivery: %d", r.StatusCode)
		}
	})
}

func TestSendCurrentPaymentStatusWebhook(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		// This payment predates the endpoint and has no event or delivery history.
		p := e.seedPayment("pay_manual", f.pay.AppID, "live", "succeeded", "MANUAL", 2700, e.clk.Now())
		path := "/dashboard/payments/" + p.ID
		viewer := e.roleClient("viewer")
		vt := csrfOf(t, e.pageOK(viewer, path))
		if r, _ := e.post(viewer, path+"/webhook", url.Values{"csrf": {vt}}); r.StatusCode != 403 {
			t.Fatalf("viewer: %d", r.StatusCode)
		}
		op := e.roleClient("operator")
		tok := csrfOf(t, e.pageOK(op, path))
		if r, body := e.post(op, path+"/webhook", url.Values{"csrf": {tok}}); r.StatusCode != 200 {
			t.Fatalf("send: %d %s", r.StatusCode, body)
		}
		var rows []store.DeliveryListRow
		if err := db.Read(ctx, func(q store.Querier) (err error) { rows, err = store.ListPaymentDeliveries(ctx, q, p.ID); return }); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].EventType != "payment.succeeded" {
			t.Fatalf("deliveries: %+v", rows)
		}
		detail, err := db.GetDelivery(ctx, rows[0].DeliveryID)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Event.ObjectVersion != p.Version || !strings.Contains(string(detail.Event.Data), `"amount":2700`) {
			t.Fatalf("snapshot: %+v", detail.Event)
		}
		e.runJobs()
		if f.sink.count() != 2 {
			t.Fatalf("delivery count: %d", f.sink.count())
		}
		if err := db.Read(ctx, func(q store.Querier) error {
			got, err := store.GetPayment(ctx, q, p.ID)
			if err == nil && (got.Status != p.Status || got.Version != p.Version || got.AmountReceived != p.AmountReceived) {
				t.Fatalf("payment changed: %+v", got)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		eps, err := e.out.ListEndpoints(ctx, p.AppID)
		if err != nil {
			t.Fatal(err)
		}
		types := []string{"refund.succeeded"}
		if err := e.out.UpdateEndpoint(ctx, eps[0].ID, outbound.EndpointUpdate{EventTypes: &types}); err != nil {
			t.Fatal(err)
		}
		if r, _ := e.post(op, path+"/webhook", url.Values{"csrf": {tok}}); r.StatusCode != 400 {
			t.Fatalf("no subscribed endpoint: %d", r.StatusCode)
		}
		e.setMode(op, "test")
		tok = csrfOf(t, e.pageOK(op, "/dashboard/payments"))
		if r, _ := e.post(op, path+"/webhook", url.Values{"csrf": {tok}}); r.StatusCode != 404 {
			t.Fatalf("wrong mode: %d", r.StatusCode)
		}
	})
}

func TestSendWebhookFromPaymentPage(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		path := "/dashboard/payments/" + f.pay.ID
		action := path + "/webhooks/replay"
		var eventID string
		_ = db.Read(ctx, func(q store.Querier) error {
			evs, err := store.ListPaymentEvents(ctx, q, f.pay.ID)
			if err != nil || len(evs) != 1 {
				t.Fatalf("events %v %v", evs, err)
			}
			eventID = evs[0].ID
			return nil
		})

		// A viewer sees no form and cannot post it.
		viewer := e.roleClient("viewer")
		body := e.pageOK(viewer, path)
		lacks(t, body, `action="`+action+`"`)
		if r, _ := e.post(viewer, action, url.Values{"csrf": {csrfOf(t, body)}, "event_id": {eventID}}); r.StatusCode != 403 {
			t.Fatalf("viewer send: %d", r.StatusCode)
		}

		// An endpoint added after the event receives it, alongside the original one.
		added := &sink{}
		added.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			added.mu.Lock()
			added.hits++
			added.mu.Unlock()
			w.WriteHeader(200)
		}))
		t.Cleanup(added.srv.Close)
		if _, _, err := e.out.CreateEndpoint(ctx, outbound.CreateEndpointInput{AppID: f.app.ID, URL: added.srv.URL}); err != nil {
			t.Fatal(err)
		}
		op := e.roleClient("operator")
		body = e.pageOK(op, path)
		tok := csrfOf(t, body)
		has(t, body, `action="`+action+`"`, `value="`+eventID+`"`)
		r, body := e.post(op, action, url.Values{"csrf": {tok}, "event_id": {eventID}})
		if r.StatusCode != 200 {
			t.Fatalf("send: %d\n%s", r.StatusCode, body)
		}
		has(t, body, "Sent to 2 endpoints")
		e.runJobs()
		if f.sink.count() != 2 || added.count() != 1 {
			t.Fatalf("original hits=%d, added hits=%d, want 2 and 1", f.sink.count(), added.count())
		}
		var aud []store.AuditRow
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			aud, err = store.ListAudit(ctx, q, store.DefaultOrgID, "webhook.resend", 10)
			return
		})
		if len(aud) != 1 || aud[0].ActorID != "usr_operator" || aud[0].Target != eventID {
			t.Fatalf("audit %+v", aud)
		}

		// An event of another payment cannot be sent through this one.
		other := e.seedPayment("pay_other", f.app.ID, "live", "succeeded", "ORD-OTHER", 500, e.clk.Now())
		err := db.Write(ctx, func(tx store.Tx) error {
			return e.out.Emit(ctx, tx, events.Event{OrgID: store.DefaultOrgID, AppID: f.app.ID, Mode: "live", Type: "payment.succeeded",
				ObjectType: "payment", ObjectID: other.ID, ObjectVersion: 2, Data: map[string]any{"id": other.ID}})
		})
		if err != nil {
			t.Fatal(err)
		}
		e.runJobs()
		var otherEvent string
		_ = db.Read(ctx, func(q store.Querier) error {
			evs, err := store.ListPaymentEvents(ctx, q, other.ID)
			if err != nil || len(evs) != 1 {
				t.Fatalf("other events %v %v", evs, err)
			}
			otherEvent = evs[0].ID
			return nil
		})
		hits := f.sink.count()
		if r, _ := e.post(op, action, url.Values{"csrf": {tok}, "event_id": {otherEvent}}); r.StatusCode != 400 {
			t.Fatalf("foreign event: %d", r.StatusCode)
		}
		e.runJobs()
		if f.sink.count() != hits {
			t.Fatalf("foreign event was sent: hits %d -> %d", hits, f.sink.count())
		}
		if r, _ := e.post(op, "/dashboard/payments/pay_nope/webhooks/replay", url.Values{"csrf": {tok}, "event_id": {eventID}}); r.StatusCode != 404 {
			t.Fatalf("unknown payment: %d", r.StatusCode)
		}
	})
}

func TestPaymentDisplayStatusEndsRetryAtExpiry(t *testing.T) {
	now := time.Date(2026, time.November, 6, 12, 0, 0, 0, time.UTC)
	failed := store.Payment{Status: "failed", ExpiresAt: now.Add(time.Minute)}
	if got, _ := paymentDisplayStatus(failed, now); got != "Ready to retry" {
		t.Errorf("within the limit: %q", got)
	}
	failed.ExpiresAt = now.Add(-time.Minute)
	if got, class := paymentDisplayStatus(failed, now); got != "Failed" || class != "failed" {
		t.Errorf("past the limit: %q, %q", got, class)
	}
}

func TestAttemptDisplayStatus(t *testing.T) {
	tests := []struct{ attempt, payment, want string }{
		{"pending", "requires_action", "pending"},
		{"created", "created", "created"},
		{"pending", "processing", "pending"},
		{"pending", "expired", "expired"},
		{"created", "expired", "expired"},
		{"pending", "failed", "expired"},
		{"pending", "succeeded", "expired"},
		{"authorized", "expired", "authorized"},
		{"failed", "expired", "failed"},
		{"captured", "succeeded", "captured"},
	}
	for _, tt := range tests {
		if got := attemptDisplayStatus(store.Attempt{Status: tt.attempt}, store.Payment{Status: tt.payment}); got != tt.want {
			t.Errorf("attempt %s on payment %s: %q, want %q", tt.attempt, tt.payment, got, tt.want)
		}
	}
}

func TestPaymentHeldForDeclinedCardsCanBeApprovedAndItsCustomerBlocked(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_review", app.ID, "live", "needs_review", "ORD-REVIEW", 9900, e.clk.Now())
		if err := db.Write(ctx, func(tx store.Tx) error {
			if _, err := store.UpsertCustomer(ctx, tx, store.Customer{ID: "cus_review", OrgID: store.DefaultOrgID, AppID: app.ID,
				Mode: "live", ExternalRef: "u-1", Email: "buyer@example.com"}, e.clk.Now()); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE payments SET customer_id = 'cus_review', amount_received = 9900,
				flags = '["declined_cards"]' WHERE id = ?`, p.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		e.seedAttempt(store.Attempt{ID: "att_review", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_rzp",
			ProviderRef: "ref_review", ProviderPaymentID: "pay_paid", Status: "captured", AmountReceived: 9900, CurrencyReceived: "INR"})
		path := "/dashboard/payments/" + p.ID

		viewer := e.roleClient("viewer")
		body := e.pageOK(viewer, path)
		lacks(t, body, path+"/approve", path+"/customer-block")
		tok := csrfOf(t, body)
		for _, action := range []string{"/approve", "/customer-block"} {
			if r, _ := e.post(viewer, path+action, url.Values{"csrf": {tok}, "blocked": {"1"}}); r.StatusCode != http.StatusForbidden {
				t.Fatalf("viewer %s: %d", action, r.StatusCode)
			}
		}

		op := e.roleClient("operator")
		body = e.pageOK(op, path)
		has(t, body, `action="`+path+`/approve"`, "Approve payment", `action="`+path+`/customer-block"`, "Block customer")

		r, body := e.post(op, path+"/customer-block", url.Values{"csrf": {csrfOf(t, body)}, "blocked": {"1"}})
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "Customer blocked") {
			t.Fatalf("block: %d\n%s", r.StatusCode, body)
		}
		has(t, body, "Blocked from paying: by an operator", "Unblock customer")
		if n := auditCount(t, db, "customer.block"); n != 1 {
			t.Fatalf("customer.block audit count = %d", n)
		}

		r, body = e.post(op, path+"/approve", url.Values{"csrf": {csrfOf(t, body)}})
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "Payment approved") {
			t.Fatalf("approve: %d\n%s", r.StatusCode, body)
		}
		lacks(t, body, "Approve payment")
		var status string
		_ = db.Read(ctx, func(q store.Querier) error {
			got, err := store.GetPayment(ctx, q, p.ID)
			status = got.Status
			return err
		})
		if status != "succeeded" || auditCount(t, db, "payment.approve") != 1 {
			t.Fatalf("after approve: %s, audit %d", status, auditCount(t, db, "payment.approve"))
		}

		r, _ = e.post(op, path+"/approve", url.Values{"csrf": {csrfOf(t, body)}})
		if r.StatusCode != http.StatusConflict {
			t.Fatalf("approved twice: %d", r.StatusCode)
		}
		r, body = e.post(op, path+"/customer-block", url.Values{"csrf": {csrfOf(t, e.pageOK(op, path))}, "blocked": {"0"}})
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "Customer unblocked") || strings.Contains(body, "Blocked from paying") {
			t.Fatalf("unblock: %d\n%s", r.StatusCode, body)
		}
	})
}

func TestPaymentCanBeTaggedFraudAndFiltered(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app := e.seedApp("alpha")
		p := e.seedPayment("pay_fraud", app.ID, "live", "succeeded", "ORD-FRAUD", 9950, e.clk.Now())
		e.seedPayment("pay_clean", app.ID, "live", "succeeded", "ORD-CLEAN", 9950, e.clk.Now())
		path := "/dashboard/payments/" + p.ID

		viewer := e.roleClient("viewer")
		body := e.pageOK(viewer, path)
		lacks(t, body, path+"/fraud")
		if r, _ := e.post(viewer, path+"/fraud", url.Values{"csrf": {csrfOf(t, body)}, "fraud": {"1"}}); r.StatusCode != http.StatusForbidden {
			t.Fatalf("viewer tag: %d", r.StatusCode)
		}

		op := e.roleClient("operator")
		r, body := e.post(op, path+"/fraud", url.Values{"csrf": {csrfOf(t, e.pageOK(op, path))}, "fraud": {"1"}})
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "Tagged as fraud") {
			t.Fatalf("tag: %d\n%s", r.StatusCode, body)
		}
		has(t, body, `risk-tag risk-tag-bad">Fraud</span>`, "Remove fraud tag")
		if n := auditCount(t, db, "payment.fraud_mark"); n != 1 {
			t.Fatalf("payment.fraud_mark audit count = %d", n)
		}
		// Tagging again changes nothing and records nothing.
		e.post(op, path+"/fraud", url.Values{"csrf": {csrfOf(t, body)}, "fraud": {"1"}})
		if n := auditCount(t, db, "payment.fraud_mark"); n != 1 {
			t.Fatalf("tagged twice: audit count = %d", n)
		}

		list := e.pageOK(viewer, "/dashboard/payments?tag=fraud")
		has(t, list, "pay_fraud", `<option value="fraud" selected>Fraud</option>`, `title="Tagged as fraud by an operator">Fraud</span>`)
		lacks(t, list, "pay_clean")
		has(t, e.pageOK(viewer, "/dashboard/payments"), "pay_fraud", "pay_clean")
		if r, _ := viewer.Get(e.srv.URL + "/dashboard/payments?tag=nope"); r.StatusCode != http.StatusBadRequest {
			t.Fatalf("unknown tag: %d", r.StatusCode)
		}

		r, body = e.post(op, path+"/fraud", url.Values{"csrf": {csrfOf(t, e.pageOK(op, path))}, "fraud": {"0"}})
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "Fraud tag removed") || auditCount(t, db, "payment.fraud_unmark") != 1 {
			t.Fatalf("untag: %d\n%s", r.StatusCode, body)
		}
		lacks(t, e.pageOK(viewer, "/dashboard/payments?tag=fraud"), "pay_fraud")
	})
}

// A checkout the buyer opened without trying a card is not an attempt.
func TestTriedAttemptsSkipsOpenedCheckouts(t *testing.T) {
	for name, tc := range map[string]struct {
		statuses []string
		want     int
	}{
		"opened only":       {[]string{"pending"}, 0},
		"created only":      {[]string{"created"}, 0},
		"declined":          {[]string{"failed"}, 1},
		"paid after opened": {[]string{"pending", "captured"}, 1},
		"held":              {[]string{"authorized"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var atts []store.Attempt
			for _, s := range tc.statuses {
				atts = append(atts, store.Attempt{Status: s})
			}
			if got := triedAttempts(atts); got != tc.want {
				t.Fatalf("triedAttempts(%v) = %d, want %d", tc.statuses, got, tc.want)
			}
		})
	}
}
