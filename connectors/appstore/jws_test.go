package appstore

import (
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/connectors/appstore/appstoretest"
)

func TestVerifyAcceptsAGoodChain(t *testing.T) {
	c := appstoretest.NewChain(t)
	v := newVerifier(c.Roots(), time.Now)
	var got struct{ A int }
	if err := v.verify(c.Sign(t, map[string]int{"a": 1}), &got); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.A != 1 {
		t.Fatalf("A = %d, want 1", got.A)
	}
}

func TestVerifyRejects(t *testing.T) {
	good := appstoretest.NewChain(t)
	enc := base64.RawURLEncoding
	payload := map[string]int{"a": 1}

	otherRoot := appstoretest.NewChain(t)
	expired := appstoretest.NewChain(t, appstoretest.WithExpiredLeaf())
	nonCA := appstoretest.NewChain(t, appstoretest.WithNonCAIntermediate())
	p384 := appstoretest.NewChain(t, appstoretest.WithLeafCurve(elliptic.P384()))
	twoCerts := appstoretest.NewChain(t)
	twoCerts.X5C = [][]byte{twoCerts.Leaf.Raw, twoCerts.Intermediate.Raw}
	fourCerts := appstoretest.NewChain(t)
	fourCerts.X5C = [][]byte{fourCerts.Leaf.Raw, fourCerts.Intermediate.Raw, fourCerts.Root.Raw, fourCerts.Root.Raw}

	tok := good.Sign(t, payload)
	parts := strings.Split(tok, ".")
	tampered := parts[0] + "." + enc.EncodeToString([]byte(`{"a":2}`)) + "." + parts[2]
	shortSig := parts[0] + "." + parts[1] + "." + enc.EncodeToString(make([]byte, 63))
	longSig := parts[0] + "." + parts[1] + "." + enc.EncodeToString(make([]byte, 65))
	noX5C := enc.EncodeToString([]byte(`{"alg":"ES256"}`)) + "." + parts[1] + "." + parts[2]
	badB64Cert := enc.EncodeToString([]byte(`{"alg":"ES256","x5c":["!!!","!!!","!!!"]}`)) + "." + parts[1] + "." + parts[2]

	noLeafMarker := appstoretest.NewChain(t, appstoretest.WithoutLeafMarker())
	noInterMarker := appstoretest.NewChain(t, appstoretest.WithoutIntermediateMarker())
	foreignRoot := appstoretest.NewChain(t)
	swapped := appstoretest.NewChain(t)
	swapped.X5C = [][]byte{swapped.Leaf.Raw, swapped.Intermediate.Raw, foreignRoot.Root.Raw}
	critHdr := enc.EncodeToString([]byte(`{"alg":"ES256","crit":["x"],"x5c":[]}`)) + "." + parts[1] + "." + parts[2]
	last := "B" // non-zero spare bits make this non-canonical
	if strings.HasSuffix(parts[2], "B") {
		last = "C"
	}
	strictB64 := parts[0] + "." + parts[1] + "." + parts[2][:len(parts[2])-1] + last

	tests := []struct {
		name   string
		roots  *x509.CertPool
		token  string
		reason string
	}{
		{"alg none", good.Roots(), good.SignRaw(t, "none", []byte(`{"a":1}`)), "is not ES256"},
		{"alg HS256", good.Roots(), good.SignRaw(t, "HS256", []byte(`{"a":1}`)), "is not ES256"},
		{"unrelated root", otherRoot.Roots(), tok, "chain:"},
		{"expired leaf", expired.Roots(), expired.Sign(t, payload), "chain:"},
		{"non-CA intermediate", nonCA.Roots(), nonCA.Sign(t, payload), "intermediate is not a CA"},
		{"P-384 leaf", p384.Roots(), p384.Sign(t, payload), "not ECDSA P-256"},
		{"payload tampered", good.Roots(), tampered, "does not verify"},
		{"signature too short", good.Roots(), shortSig, "want 64"},
		{"signature too long", good.Roots(), longSig, "want 64"},
		{"missing x5c", good.Roots(), noX5C, "x5c has 0"},
		{"x5c of 2 certificates", twoCerts.Roots(), twoCerts.Sign(t, payload), "x5c has 2"},
		{"x5c of 4 certificates", fourCerts.Roots(), fourCerts.Sign(t, payload), "x5c has 4"},
		{"x5c not base64", good.Roots(), badB64Cert, "x5c[0] encoding"},
		{"not base64 at all", good.Roots(), "@@@.@@@.@@@", "header encoding"},
		{"two segments", good.Roots(), parts[0] + "." + parts[1], "want 3 segments"},
		{"leaf marker missing", noLeafMarker.Roots(), noLeafMarker.Sign(t, payload), "leaf marker"},
		{"intermediate marker missing", noInterMarker.Roots(), noInterMarker.Sign(t, payload), "intermediate marker"},
		{"x5c root is another self-signed cert", swapped.Roots(), swapped.Sign(t, payload), "x5c[2]"},
		{"crit header member", good.Roots(), critHdr, "crit"},
		{"non-canonical base64url", good.Roots(), strictB64, "signature encoding"},
		{"empty", good.Roots(), "", "want 3 segments"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var dst map[string]int
			err := newVerifier(tc.roots, time.Now).verify(tc.token, &dst)
			if !errors.Is(err, errBadSignature) {
				t.Fatalf("err = %v, want it to wrap errBadSignature", err)
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("err = %v, want reason containing %q", err, tc.reason)
			}
		})
	}
}

func TestNewVerifierDefaultsTheClock(t *testing.T) {
	c := appstoretest.NewChain(t)
	var dst map[string]int
	if err := newVerifier(c.Roots(), nil).verify(c.Sign(t, map[string]int{"a": 1}), &dst); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestVerifyUsesTheClock(t *testing.T) {
	c := appstoretest.NewChain(t)
	late := func() time.Time { return time.Now().Add(72 * time.Hour) }
	var dst map[string]int
	if err := newVerifier(c.Roots(), late).verify(c.Sign(t, map[string]int{"a": 1}), &dst); !errors.Is(err, errBadSignature) {
		t.Fatalf("err = %v, want errBadSignature after the chain expired", err)
	}
}

func TestEmbeddedAppleRootFingerprint(t *testing.T) {
	block, _ := pem.Decode(appleRootPEM)
	if block == nil {
		t.Fatal("embedded PEM does not decode")
	}
	sum := sha256.Sum256(block.Bytes)
	const want = "63343abfb89a6a03ebb57e9b3f5fa7be7c4f5c756f3017b3a8c488c3653e9179"
	if got := hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("fingerprint = %s, want %s", got, want)
	}
	if appleRoots() == nil {
		t.Fatal("appleRoots returned nil")
	}
}
