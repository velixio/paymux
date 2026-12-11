package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	mcpRefundsScope  = "refunds"
	capPerRefundKey  = "mcp_refund_cap_per_refund"
	capDailyKey      = "mcp_refund_cap_daily"
	mcpRefundWindow  = 24 * time.Hour
	mcpRefundInitBy  = "mcp"
	mcpRefundKeyPref = "mcp:"
)

func (d *Dashboard) refundTools() []mcp.Tool {
	return []mcp.Tool{d.toolCreateRefund()}
}

type createRefundArgs struct {
	PaymentID       string `json:"payment_id"`
	ExpectedVersion *int64 `json:"expected_version"`
	Amount          int64  `json:"amount"`
	Reason          string `json:"reason"`
	IdempotencyKey  string `json:"idempotency_key"`
}

func (d *Dashboard) toolCreateRefund() mcp.Tool {
	schema := mcpSchema([]string{"payment_id", "expected_version", "reason", "idempotency_key"}, map[string]any{
		"payment_id":       strProp("the payment id"),
		"expected_version": map[string]any{"type": "integer", "minimum": 0, "description": "the payment's version from get_payment"},
		"amount":           map[string]any{"type": "integer", "minimum": 0, "description": "amount in minor units (cents, paise); 0 or omitted refunds everything still refundable"},
		"reason":           map[string]any{"type": "string", "minLength": 1, "maxLength": 500, "description": "why the refund is made"},
		"idempotency_key":  map[string]any{"type": "string", "minLength": 1, "maxLength": 100, "description": "a unique key for this refund; sending the same key again returns the first refund instead of making another"},
	})
	return mcp.Tool{
		Name: "create_refund", Scope: mcpRefundsScope, Action: authz.RefundCreate, Mutates: true, Input: schema,
		Description: "Refunds a payment, in full or in part, within the caps the admin set per currency (per refund and per rolling 24 hours, counting every MCP connection). " +
			"Needs the version from get_payment and a unique idempotency_key; repeating a key returns the first refund. The currency must have caps set, else the answer is refunds_not_enabled.",
		Call: func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
			var a createRefundArgs
			if err := mcpDecode(args, &a); err != nil {
				return nil, err
			}
			if a.ExpectedVersion == nil || *a.ExpectedVersion < 0 {
				return nil, mcpInvalid("expected_version is required: the version from get_payment")
			}
			if a.Amount < 0 {
				return nil, mcpInvalid("amount must not be negative")
			}
			if n := len(strings.TrimSpace(a.Reason)); n < 1 || len(a.Reason) > 500 {
				return nil, mcpInvalid("reason is required, 1 to 500 characters")
			}
			if n := len(a.IdempotencyKey); n < 1 || n > 100 {
				return nil, mcpInvalid("idempotency_key is required, 1 to 100 characters")
			}
			p, err := d.mcpVisiblePayment(ctx, c, a.PaymentID, nil)
			if err != nil {
				return nil, err
			}
			if err := d.mcpRecord(ctx, c, "mcp.create_refund.requested", p.ID, map[string]any{"version": *a.ExpectedVersion, "amount": a.Amount}); err != nil {
				return nil, mcpAuditFailed(err, d)
			}
			// inserted relies on db.Write not retrying the transaction: the hook
			// runs once per call, so it is true only for a refund this call created.
			inserted := false
			r, err := d.o.Core.CreateRefund(ctx, core.CreateRefundInput{
				Scope: core.Scope{AppID: p.AppID, Mode: p.Mode}, Actor: mcpActor(c), InitiatedBy: mcpRefundInitBy,
				PaymentID: p.ID, Amount: a.Amount, Reason: strings.TrimSpace(a.Reason),
				IdempotencyKey: mcpRefundKeyPref + c.GrantID + ":" + a.IdempotencyKey,
				BeforeInsert: func(ctx context.Context, tx store.Tx, pay store.Payment, amount int64, currency string) error {
					if err := d.mcpRefundPolicy(ctx, tx, c, *a.ExpectedVersion, pay, amount, currency); err != nil {
						return err
					}
					inserted = true
					return nil
				},
			})
			if err != nil {
				return nil, mcpRefundError(err)
			}
			if inserted {
				d.mcpRefundAlert(ctx, c, r)
			}
			d.mcpOutcome(ctx, c, "create_refund", p.ID, map[string]any{"refund": r.ID, "created": inserted})
			return core.ViewRefund(r), nil
		},
	}
}

