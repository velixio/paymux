package whop

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"

	"github.com/velixio/paymux/pkg/connector"
)

// Holding payments for Paymux's decision. Written from Whop's OpenAPI spec;
// not sandbox-verified yet (see the package comment).
//
// A payment rule with action "review" makes Whop authorize an eligible card
// payment without capturing it. Whop captures it on its own 48 hours after the
// authorization (auto_capture_at) unless it is captured or voided first.

var (
	_ connector.Capturer    = (*whop)(nil)
	_ connector.HoldManager = (*whop)(nil)
)

const (
	holdRuleName = "Paymux: hold for review"
	// holdMetaKey and holdMetaValue mark the one rule Paymux manages, so it is
	// found again whatever its name or id, and no other rule is ever touched.
	holdMetaKey   = "paymux"
	holdMetaValue = "hold"
	maxRulePages  = 5
)

// Capture collects a held authorization in full. The call answers a
// payment_status object (no amounts), so the payment is read again for the
// snapshot. When Whop says the payment cannot be captured (409) but it is
// captured already, that is the state asked for: the snapshot, no error.
func (w *whop) Capture(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	return w.settleHold(ctx, ref, "capture", func(s connector.PaymentSnapshot) bool {
		return s.Status == connector.PaymentSucceeded
	})
}

// Void releases a held authorization so the buyer is never charged. For some
// processors the release is confirmed later: the payment then still reads
// authorized, and payment.canceled follows. A payment already voided answers
// as it stands.
func (w *whop) Void(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	return w.settleHold(ctx, ref, "void", func(s connector.PaymentSnapshot) bool {
		return s.Status == connector.PaymentCanceled
	})
}

// settleHold posts action (capture or void) for the payment and answers it as
// it now stands. Each call has its own Idempotency-Key: Whop answers a key it
// has seen with the response it stored, so a key fixed per payment kept
// replaying one refused capture on every later try while Whop itself said the
// payment could be captured. A second capture or void of a settled payment is
// refused by Whop, so a fresh key cannot charge twice. A refusal is no error
// when the payment is already in the end state asked for (done).
func (w *whop) settleHold(ctx context.Context, ref connector.PaymentRef, action string, done func(connector.PaymentSnapshot) bool) (connector.PaymentSnapshot, error) {
	if ref.ProviderPaymentID == "" {
		return connector.PaymentSnapshot{}, errors.New("whop: " + action + " needs the provider payment id")
	}
	path := "/payments/" + url.PathEscape(ref.ProviderPaymentID) + "/" + action
	// No amount: capture defaults to the payment's total, the only amount the
	// spec allows; void takes no body.
	var in any
	if action == "capture" {
		in = map[string]any{}
	}
	err := w.do(ctx, "POST", path, nil, in, nil,
		map[string]string{"Idempotency-Key": "paymux-" + action + "-" + ref.ProviderPaymentID + "-" + rand.Text()})
	if err != nil {
		if !errors.Is(err, connector.ErrRejected) {
			return connector.PaymentSnapshot{}, err
		}
		// 409 (or another refusal): fine when the payment is already where
		// the caller wanted it.
		if snap, ferr := w.FetchPayment(ctx, ref); ferr == nil && done(snap) {
			return snap, nil
		}
		return connector.PaymentSnapshot{}, err
	}
	return w.FetchPayment(ctx, ref)
}

// paymentRule is Whop's payment rule, the part read here.
type paymentRule struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Action   string            `json:"action"`
	Status   string            `json:"status"` // active, inactive, deleted
	Metadata map[string]string `json:"metadata"`
}

func (r paymentRule) isPaymuxHold() bool {
	return r.Action == "review" && r.Metadata[holdMetaKey] == holdMetaValue && r.Status != "deleted"
}

// holdRules lists the account's Paymux hold rules, active ones first. Active
// and inactive rules are asked for one status at a time, since the default
// status filter of GET /payment_rules is not stated in the spec.
func (w *whop) holdRules(ctx context.Context) (active, inactive []paymentRule, err error) {
	for _, status := range []string{"active", "inactive"} {
		q := url.Values{"account_id": {w.cfg.CompanyID}, "action": {"review"}, "status": {status}, "first": {"100"}}
		for page := 0; page < maxRulePages; page++ {
			var list struct {
				Data     []paymentRule `json:"data"`
				PageInfo struct {
					EndCursor   string `json:"end_cursor"`
					HasNextPage bool   `json:"has_next_page"`
				} `json:"page_info"`
			}
			if err := w.do(ctx, "GET", "/payment_rules", q, nil, &list, nil); err != nil {
				return nil, nil, err
			}
			for _, r := range list.Data {
				if !r.isPaymuxHold() || r.Status != status {
					continue
				}
				if status == "active" {
					active = append(active, r)
				} else {
					inactive = append(inactive, r)
				}
			}
			if !list.PageInfo.HasNextPage || list.PageInfo.EndCursor == "" {
				break
			}
			q.Set("after", list.PageInfo.EndCursor)
		}
	}
	return active, inactive, nil
}

