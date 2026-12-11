package appstore

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// errBadSignature is wrapped by every verification failure; the connector
// maps it to connector.ErrInvalidSignature.
var errBadSignature = errors.New("appstore: signature or certificate chain invalid")

// appleRootPEM is Apple Root CA - G3, pinned. Its SHA-256 fingerprint is
// checked by TestEmbeddedAppleRootFingerprint.
//
//go:embed applerootcag3.pem
var appleRootPEM []byte

// appleRoots returns a pool holding only the pinned Apple root. It panics if
// the embedded PEM is not a certificate.
func appleRoots() *x509.CertPool {
	block, _ := pem.Decode(appleRootPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		panic("appstore: embedded Apple root is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		panic("appstore: embedded Apple root: " + err.Error())
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

// verifier checks Apple's signed payloads (compact JWS, ES256, x5c chain).
type verifier struct {
	roots *x509.CertPool
	now   func() time.Time
}

func newVerifier(roots *x509.CertPool, now func() time.Time) *verifier {
	if now == nil {
		now = time.Now
	}
	return &verifier{roots: roots, now: now}
}

// Apple marks App Store signing certificates with these extensions; without
// them a certificate that merely chains to the Apple root (an Apple Pay
// merchant certificate, say) could forge payloads.
var (
	leafMarkerOID  = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	interMarkerOID = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
)

func hasExtension(c *x509.Certificate, oid asn1.ObjectIdentifier) bool {
	for _, e := range c.Extensions {
		if e.Id.Equal(oid) {
			return true
		}
	}
	return false
}

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errBadSignature, fmt.Sprintf(format, args...))
}

// verify checks the compact JWS and, only when it is genuine, unmarshals the
// payload into dst.
func (v *verifier) verify(compact string, dst any) error {
	parts := strings.Split(compact, ".")
	if len(parts) != 3 {
		return bad("want 3 segments, got %d", len(parts))
	}
	enc := base64.RawURLEncoding.Strict()
	headerJSON, err := enc.DecodeString(parts[0])
	if err != nil {
		return bad("header encoding")
	}
	payload, err := enc.DecodeString(parts[1])
	if err != nil {
		return bad("payload encoding")
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return bad("signature encoding")
	}

	var header struct {
		Alg string   `json:"alg"`
		X5C []string `json:"x5c"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return bad("header json")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(headerJSON, &members); err != nil {
		return bad("header json")
	}
	if _, ok := members["crit"]; ok {
		return bad("header has a crit member")
	}
	if header.Alg != "ES256" {
		return bad("alg %q is not ES256", header.Alg)
	}
	if len(header.X5C) != 3 {
		return bad("x5c has %d certificates, want 3", len(header.X5C))
	}
	certs := make([]*x509.Certificate, 3)
	for i, s := range header.X5C {
		der, err := base64.StdEncoding.Strict().DecodeString(s)
		if err != nil {
			return bad("x5c[%d] encoding", i)
		}
		if certs[i], err = x509.ParseCertificate(der); err != nil {
			return bad("x5c[%d] certificate", i)
		}
	}
	leaf, inter, root := certs[0], certs[1], certs[2]
	if !inter.IsCA || !inter.BasicConstraintsValid {
		return bad("intermediate is not a CA")
	}

	intermediates := x509.NewCertPool()
	intermediates.AddCert(inter)
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots:         v.roots,
		Intermediates: intermediates,
		CurrentTime:   v.now(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return bad("chain: %v", err)
	}
	if !hasExtension(leaf, leafMarkerOID) {
		return bad("leaf lacks the App Store leaf marker")
	}
	if !hasExtension(inter, interMarkerOID) {
		return bad("intermediate lacks the App Store intermediate marker")
	}
	// The chain must be exactly the one Apple sent: leaf, x5c[1], x5c[2].
	exact := false
	for _, chain := range chains {
		if len(chain) == 3 && chain[1].Equal(inter) && chain[2].Equal(root) {
			exact = true
			break
		}
	}
	if !exact {
		return bad("verified chain is not leaf, x5c[1], x5c[2]")
	}

	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return bad("leaf key is not ECDSA P-256")
	}
	if len(sig) != 64 {
		return bad("signature is %d bytes, want 64", len(sig))
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, sum[:], r, s) {
		return bad("signature does not verify")
	}

	if err := json.Unmarshal(payload, dst); err != nil {
		return bad("payload json: %v", err)
	}
	return nil
}
