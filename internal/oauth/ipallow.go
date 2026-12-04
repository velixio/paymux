package oauth

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/velixio/paymux/internal/clientip"
	"github.com/velixio/paymux/internal/store"
)

// ParseAllowEntry parses one allowlist entry: a CIDR, or a single address
// (which becomes /32 or /128). A /0 prefix would allow everyone and is refused.
func ParseAllowEntry(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	var p netip.Prefix
	if strings.Contains(s, "/") {
		var err error
		if p, err = netip.ParsePrefix(s); err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid CIDR %q", s)
		}
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid address %q", s)
		}
		a = a.Unmap()
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, fmt.Errorf("%q would allow every address", s)
	}
	return p.Masked(), nil
}

// AllowedIP reports whether ip may call. An empty list allows everyone; an
// unparsable ip or entry never matches.
func AllowedIP(rows []store.MCPIPAllowRow, ip string) bool {
	if len(rows) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(ip, "[]"))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, r := range rows {
		p, err := ParseAllowEntry(r.CIDR)
		if err != nil {
			continue
		}
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// CheckIP applies the org's MCP IP allowlist to the request. When it refuses
// it has written the 403 answer and returns false.
func (s *Server) CheckIP(w http.ResponseWriter, r *http.Request, orgID string) bool {
	var rows []store.MCPIPAllowRow
	err := s.DB.Read(r.Context(), func(q store.Querier) (err error) {
		rows, err = store.ListMCPIPAllow(r.Context(), q, orgID)
		return
	})
	if err != nil {
		s.logger().Error("oauth: read ip allowlist", "err", err.Error())
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return false
	}
	ip := clientip.From(r, s.TrustedProxies)
	if AllowedIP(rows, ip) {
		return true
	}
	s.logger().Info("oauth: ip not allowed", "ip", ip)
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "ip_not_allowed"})
	return false
}
