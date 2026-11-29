package dashboard

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
)

// The agent API serves a local agent (cmd/paymux-mcp) holding an agent token.
// It is bearer only: no cookie is read, so there is no ambient credential for a
// cross-site request to ride, and no CORS answer lets a page read it. A token
// acts as its user, narrowed to its scopes and its one mode, and the user's
// role is checked on every request as the dashboard checks it.
const agentPrefix = prefix + "/agent/v1"

// agentTouchEvery bounds how often a token's last use is written.
const agentTouchEvery = time.Minute

// agentRequestsPerMinute bounds one token's requests: every read writes an
// audit row, so an agent polling in a loop must not grow the log unbounded.
const agentRequestsPerMinute = 120

type agentCall struct {
	tok  store.AgentTokenRow
	user store.UserRow
	org  string
}

func (c *agentCall) actor() audit.Actor { return audit.Actor{Type: audit.ActorUser, ID: c.user.ID} }

type agentHandler func(w http.ResponseWriter, r *http.Request, c *agentCall)

func (d *Dashboard) routesAgent() {
	m := d.mux
	m.HandleFunc("GET "+agentPrefix+"/payments", d.agent(AgentScopeRead, d.agentListPayments))
	m.HandleFunc("GET "+agentPrefix+"/payments/{id}", d.agent(AgentScopeRead, d.agentGetPayment))
	m.HandleFunc("POST "+agentPrefix+"/payments/{id}/approve", d.agent(AgentScopePayments, d.agentPaymentAction("approve")))
	m.HandleFunc("POST "+agentPrefix+"/payments/{id}/reject", d.agent(AgentScopePayments, d.agentPaymentAction("reject")))
	m.HandleFunc("POST "+agentPrefix+"/payments/{id}/sync", d.agent(AgentScopePayments, d.agentPaymentAction("sync")))
}

func agentJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func agentError(w http.ResponseWriter, status int, code, msg string) {
	agentJSON(w, status, map[string]string{"error": code, "message": msg})
}

// agent authenticates the bearer token and checks that it holds scope and
// that its user's role still allows every action the scope covers.
func (d *Dashboard) agent(scope string, h agentHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		unauthorized := func() {
			w.Header().Set("WWW-Authenticate", `Bearer realm="paymux-agent"`)
			agentError(w, http.StatusUnauthorized, "invalid_token", "the agent token is missing, unknown, revoked or expired")
		}
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(raw, agentTokenPrefix) || len(raw) > 128 {
			unauthorized()
			return
		}
		tok, user, err := d.o.DB.AgentTokenByHash(ctx, auth.HashToken(raw))
		if errors.Is(err, store.ErrNotFound) {
			// Debug only: anyone can send an unknown token, and a flood must
			// not push real warnings off the Logs page.
			d.o.Logger.Debug("dashboard: unknown agent token", "ip", d.clientIP(r))
			unauthorized()
			return
		}
		if err != nil {
			d.agentFail(w, err)
			return
		}
		now := d.o.Now()
		if !tok.RevokedAt.IsZero() || !now.Before(tok.ExpiresAt) || user.Disabled {
			// Use of a revoked or expired token is worth noticing: it may have leaked.
			d.o.Logger.Warn("dashboard: refused agent token", "token", tok.ID, "ip", d.clientIP(r))
			unauthorized()
			return
		}
		if d.agentLimit.locked(tok.ID, now) {
			w.Header().Set("Retry-After", "60")
			agentError(w, http.StatusTooManyRequests, "rate_limited", "too many requests with this token; wait a minute")
			return
		}
		d.agentLimit.fail(tok.ID, now) // counts the request
		org := d.sessionOrg(ctx)
		if !slices.Contains(tok.Scopes, scope) {
			agentError(w, http.StatusForbidden, "insufficient_scope", "the agent token lacks scope "+scope)
			return
		}
		actor := authz.Actor{Kind: authz.KindUser, ID: user.ID, Role: authz.Role(user.Role), OrgID: org}
		for _, act := range agentScopeActions[scope] {
			if !authz.CanWith(d.roles, actor, act, authz.Resource{}) {
				agentError(w, http.StatusForbidden, "forbidden", "the token's user may not "+string(act))
				return
			}
		}
		if now.Sub(tok.LastUsedAt) > agentTouchEvery {
			if err := d.o.DB.TouchAgentToken(ctx, tok.ID, now); err != nil {
				d.o.Logger.Warn("dashboard: touch agent token", "err", err)
			}
		}
		h(w, r, &agentCall{tok: tok, user: user, org: org})
	}
}

