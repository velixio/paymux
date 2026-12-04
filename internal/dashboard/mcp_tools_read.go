package dashboard

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/store"
)

// The read tools answer from the same stores as the dashboard's pages. Every
// list is filtered to the caller's org, mode and granted apps in its own query;
// every get of an object outside them answers not_found, as a missing id does,
// so existence does not leak.

const mcpListDefault, mcpListMax = 50, 100

// mcpAnalyticsMaxDays bounds get_analytics' window.
const mcpAnalyticsMaxDays = 366

func (d *Dashboard) readTools() []mcp.Tool {
	return []mcp.Tool{
		d.toolListApps(),
		d.toolListPayments(), d.toolGetPayment(),
		d.toolListRefunds(), d.toolGetRefund(),
		d.toolListCustomers(), d.toolGetCustomer(),
		d.toolListDisputes(), d.toolGetDispute(),
		d.toolListSubscriptions(), d.toolGetSubscription(),
		d.toolListInvoices(), d.toolGetInvoice(),
		d.toolGetAnalytics(),
	}
}

// ---- helpers ----

func mcpInvalid(msg string) error { return &mcp.ToolError{Code: "invalid_request", Message: msg} }

func mcpNotFound(what string) error {
	return &mcp.ToolError{Code: "not_found", Message: "no such " + what}
}

// mcpDecode reads tool arguments strictly: unknown fields are refused.
func mcpDecode(args json.RawMessage, v any) error {
	if t := bytes.TrimSpace(args); len(t) == 0 || string(t) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		msg := "the arguments do not match the tool's input schema"
		if err != nil {
			msg += ": " + err.Error()
		}
		return mcpInvalid(msg)
	}
	return nil
}

// mcpSchema is an object schema with no extra properties allowed.
func mcpSchema(required []string, props map[string]any) json.RawMessage {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	b, _ := json.Marshal(s)
	return b
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

// listSchema adds limit and cursor to the filters of a list tool.
func listSchema(props map[string]any) json.RawMessage {
	props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": mcpListMax, "default": mcpListDefault,
		"description": "how many rows to return, 1 to 100"}
	props["cursor"] = strProp("next_cursor from the previous page; omit for the first page")
	return mcpSchema(nil, props)
}

// pageArgs are the arguments every list tool takes.
type pageArgs struct {
	Limit  *int   `json:"limit"`
	Cursor string `json:"cursor"`
}

func (p pageArgs) resolve() (int, store.PageCursor, error) {
	limit := mcpListDefault
	if p.Limit != nil {
		limit = *p.Limit
	}
	if limit < 1 || limit > mcpListMax {
		return 0, store.PageCursor{}, mcpInvalid("limit must be 1 to 100")
	}
	if p.Cursor == "" {
		return limit, store.PageCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(p.Cursor)
	ts, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(ts, 10, 64)
	if err != nil || !ok || perr != nil || id == "" || len(id) > 128 {
		return 0, store.PageCursor{}, mcpInvalid("cursor is not one this tool returned")
	}
	return limit, store.PageCursor{CreatedAt: time.UnixMilli(n).UTC(), ID: id}, nil
}

func encodeCursor(created time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(created.UnixMilli(), 10) + "|" + id))
}

// pageOut cuts rows (fetched with one extra) to limit and returns the cursor
// of the next page, or "".
func pageOut[T any](rows []T, limit int, key func(T) (time.Time, string)) ([]T, string) {
	if len(rows) <= limit {
		return rows, ""
	}
	rows = rows[:limit]
	t, id := key(rows[limit-1])
	return rows, encodeCursor(t, id)
}

// visible reports whether an object of org, mode and app is the caller's to see.
func visible(c mcp.Caller, org, mode, appID string) bool {
	return org == c.OrgID && mode == c.Mode && c.App(appID)
}

func (d *Dashboard) mcpRead(ctx context.Context, fn func(q store.Querier) error) error {
	return d.o.DB.Read(ctx, fn)
}

type idArgs struct {
	ID string `json:"id"`
}

