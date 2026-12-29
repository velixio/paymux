package paypal

import (
	"bytes"
	"errors"
	"hash/crc32"
	"testing"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// Fuzz targets run as plain tests over their seed corpus in CI; run one for
// real with: go test -run xxx -fuzz FuzzVerifyWebhook -fuzztime 2m ./connectors/paypal

func fuzzConn(f *testing.F) *paypal {
	c, deps := build(f, &fake{})
	if err := deps.KV.Set(ctx, "paypal:cert:"+certURL, certPEM, 0); err != nil {
		f.Fatal(err)
	}
	return c
}

func FuzzVerifyWebhook(f *testing.F) {
	golden := hook(event("PAYMENT.CAPTURE.COMPLETED", captureJSON("COMPLETED", "")), signer, testNow)
	f.Add(golden.Body, golden.Header("paypal-transmission-sig"), certURL, golden.Header("paypal-transmission-time"))
	f.Add([]byte("{}"), "", "https://api.sandbox.paypal.com/v1/notifications/certs/%2e%2e", "")
	c := fuzzConn(f)
	f.Fuzz(func(t *testing.T, body []byte, sig, cert, at string) {
		req := golden
		req.Body = body
		req.Headers = map[string][]string{"Paypal-Transmission-Id": {"tid"}, "Paypal-Auth-Algo": {"SHA256withRSA"},
			"Paypal-Transmission-Sig": {sig}, "Paypal-Cert-Url": {cert}, "Paypal-Transmission-Time": {at}}
		err := c.VerifyWebhook(ctx, req)
		if err != nil && !errors.Is(err, connector.ErrInvalidSignature) && !errors.Is(err, connector.ErrTemporary) {
			t.Fatalf("untyped error: %v", err)
		}
		// PayPal signs a CRC32 of the body, so that is all that can be promised.
		if err == nil && !bytes.Equal(body, golden.Body) && crc32.ChecksumIEEE(body) != crc32.ChecksumIEEE(golden.Body) {
			t.Fatalf("a mutated body verified: %q", body)
		}
	})
}

func FuzzParseWebhook(f *testing.F) {
	for typ, res := range map[string]string{"CHECKOUT.ORDER.APPROVED": orderJSON("APPROVED", testRef, "", ""), "PAYMENT.CAPTURE.COMPLETED": captureJSON("COMPLETED", ""),
		"PAYMENT.CAPTURE.REFUNDED": refundJSON("COMPLETED", "10.00", "rf1"), "CUSTOMER.DISPUTE.CREATED": disputeJSON("OPEN", "")} {
		f.Add([]byte(event(typ, res)))
	}
	c := fuzzConn(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		ns, err := c.ParseWebhook(ctx, connector.WebhookRequest{Body: body})
		if err == nil {
			if err := connectortest.CheckNotifications(ns); err != nil {
				t.Fatal(err)
			}
		}
	})
}