func (d *Dashboard) agentFail(w http.ResponseWriter, err error) {
	d.o.Logger.Error("dashboard: agent internal error", "request_id", w.Header().Get("X-Request-Id"), "err", err)
	agentError(w, http.StatusInternalServerError, "internal", "internal error")
}

// agentRecord audits one agent request. Reads are audited before any data is
// returned; when that fails the request gets 503 and nothing else.
func (d *Dashboard) agentRecord(r *http.Request, c *agentCall, action, target string, after map[string]any) error {
	if after == nil {
		after = map[string]any{}
	}
	after["agent_token"] = c.tok.ID
	return d.o.DB.Write(r.Context(), func(tx store.Tx) error {
		return audit.Record(r.Context(), tx, audit.Entry{OrgID: c.org, Actor: c.actor(), Action: action, Target: target,
			After: after, IP: d.clientIP(r)})
	})
}

type agentPaymentSummary struct {
	core.PaymentView
	AppID     string    `json:"app_id"`
	UpdatedAt time.Time `json:"updated_at"`
	// Held is true for a payment held for review with its money authorized
	// only; CaptureBy is when the provider captures or drops it on its own.
	Held      bool       `json:"held"`
	CaptureBy *time.Time `json:"capture_by,omitempty"`
}

func agentSummary(p store.Payment) agentPaymentSummary {
	s := agentPaymentSummary{PaymentView: core.ViewPayment(p), AppID: p.AppID, UpdatedAt: p.UpdatedAt, Held: core.Held(p)}
	if p.CaptureBy > 0 {
		t := time.UnixMilli(p.CaptureBy).UTC()
		s.CaptureBy = &t
	}
	return s
}

const agentListMax = 100

// agentStatuses are the payment statuses a list may filter on.
var agentStatuses = []string{string(state.PaymentCreated), string(state.PaymentRequiresAction), string(state.PaymentProcessing),
	string(state.PaymentSucceeded), string(state.PaymentFailed), string(state.PaymentExpired), string(state.PaymentCanceled),
	string(state.PaymentNeedsReview)}

var agentFlagPattern = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

func (d *Dashboard) agentListPayments(w http.ResponseWriter, r *http.Request, c *agentCall) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > agentListMax {
			agentError(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 100")
			return
		}
		limit = n
	}
	f := store.PaymentFilter{OrgID: c.org, Mode: c.tok.Mode, Status: q.Get("status"), Flag: q.Get("flag"), Search: q.Get("q")}
	if f.Status != "" && !slices.Contains(agentStatuses, f.Status) {
		agentError(w, http.StatusBadRequest, "invalid_request", "status must be one of "+strings.Join(agentStatuses, ", "))
		return
	}
	if f.Flag != "" && !agentFlagPattern.MatchString(f.Flag) {
		agentError(w, http.StatusBadRequest, "invalid_request", "flag must be a flag name such as declined_cards")
		return
	}
	var rows []store.Payment
	if err := d.o.DB.Read(ctx, func(qq store.Querier) (err error) {
		rows, err = store.SearchPayments(ctx, qq, f, q.Get("cursor"), limit+1)
		return err
	}); err != nil {
		d.agentFail(w, err)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	if err := d.agentRecord(r, c, "agent.payment.list", "", map[string]any{"count": len(rows),
		"status": f.Status, "flag": f.Flag, "searched": f.Search != ""}); err != nil {
		d.o.Logger.Error("dashboard: agent audit", "err", err)
		agentError(w, http.StatusServiceUnavailable, "audit_unavailable", "the read could not be audited")
		return
	}
	out := make([]agentPaymentSummary, 0, len(rows))
	for _, p := range rows {
		out = append(out, agentSummary(p))
	}
	agentJSON(w, http.StatusOK, map[string]any{"payments": out, "next_cursor": next})
}

// agentPayment loads the payment of the request in the token's org and mode,
// or answers 404 and reports false.
func (d *Dashboard) agentPayment(w http.ResponseWriter, r *http.Request, c *agentCall, fn func(q store.Querier, p store.Payment) error) (store.Payment, bool) {
	ctx := r.Context()
	var p store.Payment
	err := d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, r.PathValue("id")); err != nil {
			return err
		}
		if p.OrgID != c.org || p.Mode != c.tok.Mode {
			return store.ErrNotFound
		}
		if fn != nil {
			return fn(q, p)
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		agentError(w, http.StatusNotFound, "not_found", "no such payment")
		return store.Payment{}, false
	}
	if err != nil {
		d.agentFail(w, err)
		return store.Payment{}, false
	}
	return p, true
}

