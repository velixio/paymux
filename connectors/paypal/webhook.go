package paypal

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

// webhookEvents is the complete set ParseWebhook consumes.
// PAYMENT.CAPTURE.REVERSED is only logged: the dispute behind it is what is
// booked, and one without a dispute needs a person to look at it.
var webhookEvents = []string{
	"CHECKOUT.ORDER.APPROVED",
	"CHECKOUT.PAYMENT-APPROVAL.REVERSED",
	"PAYMENT.CAPTURE.COMPLETED",
	"PAYMENT.CAPTURE.PENDING",
	"PAYMENT.CAPTURE.DECLINED",
	"PAYMENT.CAPTURE.DENIED",
	"PAYMENT.CAPTURE.REFUNDED",
	"PAYMENT.CAPTURE.REVERSED",
	"PAYMENT.REFUND.PENDING",
	"PAYMENT.REFUND.FAILED",
	"CUSTOMER.DISPUTE.CREATED",
	"CUSTOMER.DISPUTE.UPDATED",
	"CUSTOMER.DISPUTE.RESOLVED",
}

const (
	// PayPal retries a delivery for three days.
	webhookMaxAge  = 4 * 24 * time.Hour
	webhookMaxSkew = 10 * time.Minute
	certTTL        = 24 * time.Hour
	certsPerMinute = 5
)

var certPathRE = regexp.MustCompile(`^/v1/notifications/certs/[A-Za-z0-9_-]{1,100}$`)

// certHosts are the only places a signing certificate is taken from. The other
// environment's hosts are refused: its certificates sign nothing of this
// account's.
func (p *paypal) certHosts() []string {
	if p.cfg.Sandbox {
		return []string{"api.sandbox.paypal.com", "api-m.sandbox.paypal.com"}
	}
	return []string{"api.paypal.com", "api-m.paypal.com"}
}

// certGate bounds certificate downloads: the URL is in a header anybody can
// send, and a download must not use up the account's requests.
type certGate struct {
	mu    sync.Mutex
	since time.Time
	n     int
}

func (g *certGate) allow(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.since) >= time.Minute {
		g.since, g.n = now, 0
	}
	g.n++
	return g.n <= certsPerMinute
}

// certKey reads the public key of PayPal's signing certificate, from the KV
// store or from PayPal. The URL must already have been checked.
func (p *paypal) certKey(ctx context.Context, certURL string) (*rsa.PublicKey, error) {
	key := "paypal:cert:" + certURL
	raw, ok, err := p.deps.KV.Get(ctx, key)
	if err != nil || !ok {
		if !p.certs.allow(p.deps.Now()) {
			return nil, fmt.Errorf("%w: paypal: too many webhook certificates asked for", connector.ErrTemporary)
		}
		req, err := http.NewRequestWithContext(ctx, "GET", certURL, nil)
		if err != nil {
			return nil, connector.ErrInvalidSignature
		}
		resp, body, err := p.api.send(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, connector.ErrInvalidSignature
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: paypal: webhook certificate: HTTP %d", connector.ErrTemporary, resp.StatusCode)
		}
		raw = body
	}
	block, _ := pem.Decode(raw) // the first is the signing certificate, then its issuers
	if block == nil {
		return nil, connector.ErrInvalidSignature
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, connector.ErrInvalidSignature
	}
	pub, isRSA := cert.PublicKey.(*rsa.PublicKey)
	if now := p.deps.Now(); !isRSA || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, connector.ErrInvalidSignature
	}
	if !ok {
		_ = p.deps.KV.Set(ctx, key, raw, certTTL)
	}
	return pub, nil
}

// VerifyWebhook checks PayPal's signature: RSA-SHA256, with the key of a
// certificate PayPal publishes, over "<transmission id>|<time>|<webhook
// id>|<CRC32 of the raw body>". The certificate comes over TLS from PayPal's own
// API host and nowhere else.
//
// A CRC32 does not bind a body the way a hash would, so an event is a pointer
// only, as for every connector: Paymux fetches the object it names.
func (p *paypal) VerifyWebhook(ctx context.Context, req connector.WebhookRequest) error {
	id, at, certURL := req.Header("paypal-transmission-id"), req.Header("paypal-transmission-time"), req.Header("paypal-cert-url")
	sig, err := base64.StdEncoding.DecodeString(req.Header("paypal-transmission-sig"))
	if err != nil || len(sig) == 0 || p.cfg.WebhookID == "" || id == "" || !strings.EqualFold(req.Header("paypal-auth-algo"), "SHA256withRSA") {
		return connector.ErrInvalidSignature
	}
	sent, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return connector.ErrInvalidSignature
	}
	if req.ReceivedAt != 0 {
		if age := time.UnixMilli(req.ReceivedAt).Sub(sent); age > webhookMaxAge || age < -webhookMaxSkew {
			return connector.ErrInvalidSignature
		}
	}
	u, err := url.Parse(certURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !certPathRE.MatchString(u.EscapedPath()) {
		return connector.ErrInvalidSignature
	}
	known := false
	for _, h := range p.certHosts() {
		known = known || u.Host == h
	}
	if !known {
		return connector.ErrInvalidSignature
	}
	pub, err := p.certKey(ctx, u.String())
	if err != nil {
		return err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%d", id, at, p.cfg.WebhookID, crc32.ChecksumIEEE(req.Body)))
	if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) != nil {
		return connector.ErrInvalidSignature
	}
	return nil
}

