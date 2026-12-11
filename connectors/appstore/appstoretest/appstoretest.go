// Package appstoretest builds throwaway Apple-style certificate chains and
// signs JWS payloads with them. It is a test helper only: production code
// must never import it.
package appstoretest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"testing"
	"time"
)

// Chain is a generated root, intermediate and leaf, valid from one hour ago
// to 24 hours from now unless an option says otherwise.
type Chain struct {
	Root, Intermediate, Leaf *x509.Certificate
	LeafKey                  *ecdsa.PrivateKey

	// X5C, when non-nil, replaces the certificates Sign puts in the header
	// (each entry is a DER certificate).
	X5C [][]byte
}

// Option changes how NewChain builds the chain.
type Option func(*config)

type config struct {
	leafNotBefore, leafNotAfter time.Time
	intermediateIsCA            bool
	leafMarker, interMarker     bool
	leafKey                     func() (*ecdsa.PrivateKey, error)
}

// WithExpiredLeaf makes the leaf certificate expire an hour ago.
func WithExpiredLeaf() Option {
	return func(c *config) {
		c.leafNotBefore = time.Now().Add(-48 * time.Hour)
		c.leafNotAfter = time.Now().Add(-time.Hour)
	}
}

// WithNonCAIntermediate makes the intermediate a plain (non-CA) certificate.
func WithNonCAIntermediate() Option {
	return func(c *config) { c.intermediateIsCA = false }
}

// WithoutLeafMarker omits Apple's leaf marker extension (1.2.840.113635.100.6.11.1).
func WithoutLeafMarker() Option { return func(c *config) { c.leafMarker = false } }

// WithoutIntermediateMarker omits Apple's intermediate marker extension
// (1.2.840.113635.100.6.2.1).
func WithoutIntermediateMarker() Option { return func(c *config) { c.interMarker = false } }

var (
	leafMarkerOID  = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	interMarkerOID = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
	asn1Null       = []byte{5, 0}
)

// WithLeafCurve generates the leaf key on the given curve instead of P-256.
func WithLeafCurve(curve elliptic.Curve) Option {
	return func(c *config) {
		c.leafKey = func() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(curve, rand.Reader) }
	}
}

// NewChain generates an EC P-256 root (CA), intermediate (CA) and leaf.
func NewChain(t testing.TB, opts ...Option) *Chain {
	t.Helper()
	cfg := config{
		leafNotBefore:    time.Now().Add(-time.Hour),
		leafNotAfter:     time.Now().Add(24 * time.Hour),
		intermediateIsCA: true,
		leafMarker:       true,
		interMarker:      true,
		leafKey:          func() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) },
	}
	for _, o := range opts {
		o(&cfg)
	}
	notBefore, notAfter := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)

	rootKey := genKey(t)
	rootTmpl := &x509.Certificate{
		SerialNumber: serial(t), Subject: pkix.Name{CommonName: "Test Root CA"},
		NotBefore: notBefore, NotAfter: notAfter,
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	root := issue(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	interKey := genKey(t)
	interTmpl := &x509.Certificate{
		SerialNumber: serial(t), Subject: pkix.Name{CommonName: "Test Intermediate CA"},
		NotBefore: notBefore, NotAfter: notAfter,
		BasicConstraintsValid: true, IsCA: cfg.intermediateIsCA,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	if cfg.interMarker {
		interTmpl.ExtraExtensions = []pkix.Extension{{Id: interMarkerOID, Value: asn1Null}}
	}
	if cfg.intermediateIsCA {
		interTmpl.MaxPathLen = 0
		interTmpl.MaxPathLenZero = true
	}
	inter := issue(t, interTmpl, root, &interKey.PublicKey, rootKey)

	leafKey, err := cfg.leafKey()
	if err != nil {
		t.Fatalf("appstoretest: leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: serial(t), Subject: pkix.Name{CommonName: "Test Leaf"},
		NotBefore: cfg.leafNotBefore, NotAfter: cfg.leafNotAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if cfg.leafMarker {
		leafTmpl.ExtraExtensions = []pkix.Extension{{Id: leafMarkerOID, Value: asn1Null}}
	}
	leaf := issue(t, leafTmpl, inter, &leafKey.PublicKey, interKey)
	return &Chain{Root: root, Intermediate: inter, Leaf: leaf, LeafKey: leafKey}
}

// Roots returns a pool holding only this chain's root.
func (c *Chain) Roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.Root)
	return p
}

// Sign returns payload as a compact JWS (ES256) whose header carries the
// leaf, intermediate and root as standard-base64 DER in x5c.
func (c *Chain) Sign(t testing.TB, payload any) string {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("appstoretest: marshal payload: %v", err)
	}
	return c.SignRaw(t, "ES256", body)
}

// SignRaw signs the raw payload bytes with the given header alg, still using
// ES256 for the signature. It lets tests build malformed tokens.
func (c *Chain) SignRaw(t testing.TB, alg string, payload []byte) string {
	t.Helper()
	x5c := c.X5C
	if x5c == nil {
		x5c = [][]byte{c.Leaf.Raw, c.Intermediate.Raw, c.Root.Raw}
	}
	certs := make([]string, len(x5c))
	for i, der := range x5c {
		certs[i] = base64.StdEncoding.EncodeToString(der)
	}
	hdr, err := json.Marshal(map[string]any{"alg": alg, "x5c": certs})
	if err != nil {
		t.Fatalf("appstoretest: marshal header: %v", err)
	}
	enc := base64.RawURLEncoding
	input := enc.EncodeToString(hdr) + "." + enc.EncodeToString(payload)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, c.LeafKey, sum[:])
	if err != nil {
		t.Fatalf("appstoretest: sign: %v", err)
	}
	n := (c.LeafKey.Curve.Params().BitSize + 7) / 8 // 32 for P-256
	sig := make([]byte, 2*n)
	r.FillBytes(sig[:n])
	s.FillBytes(sig[n:])
	return input + "." + enc.EncodeToString(sig)
}

func genKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("appstoretest: key: %v", err)
	}
	return k
}

func serial(t testing.TB) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("appstoretest: serial: %v", err)
	}
	return n
}

func issue(t testing.TB, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatalf("appstoretest: create certificate: %v", err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("appstoretest: parse certificate: %v", err)
	}
	return c
}
