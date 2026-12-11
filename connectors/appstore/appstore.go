// Package appstore is the Apple App Store connector. Apple, not Paymux, starts
// every purchase on the device and is the merchant of record; the connector
// mirrors subscriptions from App Store Server Notifications V2 and the App
// Store Server API. It imports only the stdlib and pkg/....
package appstore

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

const (
	envProduction = "Production"
	envSandbox    = "Sandbox"

	apiProduction = "https://api.storekit.itunes.apple.com"
	apiSandbox    = "https://api.storekit-sandbox.itunes.apple.com"
)

const configSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["environment", "bundle_id", "issuer_id", "key_id", "private_key"],
  "additionalProperties": false,
  "properties": {
    "environment": {"type": "string", "title": "Environment: Production for a live account, Sandbox for a test account", "enum": ["Production", "Sandbox"]},
    "bundle_id": {"type": "string", "title": "App bundle id (com.example.app)", "minLength": 1},
    "app_apple_id": {"type": "integer", "title": "App Apple id (App Store Connect > App Information). Required by Apple for Production notifications."},
    "issuer_id": {"type": "string", "title": "In-App Purchase key issuer id (App Store Connect > Users and Access > Integrations)", "minLength": 1},
    "key_id": {"type": "string", "title": "In-App Purchase key id", "minLength": 1},
    "private_key": {"type": "string", "title": "In-App Purchase private key (the .p8 file, PEM)", "minLength": 1, "x-secret": true},
    "products": {"type": "string", "title": "Products as JSON: product id to billing interval, e.g. {\"pro.monthly\":{\"interval\":\"month\",\"interval_count\":1}}"}
  }
}`

// notificationTypes is the set of notification types ParseWebhook understands;
// anything else is parsed as a refresh.
var notificationTypes = []string{
	"SUBSCRIBED", "DID_RENEW", "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED", "EXPIRED",
	"DID_CHANGE_RENEWAL_STATUS", "DID_CHANGE_RENEWAL_PREF", "REFUND", "REFUND_REVERSED", "REVOKE",
	"OFFER_REDEEMED", "PRICE_INCREASE", "RENEWAL_EXTENDED", "TEST",
}

var info = connector.Info{
	Version:           "0.1.0",
	DisplayName:       "Apple App Store",
	Capabilities:      []connector.Capability{connector.CapSubscriptionManager},
	WebhookEvents:     notificationTypes,
	ConfigSchema:      json.RawMessage(configSchema),
	Currencies:        []string{"USD", "EUR", "GBP", "JPY", "AUD", "CAD", "CHF", "CNY", "HKD", "INR", "KRW", "MXN", "NOK", "NZD", "SEK", "SGD", "TWD", "BRL", "PLN", "TRY", "ZAR", "AED", "SAR", "THB", "IDR", "MYR", "PHP", "VND", "DKK", "CZK", "HUF", "ILS", "CLP", "COP", "PEN", "EGP", "NGN", "PKR", "KZT", "RON", "BGN", "TZS", "QAR", "KWD"},
	Methods:           []string{"app_store"},
	MerchantOfRecord:  true,
	StoreBilled:       true,
	SubscriptionModes: []connector.BillingMode{connector.ProviderManaged},
	RateLimit:         connector.RateLimit{RequestsPerSecond: 10, Burst: 20},
}

func init() { connector.Register("appstore", New, info) }

type config struct {
	Environment string `json:"environment"`
	BundleID    string `json:"bundle_id"`
	AppAppleID  int64  `json:"app_apple_id"`
	IssuerID    string `json:"issuer_id"`
	KeyID       string `json:"key_id"`
	PrivateKey  string `json:"private_key"`
	Products    string `json:"products"`
}

// Test environment: process-global, set only by UseTestEnvironment.
var (
	testMu      sync.RWMutex
	testRoots   *x509.CertPool
	testAPIBase string
)

// UseTestEnvironment makes connectors built afterwards trust roots instead of
// the pinned Apple Root CA G3 and call apiBase instead of Apple's hosts. It is
// for tests only and process-global: tests using it must not call t.Parallel.
// The returned function restores the previous values.
func UseTestEnvironment(roots *x509.CertPool, apiBase string) (restore func()) {
	testMu.Lock()
	defer testMu.Unlock()
	prevRoots, prevBase := testRoots, testAPIBase
	testRoots, testAPIBase = roots, apiBase
	return func() {
		testMu.Lock()
		defer testMu.Unlock()
		testRoots, testAPIBase = prevRoots, prevBase
	}
}

// Connector is the App Store connector.
type Connector struct {
	cfg      config
	deps     connector.Deps
	http     *http.Client
	key      *ecdsa.PrivateKey
	verifier *verifier
	apiBase  string

	tokMu  sync.Mutex
	token  string
	tokExp time.Time
}

// New is the connector.Factory for the App Store.
func New(raw json.RawMessage, deps connector.Deps) (connector.Connector, error) {
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("appstore: invalid config: %w", err)
	}
	if cfg.Environment != envProduction && cfg.Environment != envSandbox {
		return nil, errors.New("appstore: environment must be Production or Sandbox")
	}
	if cfg.BundleID == "" || cfg.IssuerID == "" || cfg.KeyID == "" || cfg.PrivateKey == "" {
		return nil, errors.New("appstore: bundle_id, issuer_id, key_id and private_key are required")
	}
	key, err := parseKey(cfg.PrivateKey)
	if err != nil {
		return nil, err
	}
	if err := checkProducts(cfg.Products); err != nil {
		return nil, err
	}

	testMu.RLock()
	roots, base := testRoots, testAPIBase
	testMu.RUnlock()
	if roots == nil {
		roots = appleRoots()
	}
	if base == "" {
		base = apiProduction
		if cfg.Environment == envSandbox {
			base = apiSandbox
		}
	}
	hc := deps.HTTP
	if hc == nil {
		hc = connector.NewHTTPClient(connector.HTTPOptions{Logger: deps.Logger, Secrets: []string{cfg.PrivateKey}, RateLimit: info.RateLimit})
	}
	return &Connector{cfg: cfg, deps: deps, http: hc, key: key, verifier: newVerifier(roots, time.Now), apiBase: base}, nil
}

// parseKey reads the PKCS#8 PEM of an In-App Purchase key. The error never
// quotes the key.
func parseKey(s string) (*ecdsa.PrivateKey, error) {
	s = strings.ReplaceAll(s, `\n`, "\n")
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("appstore: private_key is not PEM; paste the whole .p8 file")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("appstore: private_key is not a PKCS#8 key; use the .p8 file from App Store Connect")
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok || ec.Curve.Params().BitSize != 256 {
		return nil, errors.New("appstore: private_key must be an EC P-256 key")
	}
	return ec, nil
}

// checkProducts validates the products JSON: product id to billing interval.
func checkProducts(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var m map[string]struct {
		Interval      string `json:"interval"`
		IntervalCount int    `json:"interval_count"`
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return errors.New("appstore: products must be a JSON object of product id to {\"interval\",\"interval_count\"}")
	}
	for id, p := range m {
		switch p.Interval {
		case "day", "week", "month", "year":
		default:
			return fmt.Errorf("appstore: product %q: interval must be day, week, month or year", id)
		}
		if p.IntervalCount < 1 {
			return fmt.Errorf("appstore: product %q: interval_count must be at least 1", id)
		}
	}
	return nil
}

// Info implements connector.Connector.
func (c *Connector) Info() connector.Info {
	i := info
	i.Name = "appstore"
	return i
}

// CheckMode implements connector.ModeChecker: a test account must use the
// Sandbox and a live account Production.
func (c *Connector) CheckMode(mode string) error {
	switch {
	case mode == "test" && c.cfg.Environment != envSandbox:
		return errors.New("a test account needs environment Sandbox")
	case mode == "live" && c.cfg.Environment != envProduction:
		return errors.New("a live account needs environment Production")
	}
	return nil
}

var (
	_ connector.Connector           = (*Connector)(nil)
	_ connector.SubscriptionManager = (*Connector)(nil)
	_ connector.WebhookEventIDer    = (*Connector)(nil)
	_ connector.ConnectionTester    = (*Connector)(nil)
	_ connector.ModeChecker         = (*Connector)(nil)
)
