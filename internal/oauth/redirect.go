package oauth

import (
	"errors"
	"net"
	"net/url"
)

const maxRedirectURI = 2000

// ValidateRedirectURI accepts https URIs and http loopback URIs, without
// credentials or fragments.
func ValidateRedirectURI(raw string) error {
	if raw == "" || len(raw) > maxRedirectURI {
		return errors.New("redirect URI empty or too long")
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
	host := u.Hostname()
	if host == "" {
		return errors.New("redirect URI has no host")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("http redirect URI must use a loopback host")
	}
	return errors.New("redirect URI must use https")
}
