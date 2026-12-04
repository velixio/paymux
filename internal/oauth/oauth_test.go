package oauth

import (
	"reflect"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/auth"
)

func TestValidateRedirectURI(t *testing.T) {
	ok := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://127.0.0.1:33418/callback",
		"http://localhost:8080/cb",
		"http://[::1]:9/cb",
	}
	bad := []string{
		"http://example.com/cb",
		"http://localhost.evil.com/cb",
		"https://a@evil.com/cb",
		"https://x.com/cb#f",
		"javascript:alert(1)",
		"",
		"https://example.com/" + strings.Repeat("a", 2000),
	}
	for _, u := range ok {
		if err := ValidateRedirectURI(u); err != nil {
			t.Errorf("%q refused: %v", u, err)
		}
	}
	for _, u := range bad {
		if err := ValidateRedirectURI(u); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestVerifyPKCE(t *testing.T) {
	v := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	c := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !VerifyPKCE(v, c) {
		t.Error("RFC pair failed")
	}
	if VerifyPKCE(v+"x", c) {
		t.Error("wrong verifier passed")
	}
	if VerifyPKCE(v[:42], c) {
		t.Error("42-char verifier passed")
	}
}

func TestParseScopes(t *testing.T) {
	got, err := ParseScopes("payments refunds")
	if err != nil || !reflect.DeepEqual(got, []string{"read", "payments", "refunds"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := ParseScopes("admin"); err == nil {
		t.Error("admin accepted")
	}
}

func TestNewToken(t *testing.T) {
	raw, hash := NewToken(AccessPrefix)
	if !strings.HasPrefix(raw, AccessPrefix) || hash != auth.HashToken(raw) {
		t.Fatal("bad token")
	}
	if r2, _ := NewToken(AccessPrefix); r2 == raw {
		t.Fatal("not random")
	}
}

func TestServerMetadata(t *testing.T) {
	m := ServerMetadata("https://h")
	for k, want := range map[string]string{
		"issuer":                 "https://h",
		"authorization_endpoint": "https://h/dashboard/oauth/authorize",
		"token_endpoint":         "https://h/oauth/token",
		"registration_endpoint":  "https://h/oauth/register",
		"revocation_endpoint":    "https://h/oauth/revoke",
	} {
		if m[k] != want {
			t.Errorf("%s = %v, want %s", k, m[k], want)
		}
	}
	if !reflect.DeepEqual(m["code_challenge_methods_supported"], []string{"S256"}) ||
		!reflect.DeepEqual(m["scopes_supported"], Scopes) ||
		!reflect.DeepEqual(m["token_endpoint_auth_methods_supported"], []string{"none"}) {
		t.Errorf("metadata: %v", m)
	}
	if ResourceMetadata("https://h")["resource"] != "https://h/mcp" {
		t.Error("resource")
	}
}
