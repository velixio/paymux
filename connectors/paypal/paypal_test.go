package paypal

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

const (
	testRef   = "ref01"
	testOrder = "5O190127TN364715T"
	testCap   = "3C679366HH908993F"
	testRfd   = "1JU08902781691411"
	hookID    = "0EH40505U7160970P"
	certURL   = "https://api.sandbox.paypal.com/v1/notifications/certs/CERT-1"
)

var (
	ctx        = context.Background()
	testNow    = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	testConfig = json.RawMessage(`{"client_id":"cid","client_secret":"sec","webhook_secret":"` + hookID + `","sandbox":true}`)
	signer     = newKey()
	stranger   = newKey()
	certPEM    = selfSigned(signer, testNow.Add(-time.Hour), testNow.Add(24*time.Hour))
)

func newKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

func selfSigned(k *rsa.PrivateKey, from, to time.Time) []byte {
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: from, NotAfter: to}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func hook(body string, k *rsa.PrivateKey, at time.Time) connector.WebhookRequest {
	ts := at.UTC().Format(time.RFC3339)
	sum := sha256.Sum256(fmt.Appendf(nil, "tid|%s|%s|%d", ts, hookID, crc32.ChecksumIEEE([]byte(body))))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return connector.WebhookRequest{Method: "POST", Body: []byte(body), ReceivedAt: testNow.UnixMilli(), Headers: map[string][]string{
		"Paypal-Transmission-Id": {"tid"}, "Paypal-Transmission-Time": {ts}, "Paypal-Cert-Url": {certURL}, "Paypal-Auth-Algo": {"SHA256withRSA"},
		"Paypal-Transmission-Sig": {base64.StdEncoding.EncodeToString(sig)}}}
}

// fake is a PayPal that answers "METHOD /path" from routes and records calls.
type fake struct {
	mu     sync.Mutex
	routes map[string]string // "GET /v2/..." -> "status body"
	calls  []string
	bodies map[string]string
	header map[string]http.Header
	token  int // status of the token call, 0: 200
}

func (f *fake) set(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routes == nil {
		f.routes = map[string]string{}
	}
	f.routes[route] = fmt.Sprintf("%d %s", status, body)
}

func (f *fake) count(route string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == route {
			n++
		}
	}
	return
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/oauth2/token" {
		id, sec, _ := r.BasicAuth()
		if f.token != 0 || id != "cid" || sec != "sec" {
			w.WriteHeader(max(f.token, 401))
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"Client Authentication failed"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"tok","token_type":"Bearer","expires_in":31668}`)
		return
	}
	key := r.Method + " " + r.URL.Path
	b, _ := io.ReadAll(r.Body)
	if f.bodies == nil {
		f.bodies, f.header = map[string]string{}, map[string]http.Header{}
	}
	f.calls, f.bodies[key], f.header[key] = append(f.calls, key), string(b), r.Header.Clone()
	ans, ok := f.routes[key]
	if !ok {
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"name":"RESOURCE_NOT_FOUND","message":"no such thing","details":[{"issue":"INVALID_RESOURCE_ID"}]}`)
		return
	}
	var status int
	_, _ = fmt.Sscanf(ans, "%d", &status)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, ans[4:])
}

func build(t testing.TB, h http.Handler) (*paypal, connector.Deps) {
	t.Helper()
	var srv *httptest.Server
	if h != nil {
		srv = httptest.NewServer(h)
		t.Cleanup(srv.Close)
	}
	deps := connectortest.NewDeps(srv, testNow)
	c, err := New(testConfig, deps)
	if err != nil {
		t.Fatal(err)
	}
	return c.(*paypal), deps
}

func captureJSON(status, reason string) string {
	return fmt.Sprintf(`{"id":%q,"status":%q,"status_details":{"reason":%q},"amount":{"currency_code":"GBP","value":"58.50"},"custom_id":%q,
		"seller_receivable_breakdown":{"gross_amount":{"currency_code":"GBP","value":"58.50"},"paypal_fee":{"currency_code":"GBP","value":"2.87"},"net_amount":{"currency_code":"GBP","value":"55.63"}},
		"supplementary_data":{"related_ids":{"order_id":%q}},"create_time":"2026-12-29T11:00:00Z"}`, testCap, status, reason, testRef, testOrder)
}

