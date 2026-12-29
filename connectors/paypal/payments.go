package paypal

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/velixio/paymux/pkg/connector"
)

type capture struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	StatusDetails struct {
		Reason string `json:"reason"`
	} `json:"status_details"`
	Amount    amount `json:"amount"`
	CustomID  string `json:"custom_id"`
	Breakdown struct {
		Fee amount `json:"paypal_fee"`
		Net amount `json:"net_amount"`
	} `json:"seller_receivable_breakdown"`
	Supplementary struct {
		Related struct {
			OrderID string `json:"order_id"`
		} `json:"related_ids"`
	} `json:"supplementary_data"`
	CreateTime string `json:"create_time"`
	Links      []link `json:"links"`
}

type refund struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Amount    amount `json:"amount"`
	CustomID  string `json:"custom_id"`
	Breakdown struct {
		Fee amount `json:"paypal_fee"`
	} `json:"seller_payable_breakdown"`
	CreateTime string `json:"create_time"`
	Links      []link `json:"links"`
}

type order struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	PurchaseUnits []struct {
		CustomID string `json:"custom_id"`
		Amount   amount `json:"amount"`
		Payments struct {
			Captures []capture `json:"captures"`
			Refunds  []refund  `json:"refunds"`
		} `json:"payments"`
	} `json:"purchase_units"`
	CreateTime string `json:"create_time"`
	Links      []link `json:"links"`
}

// ref is our reference of the order. Ours have exactly one purchase unit.
func (o order) ref() string {
	if len(o.PurchaseUnits) != 1 {
		return ""
	}
	return o.PurchaseUnits[0].CustomID
}

func mapCapture(raw string) connector.PaymentStatus {
	switch raw {
	case "COMPLETED", "PARTIALLY_REFUNDED", "REFUNDED":
		return connector.PaymentSucceeded
	case "DECLINED", "DENIED", "FAILED":
		return connector.PaymentFailed
	}
	return connector.PaymentProcessing // "PENDING" and anything new
}

// mapOrder is the status of an order without captures.
func mapOrder(raw string) connector.PaymentStatus {
	switch raw {
	case "VOIDED":
		return connector.PaymentCanceled
	case "COMPLETED": // its capture is not listed yet
		return connector.PaymentProcessing
	}
	// "CREATED", "SAVED", "APPROVED" (not captured), "PAYER_ACTION_REQUIRED" and
	// anything new: no money has moved.
	return connector.PaymentRequiresAction
}

func (c capture) snapshot() (connector.PaymentSnapshot, error) {
	amt, err := c.Amount.minor()
	if err != nil {
		return connector.PaymentSnapshot{}, fmt.Errorf("paypal: capture %s: %w", c.ID, err)
	}
	s := connector.PaymentSnapshot{ProviderRef: c.CustomID, ProviderOrderID: c.Supplementary.Related.OrderID, ProviderPaymentID: c.ID,
		Status: mapCapture(c.Status), RawStatus: c.Status, Amount: amt, Currency: strings.ToUpper(c.Amount.Currency), Method: "paypal",
		CreatedAt: parseTime(c.CreateTime)}
	if c.StatusDetails.Reason != "" {
		s.RawStatus += "/" + c.StatusDetails.Reason // why it is pending, or was declined
	}
	if s.Status == connector.PaymentFailed {
		s.ErrorCode, s.ErrorMessage = firstNonEmpty(c.StatusDetails.Reason, c.Status), "PayPal declined the payment"
	}
	if c.Status == "REFUNDED" {
		s.AmountRefunded = amt
	}
	// The fee is in the payment's currency, or it is not this field's.
	if c.Breakdown.Fee.Currency == c.Amount.Currency {
		if s.Fee, err = c.Breakdown.Fee.minor(); err != nil {
			return connector.PaymentSnapshot{}, fmt.Errorf("paypal: fee of capture %s: %w", c.ID, err)
		}
	}
	if c.Breakdown.Net.Currency == c.Amount.Currency {
		if s.Net, err = c.Breakdown.Net.minor(); err != nil {
			return connector.PaymentSnapshot{}, fmt.Errorf("paypal: net of capture %s: %w", c.ID, err)
		}
	}
	return s, nil
}

func rank(c capture) int {
	switch mapCapture(c.Status) {
	case connector.PaymentSucceeded:
		return 3
	case connector.PaymentProcessing:
		return 2
	}
	return 1
}

