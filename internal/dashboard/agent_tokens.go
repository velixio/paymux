package dashboard

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/store"
)

// Agent token scopes. read lists and reads payments; payments also approves,
// rejects and syncs them. Neither refunds, pays out or changes settings.
const (
	AgentScopeRead     = "read"
	AgentScopePayments = "payments"

	agentTokenPrefix  = "pmat_"
	agentTokenMaxDays = 30
)

// AgentScopes lists every agent token scope.
var AgentScopes = []string{AgentScopeRead, AgentScopePayments}

// agentScopeActions are the actions a scope lets a token use, always within
// what its user's role allows.
var agentScopeActions = map[string][]authz.Action{
	AgentScopeRead:     {authz.PaymentRead},
	AgentScopePayments: {authz.PaymentRead, authz.PaymentCancel},
}

// AgentTokens mints and revokes agent tokens. It is used from the host's
// command line, never from a web form: whoever can run it already holds the
// database.
type AgentTokens struct {
	DB  *store.DB
	Now func() time.Time
}

func (a AgentTokens) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// AgentTokenInput describes a token to mint.
type AgentTokenInput struct {
	Email, Name, Mode string
	Scopes            []string
	Days              int
}

// Create mints a token for the user with this email and returns its row and
// the token, which is not stored and cannot be shown again.
func (a AgentTokens) Create(ctx context.Context, in AgentTokenInput) (store.AgentTokenRow, string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		return store.AgentTokenRow{}, "", invalid("a name of 1 to 64 characters is required")
	}
	if in.Mode != "live" && in.Mode != "test" {
		return store.AgentTokenRow{}, "", invalid("mode must be live or test")
	}
	if in.Days < 1 || in.Days > agentTokenMaxDays {
		return store.AgentTokenRow{}, "", invalid("days must be 1 to %d", agentTokenMaxDays)
	}
	var scopes []string
	for _, s := range in.Scopes {
		s = strings.TrimSpace(s)
		if !slices.Contains(AgentScopes, s) {
			return store.AgentTokenRow{}, "", invalid("unknown scope %q (scopes: %s)", s, strings.Join(AgentScopes, ", "))
		}
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	if len(scopes) == 0 {
		return store.AgentTokenRow{}, "", invalid("at least one scope is required (%s)", strings.Join(AgentScopes, ", "))
	}
	slices.Sort(scopes)
	if _, err := a.DB.FirstOrgID(ctx); errors.Is(err, store.ErrNotFound) {
		return store.AgentTokenRow{}, "", invalid("the hub has no org yet: start paymux serve once first")
	} else if err != nil {
		return store.AgentTokenRow{}, "", err
	}
	u, err := a.DB.UserByEmail(ctx, in.Email)
	if errors.Is(err, store.ErrNotFound) {
		return store.AgentTokenRow{}, "", invalid("no user with email %s", strings.ToLower(strings.TrimSpace(in.Email)))
	}
	if err != nil {
		return store.AgentTokenRow{}, "", err
	}
	if u.Disabled {
		return store.AgentTokenRow{}, "", invalid("user %s is disabled", u.Email)
	}
	// A token is a delegation: refuse scopes the user's built-in role cannot
	// use. A custom role is checked on every request instead.
	if _, builtin := authz.BuiltinRoles()[authz.Role(u.Role)]; builtin {
		actor := authz.Actor{Kind: authz.KindUser, ID: u.ID, Role: authz.Role(u.Role)}
		for _, s := range scopes {
			for _, act := range agentScopeActions[s] {
				if !authz.Can(actor, act, authz.Resource{}) {
					return store.AgentTokenRow{}, "", invalid("the %s role of %s cannot use scope %s", u.Role, u.Email, s)
				}
			}
		}
	}
	token := agentTokenPrefix + randomBase62(32)
	now := a.now()
	row := store.AgentTokenRow{ID: ids.New("agt"), UserID: u.ID, Name: name, TokenHash: auth.HashToken(token),
		Scopes: scopes, Mode: in.Mode, CreatedAt: now, ExpiresAt: now.Add(time.Duration(in.Days) * 24 * time.Hour)}
	org, err := a.DB.FirstOrgID(ctx)
	if err != nil {
		return store.AgentTokenRow{}, "", err
	}
	// The token and its audit entry commit together: no token exists that
	// the audit log does not show.
	if err := a.DB.Write(ctx, func(tx store.Tx) error {
		if err := store.InsertAgentToken(ctx, tx, row); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: audit.System, Action: "agent_token.create", Target: row.ID,
			After: map[string]any{"user": u.ID, "name": name, "scopes": scopes, "mode": in.Mode, "expires_at": row.ExpiresAt.UnixMilli()}})
	}); err != nil {
		return store.AgentTokenRow{}, "", err
	}
	return row, token, nil
}

// Revoke ends a token now. It reports false when no active token has this id.
func (a AgentTokens) Revoke(ctx context.Context, id string) (bool, error) {
	ok, err := a.DB.RevokeAgentToken(ctx, id, a.now())
	if err != nil || !ok {
		return ok, err
	}
	return true, a.record(ctx, "agent_token.revoke", id, nil)
}

// List returns every token, newest first.
func (a AgentTokens) List(ctx context.Context) ([]store.AgentTokenRow, error) {
	return a.DB.ListAgentTokens(ctx)
}

func (a AgentTokens) record(ctx context.Context, action, target string, after any) error {
	org, err := a.DB.FirstOrgID(ctx)
	if err != nil {
		return err
	}
	return a.DB.Write(ctx, func(tx store.Tx) error {
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: audit.System, Action: action, Target: target, After: after})
	})
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// randomBase62 returns n random Base62 characters (about 5.95 bits each).
func randomBase62(n int) string {
	out := make([]byte, n)
	limit := big.NewInt(int64(len(base62)))
	for i := range out {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic("dashboard: no randomness")
		}
		out[i] = base62[v.Int64()]
	}
	return string(out)
}
