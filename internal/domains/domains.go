// Package domains routes requests by Host: the base host serves everything,
// app custom domains serve only customer-facing routes (§6.2), unknown hosts
// get 421. It also answers Caddy's on-demand TLS "ask" requests.
package domains

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Domain statuses.
const (
	StatusPending = "pending"
	StatusActive  = "active"
	StatusFailed  = "failed"
)

// Domain is an app custom domain.
type Domain struct {
	AppID string
	// TwinID is the app of the other mode of AppID (its test app, for a live
	// app): a custom domain serves both, as they are one product.
	TwinID string
	Status string
	// TXTVerified is set once the DNS TXT challenge (ChallengeName,
	// ChallengeValue) was seen. Only then may a pending domain get a
	// certificate, which its activation fetch needs.
	TXTVerified bool
}

// ChallengePrefix is prepended to a host to get the name of its challenge TXT
// record.
const ChallengePrefix = "_paymux-challenge."

// ChallengeName is the DNS name whose TXT record proves control of host.
func ChallengeName(host string) string { return ChallengePrefix + Normalize(host) }

// ChallengeValue is the TXT record value that proves control of a domain with
// the given token.
func ChallengeValue(token string) string { return "paymux-verify=" + token }

// Lookup finds a custom domain by normalised host.
type Lookup interface {
	LookupHost(ctx context.Context, host string) (Domain, bool, error)
}

type ctxKey struct{}

// hostApps are the apps a custom domain serves: its own and that app's twin.
type hostApps struct{ app, twin string }

// AppFrom returns the app id bound to a custom-domain request.
func AppFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxKey{}).(hostApps)
	return v.app, ok
}

// ServesApp reports whether the request may show pages of appID: always off a
// custom domain, and on one only for the domain's app or that app's twin.
func ServesApp(ctx context.Context, appID string) bool {
	v, ok := ctx.Value(ctxKey{}).(hostApps)
	return !ok || appID != "" && (appID == v.app || appID == v.twin)
}

// customerPrefixes are the only routes served on app custom domains.
var customerPrefixes = []string{"/pay/", "/return/", "/i/", "/s/", "/assets/", "/theme/", "/l/", "/.well-known/paymux/", "/csp-report"}