func (o order) snapshot() (connector.PaymentSnapshot, error) {
	if len(o.PurchaseUnits) != 1 {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: order %s is not one Paymux made", connector.ErrNotFound, o.ID)
	}
	u := o.PurchaseUnits[0]
	var best *capture
	for i := range u.Payments.Captures {
		c := &u.Payments.Captures[i]
		if best == nil || rank(*c) > rank(*best) || rank(*c) == rank(*best) && parseTime(c.CreateTime) > parseTime(best.CreateTime) {
			best = c
		}
	}
	if best == nil {
		amt, err := u.Amount.minor()
		if err != nil {
			return connector.PaymentSnapshot{}, fmt.Errorf("paypal: order %s: %w", o.ID, err)
		}
		return connector.PaymentSnapshot{ProviderRef: u.CustomID, ProviderOrderID: o.ID, Status: mapOrder(o.Status), RawStatus: o.Status,
			Amount: amt, Currency: strings.ToUpper(u.Amount.Currency), Method: "paypal", CreatedAt: parseTime(o.CreateTime)}, nil
	}
	s, err := best.snapshot()
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	s.ProviderRef, s.ProviderOrderID = u.CustomID, o.ID
	if s.Status == connector.PaymentFailed && o.Status != "COMPLETED" {
		s.Status = connector.PaymentRequiresAction // the buyer can pay the order another way
	}
	if s.AmountRefunded == 0 {
		for _, r := range u.Payments.Refunds {
			if r.Status == "COMPLETED" && r.captureID() == best.ID {
				n, err := r.Amount.minor()
				if err != nil {
					return connector.PaymentSnapshot{}, fmt.Errorf("paypal: refund %s: %w", r.ID, err)
				}
				s.AmountRefunded += n
			}
		}
	}
	return s, nil
}

func (p *paypal) getOrder(ctx context.Context, id string) (order, error) {
	var o order
	if !orderRE.MatchString(id) {
		return o, connector.ErrNotFound
	}
	if err := p.api.do(ctx, "GET", "/v2/checkout/orders/"+escape(id), nil, nil, &o, ""); err != nil {
		return o, err
	}
	if o.ID != id {
		return o, fmt.Errorf("%w: order %q is not %q", connector.ErrNotFound, o.ID, id)
	}
	return o, nil
}

func (p *paypal) getCapture(ctx context.Context, id string) (capture, error) {
	var c capture
	if !idRE.MatchString(id) {
		return c, connector.ErrNotFound
	}
	if err := p.api.do(ctx, "GET", "/v2/payments/captures/"+escape(id), nil, nil, &c, ""); err != nil {
		return c, err
	}
	if c.ID != id {
		return c, fmt.Errorf("%w: capture %q is not %q", connector.ErrNotFound, c.ID, id)
	}
	return c, nil
}

// FetchPayment returns PayPal's view of a payment, matched strictly: an order
// or capture that does not carry the caller's reference is ErrNotFound.
//
// An order the buyer has approved is captured here, which is what takes the
// money. That needs the caller's reference to match the order's, and neither the
// payment (ref.Closed) nor the checkout to have been closed.
func (p *paypal) FetchPayment(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	if ref.ProviderPaymentID != "" {
		c, err := p.getCapture(ctx, ref.ProviderPaymentID)
		if err != nil {
			return connector.PaymentSnapshot{}, err
		}
		if ref.ProviderRef != "" && c.CustomID != ref.ProviderRef ||
			ref.ProviderOrderID != "" && c.Supplementary.Related.OrderID != "" && c.Supplementary.Related.OrderID != ref.ProviderOrderID {
			return connector.PaymentSnapshot{}, fmt.Errorf("%w: capture %s belongs to another payment", connector.ErrNotFound, c.ID)
		}
		s, err := c.snapshot()
		if err != nil || s.Status != connector.PaymentFailed || ref.ProviderOrderID == "" || ref.ProviderRef == "" {
			return s, err
		}
		// A declined capture is not the end of its order: the buyer may have
		// approved it again with another card, so the order decides.
		again, err := p.fetchOrder(ctx, ref)
		if errors.Is(err, connector.ErrNotFound) {
			return s, nil // the order is gone; the capture is what is left
		}
		return again, err
	}
	return p.fetchOrder(ctx, ref)
}

func (p *paypal) fetchOrder(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	if ref.ProviderOrderID == "" {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: paypal needs the order id", connector.ErrNotFound)
	}
	o, err := p.getOrder(ctx, ref.ProviderOrderID)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	if ref.ProviderRef != "" && o.ref() != ref.ProviderRef {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: order %s belongs to another payment", connector.ErrNotFound, o.ID)
	}
	if o.Status != "APPROVED" || ref.ProviderRef == "" || ref.Closed {
		return o.snapshot()
	}
	_, closed, err := p.deps.KV.Get(ctx, closedKey(o.ID))
	if err != nil {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: paypal: cannot tell whether order %s is closed: %v", connector.ErrTemporary, o.ID, err)
	}
	if closed {
		return o.snapshot()
	}
	return p.capture(ctx, o)
}

