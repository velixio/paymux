package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/clientip"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
)

// Alerter raises ops alerts (*notify.Alerts).
type Alerter interface {
	Raise(ctx context.Context, al notify.Alert) error
}

const (
	registerLimit  = 20  // per network (an IPv4 address or an IPv6 /64) an hour
	registerGlobal = 200 // across all networks an hour
	registerWindow = time.Hour
)

// Server is the OAuth authorization server's HTTP side: metadata, dynamic
// client registration, the token endpoint and revocation. The consent page
// lives in the dashboard and calls IssueCode.
type Server struct {
	DB             *store.DB
	Base           string
	Now            func() time.Time
	TrustedProxies []netip.Prefix
	Alerts         Alerter
	Logger         *slog.Logger
	// UserActive is true when the user exists, is enabled and its role still
	// has agent.connect. Nil counts as false.
	UserActive func(ctx context.Context, userID string) (bool, error)

	mu       sync.Mutex
	regTimes map[string][]time.Time
	regAll   []time.Time

	orgMu sync.Mutex
	org   string
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) base() string { return strings.TrimRight(s.Base, "/") }

// Routes registers the OAuth endpoints.
func (s *Server) Routes(m *http.ServeMux) {
	doc := func(f func(string) map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			writeJSON(w, http.StatusOK, f(s.Base))
		}
	}
	m.HandleFunc("GET /.well-known/oauth-protected-resource", doc(ResourceMetadata))
	m.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", doc(ResourceMetadata))
	m.HandleFunc("GET /.well-known/oauth-authorization-server", doc(ServerMetadata))
	m.HandleFunc("POST /oauth/register", s.register)
	m.HandleFunc("POST /oauth/token", s.token)
	m.HandleFunc("POST /oauth/revoke", s.revoke)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	writeJSON(w, status, body)
}