// mcpRefundPolicy runs inside the refund's transaction, under the payment
// lock: the version the caller read, then the per-org, per-currency counter
// lock that serialises refunds on different payments, then the caps.
func (d *Dashboard) mcpRefundPolicy(ctx context.Context, tx store.Tx, c mcp.Caller, expect int64, p store.Payment, amount int64, currency string) error {
	if p.Version != expect {
		return &mcp.ToolError{Code: "version_conflict",
			Message: fmt.Sprintf("the payment changed since it was read; its version is now %d: read it again", p.Version)}
	}
	if err := store.LockMCPRefundCounter(ctx, tx, p.OrgID, currency); err != nil {
		return err
	}
	per, err := capsOf(ctx, tx, p.OrgID, capPerRefundKey)
	if err != nil {
		return err
	}
	daily, err := capsOf(ctx, tx, p.OrgID, capDailyKey)
	if err != nil {
		return err
	}
	perCap, okPer := per[currency]
	dayCap, okDay := daily[currency]
	if !okPer || !okDay {
		return &mcp.ToolError{Code: "refunds_not_enabled",
			Message: "Set MCP refund caps for " + currency + " on Settings → AI connections"}
	}
	if amount > perCap {
		return &mcp.ToolError{Code: "over_cap",
			Message: "this refund is over the per-refund cap of " + moneyText(perCap, currency) + " set for MCP; a person can make it on the dashboard"}
	}
	used, err := store.SumMCPRefunds(ctx, tx, p.OrgID, p.Mode, currency, d.o.Now().Add(-mcpRefundWindow))
	if err != nil {
		return err
	}
	if used+amount > dayCap {
		msg := "this refund would pass the 24-hour cap of " + moneyText(dayCap, currency) + " set for MCP"
		if len(c.AppIDs) == 0 {
			// Only a caller who sees every app may learn how much is left: the
			// total counts refunds of apps a scoped caller cannot see.
			msg += "; " + moneyText(max(dayCap-used, 0), currency) + " is left in the last 24 hours"
		}
		return &mcp.ToolError{Code: "over_daily_cap", Message: msg}
	}
	return nil
}

func capsOf(ctx context.Context, q store.Queryer, orgID, key string) (map[string]int64, error) {
	v, err := settings.ResolveOrgWith(ctx, q, orgID, key)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	if err := v.Decode(&m); err != nil {
		return nil, fmt.Errorf("setting %s: %w", key, err)
	}
	return m, nil
}

func moneyText(minor int64, currency string) string {
	if s, err := money.FormatDecimal(minor, currency); err == nil {
		return s + " " + currency
	}
	return fmt.Sprintf("%d %s (minor units)", minor, currency)
}

func mcpRefundError(err error) error {
	var te *mcp.ToolError
	switch {
	case errors.As(err, &te):
		return te
	case errors.Is(err, core.ErrNotFound):
		return mcpNotFound("payment")
	case errors.Is(err, core.ErrConflict):
		return &mcp.ToolError{Code: "idempotency_conflict", Message: "this idempotency_key already made a different refund; use a new key"}
	case errors.Is(err, core.ErrInvalid):
		return mcpInvalid(err.Error())
	case errors.Is(err, core.ErrNotRefundable):
		return &mcp.ToolError{Code: "not_refundable", Message: err.Error()}
	case errors.Is(err, core.ErrStoreRefund):
		return &mcp.ToolError{Code: "refund_made_by_store", Message: err.Error()}
	case errors.Is(err, core.ErrRefundExceeds):
		return &mcp.ToolError{Code: "exceeds_refundable", Message: err.Error()}
	}
	return err
}

// mcpRefundAlert tells the ops channels a refund was made over MCP. A failure
// to alert is logged: the refund stands.
func (d *Dashboard) mcpRefundAlert(ctx context.Context, c mcp.Caller, r store.Refund) {
	if d.o.OAuth == nil || d.o.OAuth.Alerts == nil {
		return
	}
	who, client := c.UserID, c.ClientID
	if u, err := d.o.DB.UserByID(ctx, c.UserID); err == nil {
		who = u.Email
	}
	_ = d.mcpRead(ctx, func(q store.Querier) error {
		if cl, err := store.GetOAuthClient(ctx, q, c.ClientID); err == nil {
			client = cl.Name
		}
		return nil
	})
	if err := d.o.OAuth.Alerts.Raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: "mcp.refund",
		Message: who + " refunded " + moneyText(r.Amount, r.Currency) + " on payment " + r.PaymentID + " over MCP (" + client + ")",
		Refs:    map[string]string{"refund": r.ID, "payment": r.PaymentID, "grant": c.GrantID, "client": c.ClientID}}); err != nil {
		d.o.Logger.Warn("dashboard: raise mcp.refund", "err", err)
	}
}