// IsCustomerRoute reports whether path may be served on a custom domain.
func IsCustomerRoute(path string) bool {
	for _, p := range customerPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// pagePrefixes are the customer pages. With a checkout origin the base host
// redirects them there; /assets/ and /theme/ are not among them because the
// dashboard needs them on the base host too.
var pagePrefixes = []string{"/pay/", "/return/", "/i/", "/s/", "/l/", "/sim/", "/crypto/"}

func hasPrefix(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// IsCheckoutRoute reports whether path is served on the checkout host: the
// customer pages, the simulator's page, the assets and themes they use, and
// the endpoint their policy reports violations to (browsers do not follow a
// redirect with a report, so it is served on both hosts).
func IsCheckoutRoute(path string) bool {
	return hasPrefix(path, pagePrefixes) || strings.HasPrefix(path, "/assets/") || strings.HasPrefix(path, "/theme/") ||
		path == "/csp-report"
}

// Normalize lower-cases a host and strips any port.
func Normalize(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func servable(d Domain) bool { return d.Status == StatusActive || d.Status == StatusPending }

// Router dispatches by Host.
type Router struct {
	BaseHost string
	Lookup   Lookup
	Base     http.Handler // everything on the base host
	Customer http.Handler // customer routes on custom hosts (app id in context)

	// CheckoutHost, CheckoutOrigin and Checkout are set when the customer pages
	// have an origin of their own (PAYMUX_CHECKOUT_URL): that host serves the
	// checkout routes through Checkout and nothing else, and the base host
	// answers the customer pages with a 308 to CheckoutOrigin.
	CheckoutHost   string
	CheckoutOrigin string // scheme://host[:port], no trailing slash
	Checkout       http.Handler
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := Normalize(r.Host)
	if rt.Checkout != nil && host == Normalize(rt.CheckoutHost) {
		if !IsCheckoutRoute(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		rt.Checkout.ServeHTTP(w, r)
		return
	}
	if host == Normalize(rt.BaseHost) {
		if rt.Checkout != nil && hasPrefix(r.URL.Path, pagePrefixes) {
			http.Redirect(w, r, rt.CheckoutOrigin+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		rt.Base.ServeHTTP(w, r)
		return
	}
	d, ok, err := rt.Lookup.LookupHost(r.Context(), host)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok || !servable(d) {
		http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
		return
	}
	if !IsCustomerRoute(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	rt.Customer.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, hostApps{app: d.AppID, twin: d.TwinID})))
}

// TLSAllowOptions configures the handler for Caddy's on-demand TLS "ask".
type TLSAllowOptions struct {
	BaseHost string
	// ExtraHosts are further hosts of the hub itself (the checkout host) that
	// always get a certificate.
	ExtraHosts []string
	Lookup     Lookup
	// Resolve returns the addresses a host name resolves to; nil uses the
	// system resolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Timeout bounds the DNS lookups of one request (default 3 seconds).
	Timeout time.Duration
}

// TLSAllow answers Caddy's on_demand_tls ask: 200 when a certificate may be
// issued for the domain, 403 when not. Mount it on the internal listener only.
//
// Certificates are a limited resource (the CA caps how many it issues), and a
// domain is added in the dashboard by anyone with the right, so the answer is
// 200 only for
//
//   - the base host,
//   - a domain whose ownership was verified (active), and
//   - a domain still pending activation only once its DNS TXT challenge was
//     proven (the activation check needs a certificate to fetch its token over
//     https) and while its A or AAAA records already lead to the hub, that is,
//     include one of the base host's.
//
// Everything else, including a pending domain without the TXT proof or whose
// DNS cannot be read, is 403.
type TLSAllow struct{ o TLSAllowOptions }

// NewTLSAllow builds the handler.
func NewTLSAllow(o TLSAllowOptions) *TLSAllow {
	if o.Resolve == nil {
		o.Resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Second
	}
	return &TLSAllow{o: o}
}

// TLSAllowHandler is NewTLSAllow with the system resolver.
func TLSAllowHandler(baseHost string, lookup Lookup) http.Handler {
	return NewTLSAllow(TLSAllowOptions{BaseHost: baseHost, Lookup: lookup})
}

func (h *TLSAllow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := Normalize(r.URL.Query().Get("domain"))
	switch {
	case host == "":
		http.Error(w, "domain required", http.StatusBadRequest)
		return
	case host == Normalize(h.o.BaseHost):
		w.WriteHeader(http.StatusOK)
		return
	}
	for _, x := range h.o.ExtraHosts {
		if host == Normalize(x) {
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	d, ok, err := h.o.Lookup.LookupHost(r.Context(), host)
	if err != nil {
		http.Error(w, "lookup failed", http.StatusServiceUnavailable)
		return
	}
	switch {
	case !ok:
	case d.Status == StatusActive:
		w.WriteHeader(http.StatusOK)
		return
	case d.Status == StatusPending && d.TXTVerified && h.pointsHere(r.Context(), host):
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Error(w, "not allowed", http.StatusForbidden)
}

// pointsHere reports whether host resolves to at least one address the base
// host resolves to.
func (h *TLSAllow) pointsHere(ctx context.Context, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, h.o.Timeout)
	defer cancel()
	hub, err := h.o.Resolve(ctx, Normalize(h.o.BaseHost))
	if err != nil || len(hub) == 0 {
		return false
	}
	theirs, err := h.o.Resolve(ctx, host)
	if err != nil {
		return false
	}
	for _, a := range theirs {
		for _, b := range hub {
			if a.Unmap() == b.Unmap() {
				return true
			}
		}
	}
	return false
}
