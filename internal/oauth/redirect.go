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
