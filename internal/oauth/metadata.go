package oauth

import (
	"slices"
	"strings"
)

// ResourceMetadata is the RFC 9728 protected resource document.
func ResourceMetadata(base string) map[string]any {
	base = strings.TrimRight(base, "/")
	return map[string]any{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         slices.Clone(Scopes),
	}
}

// ServerMetadata is the RFC 8414 authorization server document.
func ServerMetadata(base string) map[string]any {
	base = strings.TrimRight(base, "/")
	return map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/dashboard/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"revocation_endpoint":                   base + "/oauth/revoke",
		"code_challenge_methods_supported":      []string{"S256"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"response_types_supported":              []string{"code"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      slices.Clone(Scopes),
	}
}
