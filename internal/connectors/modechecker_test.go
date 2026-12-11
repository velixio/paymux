package connectors_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	_ "github.com/velixio/paymux/connectors/appstore"
	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/store"
)

func appstoreConfig(t *testing.T, environment string) json.RawMessage {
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
		"environment": environment, "bundle_id": "com.example.app", "issuer_id": "issuer", "key_id": "KEY",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestModeCheckerRefusesMismatchedAccount(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		in := connectors.CreateAccountInput{Connector: "appstore", Name: "ios", Mode: "test", Config: appstoreConfig(t, "Production"), AppID: "app_1"}
		if _, err := e.svc.CreateAccount(ctx, audit.System, org, in); err == nil || !strings.Contains(err.Error(), "Sandbox") {
			t.Fatalf("test account on Production: %v", err)
		}
		var n int
		_ = e.db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM provider_accounts").Scan(&n)
		})
		if n != 0 {
			t.Errorf("a refused account was stored (%d rows)", n)
		}
		in.Config = appstoreConfig(t, "Sandbox")
		pa, err := e.svc.CreateAccount(ctx, audit.System, org, in)
		if err != nil {
			t.Fatalf("test account on Sandbox: %v", err)
		}
		// Changing the config of a test account to Production is refused too.
		err = e.svc.UpdateAccount(ctx, audit.System, org, pa.ID, connectors.UpdateAccountInput{Config: appstoreConfig(t, "Production")})
		if err == nil || !strings.Contains(err.Error(), "Sandbox") {
			t.Errorf("update to Production: %v", err)
		}
	})
}

// An app store invoices the buyer itself: the "not merchant of record" override
// is refused for its accounts (and can still be cleared).
func TestNotMerchantOfRecordIsRefusedForAStore(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		pa, err := e.svc.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{
			Connector: "appstore", Name: "ios", Mode: "test", Config: appstoreConfig(t, "Sandbox"), AppID: "app_1"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.svc.SetNotMerchantOfRecord(ctx, audit.System, org, pa.ID, true); err == nil || !strings.Contains(err.Error(), "store") {
			t.Fatalf("override on a store account: %v", err)
		}
		got, err := e.svc.Account(ctx, org, pa.ID)
		if err != nil || got.NotMerchantOfRecord {
			t.Errorf("flag stored: %+v %v", got, err)
		}
		if err := e.svc.SetNotMerchantOfRecord(ctx, audit.System, org, pa.ID, false); err != nil {
			t.Errorf("clearing the override: %v", err)
		}
	})
}
