package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/clientip"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
)

// mcpRequestsPerMinute bounds one grant's requests.
const mcpRequestsPerMinute = 120

// mcpAnonPerMinute bounds unauthenticated calls per client network.
const mcpAnonPerMinute = 60

// mcpTouchEvery bounds how often a grant's last use is written.
const mcpTouchEvery = time.Minute

// MCPHandler serves POST /mcp for OAuth-signed AI clients.
func (d *Dashboard) MCPHandler() http.Handler {
	return &mcp.Server{Tools: d.mcpTools(), Auth: d.mcpAuth, Base: d.mcpBase(), Logger: d.o.Logger}
}

func (d *Dashboard) mcpBase() string {
	if d.o.OAuth != nil && d.o.OAuth.Base != "" {
		return strings.TrimRight(d.o.OAuth.Base, "/")
	}
	return strings.TrimRight(d.o.BaseURL.String(), "/")
}

// mcpTools are the tools /mcp offers; each carries the scope and the action
// its user's role must still grant.
func (d *Dashboard) mcpTools() []mcp.Tool {
	return append(append(append(append([]mcp.Tool{d.toolWhoami()}, d.readTools()...), d.paymentTools()...), d.refundTools()...), d.adminTools()...)
}

func (d *Dashboard) toolWhoami() mcp.Tool {
	return mcp.Tool{
		Name:        "whoami",
		Scope:       "read",
		Action:      authz.AgentConnect,
		Description: "Shows who this connection acts for: the user's id, the org, the mode, the granted scopes and apps, and the actions the user's role grants now.",
		Call: func(_ context.Context, c mcp.Caller, _ json.RawMessage) (any, error) {
			return map[string]any{"user_id": c.UserID, "org_id": c.OrgID, "grant_id": c.GrantID, "client_id": c.ClientID,
				"mode": c.Mode, "scopes": c.Scopes, "app_ids": c.AppIDs, "actions": c.Actions}, nil
		},
	}
}

// mcpAuth turns the bearer access token into a Caller. Every call re-reads the
// grant and the user, so revoking a grant, disabling a user or lowering a role
// takes effect at once.
func (d *Dashboard) mcpAuth(w http.ResponseWriter, r *http.Request) (mcp.Caller, bool) {
	ctx := r.Context()
	ip := d.clientIP(r)
	fail := func(err error) (mcp.Caller, bool) {
		d.o.Logger.Error("dashboard: mcp auth", "err", err)
		writeMCPError(w, http.StatusInternalServerError, "server_error")
		return mcp.Caller{}, false
	}
	raw := ""
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		raw = h[7:]
	}
	hasToken := strings.HasPrefix(raw, oauth.AccessPrefix) && len(raw) <= 128

	var (
		tok   store.OAuthTokenRow
		grant store.OAuthGrantRow
		haveG bool
		allow []store.MCPIPAllowRow
		org   = d.sessionOrg(ctx)
	)
	err := d.o.DB.Read(ctx, func(q store.Querier) error {
		if hasToken {
			t, err := store.OAuthTokenByHash(ctx, q, auth.HashToken(raw))
			if err == nil {
				tok = t
				g, err := store.GetOAuthGrant(ctx, q, t.GrantID)
				switch {
				case err == nil:
					grant, haveG, org = g, true, g.OrgID
				case !errors.Is(err, store.ErrNotFound):
					return err
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		var err error
		allow, err = store.ListMCPIPAllow(ctx, q, org)
		return err
	})
	if err != nil {
		return fail(err)
	}
	// The allowlist comes first so a refused network learns nothing about tokens.
	if !oauth.AllowedIP(allow, ip) {
		d.o.Logger.Info("dashboard: mcp ip not allowed", "ip", ip)
		writeMCPError(w, http.StatusForbidden, "ip_not_allowed")
		return mcp.Caller{}, false
	}
	unauthorized := func() (mcp.Caller, bool) {
		// Unauthenticated calls are counted per network, so a flood of guesses
		// is slowed down.
		key, now := clientip.Group(ip), d.o.Now()
		if d.mcpAnonLimit.locked(key, now) {
			w.Header().Set("Retry-After", "60")
			writeMCPError(w, http.StatusTooManyRequests, "rate_limited")
			return mcp.Caller{}, false
		}
		d.mcpAnonLimit.fail(key, now)
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+d.mcpBase()+`/.well-known/oauth-protected-resource"`)
		writeMCPError(w, http.StatusUnauthorized, "invalid_token")
		return mcp.Caller{}, false
	}
	now := d.o.Now()
	if !hasToken || !haveG || tok.Kind != "access" || !now.Before(tok.ExpiresAt) ||
		!grant.RevokedAt.IsZero() || !now.Before(grant.ExpiresAt) {
		return unauthorized()
	}
	user, err := d.o.DB.UserByID(ctx, grant.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return unauthorized()
	}
	if err != nil {
		return fail(err)
	}
	ok, err := d.UserCanConnect(ctx, grant.UserID)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return unauthorized()
	}
	if d.mcpLimit.locked(grant.ID, now) {
		w.Header().Set("Retry-After", "60")
		writeMCPError(w, http.StatusTooManyRequests, "rate_limited")
		return mcp.Caller{}, false
	}
	d.mcpLimit.fail(grant.ID, now) // counts the request
	if now.Sub(grant.LastUsedAt) > mcpTouchEvery {
		err := d.o.DB.Write(ctx, func(tx store.Tx) error { return store.TouchOAuthGrant(ctx, tx, grant.ID, now, ip) })
		if err != nil {
			d.o.Logger.Warn("dashboard: touch oauth grant", "err", err)
		}
	}
	actor := authz.Actor{Kind: authz.KindUser, ID: user.ID, Role: authz.Role(user.Role), OrgID: grant.OrgID}
	appIDs := grant.AppIDs
	if user.AppScope == "apps" && user.Role != string(authz.RoleAdmin) {
		mine, err := d.o.DB.UserEffectiveAppIDs(ctx, user.ID)
		if err != nil {
			return fail(err)
		}
		// The user's current apps bound the grant: an empty grant means all of
		// the user's apps, and nothing left over means nothing is visible.
		appIDs = mine
		if len(grant.AppIDs) > 0 {
			appIDs = slices.DeleteFunc(slices.Clone(grant.AppIDs), func(id string) bool { return !slices.Contains(mine, id) })
		}
		actor.Scoped, actor.Apps = true, appIDs
		if len(appIDs) == 0 {
			appIDs = []string{noApps}
		}
	}
	var actions []authz.Action
	for _, a := range authz.AllActions {
		if authz.CanWith(d.roles, actor, a, authz.Resource{}) {
			actions = append(actions, a)
		}
	}
	return mcp.Caller{UserID: user.ID, OrgID: grant.OrgID, GrantID: grant.ID, ClientID: grant.ClientID, Mode: grant.Mode, IP: ip,
		Scopes: grant.Scopes, AppIDs: appIDs, Actions: actions}, true
}

func writeMCPError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}` + "\n"))
}
