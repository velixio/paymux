package paddle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/connectortest"
)

// Fuzz targets run as plain tests over their seed corpus in CI; run one for
// real with: go test -run xxx -fuzz FuzzParseWebhook -fuzztime 2m ./connectors/paddle

func FuzzParseWebhook(f *testing.F) {
	files, _ := filepath.Glob("testdata/*.json")
	if len(files) == 0 {
		f.Fatal("no fixtures")
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	c, err := New(testConfig, connectortest.NewDeps(nil, time.Unix(nowUnix, 0)))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		ns, err := c.ParseWebhook(context.Background(), connector.WebhookRequest{Body: body})
		if err != nil {
			return
		}
		if err := connectortest.CheckNotifications(ns); err != nil {
			t.Fatal(err)
		}
	})
}

// A header that was not made with the secret over this body never verifies.
func FuzzVerifyWebhook(f *testing.F) {
	body := []byte(`{"event_id":"e"}`)
	f.Add("ts=1;h1=", body)
	f.Add("ts=1760702400;h1=00;h1=11", body)
	c, err := New(testConfig, connectortest.NewDeps(nil, time.Unix(nowUnix, 0)))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, hdr string, b []byte) {
		err := c.VerifyWebhook(context.Background(), connector.WebhookRequest{Body: b, ReceivedAt: nowUnix * 1000,
			Headers: map[string][]string{"Paddle-Signature": {hdr}}})
		if err == nil {
			t.Fatalf("%q verified a body it did not sign", hdr)
		}
	})
}