func orderJSON(status, ref, captures, refunds string) string {
	return fmt.Sprintf(`{"id":%q,"status":%q,"purchase_units":[{"reference_id":"default","custom_id":%q,"amount":{"currency_code":"GBP","value":"58.50"},
		"payments":{"captures":[%s],"refunds":[%s]}}],"create_time":"2026-12-29T10:59:00Z",
		"links":[{"rel":"payer-action","href":"https://www.sandbox.paypal.com/checkoutnow?token=%s"}]}`, testOrder, status, ref, captures, refunds, testOrder)
}

func refundJSON(status, value, customID string) string {
	return fmt.Sprintf(`{"id":%q,"status":%q,"amount":{"currency_code":"GBP","value":%q},"custom_id":%q,
		"seller_payable_breakdown":{"paypal_fee":{"currency_code":"GBP","value":"0.40"}},"create_time":"2026-12-29T11:30:00Z",
		"links":[{"rel":"self","href":"https://api-m.sandbox.paypal.com/v2/payments/refunds/%s"},{"rel":"up","href":"https://api-m.sandbox.paypal.com/v2/payments/captures/%s"}]}`,
		testRfd, status, value, customID, testRfd, testCap)
}

const (
	getOrder   = "GET /v2/checkout/orders/" + testOrder
	doCapture  = "POST /v2/checkout/orders/" + testOrder + "/capture"
	getCapture = "GET /v2/payments/captures/" + testCap
	doRefund   = "POST /v2/payments/captures/" + testCap + "/refund"
	getRefund  = "GET /v2/payments/refunds/" + testRfd
)

func answering(route string, body string) *fake {
	f := &fake{}
	f.set(route, 200, body)
	return f
}

func event(typ, resource string) string {
	return fmt.Sprintf(`{"id":"WH-1","event_type":%q,"create_time":"2026-12-29T11:00:01Z","resource":%s}`, typ, resource)
}

var checkoutReq = connector.CheckoutRequest{PaymentID: "pay_1", AttemptID: "att_1", ProviderRef: testRef, Amount: 5850, Currency: "GBP", Description: "Annual plan"}

func TestConformance(t *testing.T) {
	var statuses []connectortest.StatusCase
	for raw, want := range map[string]connector.PaymentStatus{"CREATED": connector.PaymentRequiresAction, "SAVED": connector.PaymentRequiresAction,
		"PAYER_ACTION_REQUIRED": connector.PaymentRequiresAction, "VOIDED": connector.PaymentCanceled, "SOMETHING_NEW": connector.PaymentRequiresAction} {
		statuses = append(statuses, connectortest.StatusCase{Raw: raw, Want: want, WantAmount: 5850, Handler: answering(getOrder, orderJSON(raw, testRef, "", ""))})
	}
	for raw, want := range map[string]connector.PaymentStatus{"COMPLETED": connector.PaymentSucceeded, "PARTIALLY_REFUNDED": connector.PaymentSucceeded,
		"REFUNDED": connector.PaymentSucceeded, "PENDING": connector.PaymentProcessing, "DECLINED": connector.PaymentFailed, "FAILED": connector.PaymentFailed,
		"NEW_STATUS": connector.PaymentProcessing} {
		statuses = append(statuses, connectortest.StatusCase{Raw: raw, Want: want, WantAmount: 5850,
			Handler: answering(getOrder, orderJSON("COMPLETED", testRef, captureJSON(raw, ""), ""))})
	}
	body := event("PAYMENT.CAPTURE.COMPLETED", captureJSON("COMPLETED", ""))
	stale := hook(body, signer, testNow.Add(-5*24*time.Hour))
	ok := &fake{}
	ok.set("POST /v2/checkout/orders", 201, orderJSON("PAYER_ACTION_REQUIRED", testRef, "", ""))
	connectortest.Run(t, func(cfg json.RawMessage, deps connector.Deps) (connector.Connector, error) {
		if err := deps.KV.Set(ctx, "paypal:cert:"+certURL, certPEM, 0); err != nil {
			return nil, err
		}
		return New(cfg, deps)
	}, connectortest.Fixtures{Config: testConfig, Now: testNow, Ref: connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder}, Statuses: statuses,
		Webhooks: connectortest.WebhookFixtures{Valid: hook(body, signer, testNow), WrongSecret: hook(body, stranger, testNow), Stale: &stale,
			SignatureHeaders: []string{"paypal-transmission-id", "paypal-transmission-time", "paypal-transmission-sig", "paypal-cert-url", "paypal-auth-algo"}},
		Return: &connectortest.ReturnFixtures{
			Valid:    connector.ReturnRequest{ProviderRef: testRef, Query: map[string][]string{"token": {testOrder}, "PayerID": {"X"}}},
			Tampered: connector.ReturnRequest{ProviderRef: testRef, Query: map[string][]string{"token": {"../x"}}},
			Want:     connector.ReturnResult{ProviderRef: testRef, ProviderOrderID: testOrder}},
		Checkout: checkoutReq, CheckoutHandler: ok, ConnectionOK: &fake{}, ConnectionRejected: &fake{token: 401}})
}

