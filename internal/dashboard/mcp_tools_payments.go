package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/mcp"
	"github.com/velixio/paymux/internal/store"
)

// The payment action tools do what the dashboard's buttons and the agent API
// do, through the same core calls, as the user behind the grant. Each is
// audited with a "mcp.<tool>.requested" entry before anything is done; the
// core writes its own entry for the change, and a "mcp.<tool>" entry follows a
// success. There is deliberately no tool to clear a fraud tag or unblock a
// customer: those flags make approve a person's call, and an AI client may add
// safeguards but never remove them.

const paymentsScope = "payments"

func (d *Dashboard) paymentTools() []mcp.Tool {
	return []mcp.Tool{
		d.toolPaymentAction("approve_payment", "approve",
			"Approves a payment held for review (captures it). Needs the version from get_payment. A payment tagged fraud, or whose customer is blocked, answers needs_human: a person must approve it on the dashboard. When the provider has not confirmed the capture yet the result says approval_pending."),
		d.toolPaymentAction("reject_payment", "reject",
			"Rejects a payment held with an authorized, uncaptured card (voids it). Needs the version from get_payment."),
		d.toolPaymentAction("sync_payment", "sync",
			"Fetches the latest status of a payment from its provider and applies it. Needs the version from get_payment."),
		d.toolMarkFraud(),
		d.toolBlockCustomer(),
	}
}

func paymentTool(name, desc string, input json.RawMessage, call func(context.Context, mcp.Caller, json.RawMessage) (any, error)) mcp.Tool {
	return mcp.Tool{Name: name, Description: desc, Scope: paymentsScope, Action: authz.PaymentCancel, Mutates: true, Input: input, Call: call}
}

// mcpRecord audits a request made over MCP, as the user and naming the grant and client.
func (d *Dashboard) mcpRecord(ctx context.Context, c mcp.Caller, action, target string, after map[string]any) error {
	after["via"], after["grant"], after["client"] = "mcp", c.GrantID, c.ClientID
	return d.o.DB.Write(ctx, func(tx store.Tx) error {
		return audit.Record(ctx, tx, audit.Entry{OrgID: c.OrgID, Actor: mcpActor(c), Action: action, Target: target, After: after, IP: c.IP})
	})
}

// mcpOutcome audits a done action. The action is already done and its
// requested entry is written, so a failure here is logged, not reported.
func (d *Dashboard) mcpOutcome(ctx context.Context, c mcp.Caller, name, target string, after map[string]any) {
	if err := d.mcpRecord(ctx, c, "mcp."+name, target, after); err != nil {
		d.o.Logger.Error("dashboard: mcp audit of an outcome", "tool", name, "target", target, "err", err)
	}
}

func mcpActor(c mcp.Caller) audit.Actor { return audit.Actor{Type: audit.ActorUser, ID: c.UserID} }

func mcpAuditFailed(err error, d *Dashboard) error {
	d.o.Logger.Error("dashboard: mcp audit", "err", err)
	return &mcp.ToolError{Code: "audit_unavailable", Message: "the request could not be audited, so nothing was done"}
}

// mcpVisiblePayment reads a payment the caller may see, or answers not_found.
func (d *Dashboard) mcpVisiblePayment(ctx context.Context, c mcp.Caller, id string, extra func(q store.Querier, p store.Payment) error) (store.Payment, error) {
	if id == "" || len(id) > 128 {
		return store.Payment{}, mcpInvalid("payment_id is required")
	}
	var p store.Payment
	err := d.mcpRead(ctx, func(q store.Querier) (err error) {
		if p, err = store.GetPayment(ctx, q, id); err != nil {
			return err
		}
		if !visible(c, p.OrgID, p.Mode, p.AppID) {
			return store.ErrNotFound
		}
		if extra != nil {
			return extra(q, p)
		}
		return nil
	})
	return p, notFoundOr(err, "payment")
}

func (d *Dashboard) mcpPaymentResult(ctx context.Context, id string) (any, error) {
	var now store.Payment
	if err := d.mcpRead(ctx, func(q store.Querier) (err error) { now, err = store.GetPayment(ctx, q, id); return }); err != nil {
		return nil, err
	}
	return struct {
		agentPaymentSummary
		ApprovalPending bool `json:"approval_pending,omitempty"`
	}{agentSummary(now), core.ApprovalPending(now)}, nil
}

type paymentActionArgs struct {
	PaymentID       string `json:"payment_id"`
	ExpectedVersion *int64 `json:"expected_version"`
}