// allowRegistration counts one registration from the network of ip; false
// once its hourly limit or the global one is spent.
func (s *Server) allowRegistration(ip string) bool {
	now := s.now()
	key := clientip.Group(ip)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.regTimes == nil {
		s.regTimes = map[string][]time.Time{}
	}
	recent := func(ts []time.Time) []time.Time {
		kept := make([]time.Time, 0, len(ts))
		for _, t := range ts {
			if now.Sub(t) < registerWindow {
				kept = append(kept, t)
			}
		}
		return kept
	}
	for k, ts := range s.regTimes { // drop idle networks
		if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= registerWindow {
			delete(s.regTimes, k)
		}
	}
	s.regAll = recent(s.regAll)
	kept := recent(s.regTimes[key])
	if len(kept) >= registerLimit || len(s.regAll) >= registerGlobal {
		s.regTimes[key] = kept
		return false
	}
	s.regTimes[key] = append(kept, now)
	s.regAll = append(s.regAll, now)
	return true
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.hubOrg(w, r)
	if !ok || !s.CheckIP(w, r, orgID) {
		return
	}
	ip := clientip.From(r, s.TrustedProxies)
	if !s.allowRegistration(ip) {
		oauthError(w, http.StatusTooManyRequests, "too_many_requests", "too many registrations from this address")
		return
	}
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "body must be JSON")
		return
	}
	if req.AuthMethod != "" && req.AuthMethod != "none" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "only token_endpoint_auth_method none is supported")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "one to ten redirect_uris are required")
		return
	}
	for _, u := range req.RedirectURIs {
		if err := ValidateRedirectURI(u); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		name = "MCP client"
	}
	if len([]rune(name)) > 100 {
		name = string([]rune(name)[:100])
	}
	c := store.OAuthClientRow{ID: ids.New("ocl"), Name: name, RedirectURIs: req.RedirectURIs, CreatedIP: ip, CreatedAt: s.now()}
	if err := s.DB.Write(r.Context(), func(tx store.Tx) error { return store.InsertOAuthClient(r.Context(), tx, c) }); err != nil {
		s.logger().Error("oauth: register client", "err", err.Error())
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

// IssueCode stores a single-use authorization code for the grant and returns
// the raw code (shown once, in the redirect).
func (s *Server) IssueCode(ctx context.Context, tx store.Tx, grantID, redirectURI, challenge string) (string, error) {
	raw, hash := NewToken(CodePrefix)
	err := store.InsertOAuthCode(ctx, tx, store.OAuthCodeRow{Hash: hash, GrantID: grantID, RedirectURI: redirectURI,
		CodeChallenge: challenge, ExpiresAt: s.now().Add(CodeTTL)})
	if err != nil {
		return "", err
	}
	return raw, nil
}

// tokenErr is an RFC 6749 error; as a transaction's error it rolls it back.
type tokenErr struct {
	status       int
	code, detail string
}

func (e *tokenErr) Error() string { return e.code + ": " + e.detail }

func grantErr(detail string) *tokenErr {
	return &tokenErr{http.StatusBadRequest, "invalid_grant", detail}
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "body must be form encoded")
		return
	}
	grantOf := func(ctx context.Context, q store.Querier) (string, error) { return "", store.ErrNotFound }
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		grantOf = func(ctx context.Context, q store.Querier) (string, error) {
			c, err := store.OAuthCodeByHash(ctx, q, hashOf(r.PostForm.Get("code")))
			return c.GrantID, err
		}
	case "refresh_token":
		grantOf = tokenGrant(hashOf(r.PostForm.Get("refresh_token")))
	}
	orgID, ok := s.ipOrg(w, r, grantOf)
	if !ok || !s.CheckIP(w, r, orgID) {
		return
	}
	var (
		resp map[string]any
		err  error
	)
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		resp, err = s.exchangeCode(r)
	case "refresh_token":
		resp, err = s.exchangeRefresh(r)
	default:
		err = &tokenErr{http.StatusBadRequest, "unsupported_grant_type", ""}
	}
	var te *tokenErr
	switch {
	case errors.As(err, &te):
		oauthError(w, te.status, te.code, te.detail)
	case err != nil:
		s.logger().Error("oauth: token", "err", err.Error())
		oauthError(w, http.StatusInternalServerError, "server_error", "")
	default:
		writeJSON(w, http.StatusOK, resp)
	}
}

func tokenGrant(hash string) func(context.Context, store.Querier) (string, error) {
	return func(ctx context.Context, q store.Querier) (string, error) {
		t, err := store.OAuthTokenByHash(ctx, q, hash)
		return t.GrantID, err
	}
}

// ipOrg is the org whose allowlist applies: the org of the grant the request
// names when it is known, else the hub's single org.
func (s *Server) ipOrg(w http.ResponseWriter, r *http.Request, grantOf func(context.Context, store.Querier) (string, error)) (string, bool) {
	var org string
	if err := s.DB.Read(r.Context(), func(q store.Querier) error {
		id, err := grantOf(r.Context(), q)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				s.logger().Warn("oauth: resolve grant for the allowlist", "err", err.Error())
			}
			return nil
		}
		g, err := store.GetOAuthGrant(r.Context(), q, id)
		switch {
		case err == nil:
			org = g.OrgID
		case !errors.Is(err, store.ErrNotFound):
			s.logger().Warn("oauth: read grant for the allowlist", "err", err.Error())
		}
		return nil
	}); err != nil {
		s.logger().Warn("oauth: read for the allowlist", "err", err.Error())
	}
	if org != "" {
		return org, true
	}
	return s.hubOrg(w, r)
}

// hubOrg is the hub's single org, cached once found; it serves the IP
// allowlist where no grant is known yet.
func (s *Server) hubOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	s.orgMu.Lock()
	defer s.orgMu.Unlock()
	if s.org != "" {
		return s.org, true
	}
	org, err := s.DB.FirstOrgID(r.Context())
	if err != nil {
		s.logger().Error("oauth: resolve org", "err", err.Error())
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return "", false
	}
	s.org = org
	return org, true
}

