// Package oauth holds the pure building blocks of the hub's OAuth 2.1
// server: token formats, PKCE, scopes and lifetimes.
package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/authz"
)

const (
	AccessPrefix  = "pmoa_"
	RefreshPrefix = "pmor_"
	CodePrefix    = "pmoc_"

	AccessTTL           = time.Hour
	CodeTTL             = 60 * time.Second
	RefreshIdle         = 30 * 24 * time.Hour
	GrantMax            = 90 * 24 * time.Hour
	UnapprovedClientTTL = 24 * time.Hour
)

// Scopes are the scopes a client may request.
var Scopes = []string{"read", "logs", "audit", "payments", "refunds"}

// ScopeActions maps each scope to the actions it can grant.
var ScopeActions = map[string][]authz.Action{
	"read":     {authz.PaymentRead},
	"logs":     {authz.LogsRead},
	"audit":    {authz.AuditRead},
	"payments": {authz.PaymentCancel},
	"refunds":  {authz.RefundCreate},
}

// NewToken returns a random token with the prefix and its stored hash.
func NewToken(prefix string) (raw, hash string) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("oauth: random source failed: " + err.Error())
	}
	raw = prefix + base64.RawURLEncoding.EncodeToString(b)
	return raw, auth.HashToken(raw)
}

// VerifyPKCE checks an S256 code challenge against the verifier.
func VerifyPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, c := range verifier {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

// ParseScopes parses a space separated scope string; "read" is always included.
func ParseScopes(raw string) ([]string, error) {
	seen := map[string]bool{"read": true}
	out := []string{"read"}
	for _, s := range strings.Fields(raw) {
		if _, ok := ScopeActions[s]; !ok {
			return nil, fmt.Errorf("unknown scope %q", s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}