// capture takes the money of an approved order. An order can be captured only
// once, so no idempotency key is needed; one would also repeat an old refusal
// after the buyer chose another card.
func (p *paypal) capture(ctx context.Context, o order) (connector.PaymentSnapshot, error) {
	var done order
	err := p.api.do(ctx, "POST", "/v2/checkout/orders/"+escape(o.ID)+"/capture", nil, struct{}{}, &done, "")
	switch issue := issueOf(err); {
	case err == nil:
		if done.ID != o.ID {
			return connector.PaymentSnapshot{}, fmt.Errorf("paypal: the capture of order %s answered for %q", o.ID, done.ID)
		}
		if done.ref() != o.ref() || len(done.PurchaseUnits[0].Payments.Captures) == 0 {
			break // a short answer: read the order
		}
		return done.snapshot()
	case issue.Issue == "ORDER_ALREADY_CAPTURED": // the return and the webhook arrived together
	case errors.Is(err, connector.ErrRejected):
		// PayPal took nothing: a declined card, or an account that cannot be paid.
		// The buyer can go back and choose another way.
		s, serr := o.snapshot()
		if serr != nil {
			return s, serr
		}
		s.ErrorCode, s.ErrorMessage = firstNonEmpty(issue.Issue, issue.Name), issue.Message
		s.TryID = o.ID + ":" + s.ErrorCode
		if s.ErrorCode != "INSTRUMENT_DECLINED" && p.deps.Logger != nil {
			p.deps.Logger.Warn("paypal: an approved order could not be captured; the account may not be able to take payments",
				"order", o.ID, "issue", s.ErrorCode, "message", s.ErrorMessage)
		}
		return s, nil
	default:
		return connector.PaymentSnapshot{}, err
	}
	again, err := p.getOrder(ctx, o.ID)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	if again.ref() != o.ref() {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: order %s belongs to another payment", connector.ErrNotFound, o.ID)
	}
	return again.snapshot()
}

// ---- refunds ----

func mapRefund(raw string) connector.RefundStatus {
	switch raw {
	case "COMPLETED":
		return connector.RefundSucceeded
	case "CANCELLED", "FAILED":
		return connector.RefundFailed
	}
	return connector.RefundPending // "PENDING" and anything new
}

// captureID is the capture a refund is of: PayPal names it only in a link.
func (r refund) captureID() string {
	_, id, ok := strings.Cut(linkOf(r.Links, "up"), "/v2/payments/captures/")
	if !ok || !idRE.MatchString(id) {
		return ""
	}
	return id
}

func (r refund) snapshot() (connector.RefundSnapshot, error) {
	amt, err := r.Amount.minor()
	if err != nil {
		return connector.RefundSnapshot{}, fmt.Errorf("paypal: refund %s: %w", r.ID, err)
	}
	return connector.RefundSnapshot{ProviderRef: r.CustomID, ProviderRefundID: r.ID, ProviderPaymentID: r.captureID(),
		Status: mapRefund(r.Status), RawStatus: r.Status, Amount: amt, Currency: strings.ToUpper(r.Amount.Currency), CreatedAt: parseTime(r.CreateTime)}, nil
}

// Refund refunds part or all of a capture. The refund's provider_ref is the
// PayPal-Request-Id, so a retried job gets the same refund, and its custom_id.
func (p *paypal) Refund(ctx context.Context, req connector.RefundRequest) (connector.RefundSnapshot, error) {
	if !idRE.MatchString(req.ProviderPaymentID) || req.ProviderRef == "" || len(req.ProviderRef) > maxRef {
		return connector.RefundSnapshot{}, errors.New("paypal: a refund needs the capture id and a provider_ref")
	}
	amt, err := newAmount(req.Amount, req.Currency)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	in := map[string]any{"amount": amt, "custom_id": req.ProviderRef}
	if n := cut(req.Reason, maxNote); n != "" {
		in["note_to_payer"] = n
	}
	var r refund
	if err := p.api.do(ctx, "POST", "/v2/payments/captures/"+escape(req.ProviderPaymentID)+"/refund", nil, in, &r, req.ProviderRef); err != nil {
		if errors.Is(err, connector.ErrRejected) && issueOf(err).Status == 422 {
			return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: issueOf(err).Message}
		}
		return connector.RefundSnapshot{}, err
	}
	if r.ID == "" {
		return connector.RefundSnapshot{}, errors.New("paypal: the refund response has no id")
	}
	snap, err := r.snapshot()
	if err != nil {
		return snap, err
	}
	// It is the answer to this request, whatever a short response leaves out.
	snap.ProviderRef, snap.ProviderPaymentID = req.ProviderRef, req.ProviderPaymentID
	if snap.Currency == "" {
		snap.Amount, snap.Currency = req.Amount, req.Currency
	}
	return snap, nil
}