func (s *Server) checkResource(v string, required bool) error {
	if v == "" {
		if required {
			return &tokenErr{http.StatusBadRequest, "invalid_request", "resource is required"}
		}
		return nil
	}
	if v != s.base()+"/mcp" {
		return &tokenErr{http.StatusBadRequest, "invalid_target", "unknown resource"}
	}
	return nil
}

// activeGrant loads the grant and refuses it when revoked, expired, for
// another client, or when its user may no longer connect.
func (s *Server) activeGrant(ctx context.Context, tx store.Tx, id, clientID string) (store.OAuthGrantRow, error) {
	g, err := store.GetOAuthGrant(ctx, tx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return g, grantErr("unknown grant")
		}
		return g, err
	}
	if !g.RevokedAt.IsZero() || !s.now().Before(g.ExpiresAt) {
		return g, grantErr("grant is no longer active")
	}
	if g.ClientID != clientID {
		return g, grantErr("client mismatch")
	}
	active := false
	if s.UserActive != nil {
		if active, err = s.UserActive(ctx, g.UserID); err != nil {
			return g, err
		}
	}
	if !active {
		return g, grantErr("user may no longer connect")
	}
	return g, nil
}

// issue stores a fresh access and refresh token pair for the grant. parent is
// the refresh hash being rotated ("" for the first pair).
func (s *Server) issue(ctx context.Context, tx store.Tx, g store.OAuthGrantRow, parent string) (map[string]any, error) {
	now := s.now()
	access, ah := NewToken(AccessPrefix)
	refresh, rh := NewToken(RefreshPrefix)
	if err := store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: ah, GrantID: g.ID, Kind: "access", ExpiresAt: now.Add(AccessTTL)}); err != nil {
		return nil, err
	}
	if err := store.InsertOAuthToken(ctx, tx, store.OAuthTokenRow{Hash: rh, GrantID: g.ID, Kind: "refresh", ParentHash: parent, ExpiresAt: now.Add(RefreshIdle)}); err != nil {
		return nil, err
	}
	return map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(AccessTTL / time.Second),
		"refresh_token": refresh,
		"scope":         strings.Join(g.Scopes, " "),
	}, nil
}

func (s *Server) exchangeCode(r *http.Request) (map[string]any, error) {
	ctx, f := r.Context(), r.PostForm
	code, verifier, redirect, clientID := f.Get("code"), f.Get("code_verifier"), f.Get("redirect_uri"), f.Get("client_id")
	if code == "" || verifier == "" || redirect == "" || clientID == "" {
		return nil, &tokenErr{http.StatusBadRequest, "invalid_request", "code, code_verifier, redirect_uri and client_id are required"}
	}
	if err := s.checkResource(f.Get("resource"), true); err != nil {
		return nil, err
	}
	// The code is burned first and for good, whatever else fails.
	var (
		row      store.OAuthCodeRow
		replayed bool
		replayG  store.OAuthGrantRow
	)
	err := s.DB.Write(ctx, func(tx store.Tx) (err error) {
		row, err = store.UseOAuthCode(ctx, tx, hashOf(code), s.now())
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		// A used code came back (RFC 6749 4.1.2): revoke the grant it made, and commit.
		used, err := store.OAuthCodeByHash(ctx, tx, hashOf(code))
		if errors.Is(err, store.ErrNotFound) {
			return grantErr("unknown or used code")
		}
		if err != nil {
			return err
		}
		g, err := store.GetOAuthGrant(ctx, tx, used.GrantID)
		if err != nil {
			return err
		}
		if _, err := store.RevokeOAuthGrant(ctx, tx, g.ID, "system", s.now()); err != nil {
			return err
		}
		replayed, replayG = true, g
		return nil
	})
	if err != nil {
		return nil, err
	}
	if replayed {
		s.raiseReuse(ctx, replayG, "mcp.code_reused", "An MCP authorization code was used twice; the connection was revoked.")
		return nil, grantErr("unknown or used code")
	}
	if !s.now().Before(row.ExpiresAt) {
		return nil, grantErr("code expired")
	}
	if row.RedirectURI != redirect {
		return nil, grantErr("redirect_uri mismatch")
	}
	if !VerifyPKCE(verifier, row.CodeChallenge) {
		return nil, grantErr("PKCE verification failed")
	}
	var resp map[string]any
	err = s.DB.Write(ctx, func(tx store.Tx) error {
		g, err := s.activeGrant(ctx, tx, row.GrantID, clientID)
		if err != nil {
			return err
		}
		resp, err = s.issue(ctx, tx, g, "")
		return err
	})
	return resp, err
}

