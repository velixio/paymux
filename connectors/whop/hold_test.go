package whop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// holdFake is a Whop API with one payment (pay_w1) and a set of payment rules.
type holdFake struct {
	mu      sync.Mutex
	status  string // payment status, e.g. "authorized"
	sub     string // payment substatus
	autoAt  string
	expires string
	force   map[string]int // "METHOD /path" -> forced HTTP status (0 = apply)
	rules   []map[string]any
	calls   []string
	bodies  map[string][]byte
	hdr     map[string]http.Header
	queries []string
}

func newHoldFake() *holdFake {
	return &holdFake{status: "authorized", sub: "requires_capture", autoAt: "2026-10-19T12:00:00Z", force: map[string]int{},
		bodies: map[string][]byte{}, hdr: map[string]http.Header{}}
}

func (f *holdFake) payment() map[string]any {
	p := map[string]any{"id": "pay_w1", "status": f.status, "substatus": f.sub, "total": 4.99, "currency": "usd",
		"checkout_configuration_id": "ch_1", "refunded_amount": 0, "payment_method_type": "card",
		"metadata": map[string]string{"ref": "pay_ref_01"}, "created_at": "2026-10-17T11:59:00Z"}
	if f.autoAt != "" {
		p["auto_capture_at"] = f.autoAt
	}
	if f.expires != "" {
		p["capture_expires_at"] = f.expires
	}
	return p
}

func (f *holdFake) rule(id string) map[string]any {
	for _, r := range f.rules {
		if r["id"] == id {
			return r
		}
	}
	return nil
}

func (f *holdFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, key)
	f.bodies[key], f.hdr[key] = b, r.Header.Clone()
	refusal := map[string]any{"error": map[string]any{"message": "not eligible"}}
	if code := f.force[key]; code != 0 {
		write(w, code, refusal)
		return
	}
	switch {
	case key == "GET /api/v1/payments/pay_w1":
		write(w, 200, f.payment())
	case key == "POST /api/v1/payments/pay_w1/capture":
		f.status, f.sub = "paid", "succeeded"
		// Whop answers a payment_status object here, with no amounts.
		write(w, 200, map[string]any{"id": "pay_w1", "object": "payment_status", "status": "succeeded"})
	case key == "POST /api/v1/payments/pay_w1/void":
		f.status, f.sub = "void", "canceled"
		write(w, 200, f.payment())
	case key == "GET /api/v1/payment_rules":
		f.queries = append(f.queries, r.URL.RawQuery)
		var d []any
		for _, rl := range f.rules {
			if rl["status"] == r.URL.Query().Get("status") && rl["action"] == r.URL.Query().Get("action") {
				d = append(d, rl)
			}
		}
		write(w, 200, map[string]any{"data": d, "page_info": map[string]any{"has_next_page": false}})
	case key == "POST /api/v1/payment_rules":
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		in["id"], in["status"] = "prule_new", "active"
		f.rules = append(f.rules, in)
		write(w, 201, in)
	case strings.HasPrefix(r.URL.Path, "/api/v1/payment_rules/"):
		id, verb, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/payment_rules/"), "/")
		rl := f.rule(id)
		switch {
		case rl == nil:
			write(w, 404, refusal)
		case r.Method == "GET":
			write(w, 200, rl)
		case verb == "activate" || verb == "deactivate":
			rl["status"] = map[string]string{"activate": "active", "deactivate": "inactive"}[verb]
			write(w, 200, rl)
		default:
			write(w, 404, refusal)
		}
	default:
		write(w, 404, refusal)
	}
}