func TestDecodeFailuresAreRecorded(t *testing.T) {
	connectortest.RecordsDecodeFailures(t, New, testConfig, func(ctx context.Context, c connector.Connector) error {
		_, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder})
		return err
	})
}

func TestCheckoutCreatesOneOrderPerAttempt(t *testing.T) {
	f := &fake{}
	f.set("POST /v2/checkout/orders", 201, orderJSON("PAYER_ACTION_REQUIRED", testRef, "", ""))
	c, _ := build(t, f)
	res, err := c.CreateCheckout(ctx, checkoutReq)
	if err != nil || res.ProviderOrderID != testOrder || res.NextAction.URL != "https://www.sandbox.paypal.com/checkoutnow?token="+testOrder {
		t.Fatalf("%+v %v", res, err)
	}
	const route = "POST /v2/checkout/orders"
	if got := f.header[route].Get("PayPal-Request-Id"); got != testRef {
		t.Errorf("request id %q", got)
	}
	for _, want := range []string{`"intent":"CAPTURE"`, `"value":"58.50"`, `"custom_id":"ref01"`, `"invoice_id":"ref01"`, `"NO_SHIPPING"`, `"PAY_NOW"`} {
		if !strings.Contains(f.bodies[route], want) {
			t.Errorf("order lacks %s: %s", want, f.bodies[route])
		}
	}
	for _, cur := range []string{"INR", "HUF", "TWD"} {
		req := checkoutReq
		req.Currency = cur
		if _, err := c.CreateCheckout(ctx, req); err == nil {
			t.Errorf("%s was accepted", cur)
		}
	}
	if n := f.count(route); n != 1 {
		t.Errorf("%d orders made", n)
	}
}

var fullRef = connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder}

func TestApprovedOrderIsCaptured(t *testing.T) {
	f := answering(getOrder, orderJSON("APPROVED", testRef, "", ""))
	f.set(doCapture, 201, orderJSON("COMPLETED", testRef, captureJSON("COMPLETED", ""), ""))
	c, _ := build(t, f)
	s, err := c.FetchPayment(ctx, fullRef)
	if err != nil || s.Status != connector.PaymentSucceeded || s.ProviderPaymentID != testCap || s.Amount != 5850 || s.Fee != 287 || s.Net != 5563 {
		t.Fatalf("%+v %v", s, err)
	}
}

// Capturing takes money: an order that is not this attempt's, that the caller
// cannot name, or that was closed must be left alone.
func TestApprovedOrderIsNotCapturedUnlessItIsOursAndOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		ref    connector.PaymentRef
		closed bool
		want   error
	}{
		"another reference": {ref: connector.PaymentRef{ProviderRef: "other", ProviderOrderID: testOrder}, want: connector.ErrNotFound},
		"no reference":      {ref: connector.PaymentRef{ProviderOrderID: testOrder}},
		"closed":            {ref: fullRef, closed: true},
		"payment closed":    {ref: connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder, Closed: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := answering(getOrder, orderJSON("APPROVED", testRef, "", ""))
			f.set(doCapture, 201, orderJSON("COMPLETED", testRef, captureJSON("COMPLETED", ""), ""))
			c, _ := build(t, f)
			if tc.closed {
				if err := c.CloseCheckout(ctx, fullRef); err != nil {
					t.Fatal(err)
				}
			}
			s, err := c.FetchPayment(ctx, tc.ref)
			if !errors.Is(err, tc.want) || err == nil && s.Status != connector.PaymentRequiresAction {
				t.Errorf("%+v %v", s, err)
			}
			if n := f.count(doCapture); n != 0 {
				t.Errorf("captured %d times", n)
			}
		})
	}
}