type agentAttempt struct {
	ID                string    `json:"id"`
	Status            string    `json:"status"`
	ProviderAccountID string    `json:"provider_account_id"`
	ProviderOrderID   string    `json:"provider_order_id,omitempty"`
	ProviderPaymentID string    `json:"provider_payment_id,omitempty"`
	Method            string    `json:"method,omitempty"`
	AmountReceived    int64     `json:"amount_received"`
	CurrencyReceived  string    `json:"currency_received,omitempty"`
	FailureCode       string    `json:"failure_code,omitempty"`
	FailureMessage    string    `json:"failure_message,omitempty"`
	Duplicate         bool      `json:"duplicate,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type agentEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
}

type agentDelivery struct {
	ID          string     `json:"id"`
	EventType   string     `json:"event_type"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	LastStatus  int        `json:"last_status,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}

func (d *Dashboard) agentGetPayment(w http.ResponseWriter, r *http.Request, c *agentCall) {
	ctx := r.Context()
	var (
		attempts   []store.Attempt
		events     []store.EventRow
		deliveries []store.DeliveryListRow
	)
	p, ok := d.agentPayment(w, r, c, func(q store.Querier, p store.Payment) (err error) {
		if attempts, err = store.ListAttempts(ctx, q, p.ID); err != nil {
			return err
		}
		if events, err = store.ListPaymentEvents(ctx, q, p.ID); err != nil {
			return err
		}
		deliveries, err = store.ListPaymentDeliveries(ctx, q, p.ID)
		return err
	})
	if !ok {
		return
	}
	if err := d.agentRecord(r, c, "agent.payment.read", p.ID, nil); err != nil {
		d.o.Logger.Error("dashboard: agent audit", "err", err)
		agentError(w, http.StatusServiceUnavailable, "audit_unavailable", "the read could not be audited")
		return
	}
	out := struct {
		agentPaymentSummary
		Approvable bool            `json:"approvable"`
		Attempts   []agentAttempt  `json:"attempts"`
		Events     []agentEvent    `json:"events"`
		Deliveries []agentDelivery `json:"webhook_deliveries"`
	}{agentPaymentSummary: agentSummary(p), Approvable: core.Approvable(p),
		Attempts: []agentAttempt{}, Events: []agentEvent{}, Deliveries: []agentDelivery{}}
	for _, a := range attempts {
		out.Attempts = append(out.Attempts, agentAttempt{ID: a.ID, Status: a.Status, ProviderAccountID: a.ProviderAccountID,
			ProviderOrderID: a.ProviderOrderID, ProviderPaymentID: a.ProviderPaymentID, Method: a.Method,
			AmountReceived: a.AmountReceived, CurrencyReceived: a.CurrencyReceived, FailureCode: a.FailureCode,
			FailureMessage: a.FailureMessage, Duplicate: a.Duplicate, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt})
	}
	for _, e := range events {
		out.Events = append(out.Events, agentEvent{ID: e.ID, Type: e.Type, CreatedAt: e.CreatedAt})
	}
	for _, dl := range deliveries {
		row := agentDelivery{ID: dl.DeliveryID, EventType: dl.EventType, Status: dl.Status, Attempts: dl.AttemptCount,
			LastStatus: dl.LastStatus, LastError: urlPastHost.ReplaceAllString(dl.LastError, "$1$2")}
		if !dl.DeliveredAt.IsZero() {
			t := dl.DeliveredAt
			row.DeliveredAt = &t
		}
		out.Deliveries = append(out.Deliveries, row)
	}
	agentJSON(w, http.StatusOK, out)
}

// agentPaymentAction approves, rejects or syncs a payment through the same
// calls as the dashboard's buttons. The body must carry the version the agent
// last read: approve and reject check it in core before the provider is asked
// and again under the row lock, so the agent never acts on a payment that
// changed since. The request is audited before anything is done, so an action
// can always be told apart from a person's even if the outcome entry is lost.
func (d *Dashboard) agentPaymentAction(verb string) agentHandler {
	return func(w http.ResponseWriter, r *http.Request, c *agentCall) {
		ctx := r.Context()
		var body struct {
			ExpectedVersion *int64 `json:"expected_version"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || body.ExpectedVersion == nil || dec.Decode(&struct{}{}) != io.EOF {
			agentError(w, http.StatusBadRequest, "invalid_request", `the body must be {"expected_version": N}, the version from get_payment`)
			return
		}
		expect := *body.ExpectedVersion
		if expect < 0 {
			agentError(w, http.StatusBadRequest, "invalid_request", "expected_version must be the version from get_payment")
			return
		}
		var attempts []store.Attempt
		p, ok := d.agentPayment(w, r, c, func(q store.Querier, p store.Payment) (err error) {
			attempts, err = store.ListAttempts(ctx, q, p.ID)
			return err
		})
		if !ok {
			return
		}
		conflict := func(version int64) {
			agentJSON(w, http.StatusConflict, map[string]any{"error": "version_conflict",
				"message": "the payment changed since it was read; read it again", "version": version})
		}
		if p.Version != expect {
			conflict(p.Version)
			return
		}
		// A payment tagged fraud, or whose customer is blocked, is a person's call.
		if verb == "approve" && (p.HasFlag(core.FlagFraud) || p.HasFlag(core.FlagCustomerBlocked)) {
			agentError(w, http.StatusConflict, "needs_human", "this payment is tagged fraud or its customer is blocked: approve it on the dashboard if it should be")
			return
		}
		if err := d.agentRecord(r, c, "agent.payment."+verb+".requested", p.ID, map[string]any{"version": expect}); err != nil {
			d.o.Logger.Error("dashboard: agent audit", "err", err)
			agentError(w, http.StatusServiceUnavailable, "audit_unavailable", "the request could not be audited, so nothing was done")
			return
		}
		var err error
		switch verb {
		case "approve":
			_, err = d.o.Core.ApproveReviewGuarded(ctx, c.actor(), p.ID, core.ReviewGuard{Version: expect, HumanOnly: true})
			if errors.Is(err, core.ErrInvalidState) {
				agentError(w, http.StatusConflict, "invalid_state", "only a payment held for review can be approved, and a held one only once the provider confirms the capture")
				return
			}
		case "reject":
			_, err = d.o.Core.RejectReviewGuarded(ctx, c.actor(), p.ID, core.ReviewGuard{Version: expect})
			if errors.Is(err, core.ErrInvalidState) {
				agentError(w, http.StatusConflict, "invalid_state", "only a payment held with an authorized, uncaptured card can be rejected")
				return
			}
		case "sync":
			err = d.syncFromProvider(ctx, p, attempts)
			if errors.Is(err, errNoAttemptToSync) {
				agentError(w, http.StatusConflict, "invalid_state", "the payment has no provider attempt to sync")
				return
			}
			if err != nil {
				agentError(w, http.StatusBadGateway, "provider_unavailable", "the latest status could not be fetched from the provider; try again shortly")
				return
			}
		}
		if errors.Is(err, core.ErrNeedsHuman) {
			agentError(w, http.StatusConflict, "needs_human", "this payment is tagged fraud or its customer is blocked: approve it on the dashboard if it should be")
			return
		}
		if errors.Is(err, core.ErrVersionChanged) {
			var now store.Payment
			_ = d.o.DB.Read(ctx, func(q store.Querier) (err error) { now, err = store.GetPayment(ctx, q, p.ID); return })
			conflict(now.Version)
			return
		}
		if err != nil {
			// The provider may have acted before the error: read the payment
			// again before trying anything else.
			d.o.Logger.Error("dashboard: agent action", "verb", verb, "payment", p.ID, "err", err)
			agentError(w, http.StatusInternalServerError, "internal", "the action failed; read the payment again before retrying, as the provider may have acted")
			return
		}
		if err := d.agentRecord(r, c, "agent.payment."+verb, p.ID, map[string]any{"from_version": p.Version}); err != nil {
			// The action is done and its requested entry is written; do not
			// report a success as a failure.
			d.o.Logger.Error("dashboard: agent audit of an outcome", "verb", verb, "payment", p.ID, "err", err)
		}
		var now store.Payment
		if err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { now, err = store.GetPayment(ctx, q, p.ID); return }); err != nil {
			d.agentFail(w, err)
			return
		}
		agentJSON(w, http.StatusOK, agentSummary(now))
	}
}