func (s *Server) exchangeRefresh(r *http.Request) (map[string]any, error) {
	ctx, f := r.Context(), r.PostForm
	raw, clientID := f.Get("refresh_token"), f.Get("client_id")
	if raw == "" || clientID == "" {
		return nil, &tokenErr{http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required"}
	}
	var (
		resp    map[string]any
		reusedG store.OAuthGrantRow
		reused  bool
	)
	err := s.DB.Write(ctx, func(tx store.Tx) error {
		hash := hashOf(raw)
		row, wasUsed, err := store.UseRefreshToken(ctx, tx, hash, s.now())
		if errors.Is(err, store.ErrNotFound) {
			return grantErr("unknown refresh token")
		}
		if err != nil {
			return err
		}
		if wasUsed {
			// A rotated token came back: someone holds a copy. End the grant
			// and commit, so the revocation sticks.
			g, err := store.GetOAuthGrant(ctx, tx, row.GrantID)
			if err != nil {
				return err
			}
			if _, err := store.RevokeOAuthGrant(ctx, tx, g.ID, "system", s.now()); err != nil {
				return err
			}
			reused, reusedG = true, g
			return nil
		}
		// Reuse is judged first, so a stolen refresh token replayed with the wrong
		// client or resource still ends the grant. The checks below only gate a
		// rotation, and their error rolls the transaction back.
		if err := s.checkResource(f.Get("resource"), false); err != nil {
			return err
		}
		if !s.now().Before(row.ExpiresAt) {
			return grantErr("refresh token expired")
		}
		g, err := s.activeGrant(ctx, tx, row.GrantID, clientID)
		if err != nil {
			return err
		}
		resp, err = s.issue(ctx, tx, g, hash)
		return err
	})
	if err != nil {
		return nil, err
	}
	if reused {
		s.raiseReuse(ctx, reusedG, "mcp.refresh_reused", "An MCP refresh token was used twice; the connection was revoked.")
		return nil, grantErr("refresh token already used; the grant is revoked")
	}
	return resp, nil
}

func (s *Server) raiseReuse(ctx context.Context, g store.OAuthGrantRow, kind, msg string) {
	s.logger().Warn("oauth: "+kind+", grant revoked", "grant", g.ID, "client", g.ClientID)
	if s.Alerts == nil {
		return
	}
	err := s.Alerts.Raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: kind,
		Message: msg,
		Refs:    map[string]string{"grant": g.ID, "client": g.ClientID, "user": g.UserID}})
	if err != nil {
		s.logger().Warn("oauth: raise alert", "err", err.Error())
	}
}

// revoke implements RFC 7009: it revokes the grant behind the token and
// answers 200 whether or not the token is known.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "body must be form encoded")
		return
	}
	raw := r.PostForm.Get("token")
	orgID, ok := s.ipOrg(w, r, tokenGrant(hashOf(raw)))
	if !ok || !s.CheckIP(w, r, orgID) {
		return
	}
	if raw == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	ctx := r.Context()
	err := s.DB.Write(ctx, func(tx store.Tx) error {
		t, err := store.OAuthTokenByHash(ctx, tx, hashOf(raw))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = store.RevokeOAuthGrant(ctx, tx, t.GrantID, "client", s.now())
		return err
	})
	if err != nil {
		s.logger().Error("oauth: revoke", "err", err.Error())
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func hashOf(raw string) string { return auth.HashToken(raw) }