func newHoldConn(t *testing.T, f http.Handler) connector.Connector {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(testConfig, connectortest.NewDeps(srv, time.Unix(nowUnix, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var holdRef = connector.PaymentRef{ProviderPaymentID: "pay_w1"}

func TestCapabilityAndInterfaces(t *testing.T) {
	c := newHoldConn(t, newHoldFake())
	if !c.Info().Has(connector.CapCapture) {
		t.Error("CapCapture not declared")
	}
	if _, ok := c.(connector.Capturer); !ok {
		t.Error("not a Capturer")
	}
	if _, ok := c.(connector.HoldManager); !ok {
		t.Error("not a HoldManager")
	}
}

func TestHeldPaymentSnapshot(t *testing.T) {
	f := newHoldFake()
	f.expires = "2026-10-24T12:00:00Z"
	s, err := newHoldConn(t, f).FetchPayment(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentAuthorized || s.RawStatus != "requires_capture" || s.Amount != 499 {
		t.Fatalf("snapshot %+v err %v", s, err)
	}
	if want := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC).UnixMilli(); s.CaptureBy != want {
		t.Errorf("CaptureBy = %d, want auto_capture_at %d", s.CaptureBy, want)
	}
	// Without auto_capture_at the expiry of the authorization is the deadline.
	f.autoAt = ""
	s, _ = newHoldConn(t, f).FetchPayment(context.Background(), holdRef)
	if want := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC).UnixMilli(); s.CaptureBy != want {
		t.Errorf("CaptureBy = %d, want capture_expires_at %d", s.CaptureBy, want)
	}
}

func TestMapPaymentStatusHolds(t *testing.T) {
	for _, c := range []struct {
		status, sub string
		want        connector.PaymentStatus
	}{
		{"authorized", "requires_capture", connector.PaymentAuthorized},
		{"authorized", "", connector.PaymentAuthorized},
		{"", "requires_capture", connector.PaymentAuthorized},
		{"void", "canceled", connector.PaymentCanceled},
		{"void", "", connector.PaymentCanceled},
		{"paid", "succeeded", connector.PaymentSucceeded},
		{"failed", "failed", connector.PaymentFailed},
	} {
		if got := mapPaymentStatus(c.status, c.sub); got != c.want {
			t.Errorf("%s/%s = %s, want %s", c.status, c.sub, got, c.want)
		}
	}
	// Only a payment that is still held has a CaptureBy.
	s, _ := (paymentEntity{Status: "paid", Substatus: "succeeded", Currency: "usd", Total: "1", AutoCaptureAt: "2026-10-19T12:00:00Z"}).snapshot()
	if s.CaptureBy != 0 {
		t.Errorf("CaptureBy on a captured payment = %d", s.CaptureBy)
	}
}

func TestRankPrefersHeldOverPending(t *testing.T) {
	held := paymentEntity{Status: "authorized", Substatus: "requires_capture"}
	for name, p := range map[string]paymentEntity{
		"pending": {Status: "open", Substatus: "pending"}, "draft": {Status: "draft", Substatus: "draft"}, "failed": {Status: "failed", Substatus: "failed"},
	} {
		if rank(held) <= rank(p) {
			t.Errorf("held does not outrank %s", name)
		}
	}
	if rank(paymentEntity{Status: "paid", Substatus: "succeeded"}) <= rank(held) {
		t.Error("a captured payment must outrank a held one")
	}
}

func TestFetchByCheckoutFindsHeldPayment(t *testing.T) {
	c := newHoldConn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held := map[string]any{"id": "pay_h", "status": "authorized", "substatus": "requires_capture", "total": 4.99, "currency": "usd",
			"checkout_configuration_id": "ch_1", "auto_capture_at": "2026-10-19T12:00:00Z"}
		failed := map[string]any{"id": "pay_f", "status": "failed", "substatus": "failed", "total": 4.99, "currency": "usd", "checkout_configuration_id": "ch_1"}
		write(w, 200, map[string]any{"data": []any{failed, held}})
	}))
	s, err := c.FetchPayment(context.Background(), connector.PaymentRef{ProviderOrderID: "ch_1"})
	if err != nil || s.ProviderPaymentID != "pay_h" || s.Status != connector.PaymentAuthorized {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestCapture(t *testing.T) {
	f := newHoldFake()
	s, err := newHoldConn(t, f).(connector.Capturer).Capture(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentSucceeded || s.Amount != 499 {
		t.Fatalf("snapshot %+v err %v", s, err)
	}
	const key = "POST /api/v1/payments/pay_w1/capture"
	first := f.hdr[key].Get("Idempotency-Key")
	if !strings.HasPrefix(first, "paymux-capture-pay_w1-") || len(first) <= len("paymux-capture-pay_w1-") {
		t.Errorf("Idempotency-Key = %q", first)
	}
	// Whop replays the stored answer of a key it has seen: a later try must not
	// reuse the key of a refused one.
	f.status, f.sub = "authorized", "requires_capture"
	if _, err := newHoldConn(t, f).(connector.Capturer).Capture(context.Background(), holdRef); err != nil {
		t.Fatal(err)
	}
	if again := f.hdr[key].Get("Idempotency-Key"); again == first {
		t.Errorf("a second capture reused Idempotency-Key %q", again)
	}
	if v := f.hdr[key].Get("Api-Version-Date"); v != apiVersionDate {
		t.Errorf("Api-Version-Date = %q", v)
	}
	if body := string(f.bodies[key]); body != "{}" {
		t.Errorf("capture body = %q (the amount defaults to the total)", body)
	}
}

func TestCaptureNeedsPaymentID(t *testing.T) {
	c := newHoldConn(t, newHoldFake()).(connector.Capturer)
	if _, err := c.Capture(context.Background(), connector.PaymentRef{ProviderOrderID: "ch_1"}); err == nil {
		t.Fatal("want an error")
	}
}

func TestCaptureConflictIsFineWhenAlreadyCaptured(t *testing.T) {
	f := newHoldFake()
	f.status, f.sub = "paid", "succeeded"
	f.force["POST /api/v1/payments/pay_w1/capture"] = 409
	s, err := newHoldConn(t, f).(connector.Capturer).Capture(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentSucceeded {
		t.Fatalf("snapshot %+v err %v", s, err)
	}
}

func TestCaptureConflictOfAVoidedPaymentIsAnError(t *testing.T) {
	f := newHoldFake()
	f.status, f.sub = "void", "canceled"
	f.force["POST /api/v1/payments/pay_w1/capture"] = 409
	_, err := newHoldConn(t, f).(connector.Capturer).Capture(context.Background(), holdRef)
	if !errors.Is(err, connector.ErrRejected) {
		t.Fatalf("err = %v, want ErrRejected", err)
	}
}

func TestVoid(t *testing.T) {
	f := newHoldFake()
	s, err := newHoldConn(t, f).(connector.Capturer).Void(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentCanceled || s.CaptureBy != 0 {
		t.Fatalf("snapshot %+v err %v", s, err)
	}
	const key = "POST /api/v1/payments/pay_w1/void"
	if k := f.hdr[key].Get("Idempotency-Key"); !strings.HasPrefix(k, "paymux-void-pay_w1-") {
		t.Errorf("Idempotency-Key = %q", k)
	}
	if len(f.bodies[key]) != 0 {
		t.Errorf("void body = %q", f.bodies[key])
	}
}

func TestVoidConflictIsFineWhenAlreadyVoided(t *testing.T) {
	f := newHoldFake()
	f.status, f.sub = "void", "canceled"
	f.force["POST /api/v1/payments/pay_w1/void"] = 409
	s, err := newHoldConn(t, f).(connector.Capturer).Void(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentCanceled {
		t.Fatalf("snapshot %+v err %v", s, err)
	}
}

func TestVoidConflictOfACapturedPaymentIsAnError(t *testing.T) {
	f := newHoldFake()
	f.status, f.sub = "paid", "succeeded"
	f.force["POST /api/v1/payments/pay_w1/void"] = 409
	if _, err := newHoldConn(t, f).(connector.Capturer).Void(context.Background(), holdRef); !errors.Is(err, connector.ErrRejected) {
		t.Fatalf("err = %v, want ErrRejected", err)
	}
}

func TestVoidKeepsAnUnconfirmedReleaseAuthorized(t *testing.T) {
	// Some processors confirm the release later: the payment still reads
	// authorized until payment.canceled follows.
	c := newHoldConn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]any{"id": "pay_w1", "status": "authorized", "substatus": "requires_capture", "total": 4.99, "currency": "usd"})
	}))
	s, err := c.(connector.Capturer).Void(context.Background(), holdRef)
	if err != nil || s.Status != connector.PaymentAuthorized {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestParseHoldWebhooks(t *testing.T) {
	c := newConn(t, newFake(""))
	ns, err := c.ParseWebhook(context.Background(), webhook(t, "payment_authorized", "msg_2Hold", []byte(testSecret), nowUnix))
	if err != nil || len(ns) != 1 {
		t.Fatalf("%v %v", ns, err)
	}
	p := ns[0].Payment
	if ns[0].Kind != connector.NotifyPayment || ns[0].EventType != "payment.authorized" || p.Status != connector.PaymentAuthorized ||
		p.ProviderRef != "pay_ref_01" || p.Amount != 499 || p.CaptureBy != time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC).UnixMilli() {
		t.Errorf("authorized = %+v", ns[0])
	}
	ns, err = c.ParseWebhook(context.Background(), webhook(t, "payment_canceled", "msg_2Rel", []byte(testSecret), nowUnix))
	if err != nil || len(ns) != 1 {
		t.Fatalf("%v %v", ns, err)
	}
	if p := ns[0].Payment; ns[0].EventType != "payment.canceled" || p.Status != connector.PaymentCanceled || p.CaptureBy != 0 {
		t.Errorf("canceled = %+v", ns[0])
	}
	for _, ev := range []string{"payment.authorized", "payment.canceled"} {
		found := false
		for _, e := range whopWebhookEvents {
			found = found || e == ev
		}
		if !found {
			t.Errorf("%s is not subscribed", ev)
		}
	}
}

func ruleOf(id, status string, meta map[string]string) map[string]any {
	return map[string]any{"id": id, "name": "x", "action": "review", "status": status, "metadata": meta}
}

func TestSetHoldCreatesTheRule(t *testing.T) {
	f := newHoldFake()
	// Someone's own rule, and a review rule that is not Paymux's: untouched.
	f.rules = []map[string]any{ruleOf("prule_own", "active", map[string]string{}), ruleOf("prule_other", "active", map[string]string{"paymux": "other"})}
	c := newHoldConn(t, f).(connector.HoldManager)
	st, err := c.SetHold(context.Background(), true)
	if err != nil || !st.On || !strings.Contains(st.Detail, "prule_new") {
		t.Fatalf("%+v %v", st, err)
	}
	var in struct {
		AccountID  string `json:"account_id"`
		Name       string `json:"name"`
		Action     string `json:"action"`
		Conditions struct {
			All []struct {
				Field    string  `json:"field"`
				Operator string  `json:"operator"`
				Value    float64 `json:"value"`
			} `json:"all"`
		} `json:"conditions"`
		Metadata map[string]string `json:"metadata"`
	}
	body := f.bodies["POST /api/v1/payment_rules"]
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	if in.AccountID != "biz_1" || in.Name != "Paymux: hold for review" || in.Action != "review" || in.Metadata["paymux"] != "hold" ||
		len(in.Conditions.All) != 1 || in.Conditions.All[0].Field != "amount_in_usd" || in.Conditions.All[0].Operator != "gte" ||
		in.Conditions.All[0].Value != 0 || !strings.Contains(string(body), `"value":0`) {
		t.Errorf("create body = %s", body)
	}
	for _, id := range []string{"prule_own", "prule_other"} {
		if f.rule(id)["status"] != "active" {
			t.Errorf("%s was changed", id)
		}
	}
	// Turning it on again writes nothing.
	f.calls = nil
	if st, err = c.SetHold(context.Background(), true); err != nil || !st.On {
		t.Fatalf("%+v %v", st, err)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("second SetHold(true) wrote: %s", call)
		}
	}
}

func TestSetHoldReactivatesTheRule(t *testing.T) {
	f := newHoldFake()
	f.rules = []map[string]any{ruleOf("prule_p", "inactive", map[string]string{"paymux": "hold"})}
	st, err := newHoldConn(t, f).(connector.HoldManager).SetHold(context.Background(), true)
	if err != nil || !st.On || !strings.Contains(st.Detail, "prule_p") {
		t.Fatalf("%+v %v", st, err)
	}
	if f.rule("prule_p")["status"] != "active" || len(f.rules) != 1 {
		t.Errorf("rules = %+v", f.rules)
	}
}

func TestSetHoldDeactivates(t *testing.T) {
	f := newHoldFake()
	f.rules = []map[string]any{ruleOf("prule_p", "active", map[string]string{"paymux": "hold"}), ruleOf("prule_own", "active", nil)}
	st, err := newHoldConn(t, f).(connector.HoldManager).SetHold(context.Background(), false)
	if err != nil || st.On {
		t.Fatalf("%+v %v", st, err)
	}
	if f.rule("prule_p")["status"] != "inactive" || f.rule("prule_own")["status"] != "active" {
		t.Errorf("rules = %+v", f.rules)
	}
	// Off when there is no rule at all is no error and creates nothing.
	f2 := newHoldFake()
	if st, err = newHoldConn(t, f2).(connector.HoldManager).SetHold(context.Background(), false); err != nil || st.On || len(f2.rules) != 0 {
		t.Fatalf("%+v %v %v", st, err, f2.rules)
	}
}

func TestSetHoldKeepsExactlyOneActiveRule(t *testing.T) {
	f := newHoldFake()
	f.rules = []map[string]any{ruleOf("prule_a", "active", map[string]string{"paymux": "hold"}), ruleOf("prule_b", "active", map[string]string{"paymux": "hold"})}
	if _, err := newHoldConn(t, f).(connector.HoldManager).SetHold(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if f.rule("prule_a")["status"] != "active" || f.rule("prule_b")["status"] != "inactive" {
		t.Errorf("rules = %+v", f.rules)
	}
}

func TestSetHoldConflicts(t *testing.T) {
	// A 409 on a rule that is still inactive is an error.
	f := newHoldFake()
	f.rules = []map[string]any{ruleOf("prule_p", "inactive", map[string]string{"paymux": "hold"})}
	f.force["POST /api/v1/payment_rules/prule_p/activate"] = 409
	if _, err := newHoldConn(t, f).(connector.HoldManager).SetHold(context.Background(), true); err == nil {
		t.Fatal("a 409 on a rule that is still inactive must be an error")
	}
	// A 409 because someone just activated it is the state asked for.
	c := newHoldConn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/payment_rules":
			var d []any
			if r.URL.Query().Get("status") == "inactive" {
				d = append(d, ruleOf("prule_p", "inactive", map[string]string{"paymux": "hold"}))
			}
			write(w, 200, map[string]any{"data": d})
		case "POST /api/v1/payment_rules/prule_p/activate":
			write(w, 409, map[string]any{"error": map[string]any{"message": "already active"}})
		case "GET /api/v1/payment_rules/prule_p":
			write(w, 200, ruleOf("prule_p", "active", map[string]string{"paymux": "hold"}))
		}
	}))
	if st, err := c.(connector.HoldManager).SetHold(context.Background(), true); err != nil || !st.On {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestHoldState(t *testing.T) {
	f := newHoldFake()
	c := newHoldConn(t, f).(connector.HoldManager)
	st, err := c.HoldState(context.Background())
	if err != nil || st.On || st.Detail == "" {
		t.Fatalf("no rule: %+v %v", st, err)
	}
	f.rules = []map[string]any{ruleOf("prule_p", "inactive", map[string]string{"paymux": "hold"})}
	if st, err = c.HoldState(context.Background()); err != nil || st.On || !strings.Contains(st.Detail, "prule_p") {
		t.Fatalf("inactive: %+v %v", st, err)
	}
	f.rules[0]["status"] = "active"
	if st, err = c.HoldState(context.Background()); err != nil || !st.On || !strings.Contains(st.Detail, "prule_p") {
		t.Fatalf("active: %+v %v", st, err)
	}
	// A deleted rule is not a hold.
	f.rules[0]["status"] = "deleted"
	if st, _ = c.HoldState(context.Background()); st.On {
		t.Fatalf("deleted: %+v", st)
	}
	// Reads are scoped to the company.
	if len(f.queries) == 0 || !strings.Contains(f.queries[0], "account_id=biz_1") {
		t.Errorf("queries = %v", f.queries)
	}
}