func issueJSON(issue string) string {
	return fmt.Sprintf(`{"name":"UNPROCESSABLE_ENTITY","message":"refused","debug_id":"d1","details":[{"issue":%q,"description":"why"}]}`, issue)
}

// The attempt keeps the id of a declined capture. When the buyer then approves the
// same order with another card, that approval has to be captured.
func TestAnOrderApprovedAgainAfterADeclineIsCaptured(t *testing.T) {
	ref := connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder, ProviderPaymentID: testCap}
	f := answering(getCapture, captureJSON("DECLINED", ""))
	c, _ := build(t, f)
	if s, err := c.FetchPayment(ctx, ref); err != nil || s.Status != connector.PaymentFailed {
		t.Errorf("order gone: %+v %v", s, err)
	}
	f.set(getOrder, 200, orderJSON("APPROVED", testRef, captureJSON("DECLINED", ""), ""))
	paid := strings.ReplaceAll(captureJSON("COMPLETED", ""), testCap, "8AB")
	f.set(doCapture, 201, orderJSON("COMPLETED", testRef, captureJSON("DECLINED", "")+","+paid, ""))
	if s, err := c.FetchPayment(ctx, ref); err != nil || s.Status != connector.PaymentSucceeded || s.ProviderPaymentID != "8AB" {
		t.Errorf("approved again: %+v %v", s, err)
	}
	if n := f.count(doCapture); n != 1 {
		t.Errorf("captured %d times", n)
	}
}

func TestCaptureRefusals(t *testing.T) {
	t.Run("declined: the buyer may try again", func(t *testing.T) {
		f := answering(getOrder, orderJSON("APPROVED", testRef, "", ""))
		f.set(doCapture, 422, issueJSON("INSTRUMENT_DECLINED"))
		c, _ := build(t, f)
		s, err := c.FetchPayment(ctx, fullRef)
		if err != nil || s.Status != connector.PaymentRequiresAction || s.ErrorCode != "INSTRUMENT_DECLINED" || s.ErrorMessage != "why" || s.TryID == "" {
			t.Fatalf("%+v %v", s, err)
		}
	})
	t.Run("in progress: asked again later", func(t *testing.T) {
		f := answering(getOrder, orderJSON("APPROVED", testRef, "", ""))
		f.set(doCapture, 422, issueJSON("ORDER_COMPLETION_IN_PROGRESS"))
		c, _ := build(t, f)
		if _, err := c.FetchPayment(ctx, fullRef); !errors.Is(err, connector.ErrTemporary) {
			t.Fatal(err)
		}
	})
	t.Run("already captured: read again", func(t *testing.T) {
		f := &fake{}
		f.set(doCapture, 422, issueJSON("ORDER_ALREADY_CAPTURED"))
		n := 0
		c, _ := build(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method+" "+r.URL.Path == getOrder {
				if n++; n == 1 {
					f.set(getOrder, 200, orderJSON("APPROVED", testRef, "", ""))
				} else {
					f.set(getOrder, 200, orderJSON("COMPLETED", testRef, captureJSON("COMPLETED", ""), ""))
				}
			}
			f.ServeHTTP(w, r)
		}))
		s, err := c.FetchPayment(ctx, fullRef)
		if err != nil || s.Status != connector.PaymentSucceeded || s.ProviderPaymentID != testCap {
			t.Fatalf("%+v %v", s, err)
		}
	})
}

func TestPendingCaptureSaysWhy(t *testing.T) {
	c, _ := build(t, answering(getCapture, captureJSON("PENDING", "PENDING_REVIEW")))
	s, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderRef: testRef, ProviderOrderID: testOrder, ProviderPaymentID: testCap})
	if err != nil || s.Status != connector.PaymentProcessing || s.RawStatus != "PENDING/PENDING_REVIEW" || s.ErrorCode != "" {
		t.Fatalf("%+v %v", s, err)
	}
	for _, ref := range []connector.PaymentRef{{ProviderRef: "other", ProviderPaymentID: testCap}, {ProviderRef: testRef, ProviderOrderID: "OTHER1", ProviderPaymentID: testCap}} {
		if _, err := c.FetchPayment(ctx, ref); !errors.Is(err, connector.ErrNotFound) {
			t.Errorf("%+v: %v", ref, err)
		}
	}
}