func (a idArgs) check(what string) error {
	if a.ID == "" || len(a.ID) > 128 {
		return mcpInvalid("id is required: the " + what + " id")
	}
	return nil
}

func dedupe(ids []string) []string {
	if len(ids) == 0 {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func tptr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func rawJSON(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}

func parseDay(name, s string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02", s, loc)
	if err != nil {
		return time.Time{}, mcpInvalid(name + " must be a date, YYYY-MM-DD")
	}
	return t, nil
}

const readScope = "read"

// readTool builds a read tool; the caller's app list is de-duplicated before use.
func readTool(name, desc string, action authz.Action, input json.RawMessage, call func(context.Context, mcp.Caller, json.RawMessage) (any, error)) mcp.Tool {
	return mcp.Tool{Name: name, Description: desc, Scope: readScope, Action: action, Input: input,
		Call: func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			c.AppIDs = dedupe(c.AppIDs)
			return call(ctx, c, args)
		}}
}

// ---- apps ----

func (d *Dashboard) toolListApps() mcp.Tool {
	return readTool("list_apps", "Lists the apps this connection may see, in its mode: id, name, slug, accepted currencies.",
		authz.SettingsRead, mcpSchema(nil, map[string]any{}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			if err := mcpDecode(args, &struct{}{}); err != nil {
				return nil, err
			}
			var apps []store.App
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) { apps, err = store.ListAppsInMode(ctx, q, c.OrgID, c.Mode); return }); err != nil {
				return nil, err
			}
			out := []map[string]any{}
			for _, a := range apps {
				if !c.App(a.ID) {
					continue
				}
				cur := a.AcceptedCurrencies
				if cur == nil {
					cur = []string{}
				}
				out = append(out, map[string]any{"id": a.ID, "name": a.Name, "slug": a.Slug, "mode": a.Mode, "twin_id": a.TwinID,
					"accepted_currencies": cur, "created_at": a.CreatedAt.UTC()})
			}
			return map[string]any{"apps": out}, nil
		})
}

// ---- payments ----