// ParseWebhook turns an event into Notifications. It makes no requests.
func (p *paypal) ParseWebhook(_ context.Context, req connector.WebhookRequest) ([]connector.Notification, error) {
	var ev struct {
		ID         string          `json:"id"`
		Type       string          `json:"event_type"`
		CreateTime string          `json:"create_time"`
		Resource   json.RawMessage `json:"resource"`
	}
	if err := json.Unmarshal(req.Body, &ev); err != nil {
		return nil, fmt.Errorf("paypal: bad webhook body: %w", err)
	}
	n := connector.Notification{EventID: ev.ID, EventType: ev.Type, OccurredAt: parseTime(ev.CreateTime)}
	var err error
	switch ev.Type {
	case "CHECKOUT.ORDER.APPROVED":
		var o order
		if err = json.Unmarshal(ev.Resource, &o); err == nil {
			var s connector.PaymentSnapshot
			s, err = o.snapshot()
			n.Kind, n.Payment = connector.NotifyPayment, &s
		}
	case "CHECKOUT.PAYMENT-APPROVAL.REVERSED":
		var r struct {
			OrderID       string `json:"order_id"`
			PurchaseUnits []struct {
				CustomID string `json:"custom_id"`
			} `json:"purchase_units"`
		}
		if err = json.Unmarshal(ev.Resource, &r); err == nil {
			s := connector.PaymentSnapshot{ProviderOrderID: r.OrderID, Status: connector.PaymentRequiresAction, RawStatus: "APPROVAL_REVERSED"}
			if len(r.PurchaseUnits) == 1 {
				s.ProviderRef = r.PurchaseUnits[0].CustomID
			}
			n.Kind, n.Payment = connector.NotifyPayment, &s
		}
	case "PAYMENT.CAPTURE.COMPLETED", "PAYMENT.CAPTURE.PENDING", "PAYMENT.CAPTURE.DECLINED", "PAYMENT.CAPTURE.DENIED":
		var c capture
		if err = json.Unmarshal(ev.Resource, &c); err == nil {
			var s connector.PaymentSnapshot
			s, err = c.snapshot()
			n.Kind, n.Payment = connector.NotifyPayment, &s
		}
	case "PAYMENT.CAPTURE.REFUNDED", "PAYMENT.REFUND.PENDING", "PAYMENT.REFUND.FAILED":
		var r refund
		if err = json.Unmarshal(ev.Resource, &r); err == nil {
			var s connector.RefundSnapshot
			s, err = r.snapshot()
			n.Kind, n.Refund = connector.NotifyRefund, &s
		}
	case "CUSTOMER.DISPUTE.CREATED", "CUSTOMER.DISPUTE.UPDATED", "CUSTOMER.DISPUTE.RESOLVED":
		var d dispute
		if err = json.Unmarshal(ev.Resource, &d); err == nil {
			var s connector.DisputeSnapshot
			s, err = d.snapshot()
			n.Kind, n.Dispute = connector.NotifyDispute, &s
		}
	case "PAYMENT.CAPTURE.REVERSED":
		var c capture
		if err = json.Unmarshal(ev.Resource, &c); err == nil {
			if p.deps.Logger != nil {
				p.deps.Logger.Error("paypal: PayPal reversed a payment; if no dispute was opened for it, Paymux still shows it as paid", "capture", c.ID)
			}
			return nil, nil
		}
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("paypal: %s: %w", ev.Type, err)
	}
	if err := n.Validate(); err != nil {
		return nil, fmt.Errorf("paypal: %w", err)
	}
	return []connector.Notification{n}, nil
}

type webhook struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// ConfigureWebhook creates the webhook once and updates its events on later
// clicks. What it hands back to be stored is the webhook's id, which the
// signature covers; PayPal has no signing secret.
func (p *paypal) ConfigureWebhook(ctx context.Context, cfg connector.ProviderWebhookConfig) (connector.ProviderWebhookResult, error) {
	if cfg.URL == "" {
		return connector.ProviderWebhookResult{}, errors.New("paypal: webhook URL is required")
	}
	types := make([]map[string]string, 0, len(webhookEvents))
	for _, e := range webhookEvents {
		types = append(types, map[string]string{"name": e})
	}
	var l struct {
		Webhooks []webhook `json:"webhooks"`
	}
	if err := p.api.do(ctx, "GET", "/v1/notifications/webhooks", nil, nil, &l, ""); err != nil {
		return connector.ProviderWebhookResult{}, err
	}
	for _, w := range l.Webhooks {
		if w.URL != cfg.URL || !idRE.MatchString(w.ID) {
			continue
		}
		patch := []any{map[string]any{"op": "replace", "path": "/event_types", "value": types}}
		// PayPal refuses a patch that changes nothing; the events are right then.
		if err := p.api.do(ctx, "PATCH", "/v1/notifications/webhooks/"+escape(w.ID), nil, patch, nil, ""); err != nil && issueOf(err).Name != "WEBHOOK_PATCH_REQUEST_NO_CHANGE" {
			return connector.ProviderWebhookResult{}, err
		}
		return connector.ProviderWebhookResult{Secret: w.ID}, nil
	}
	var made webhook
	if err := p.api.do(ctx, "POST", "/v1/notifications/webhooks", nil, map[string]any{"url": cfg.URL, "event_types": types}, &made, ""); err != nil {
		return connector.ProviderWebhookResult{}, err
	}
	if !idRE.MatchString(made.ID) || made.URL != "" && made.URL != cfg.URL {
		return connector.ProviderWebhookResult{}, errors.New("paypal: the created webhook has no id or another URL")
	}
	return connector.ProviderWebhookResult{Secret: made.ID, Created: true}, nil
}

var _ connector.WebhookConfigurator = (*paypal)(nil)