func TestRefunds(t *testing.T) {
	req := connector.RefundRequest{ProviderRef: "rf1", ProviderPaymentID: testCap, Amount: 1000, Currency: "GBP", Reason: "asked"}
	f := &fake{}
	f.set(doRefund, 201, refundJSON("COMPLETED", "10.00", "rf1"))
	f.set(getRefund, 200, refundJSON("COMPLETED", "10.00", "rf1"))
	f.set(getCapture, 200, captureJSON("PARTIALLY_REFUNDED", ""))
	f.set(getOrder, 200, orderJSON("COMPLETED", testRef, captureJSON("PARTIALLY_REFUNDED", ""), refundJSON("COMPLETED", "10.00", "rf1")))
	c, _ := build(t, f)
	want := connector.RefundSnapshot{ProviderRef: "rf1", ProviderRefundID: testRfd, ProviderPaymentID: testCap, Status: connector.RefundSucceeded,
		RawStatus: "COMPLETED", Amount: 1000, Currency: "GBP", CreatedAt: time.Date(2026, 12, 29, 11, 30, 0, 0, time.UTC).UnixMilli()}
	if got, err := c.Refund(ctx, req); err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}
	if got := f.header[doRefund].Get("PayPal-Request-Id"); got != "rf1" {
		t.Errorf("request id %q", got)
	}
	// By id, and by our reference when the answer was lost.
	for _, ref := range []connector.RefundRef{{ProviderRefundID: testRfd, ProviderPaymentID: testCap}, {ProviderRef: "rf1", ProviderPaymentID: testCap}} {
		if got, err := c.FetchRefund(ctx, ref); err != nil || got != want {
			t.Errorf("%+v: %+v %v", ref, got, err)
		}
	}
	if _, err := c.FetchRefund(ctx, connector.RefundRef{ProviderRef: "rf2", ProviderPaymentID: testCap}); !errors.Is(err, connector.ErrNotFound) {
		t.Errorf("unknown refund: %v", err)
	}
	if s, err := c.FetchPayment(ctx, fullRef); err != nil || s.AmountRefunded != 1000 {
		t.Errorf("refunded %d %v", s.AmountRefunded, err)
	}
	fees, err := c.ListPaymentFees(ctx, connector.PaymentRef{ProviderPaymentID: testCap})
	if err != nil || len(fees) != 2 || fees[0].Amount != 287 || fees[0].Kind != connector.FeePayment || fees[1].Amount != -40 || fees[1].Kind != connector.FeeRefund {
		t.Errorf("fees %+v %v", fees, err)
	}
	f.set(doRefund, 422, issueJSON("REFUND_AMOUNT_EXCEEDED"))
	var nr connector.ErrNotRefundable
	if _, err := c.Refund(ctx, req); !errors.As(err, &nr) || nr.Reason != "why" {
		t.Errorf("refused refund: %v", err)
	}
}

func disputeJSON(status, outcome string) string {
	return fmt.Sprintf(`{"dispute_id":"PP-D-1","status":%q,"dispute_life_cycle_stage":"CHARGEBACK","reason":"UNAUTHORISED","dispute_amount":{"currency_code":"GBP","value":"58.50"},
		"disputed_transactions":[{"seller_transaction_id":%q}],"dispute_outcome":{"outcome_code":%q},"seller_response_due_date":"2027-01-08T00:00:00Z","create_time":"2026-12-29T11:00:00Z"}`, status, testCap, outcome)
}

func TestDisputes(t *testing.T) {
	const get = "GET /v1/customer/disputes/PP-D-1"
	for _, tc := range []struct {
		status, outcome string
		want            connector.DisputeStatus
	}{
		{"WAITING_FOR_SELLER_RESPONSE", "", connector.DisputeNeedsResponse}, {"UNDER_REVIEW", "", connector.DisputeUnderReview},
		{"OPEN", "", connector.DisputeUnderReview}, {"RESOLVED", "RESOLVED_BUYER_FAVOUR", connector.DisputeLost},
		{"RESOLVED", "RESOLVED_SELLER_FAVOUR", connector.DisputeWon}, {"RESOLVED", "CANCELED_BY_BUYER", connector.DisputeWon},
		{"RESOLVED", "NONE", connector.DisputeClosed}, {"NEW", "", connector.DisputeUnderReview},
	} {
		c, _ := build(t, answering(get, disputeJSON(tc.status, tc.outcome)))
		d, err := c.FetchDispute(ctx, connector.DisputeRef{ProviderDisputeID: "PP-D-1"})
		if err != nil || d.Status != tc.want || d.ProviderPaymentID != testCap || d.Amount != 5850 || d.Phase != "chargeback" || d.DueBy == 0 {
			t.Errorf("%s/%s: %+v %v", tc.status, tc.outcome, d, err)
		}
	}
	f := answering(get, disputeJSON("OPEN", ""))
	f.set("GET /v1/customer/disputes", 200, `{"items":[{"dispute_id":"PP-D-1"}],"links":[{"rel":"next","href":"https://api-m.sandbox.paypal.com/v1/customer/disputes?next_page_token=abc"}]}`)
	c, _ := build(t, f)
	pg, err := c.ListDisputes(ctx, connector.TimeRange{From: testNow.Add(-time.Hour).UnixMilli(), To: testNow.UnixMilli()}, "")
	if err != nil || len(pg.Items) != 1 || pg.Items[0].ProviderPaymentID != testCap || pg.Next != "abc" {
		t.Errorf("%+v %v", pg, err)
	}
}