func (d *Dashboard) toolListPayments() mcp.Tool {
	return readTool("list_payments", "Lists payments, newest first, with optional filters: status, app_id, customer_id, flag, q (id, order reference, customer email or provider id), currency, and created_from / created_to (RFC 3339, from inclusive, to exclusive).",
		authz.PaymentRead, listSchema(map[string]any{
			"status":       map[string]any{"type": "string", "enum": agentStatuses},
			"flag":         strProp("a flag name such as declined_cards"),
			"q":            strProp("search text"),
			"currency":     strProp("three-letter currency code"),
			"app_id":       strProp("only payments of this app; it must be one this connection may see"),
			"customer_id":  strProp("only payments of this customer"),
			"created_from": strProp("only payments created at or after this time, RFC 3339"),
			"created_to":   strProp("only payments created before this time, RFC 3339"),
		}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Status      string `json:"status"`
				Flag        string `json:"flag"`
				Q           string `json:"q"`
				Currency    string `json:"currency"`
				AppID       string `json:"app_id"`
				CustomerID  string `json:"customer_id"`
				CreatedFrom string `json:"created_from"`
				CreatedTo   string `json:"created_to"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.PaymentFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, Status: a.Status, Flag: a.Flag, Search: a.Q, Currency: a.Currency}
			if a.AppID != "" {
				if len(a.AppID) > 128 || !c.App(a.AppID) {
					return nil, mcpInvalid("app_id is not an app this connection may see")
				}
				f.AppID = a.AppID
			}
			if len(a.CustomerID) > 128 {
				return nil, mcpInvalid("customer_id is too long")
			}
			f.CustomerID = a.CustomerID
			for _, t := range []struct {
				name, val string
				dst       *time.Time
			}{{"created_from", a.CreatedFrom, &f.From}, {"created_to", a.CreatedTo, &f.To}} {
				if t.val == "" {
					continue
				}
				v, err := time.Parse(time.RFC3339, t.val)
				if err != nil {
					return nil, mcpInvalid(t.name + " must be an RFC 3339 time, such as 2026-12-01T00:00:00Z")
				}
				*t.dst = v
			}
			if f.Status != "" && !slices.Contains(agentStatuses, f.Status) {
				return nil, mcpInvalid("status must be one of " + strings.Join(agentStatuses, ", "))
			}
			if f.Flag != "" && !agentFlagPattern.MatchString(f.Flag) {
				return nil, mcpInvalid("flag must be a flag name such as declined_cards")
			}
			if f.Currency != "" && !currencyRE.MatchString(f.Currency) {
				return nil, mcpInvalid("currency must be a three-letter code")
			}
			var rows []store.Payment
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				// SearchPayments resolves the cursor's position by id whatever its
				// mode or app, so the id must be one the caller may see.
				if cur.ID != "" {
					cp, err := store.GetPayment(ctx, q, cur.ID)
					if errors.Is(err, store.ErrNotFound) || (err == nil && !visible(c, cp.OrgID, cp.Mode, cp.AppID)) {
						return mcpInvalid("bad cursor")
					}
					if err != nil {
						return err
					}
				}
				rows, err = store.SearchPayments(ctx, q, f, cur.ID, limit+1)
				return
			}); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(p store.Payment) (time.Time, string) { return p.CreatedAt, p.ID })
			out := make([]agentPaymentSummary, 0, len(rows))
			for _, p := range rows {
				out = append(out, agentSummary(p))
			}
			return map[string]any{"payments": out, "next_cursor": next}, nil
		})
}

type timelineEntry struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail,omitempty"`
}

func (d *Dashboard) toolGetPayment() mcp.Tool {
	return readTool("get_payment", "Shows one payment with its attempts and the card tries of each, a timeline of what happened, and its refunds.",
		authz.PaymentRead, mcpSchema([]string{"id"}, map[string]any{"id": strProp("the payment id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("payment"); err != nil {
				return nil, err
			}
			var (
				p       store.Payment
				events  []store.EventRow
				refunds []store.Refund
			)
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if p, err = store.GetPayment(ctx, q, a.ID); err != nil {
					return err
				}
				if !visible(c, p.OrgID, p.Mode, p.AppID) {
					return store.ErrNotFound
				}
				if events, err = store.ListPaymentEvents(ctx, q, p.ID); err != nil {
					return err
				}
				refunds, err = store.ListRefunds(ctx, q, p.ID)
				return
			}); err != nil {
				return nil, notFoundOr(err, "payment")
			}
			attempts, err := d.o.Core.PaymentAttempts(ctx, core.Scope{AppID: p.AppID, Mode: p.Mode}, p.ID)
			if err != nil {
				return nil, err
			}
			timeline := []timelineEntry{{At: p.CreatedAt.UTC(), Kind: "payment.created"}}
			for _, e := range events {
				timeline = append(timeline, timelineEntry{At: e.CreatedAt.UTC(), Kind: "event", Detail: e.Type})
			}
			for _, at := range attempts {
				timeline = append(timeline, timelineEntry{At: at.CreatedAt.UTC(), Kind: "attempt", Detail: at.ID + " " + at.Status})
				for _, t := range at.Tries {
					timeline = append(timeline, timelineEntry{At: t.CreatedAt.UTC(), Kind: "try", Detail: at.ID + " " + t.Status +
						strings.TrimRight(" "+t.FailureCode, " ")})
				}
			}
			rv := make([]core.RefundView, 0, len(refunds))
			for _, r := range refunds {
				timeline = append(timeline, timelineEntry{At: r.CreatedAt.UTC(), Kind: "refund", Detail: r.ID + " " + r.Status})
				rv = append(rv, core.ViewRefund(r))
			}
			slices.SortStableFunc(timeline, func(x, y timelineEntry) int { return x.At.Compare(y.At) })
			return struct {
				agentPaymentSummary
				Approvable bool               `json:"approvable"`
				Attempts   []core.AttemptView `json:"attempts"`
				Timeline   []timelineEntry    `json:"timeline"`
				Refunds    []core.RefundView  `json:"refunds"`
			}{agentSummary(p), core.Approvable(p), attempts, timeline, rv}, nil
		})
}

// notFoundOr maps a store miss to the tool's not_found and passes other errors.
func notFoundOr(err error, what string) error {
	if errors.Is(err, store.ErrNotFound) {
		return mcpNotFound(what)
	}
	return err
}

// ---- refunds ----

func (d *Dashboard) toolListRefunds() mcp.Tool {
	return readTool("list_refunds", "Lists refunds, newest first, optionally of one payment or status.",
		authz.RefundRead, listSchema(map[string]any{
			"payment_id": strProp("only refunds of this payment"),
			"status":     strProp("only refunds of this status, such as pending or succeeded"),
		}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				PaymentID string `json:"payment_id"`
				Status    string `json:"status"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.PageFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, PaymentID: a.PaymentID, Status: a.Status}
			var rows []store.Refund
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) { rows, err = store.PageRefunds(ctx, q, f, cur, limit+1); return }); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(r store.Refund) (time.Time, string) { return r.CreatedAt, r.ID })
			out := make([]core.RefundView, 0, len(rows))
			for _, r := range rows {
				out = append(out, core.ViewRefund(r))
			}
			return map[string]any{"refunds": out, "next_cursor": next}, nil
		})
}

func (d *Dashboard) toolGetRefund() mcp.Tool {
	return readTool("get_refund", "Shows one refund.", authz.RefundRead,
		mcpSchema([]string{"id"}, map[string]any{"id": strProp("the refund id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("refund"); err != nil {
				return nil, err
			}
			var r store.Refund
			err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if r, err = store.GetRefund(ctx, q, a.ID); err == nil && !visible(c, r.OrgID, r.Mode, r.AppID) {
					err = store.ErrNotFound
				}
				return
			})
			if err != nil {
				return nil, notFoundOr(err, "refund")
			}
			return core.ViewRefund(r), nil
		})
}

// ---- customers ----

type customerOut struct {
	ID          string    `json:"id"`
	AppID       string    `json:"app_id"`
	ExternalRef string    `json:"external_ref,omitempty"`
	Name        string    `json:"name,omitempty"`
	Email       string    `json:"email,omitempty"`
	Phone       string    `json:"phone,omitempty"`
	Country     string    `json:"billing_country,omitempty"`
	Blocked     bool      `json:"blocked"`
	CreatedAt   time.Time `json:"created_at"`
}

func viewCustomer(c store.Customer) customerOut {
	return customerOut{ID: c.ID, AppID: c.AppID, ExternalRef: c.ExternalRef, Name: c.Name, Email: c.Email, Phone: c.Phone,
		Country: c.Billing.Country, Blocked: !c.BlockedAt.IsZero(), CreatedAt: c.CreatedAt.UTC()}
}

func (d *Dashboard) toolListCustomers() mcp.Tool {
	return readTool("list_customers", "Lists customers, newest first; q matches email, name or external reference.",
		authz.PaymentRead, listSchema(map[string]any{"q": strProp("search text")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Q string `json:"q"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.PageFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, Search: a.Q}
			var rows []store.Customer
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) { rows, err = store.PageCustomers(ctx, q, f, cur, limit+1); return }); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(x store.Customer) (time.Time, string) { return x.CreatedAt, x.ID })
			out := make([]customerOut, 0, len(rows))
			for _, x := range rows {
				out = append(out, viewCustomer(x))
			}
			return map[string]any{"customers": out, "next_cursor": next}, nil
		})
}