func (d *Dashboard) toolPaymentAction(name, verb, desc string) mcp.Tool {
	schema := mcpSchema([]string{"payment_id", "expected_version"}, map[string]any{
		"payment_id":       strProp("the payment id"),
		"expected_version": map[string]any{"type": "integer", "minimum": 0, "description": "the payment's version from get_payment"},
	})
	return paymentTool(name, desc, schema, func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
		var a paymentActionArgs
		if err := mcpDecode(args, &a); err != nil {
			return nil, err
		}
		if a.ExpectedVersion == nil || *a.ExpectedVersion < 0 {
			return nil, mcpInvalid("expected_version is required: the version from get_payment")
		}
		expect := *a.ExpectedVersion
		var attempts []store.Attempt
		p, err := d.mcpVisiblePayment(ctx, c, a.PaymentID, func(q store.Querier, p store.Payment) (err error) {
			attempts, err = store.ListAttempts(ctx, q, p.ID)
			return err
		})
		if err != nil {
			return nil, err
		}
		conflict := func(version int64) error {
			return &mcp.ToolError{Code: "version_conflict",
				Message: fmt.Sprintf("the payment changed since it was read; its version is now %d: read it again", version)}
		}
		if p.Version != expect {
			return nil, conflict(p.Version)
		}
		needsHuman := &mcp.ToolError{Code: "needs_human", Message: "this payment is tagged fraud or its customer is blocked: approve it on the dashboard if it should be"}
		if verb == "approve" && (p.HasFlag(core.FlagFraud) || p.HasFlag(core.FlagCustomerBlocked)) {
			return nil, needsHuman
		}
		if err := d.mcpRecord(ctx, c, "mcp."+name+".requested", p.ID, map[string]any{"version": expect}); err != nil {
			return nil, mcpAuditFailed(err, d)
		}
		switch verb {
		case "approve":
			_, err = d.o.Core.ApproveReviewGuarded(ctx, mcpActor(c), p.ID, core.ReviewGuard{Version: expect, HumanOnly: true})
			if errors.Is(err, core.ErrInvalidState) {
				return nil, &mcp.ToolError{Code: "invalid_state", Message: "only a payment held for review can be approved"}
			}
		case "reject":
			_, err = d.o.Core.RejectReviewGuarded(ctx, mcpActor(c), p.ID, core.ReviewGuard{Version: expect})
			if errors.Is(err, core.ErrInvalidState) {
				return nil, &mcp.ToolError{Code: "invalid_state", Message: "only a payment held with an authorized, uncaptured card can be rejected"}
			}
		case "sync":
			err = d.syncFromProvider(ctx, p, attempts)
			if errors.Is(err, errNoAttemptToSync) {
				return nil, &mcp.ToolError{Code: "invalid_state", Message: "the payment has no provider attempt to sync"}
			}
			if err != nil {
				d.o.Logger.Error("dashboard: mcp sync", "payment", p.ID, "err", err)
				return nil, &mcp.ToolError{Code: "provider_unavailable", Message: "the latest status could not be fetched from the provider; try again shortly"}
			}
		}
		switch {
		case errors.Is(err, core.ErrNotFound):
			return nil, mcpNotFound("payment")
		case errors.Is(err, core.ErrNeedsHuman):
			return nil, needsHuman
		case errors.Is(err, core.ErrVersionChanged):
			var now store.Payment
			_ = d.mcpRead(ctx, func(q store.Querier) (err error) { now, err = store.GetPayment(ctx, q, p.ID); return })
			return nil, conflict(now.Version)
		case err != nil:
			// The provider may have acted before the error: the caller must read again.
			d.o.Logger.Error("dashboard: mcp action", "verb", verb, "payment", p.ID, "err", err)
			return nil, &mcp.ToolError{Code: "internal", Message: "the action failed; read the payment again before retrying, as the provider may have acted"}
		}
		d.mcpOutcome(ctx, c, name, p.ID, map[string]any{"from_version": p.Version})
		return d.mcpPaymentResult(ctx, p.ID)
	})
}

func (d *Dashboard) toolMarkFraud() mcp.Tool {
	const name = "mark_fraud"
	desc := "Tags a payment as fraud. Refund it and block the customer separately if needed. A fraud tag can only be removed on the dashboard."
	schema := mcpSchema([]string{"payment_id"}, map[string]any{"payment_id": strProp("the payment id")})
	return paymentTool(name, desc, schema, func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
		var a struct {
			PaymentID string `json:"payment_id"`
		}
		if err := mcpDecode(args, &a); err != nil {
			return nil, err
		}
		p, err := d.mcpVisiblePayment(ctx, c, a.PaymentID, nil)
		if err != nil {
			return nil, err
		}
		if err := d.mcpRecord(ctx, c, "mcp."+name+".requested", p.ID, map[string]any{"version": p.Version}); err != nil {
			return nil, mcpAuditFailed(err, d)
		}
		if _, err := d.o.Core.SetFraud(ctx, mcpActor(c), p.ID, true); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return nil, mcpNotFound("payment")
			}
			return nil, err
		}
		d.mcpOutcome(ctx, c, name, p.ID, map[string]any{"from_version": p.Version})
		return d.mcpPaymentResult(ctx, p.ID)
	})
}

func (d *Dashboard) toolBlockCustomer() mcp.Tool {
	const name = "block_customer"
	desc := "Blocks a customer: they cannot start a payment, and a payment of theirs that succeeds goes to review. Unblocking is only possible on the dashboard."
	schema := mcpSchema([]string{"customer_id"}, map[string]any{"customer_id": strProp("the customer id")})
	return paymentTool(name, desc, schema, func(ctx context.Context, c mcp.Caller, args json.RawMessage) (any, error) {
		var a struct {
			CustomerID string `json:"customer_id"`
		}
		if err := mcpDecode(args, &a); err != nil {
			return nil, err
		}
		if a.CustomerID == "" || len(a.CustomerID) > 128 {
			return nil, mcpInvalid("customer_id is required")
		}
		var cu store.Customer
		err := d.mcpRead(ctx, func(q store.Querier) (err error) {
			if cu, err = store.GetCustomer(ctx, q, a.CustomerID); err != nil {
				return err
			}
			if !visible(c, cu.OrgID, cu.Mode, cu.AppID) {
				return store.ErrNotFound
			}
			return nil
		})
		if err != nil {
			return nil, notFoundOr(err, "customer")
		}
		if err := d.mcpRecord(ctx, c, "mcp."+name+".requested", cu.ID, map[string]any{}); err != nil {
			return nil, mcpAuditFailed(err, d)
		}
		changed, err := d.o.Core.SetCustomerBlocked(ctx, mcpActor(c), cu.ID, true)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return nil, mcpNotFound("customer")
			}
			return nil, err
		}
		d.mcpOutcome(ctx, c, name, cu.ID, map[string]any{})
		return map[string]any{"customer_id": cu.ID, "blocked": true, "changed": changed}, nil
	})
}