func TestParseWebhookEvents(t *testing.T) {
	c, _ := build(t, nil)
	reversed := fmt.Sprintf(`{"order_id":%q,"purchase_units":[{"custom_id":%q}]}`, testOrder, testRef)
	for typ, resource := range map[string]string{
		"CHECKOUT.ORDER.APPROVED": orderJSON("APPROVED", testRef, "", ""), "CHECKOUT.PAYMENT-APPROVAL.REVERSED": reversed,
		"PAYMENT.CAPTURE.COMPLETED": captureJSON("COMPLETED", ""), "PAYMENT.CAPTURE.PENDING": captureJSON("PENDING", "ECHECK"),
		"PAYMENT.CAPTURE.DECLINED": captureJSON("DECLINED", ""), "PAYMENT.CAPTURE.DENIED": captureJSON("DENIED", ""),
		"PAYMENT.CAPTURE.REFUNDED": refundJSON("COMPLETED", "10.00", "rf1"), "PAYMENT.REFUND.PENDING": refundJSON("PENDING", "10.00", "rf1"),
		"PAYMENT.REFUND.FAILED": refundJSON("FAILED", "10.00", "rf1"), "CUSTOMER.DISPUTE.CREATED": disputeJSON("OPEN", ""),
		"CUSTOMER.DISPUTE.UPDATED": disputeJSON("UNDER_REVIEW", ""), "CUSTOMER.DISPUTE.RESOLVED": disputeJSON("RESOLVED", "NONE"),
	} {
		ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: []byte(event(typ, resource))})
		if err != nil || len(ns) != 1 {
			t.Errorf("%s: %v %v", typ, ns, err)
			continue
		}
		if n := ns[0]; n.Payment != nil && (n.Payment.ProviderRef != testRef || n.Payment.ProviderOrderID != testOrder) ||
			n.Refund != nil && n.Refund.ProviderPaymentID != testCap || n.Dispute != nil && n.Dispute.ProviderPaymentID != testCap {
			t.Errorf("%s: %+v", typ, n)
		}
	}
	var log strings.Builder
	c.deps.Logger = slog.New(slog.NewTextHandler(&log, nil))
	if ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: []byte(event("PAYMENT.CAPTURE.REVERSED", captureJSON("COMPLETED", "")))}); err != nil || ns != nil || !strings.Contains(log.String(), testCap) {
		t.Errorf("reversal: %v %v, logged %q", ns, err, log.String())
	}
	if len(webhookEvents) != 13 {
		t.Errorf("%d events subscribed; the test covers 13", len(webhookEvents))
	}
	if ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: []byte(event("BILLING.PLAN.CREATED", `{}`))}); err != nil || ns != nil {
		t.Errorf("unknown event: %v %v", ns, err)
	}
}

