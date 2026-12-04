package oauth

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

const maxRedirectURI = 2000

// ValidateRedirectURI accepts https URIs and http loopback URIs, without
// credentials or fragments.
func ValidateRedirectURI(raw string) error {
	if raw == "" || len(raw) > maxRedirectURI {
		return errors.New("redirect URI empty or too long")
	}
	if strings.Contains(raw, "#") {
		return errors.New("redirect URI must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("redirect URI is not a valid URL")
	}
	if u.User != nil {
		return errors.New("redirect URI must not contain credentials")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return errors.New("redirect URI must not contain a fragment")
	}
	if !strings.HasPrefix(raw, u.Scheme+":") {
		return errors.New("redirect URI scheme must be lowercase")
	}
	if !strictAuthority(rawAuthority(raw)) {
		return errors.New("redirect URI host has characters that are not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("redirect URI has no host")
	}
	if host != strings.ToLower(host) {
		return errors.New("redirect URI host must be lowercase")
	}
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("redirect URI has an empty port")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || p[0] < '0' || p[0] > '9' {
			return errors.New("redirect URI port is invalid")
		}
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return errors.New("http redirect URI must use a loopback host")
	}
	return errors.New("redirect URI must use https")
}

// rawAuthority is the host[:port] of raw exactly as written (no decoding).
func rawAuthority(raw string) string {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// StrictAuthority reports whether a host[:port] is made only of lowercase
// letters, digits, dots and hyphens, or is the bracketed [::1], with an
// optional numeric port. Anything else (percent escapes, ";", ",", quotes) is
// refused so a host can never carry syntax into a header such as a CSP.
func StrictAuthority(a string) bool { return strictAuthority(a) }

func strictAuthority(a string) bool {
	host, port := a, ""
	if strings.HasPrefix(a, "[") {
		i := strings.Index(a, "]")
		if i < 0 || a[:i+1] != "[::1]" {
			return false
		}
		host, port = a[:i+1], a[i+1:]
		if port != "" {
			if port[0] != ':' {
				return false
			}
			port = port[1:]
		}
		host = ""
	} else if i := strings.LastIndex(a, ":"); i >= 0 {
		host, port = a[:i], a[i+1:]
	}
	if host == "" && !strings.HasPrefix(a, "[") {
		return false
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
