package dashboard

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/store"
)

// The logs and audit tools answer what the dashboard's Logs and Audit pages
// show to a role holding the same action: not narrowed by the grant's mode
// (both modes are shown). A grant limited to some apps sees only those apps'
// log rows, and audit is refused to it.

const (
	logsScope  = "logs"
	auditScope = "audit"
)

func (d *Dashboard) adminTools() []mcp.Tool { return []mcp.Tool{d.toolListLogs(), d.toolListAudit()} }

func adminTool(name, desc, scope string, action authz.Action, input json.RawMessage, call func(context.Context, mcp.Caller, json.RawMessage) (any, error)) mcp.Tool {
	return mcp.Tool{Name: name, Description: desc, Scope: scope, Action: action, Input: input, Call: call}
}

// sinceArg parses an optional RFC3339 time.
func sinceArg(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, mcpInvalid("since must be an RFC3339 time, such as 2026-12-01T00:00:00Z")
	}
	return t.UTC(), nil
}

// redactedJSON redacts a stored JSON document again; it stays a JSON value
// when the result is still valid JSON, else it is returned as a string.
func (d *Dashboard) redactedJSON(s string) any {
	s = d.logOut(s)
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return s
}

type logOutRow struct {
	ID                string    `json:"id"`
	At                time.Time `json:"at"`
	Level             string    `json:"level"`
	Kind              string    `json:"kind"`
	Component         string    `json:"component"`
	Msg               string    `json:"msg"`
	RequestID         string    `json:"request_id,omitempty"`
	JobID             string    `json:"job_id,omitempty"`
	AppID             string    `json:"app_id,omitempty"`
	PaymentID         string    `json:"payment_id,omitempty"`
	AttemptID         string    `json:"attempt_id,omitempty"`
	RefundID          string    `json:"refund_id,omitempty"`
	SubscriptionID    string    `json:"subscription_id,omitempty"`
	ProviderAccountID string    `json:"provider_account_id,omitempty"`
	Connector         string    `json:"connector,omitempty"`
	Status            int       `json:"status,omitempty"`
	DurationMS        int64     `json:"duration_ms,omitempty"`
	Attrs             any       `json:"attrs,omitempty"`
}

func (d *Dashboard) viewLogOut(r store.LogRow) logOutRow {
	o := d.logOut
	return logOutRow{ID: r.ID, At: r.At.UTC(), Level: r.Level, Kind: r.Kind, Component: o(r.Component), Msg: o(r.Msg),
		RequestID: o(r.RequestID), JobID: o(r.JobID), AppID: o(r.AppID), PaymentID: o(r.PaymentID), AttemptID: o(r.AttemptID),
		RefundID: o(r.RefundID), SubscriptionID: o(r.SubscriptionID), ProviderAccountID: o(r.ProviderAccountID),
		Connector: o(r.Connector), Status: r.Status, DurationMS: r.DurationMS, Attrs: d.redactedJSON(r.Attrs)}
}

func (d *Dashboard) toolListLogs() mcp.Tool {
	return adminTool("list_logs", "Lists the hub's error and warning log, newest first, redacted as on the dashboard's Logs page. Request and response bodies are not included.",
		logsScope, authz.LogsRead, listSchema(map[string]any{
			"level": map[string]any{"type": "string", "enum": logLevels, "description": "only rows of this level"},
			"since": strProp("only rows at or after this RFC3339 time"),
		}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Level string `json:"level"`
				Since string `json:"since"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			if a.Level != "" && !slices.Contains(logLevels, a.Level) {
				return nil, mcpInvalid("level must be one of " + strings.Join(logLevels, ", "))
			}
			since, err := sinceArg(a.Since)
			if err != nil {
				return nil, err
			}
			if d.logsDisabled() {
				return nil, &mcp.ToolError{Code: "unavailable", Message: "the error log in the database is not available on this instance"}
			}
			// An all-apps grant sees what the Logs page shows; a grant on apps sees only
			// those apps' rows, never process-wide or app-less ones.
			c.AppIDs = dedupe(c.AppIDs)
			sf := store.LogFilter{OrgID: c.OrgID, IncludeUnscoped: len(c.AppIDs) == 0, AppIDs: c.AppIDs, Level: a.Level, From: since,
				BeforeAt: cur.CreatedAt, BeforeID: cur.ID, Limit: limit + 1}
			var rows []store.LogRow
			if err := d.o.LogDB.Read(ctx, func(q store.Querier) (err error) { rows, err = store.SearchLogs(ctx, q, sf); return }); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(r store.LogRow) (time.Time, string) { return r.At, r.ID })
			out := make([]logOutRow, 0, len(rows))
			for _, r := range rows {
				out = append(out, d.viewLogOut(r))
			}
			return map[string]any{"logs": out, "next_cursor": next}, nil
		})
}

type auditOutRow struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	ActorType string    `json:"actor_type"`
	ActorID   string    `json:"actor_id,omitempty"`
	Action    string    `json:"action"`
	Target    string    `json:"target,omitempty"`
	Before    any       `json:"before,omitempty"`
	After     any       `json:"after,omitempty"`
	IP        string    `json:"ip,omitempty"`
}

func jsonOrString(s string) any {
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return s
}

func (d *Dashboard) toolListAudit() mcp.Tool {
	return adminTool("list_audit", "Lists the org's audit log, newest first. Before and after are the redacted values recorded with each change.",
		auditScope, authz.AuditRead, listSchema(map[string]any{
			"action": strProp("only rows of exactly this action, such as setting.update"),
			"target": strProp("only rows about exactly this target"),
			"since":  strProp("only rows at or after this RFC3339 time"),
		}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Action string `json:"action"`
				Target string `json:"target"`
				Since  string `json:"since"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if len(c.AppIDs) > 0 {
				return nil, &mcp.ToolError{Code: "forbidden", Message: "the audit log is org-wide; connect with all apps to read it"}
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			if len(a.Action) > 128 || len(a.Target) > 256 {
				return nil, mcpInvalid("action or target is too long")
			}
			since, err := sinceArg(a.Since)
			if err != nil {
				return nil, err
			}
			f := store.AuditPage{OrgID: c.OrgID, Action: a.Action, Target: a.Target, Since: since, Before: cur.CreatedAt, BeforeID: cur.ID}
			var rows []store.AuditRow
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) { rows, err = store.PageAudit(ctx, q, f, limit+1); return }); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(r store.AuditRow) (time.Time, string) { return r.At, r.ID })
			out := make([]auditOutRow, 0, len(rows))
			for _, r := range rows {
				out = append(out, auditOutRow{ID: r.ID, At: r.At.UTC(), ActorType: r.ActorType, ActorID: r.ActorID, Action: r.Action,
					Target: r.Target, Before: jsonOrString(r.Before), After: jsonOrString(r.After), IP: r.IP})
			}
			return map[string]any{"audit": out, "next_cursor": next}, nil
		})
}