// SetHold turns holding of every new payment on or off by keeping exactly one
// active Paymux rule: on finds the rule marked {"paymux":"hold"} (activating it
// when inactive) or creates it; off deactivates it. The rule is never deleted,
// so the payments it decided keep naming it.
//
// Whop applies one rule action per payment, in the order allow, block, review,
// enforce_3ds. While this rule matches every payment, the account's own
// enforce_3ds rules are therefore skipped for held payments (Whop's other 3DS
// requirements still apply), and an account "allow" or "block" rule still wins.
func (w *whop) SetHold(ctx context.Context, on bool) (connector.HoldState, error) {
	active, inactive, err := w.holdRules(ctx)
	if err != nil {
		return connector.HoldState{}, err
	}
	if !on {
		for _, r := range active {
			if err := w.setRuleActive(ctx, r.ID, false); err != nil {
				return connector.HoldState{}, err
			}
		}
		return connector.HoldState{On: false, Detail: "holding is off: no active Paymux rule on the Whop account"}, nil
	}
	var keep string
	switch {
	case len(active) > 0:
		keep = active[0].ID
		// A second active rule (made twice by a retry) is switched off, so
		// there is exactly one.
		for _, r := range active[1:] {
			if err := w.setRuleActive(ctx, r.ID, false); err != nil {
				return connector.HoldState{}, err
			}
		}
	case len(inactive) > 0:
		keep = inactive[0].ID
		if err := w.setRuleActive(ctx, keep, true); err != nil {
			return connector.HoldState{}, err
		}
	default:
		// amount_in_usd gte 0 is true for every payment: it is a numeric
		// field every payment has (so "a payment attribute the rule cannot
		// read does not match" never applies), it runs before the bank
		// authorizes (unlike avs_check and cvv_check, which only see freshly
		// typed cards), and Whop documents 0 as the lowest value it accepts.
		// Whop has no condition-less rule: at least one condition is needed.
		in := map[string]any{
			"account_id": w.cfg.CompanyID,
			"name":       holdRuleName,
			"action":     "review",
			"conditions": map[string]any{"all": []map[string]any{{"field": "amount_in_usd", "operator": "gte", "value": 0}}},
			"metadata":   map[string]string{holdMetaKey: holdMetaValue},
		}
		var out paymentRule
		if err := w.do(ctx, "POST", "/payment_rules", nil, in, &out, nil); err != nil {
			return connector.HoldState{}, err
		}
		if out.ID == "" {
			return connector.HoldState{}, errors.New("whop: payment rule response lacks an id")
		}
		keep = out.ID
	}
	return connector.HoldState{On: true, Detail: "Whop payment rule " + keep}, nil
}

// setRuleActive activates or deactivates a rule. A 409 means the rule is not
// in a state to change; when it is already as asked, that is success.
func (w *whop) setRuleActive(ctx context.Context, id string, active bool) error {
	verb, want := "deactivate", "inactive"
	if active {
		verb, want = "activate", "active"
	}
	var out paymentRule
	err := w.do(ctx, "POST", "/payment_rules/"+url.PathEscape(id)+"/"+verb, nil, nil, &out, nil)
	if err == nil {
		return nil
	}
	if errors.Is(err, connector.ErrRejected) {
		var cur paymentRule
		if gerr := w.do(ctx, "GET", "/payment_rules/"+url.PathEscape(id), nil, nil, &cur, nil); gerr == nil && cur.Status == want {
			return nil
		}
	}
	return fmt.Errorf("whop: %s payment rule %s: %w", verb, id, err)
}

// HoldState reports whether an active Paymux rule exists on the account, so
// Paymux notices when someone switched it off (or on) in the Whop dashboard.
func (w *whop) HoldState(ctx context.Context) (connector.HoldState, error) {
	active, inactive, err := w.holdRules(ctx)
	if err != nil {
		return connector.HoldState{}, err
	}
	switch {
	case len(active) > 0:
		return connector.HoldState{On: true, Detail: "Whop payment rule " + active[0].ID}, nil
	case len(inactive) > 0:
		return connector.HoldState{Detail: "Whop payment rule " + inactive[0].ID + " is inactive"}, nil
	}
	return connector.HoldState{Detail: "no Paymux payment rule on the Whop account"}, nil
}