func (d *Dashboard) toolGetCustomer() mcp.Tool {
	return readTool("get_customer", "Shows one customer with billing details, the block reason if blocked, and their latest payments.",
		authz.PaymentRead, mcpSchema([]string{"id"}, map[string]any{"id": strProp("the customer id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("customer"); err != nil {
				return nil, err
			}
			var (
				cu   store.Customer
				pays []store.Payment
			)
			err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if cu, err = store.GetCustomer(ctx, q, a.ID); err != nil {
					return err
				}
				if !visible(c, cu.OrgID, cu.Mode, cu.AppID) {
					return store.ErrNotFound
				}
				pays, err = store.ListCustomerPayments(ctx, q, cu.OrgID, cu.Mode, cu.ID, "", 10)
				return
			})
			if err != nil {
				return nil, notFoundOr(err, "customer")
			}
			recent := make([]agentPaymentSummary, 0, len(pays))
			for _, p := range pays {
				recent = append(recent, agentSummary(p))
			}
			return struct {
				customerOut
				Billing       store.Billing         `json:"billing"`
				BlockedAt     *time.Time            `json:"blocked_at,omitempty"`
				BlockedReason string                `json:"blocked_reason,omitempty"`
				Payments      []agentPaymentSummary `json:"recent_payments"`
			}{viewCustomer(cu), cu.Billing, tptr(cu.BlockedAt), cu.BlockedReason, recent}, nil
		})
}