// FetchRefund reads a refund by its id. Without one (the answer to Refund was
// lost) it is the refund of the payment's order that carries our reference.
func (p *paypal) FetchRefund(ctx context.Context, ref connector.RefundRef) (connector.RefundSnapshot, error) {
	if ref.ProviderRefundID != "" {
		if !idRE.MatchString(ref.ProviderRefundID) {
			return connector.RefundSnapshot{}, connector.ErrNotFound
		}
		var r refund
		if err := p.api.do(ctx, "GET", "/v2/payments/refunds/"+escape(ref.ProviderRefundID), nil, nil, &r, ""); err != nil {
			return connector.RefundSnapshot{}, err
		}
		if r.ID != ref.ProviderRefundID || ref.ProviderPaymentID != "" && r.captureID() != "" && r.captureID() != ref.ProviderPaymentID {
			return connector.RefundSnapshot{}, fmt.Errorf("%w: refund %s belongs to another payment", connector.ErrNotFound, r.ID)
		}
		return r.snapshot()
	}
	if ref.ProviderRef == "" || ref.ProviderPaymentID == "" {
		return connector.RefundSnapshot{}, errors.New("paypal: RefundRef needs the refund id, or the capture id and the provider_ref")
	}
	refunds, err := p.refundsOf(ctx, ref.ProviderPaymentID)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	for _, r := range refunds {
		if r.CustomID == ref.ProviderRef {
			return r.snapshot()
		}
	}
	return connector.RefundSnapshot{}, connector.ErrNotFound
}

// refundsOf lists a capture's refunds, which PayPal keeps on its order.
func (p *paypal) refundsOf(ctx context.Context, captureID string) ([]refund, error) {
	c, err := p.getCapture(ctx, captureID)
	if err != nil {
		return nil, err
	}
	return p.refundsOfCapture(ctx, c)
}

func (p *paypal) refundsOfCapture(ctx context.Context, c capture) ([]refund, error) {
	if c.Supplementary.Related.OrderID == "" {
		return nil, fmt.Errorf("paypal: capture %s names no order", c.ID)
	}
	o, err := p.getOrder(ctx, c.Supplementary.Related.OrderID)
	if err != nil {
		return nil, err
	}
	var out []refund
	for _, u := range o.PurchaseUnits {
		for _, r := range u.Payments.Refunds {
			if r.captureID() == c.ID {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// ListPaymentFees is the fee PayPal took from a payment and, for each refund,
// the part of it PayPal gave back. A dispute's fee is not in the API's answers.
func (p *paypal) ListPaymentFees(ctx context.Context, ref connector.PaymentRef) ([]connector.FeeLine, error) {
	c, err := p.getCapture(ctx, ref.ProviderPaymentID)
	if err != nil {
		return nil, err
	}
	fee, err := c.Breakdown.Fee.minor()
	if err != nil {
		return nil, fmt.Errorf("paypal: fee of capture %s: %w", c.ID, err)
	}
	var out []connector.FeeLine
	if fee != 0 {
		out = append(out, connector.FeeLine{Kind: connector.FeePayment, Code: "paypal_fee", Label: "PayPal fee", Amount: fee,
			Currency: strings.ToUpper(c.Breakdown.Fee.Currency), SourceID: c.ID, At: parseTime(c.CreateTime)})
	}
	if c.Status != "REFUNDED" && c.Status != "PARTIALLY_REFUNDED" {
		return out, nil
	}
	refunds, err := p.refundsOfCapture(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, r := range refunds {
		back, err := r.Breakdown.Fee.minor()
		if err != nil {
			return nil, fmt.Errorf("paypal: fee of refund %s: %w", r.ID, err)
		}
		if back != 0 && r.Status == "COMPLETED" {
			out = append(out, connector.FeeLine{Kind: connector.FeeRefund, Code: "paypal_fee_returned", Label: "Fee returned on refund",
				Amount: -back, Currency: strings.ToUpper(r.Breakdown.Fee.Currency), SourceID: r.ID, At: parseTime(r.CreateTime)})
		}
	}
	return out, nil
}

var (
	_ connector.Refunder  = (*paypal)(nil)
	_ connector.FeeLister = (*paypal)(nil)
)
