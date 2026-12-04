// Package mcp serves the Model Context Protocol over Streamable HTTP
// (JSON-RPC, POST only) for AI clients that signed in through OAuth.
package mcp

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/velixio/paymux/internal/authz"
)

// Caller is who a request acts for: the user behind an OAuth grant, limited by
// the grant's scopes, apps and mode and by the user's role as it is now.
type Caller struct {
	UserID, OrgID, GrantID, ClientID, Mode, IP string
	Scopes, AppIDs                             []string
	Actions                                    []authz.Action
}

// Allowed reports whether the caller may use t: its scope was granted and the
// user's role still grants its action. A tool with no scope or no action does
// not need one (whoami).
func (c Caller) Allowed(t Tool) bool {
	if t.Scope != "" && !slices.Contains(c.Scopes, t.Scope) {
		return false
	}
	return t.Action == "" || slices.Contains(c.Actions, t.Action)
}

// App reports whether the grant covers the app (no app list means every app).
func (c Caller) App(appID string) bool {
	return len(c.AppIDs) == 0 || slices.Contains(c.AppIDs, appID)
}

// Tool is one MCP tool. Input is its JSON Schema.
type Tool struct {
	Name, Description, Scope string
	Action                   authz.Action
	Mutates                  bool
	Input                    json.RawMessage
	Call                     func(ctx context.Context, c Caller, args json.RawMessage) (any, error)
}

// ToolError is a refusal the model can read: it is answered as a tool result
// with isError set, not as a protocol error.
type ToolError struct{ Code, Message string }

func (e *ToolError) Error() string { return e.Code + ": " + e.Message }