// ---- disputes ----

type disputeOut struct {
	ID         string     `json:"id"`
	AppID      string     `json:"app_id"`
	PaymentID  string     `json:"payment_id"`
	Amount     int64      `json:"amount"`
	AmountHeld int64      `json:"amount_held"`
	Currency   string     `json:"currency"`
	Reason     string     `json:"reason,omitempty"`
	Status     string     `json:"status"`
	Stage      string     `json:"stage,omitempty"`
	DueBy      *time.Time `json:"due_by,omitempty"`
	Version    int64      `json:"version"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

func viewDispute(x store.Dispute) disputeOut {
	return disputeOut{ID: x.ID, AppID: x.AppID, PaymentID: x.PaymentID, Amount: x.Amount, AmountHeld: x.AmountHeld, Currency: x.Currency,
		Reason: x.Reason, Status: x.Status, Stage: x.Stage, DueBy: tptr(x.DueBy), Version: x.Version, CreatedAt: x.CreatedAt.UTC(), UpdatedAt: x.UpdatedAt.UTC()}
}

func (d *Dashboard) toolListDisputes() mcp.Tool {
	return readTool("list_disputes", "Lists disputes, newest first, optionally of one status such as needs_response.",
		authz.PaymentRead, listSchema(map[string]any{"status": strProp("needs_response, under_review, won or lost")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Status string `json:"status"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.PageFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, Status: a.Status}
			var rows []store.Dispute
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) { rows, err = store.PageDisputes(ctx, q, f, cur, limit+1); return }); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(x store.Dispute) (time.Time, string) { return x.CreatedAt, x.ID })
			out := make([]disputeOut, 0, len(rows))
			for _, x := range rows {
				out = append(out, viewDispute(x))
			}
			return map[string]any{"disputes": out, "next_cursor": next}, nil
		})
}

func (d *Dashboard) toolGetDispute() mcp.Tool {
	return readTool("get_dispute", "Shows one dispute with the evidence notes recorded so far.",
		authz.PaymentRead, mcpSchema([]string{"id"}, map[string]any{"id": strProp("the dispute id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("dispute"); err != nil {
				return nil, err
			}
			var x store.Dispute
			err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if x, err = store.GetDispute(ctx, q, a.ID); err == nil && !visible(c, x.OrgID, x.Mode, x.AppID) {
					err = store.ErrNotFound
				}
				return
			})
			if err != nil {
				return nil, notFoundOr(err, "dispute")
			}
			return struct {
				disputeOut
				Evidence json.RawMessage `json:"evidence,omitempty"`
			}{viewDispute(x), rawJSON(x.Evidence)}, nil
		})
}

// ---- subscriptions ----