// The certificate's address is in a header anybody can send: it is fetched only
// from PayPal, once, and a flood of made-up ones is cut off.
func TestWebhookCertificate(t *testing.T) {
	const cert = "GET /v1/notifications/certs/CERT-1"
	body := event("PAYMENT.CAPTURE.COMPLETED", captureJSON("COMPLETED", ""))
	f := answering(cert, string(certPEM))
	c, _ := build(t, f)
	for range 2 {
		if err := c.VerifyWebhook(ctx, hook(body, signer, testNow)); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(cert); n != 1 {
		t.Errorf("certificate fetched %d times", n)
	}
	for _, u := range []string{"https://evil.example/v1/notifications/certs/CERT-1", "http://api.sandbox.paypal.com/v1/notifications/certs/CERT-1",
		"https://api.sandbox.paypal.com.evil.example/v1/notifications/certs/CERT-1", "https://api.paypal.com/v1/notifications/certs/CERT-1",
		"https://x@api.sandbox.paypal.com/v1/notifications/certs/CERT-1", "https://api.sandbox.paypal.com/v1/notifications/certs/../x",
		"https://api.sandbox.paypal.com:8443/v1/notifications/certs/CERT-1", "https://api.sandbox.paypal.com/v1/notifications/certs/CERT-1?x=1"} {
		w := hook(body, signer, testNow)
		w.Headers["Paypal-Cert-Url"] = []string{u}
		if err := c.VerifyWebhook(ctx, w); !errors.Is(err, connector.ErrInvalidSignature) {
			t.Errorf("%s: %v", u, err)
		}
	}
	if n := len(f.calls); n != 1 {
		t.Errorf("%d requests for refused addresses: %v", n-1, f.calls)
	}
	for i := range 20 {
		w := hook(body, signer, testNow)
		w.Headers["Paypal-Cert-Url"] = []string{fmt.Sprintf("https://api.sandbox.paypal.com/v1/notifications/certs/FAKE-%d", i)}
		if err := c.VerifyWebhook(ctx, w); err == nil {
			t.Fatal("a made-up certificate was accepted")
		}
	}
	if n := len(f.calls); n > certsPerMinute {
		t.Errorf("%d certificate requests in a minute", n)
	}

	expired, _ := build(t, answering(cert, string(selfSigned(signer, testNow.Add(-48*time.Hour), testNow.Add(-time.Hour)))))
	if err := expired.VerifyWebhook(ctx, hook(body, signer, testNow)); !errors.Is(err, connector.ErrInvalidSignature) {
		t.Errorf("expired certificate: %v", err)
	}
}

func TestConfigureWebhook(t *testing.T) {
	const list, patch, post = "GET /v1/notifications/webhooks", "PATCH /v1/notifications/webhooks/" + hookID, "POST /v1/notifications/webhooks"
	cfg := connector.ProviderWebhookConfig{URL: "https://pay.example.com/hooks/pa_1"}
	f := answering(list, `{"webhooks":[{"id":"OTHER1","url":"https://elsewhere.example.com"}]}`)
	f.set(post, 201, fmt.Sprintf(`{"id":%q,"url":%q}`, hookID, cfg.URL))
	c, _ := build(t, f)
	if res, err := c.ConfigureWebhook(ctx, cfg); err != nil || !res.Created || res.Secret != hookID {
		t.Fatalf("create: %+v %v", res, err)
	}
	f.set(list, 200, fmt.Sprintf(`{"webhooks":[{"id":%q,"url":%q}]}`, hookID, cfg.URL))
	f.set(patch, 200, `{}`)
	if res, err := c.ConfigureWebhook(ctx, cfg); err != nil || res.Created || res.Secret != hookID {
		t.Fatalf("update: %+v %v", res, err)
	}
	f.set(patch, 400, `{"name":"WEBHOOK_PATCH_REQUEST_NO_CHANGE"}`)
	if _, err := c.ConfigureWebhook(ctx, cfg); err != nil {
		t.Fatalf("nothing to change: %v", err)
	}
	if n := f.count(post); n != 1 {
		t.Errorf("%d webhooks made", n)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	for status, want := range map[int]error{400: connector.ErrRejected, 403: connector.ErrRejected, 404: connector.ErrNotFound, 401: connector.ErrInvalidCredentials, 500: connector.ErrTemporary, 503: connector.ErrTemporary} {
		f := &fake{}
		f.set(getOrder, status, `{"name":"X","message":"m"}`)
		c, _ := build(t, f)
		if _, err := c.FetchPayment(ctx, fullRef); !errors.Is(err, want) {
			t.Errorf("%d: %v", status, err)
		}
	}
	f := &fake{}
	f.set(getOrder, 429, `{"name":"RATE_LIMIT_REACHED"}`)
	c, _ := build(t, f)
	var rl connector.ErrRateLimited
	if _, err := c.FetchPayment(ctx, fullRef); !errors.As(err, &rl) {
		t.Errorf("429: %v", err)
	}
}