type subscriptionOut struct {
	ID                 string            `json:"id"`
	AppID              string            `json:"app_id"`
	CustomerID         string            `json:"customer_id"`
	Status             string            `json:"status"`
	BillingMode        string            `json:"billing_mode"`
	Amount             int64             `json:"amount"`
	Currency           string            `json:"currency"`
	Interval           string            `json:"interval"`
	IntervalCount      int               `json:"interval_count"`
	CurrentPeriodStart *time.Time        `json:"current_period_start,omitempty"`
	CurrentPeriodEnd   *time.Time        `json:"current_period_end,omitempty"`
	TrialEnd           *time.Time        `json:"trial_end,omitempty"`
	TotalCount         int               `json:"total_count"`
	RenewalsDone       int               `json:"renewals_done"`
	CancelAtPeriodEnd  bool              `json:"cancel_at_period_end"`
	CanceledAt         *time.Time        `json:"canceled_at,omitempty"`
	EndedAt            *time.Time        `json:"ended_at,omitempty"`
	PendingAmount      int64             `json:"pending_amount,omitempty"`
	DunningAttempt     int               `json:"dunning_attempt"`
	NextRetryAt        *time.Time        `json:"next_retry_at,omitempty"`
	Description        string            `json:"description,omitempty"`
	Metadata           map[string]string `json:"metadata"`
	Version            int64             `json:"version"`
	CreatedAt          time.Time         `json:"created_at"`
}

func viewSubscription(s store.Subscription) subscriptionOut {
	meta := s.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	return subscriptionOut{ID: s.ID, AppID: s.AppID, CustomerID: s.CustomerID, Status: s.Status, BillingMode: s.BillingMode, Amount: s.Amount,
		Currency: s.Currency, Interval: s.Interval, IntervalCount: s.IntervalCount, CurrentPeriodStart: tptr(s.CurrentPeriodStart),
		CurrentPeriodEnd: tptr(s.CurrentPeriodEnd), TrialEnd: tptr(s.TrialEnd), TotalCount: s.TotalCount, RenewalsDone: s.RenewalsDone,
		CancelAtPeriodEnd: s.CancelAtPeriodEnd, CanceledAt: tptr(s.CanceledAt), EndedAt: tptr(s.EndedAt), PendingAmount: s.PendingAmount,
		DunningAttempt: s.DunningAttempt, NextRetryAt: tptr(s.NextRetryAt), Description: s.Description, Metadata: meta,
		Version: s.Version, CreatedAt: s.CreatedAt.UTC()}
}

func (d *Dashboard) toolListSubscriptions() mcp.Tool {
	return readTool("list_subscriptions", "Lists subscriptions, newest first, optionally of one status; q matches the id or the customer's email.",
		authz.PaymentRead, listSchema(map[string]any{"status": strProp("a subscription status such as active or past_due"), "q": strProp("search text")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Status string `json:"status"`
				Q      string `json:"q"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.SubFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, Status: a.Status, Search: a.Q}
			var rows []store.Subscription
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				rows, err = store.SearchSubscriptions(ctx, q, f, cur.ID, limit+1)
				return
			}); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(s store.Subscription) (time.Time, string) { return s.CreatedAt, s.ID })
			out := make([]subscriptionOut, 0, len(rows))
			for _, s := range rows {
				out = append(out, viewSubscription(s))
			}
			return map[string]any{"subscriptions": out, "next_cursor": next}, nil
		})
}

func (d *Dashboard) toolGetSubscription() mcp.Tool {
	return readTool("get_subscription", "Shows one subscription with its billing cycles.",
		authz.PaymentRead, mcpSchema([]string{"id"}, map[string]any{"id": strProp("the subscription id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("subscription"); err != nil {
				return nil, err
			}
			var (
				s      store.Subscription
				cycles []store.Cycle
			)
			err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if s, err = store.GetSubscription(ctx, q, a.ID); err != nil {
					return err
				}
				if !visible(c, s.OrgID, s.Mode, s.AppID) {
					return store.ErrNotFound
				}
				cycles, err = store.ListCycles(ctx, q, s.ID)
				return
			})
			if err != nil {
				return nil, notFoundOr(err, "subscription")
			}
			type cycleOut struct {
				ID          string    `json:"id"`
				PeriodIndex int       `json:"period_index"`
				PaymentID   string    `json:"payment_id,omitempty"`
				Amount      int64     `json:"amount"`
				State       string    `json:"state"`
				Retries     int       `json:"retries"`
				CreatedAt   time.Time `json:"created_at"`
			}
			cs := make([]cycleOut, 0, len(cycles))
			for _, y := range cycles {
				cs = append(cs, cycleOut{y.ID, y.PeriodIndex, y.PaymentID, y.Amount, y.State, y.Retries, y.CreatedAt.UTC()})
			}
			return struct {
				subscriptionOut
				Cycles []cycleOut `json:"cycles"`
			}{viewSubscription(s), cs}, nil
		})
}

// ---- invoices ----

type invoiceOut struct {
	ID             string    `json:"id"`
	Number         string    `json:"number"`
	AppID          string    `json:"app_id"`
	PaymentID      string    `json:"payment_id"`
	SubscriptionID string    `json:"subscription_id,omitempty"`
	IssuedAt       time.Time `json:"issued_at"`
	SupplyType     string    `json:"supply_type"`
	PlaceOfSupply  string    `json:"place_of_supply"`
	Currency       string    `json:"currency"`
	Taxable        int64     `json:"taxable"`
	CGST           int64     `json:"cgst"`
	SGST           int64     `json:"sgst"`
	IGST           int64     `json:"igst"`
	Total          int64     `json:"total"`
	Flags          []string  `json:"flags"`
}

func viewInvoice(i store.Invoice) invoiceOut {
	flags := i.Flags
	if flags == nil {
		flags = []string{}
	}
	return invoiceOut{ID: i.ID, Number: i.Number, AppID: i.AppID, PaymentID: i.PaymentID, SubscriptionID: i.SubscriptionID, IssuedAt: i.IssuedAt.UTC(),
		SupplyType: i.SupplyType, PlaceOfSupply: i.PlaceOfSupply, Currency: i.Currency, Taxable: i.Taxable, CGST: i.CGST, SGST: i.SGST,
		IGST: i.IGST, Total: i.Total, Flags: flags}
}

func (d *Dashboard) toolListInvoices() mcp.Tool {
	return readTool("list_invoices", "Lists tax invoices, newest first; q matches the number or the buyer; from and to are dates (YYYY-MM-DD, both inclusive) on the issue day.",
		authz.SettingsRead, listSchema(map[string]any{"q": strProp("invoice number or buyer"), "from": strProp("first issue day, YYYY-MM-DD"),
			"to": strProp("last issue day, YYYY-MM-DD")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				pageArgs
				Q    string `json:"q"`
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			limit, cur, err := a.resolve()
			if err != nil {
				return nil, err
			}
			f := store.DocFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, Q: a.Q}
			loc := d.location()
			if a.From != "" {
				if f.From, err = parseDay("from", a.From, loc); err != nil {
					return nil, err
				}
			}
			if a.To != "" {
				t, err := parseDay("to", a.To, loc)
				if err != nil {
					return nil, err
				}
				f.To = t.AddDate(0, 0, 1)
			}
			var rows []store.Invoice
			if err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				rows, err = store.SearchInvoices(ctx, q, f, cur.ID, limit+1)
				return
			}); err != nil {
				return nil, err
			}
			rows, next := pageOut(rows, limit, func(i store.Invoice) (time.Time, string) { return i.IssuedAt, i.ID })
			out := make([]invoiceOut, 0, len(rows))
			for _, i := range rows {
				out = append(out, viewInvoice(i))
			}
			return map[string]any{"invoices": out, "next_cursor": next}, nil
		})
}

func (d *Dashboard) toolGetInvoice() mcp.Tool {
	return readTool("get_invoice", "Shows one tax invoice with its lines, supplier and buyer.",
		authz.SettingsRead, mcpSchema([]string{"id"}, map[string]any{"id": strProp("the invoice id")}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a idArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if err := a.check("invoice"); err != nil {
				return nil, err
			}
			var i store.Invoice
			err := d.mcpRead(ctx, func(q store.Querier) (err error) {
				if i, err = store.GetInvoice(ctx, q, a.ID); err == nil && !visible(c, i.OrgID, i.Mode, i.AppID) {
					err = store.ErrNotFound
				}
				return
			})
			if err != nil {
				return nil, notFoundOr(err, "invoice")
			}
			return struct {
				invoiceOut
				Supplier      json.RawMessage `json:"supplier,omitempty"`
				Recipient     json.RawMessage `json:"recipient,omitempty"`
				Lines         json.RawMessage `json:"lines,omitempty"`
				PaymentMethod string          `json:"payment_method,omitempty"`
			}{viewInvoice(i), rawJSON(string(i.Supplier)), rawJSON(string(i.Recipient)), rawJSON(string(i.Lines)), i.PaymentMethod}, nil
		})
}

// ---- analytics ----

func (d *Dashboard) toolGetAnalytics() mcp.Tool {
	return readTool("get_analytics", "Money and payment counts per currency for a date range (at most 366 days): gross, refunds and net from the ledger, and payments created, paid, failed, waiting and incomplete. Same numbers as the dashboard's Overview and Analytics pages.",
		authz.PaymentRead, mcpSchema([]string{"from", "to"}, map[string]any{
			"from": strProp("first day, YYYY-MM-DD, in the dashboard's time zone"),
			"to":   strProp("last day, YYYY-MM-DD, inclusive; at most 366 days from `from`"),
		}),
		func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a struct {
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			loc := d.location()
			from, err := parseDay("from", a.From, loc)
			if err != nil {
				return nil, err
			}
			last, err := parseDay("to", a.To, loc)
			if err != nil {
				return nil, err
			}
			if last.Before(from) {
				return nil, mcpInvalid("from must not be after to")
			}
			to := last.AddDate(0, 0, 1)
			if from.AddDate(0, 0, mcpAnalyticsMaxDays).Before(to) {
				return nil, mcpInvalid("the range may span at most 366 days")
			}
			type sum struct{ gross, refunds int64 }
			money := map[string]*sum{}
			var counts []store.PaymentCounts
			if err := d.mcpRead(ctx, func(q store.Querier) error {
				rows, err := store.LedgerSeries(ctx, q, store.SeriesFilter{OrgID: c.OrgID, Mode: c.Mode, AppIDs: c.AppIDs, From: from, To: to})
				if err != nil {
					return err
				}
				for _, r := range rows {
					s := money[r.Currency]
					if s == nil {
						s = &sum{}
						money[r.Currency] = s
					}
					s.gross += r.Gross
					s.refunds += r.Refunds
				}
				counts, err = store.CountPaymentsByCurrency(ctx, q, c.OrgID, c.Mode, c.AppIDs, from, to)
				return err
			}); err != nil {
				return nil, err
			}
			type row struct {
				Currency                                   string `json:"currency"`
				Gross, Refunds, Net                        int64
				Created, Paid, Failed, Waiting, Incomplete int64
			}
			byCur := map[string]*row{}
			get := func(cur string) *row {
				if byCur[cur] == nil {
					byCur[cur] = &row{Currency: cur}
				}
				return byCur[cur]
			}
			for cur, s := range money {
				r := get(cur)
				r.Gross, r.Refunds, r.Net = s.gross, s.refunds, s.gross-s.refunds
			}
			for _, n := range counts {
				r := get(n.Currency)
				r.Created, r.Paid, r.Failed, r.Waiting, r.Incomplete = n.Created, n.Paid, n.Failed, n.Waiting, n.Incomplete
			}
			curs := make([]string, 0, len(byCur))
			for k := range byCur {
				curs = append(curs, k)
			}
			slices.Sort(curs)
			out := make([]map[string]any, 0, len(curs))
			for _, k := range curs {
				r := byCur[k]
				out = append(out, map[string]any{"currency": k, "gross": r.Gross, "refunds": r.Refunds, "net": r.Net,
					"payments_created": r.Created, "payments_paid": r.Paid, "payments_failed": r.Failed,
					"payments_waiting": r.Waiting, "payments_incomplete": r.Incomplete})
			}
			return map[string]any{"from": a.From, "to": a.To, "currencies": out}, nil
		})
}
