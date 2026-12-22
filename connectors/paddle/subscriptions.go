package paddle

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

// Recurring billing through Paddle subscriptions (provider_managed). Paddle is
// the merchant of record: it charges, retries and emails the customer; Paymux
// creates the checkout, mirrors the subscription from webhooks and cancels it.
//
// CreateSubscriptionCheckout creates a transaction whose one item is a
// non-catalog recurring price (billing_cycle set), so no catalog setup is
// needed. When the customer pays it, Paddle creates the subscription and
// copies the transaction's custom_data to it; every renewal transaction then
// carries the subscription_id (and the same custom_data). The first payment
// and each renewal are reported as subscription notifications carrying the
// payment, as Whop's are.
//
// Written from the Paddle Billing documentation, not yet run against a
// sandbox. TODO(spec): confirm that custom_data reaches the subscription and its
// renewal transactions, that transaction.completed (not transaction.paid)
// is the first event that carries subscription_id, and that PATCH
// /subscriptions/{id} accepts a non-catalog price with product_id and
// proration_billing_mode do_not_bill.

var paddleIntervals = map[string]bool{"day": true, "week": true, "month": true, "year": true}

type subscriptionEntity struct {
	ID                   string         `json:"id"`
	Status               string         `json:"status"`
	CurrencyCode         string         `json:"currency_code"`
	CustomData           map[string]any `json:"custom_data"`
	CurrentBillingPeriod *struct {
		StartsAt string `json:"starts_at"`
		EndsAt   string `json:"ends_at"`
	} `json:"current_billing_period"`
	ScheduledChange *struct {
		Action string `json:"action"`
	} `json:"scheduled_change"`
	Items []struct {
		Quantity int `json:"quantity"`
		Price    struct {
			ID           string `json:"id"`
			ProductID    string `json:"product_id"`
			Name         string `json:"name"`
			Description  string `json:"description"`
			BillingCycle *struct {
				Interval  string `json:"interval"`
				Frequency int    `json:"frequency"`
			} `json:"billing_cycle"`
			UnitPrice struct {
				Amount       string `json:"amount"`
				CurrencyCode string `json:"currency_code"`
			} `json:"unit_price"`
		} `json:"price"`
	} `json:"items"`
}

// subscriptionStatus maps Paddle's subscription status to the SDK's. A
// trialing subscription is active (billing is Paddle's); a paused one too,
// since the SDK has no paused state and Paddle resumes it by itself.
func subscriptionStatus(raw string) string {
	switch strings.ToLower(raw) {
	case "past_due":
		return "past_due"
	case "canceled":
		return "canceled"
	}
	return "active" // active, trialing, paused and anything new
}

func (s subscriptionEntity) ref() string {
	v, _ := s.CustomData["ref"].(string)
	return v
}

func (s subscriptionEntity) snapshot() (connector.SubscriptionSnapshot, error) {
	snap := connector.SubscriptionSnapshot{ProviderSubscriptionID: s.ID, ProviderRef: s.ref(), Status: subscriptionStatus(s.Status),
		RawStatus: s.Status, Currency: strings.ToUpper(s.CurrencyCode)}
	for _, it := range s.Items {
		v, err := minor(it.Price.UnitPrice.Amount)
		if err != nil {
			return connector.SubscriptionSnapshot{}, err
		}
		snap.Amount += v * int64(max(it.Quantity, 1))
	}
	if p := s.CurrentBillingPeriod; p != nil {
		snap.CurrentPeriodStart, snap.CurrentPeriodEnd = parseTime(p.StartsAt), parseTime(p.EndsAt)
	}
	return snap, nil
}

// recurringPrice is a non-catalog price that bills every frequency intervals.
func (p *paddle) recurringPrice(name, desc, amount, currency, interval string, frequency int) map[string]any {
	return map[string]any{
		"description":   desc,
		"name":          name,
		"unit_price":    map[string]string{"amount": amount, "currency_code": currency},
		"tax_mode":      "internal", // the customer pays the amount Paymux asked for
		"quantity":      oneOnly(),
		"billing_cycle": map[string]any{"interval": interval, "frequency": frequency},
	}
}

// CreateSubscriptionCheckout creates a transaction for one recurring
// non-catalog item and sends the customer to its checkout.url.
func (p *paddle) CreateSubscriptionCheckout(ctx context.Context, req connector.SubscriptionRequest) (connector.CheckoutResult, error) {
	if req.ProviderRef == "" || req.Amount <= 0 || req.IntervalCount < 1 {
		return connector.CheckoutResult{}, errors.New("paddle: provider_ref, a positive amount and interval_count >= 1 are required")
	}
	if !paddleIntervals[req.Interval] {
		return connector.CheckoutResult{}, fmt.Errorf("paddle: unsupported interval %q", req.Interval)
	}
	amount, err := amountString(req.Amount, req.Currency)
	if err != nil {
		return connector.CheckoutResult{}, err
	}
	name := title(req.Description, "Subscription")
	price := p.recurringPrice(name, "Paymux subscription "+req.ProviderRef, amount, req.Currency, req.Interval, req.IntervalCount)
	price["product"] = map[string]any{"name": name, "tax_category": p.cfg.TaxCategory}
	if req.StartAt > 0 {
		if d := time.UnixMilli(req.StartAt).Sub(p.deps.Now()); d > 0 {
			// A trial: nothing is charged until it ends.
			price["trial_period"] = map[string]any{"interval": "day", "frequency": int((d + 24*time.Hour - 1) / (24 * time.Hour))}
		}
	}
	in := map[string]any{
		"items":           []any{map[string]any{"quantity": 1, "price": price}},
		"currency_code":   req.Currency,
		"collection_mode": "automatic",
		"custom_data":     map[string]string{"ref": req.ProviderRef, "sub": req.SubscriptionID},
	}
	p.checkoutField(in)
	var out struct {
		Data struct {
			ID       string `json:"id"`
			Checkout *struct {
				URL string `json:"url"`
			} `json:"checkout"`
		} `json:"data"`
	}
	if err := p.do(ctx, "POST", "/transactions", nil, in, &out); err != nil {
		return connector.CheckoutResult{}, err
	}
	if out.Data.ID == "" {
		return connector.CheckoutResult{}, errors.New("paddle: transaction response lacks an id")
	}
	link := ""
	if out.Data.Checkout != nil {
		link = out.Data.Checkout.URL
	}
	action, err := p.checkoutAction(out.Data.ID, link, req.ProviderRef, req.Customer.Email)
	if err != nil {
		return connector.CheckoutResult{}, err
	}
	// ProviderOrderID is the transaction: the subscription id is not known
	// until the customer pays. Notifications carry the provider_ref (from
	// custom_data) so the subscription can be linked.
	return connector.CheckoutResult{ProviderOrderID: out.Data.ID, NextAction: action}, nil
}

func (p *paddle) getSubscription(ctx context.Context, id string) (subscriptionEntity, error) {
	if !strings.HasPrefix(id, "sub_") {
		return subscriptionEntity{}, connector.ErrNotFound // the checkout's transaction: nothing was bought yet
	}
	var out struct {
		Data subscriptionEntity `json:"data"`
	}
	if err := p.do(ctx, "GET", "/subscriptions/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return subscriptionEntity{}, err
	}
	return out.Data, nil
}

// FetchSubscription reads a subscription. Before the customer pays, the only id
// is the checkout transaction's: that is reported as not found.
func (p *paddle) FetchSubscription(ctx context.Context, ref connector.SubscriptionRef) (connector.SubscriptionSnapshot, error) {
	s, err := p.getSubscription(ctx, ref.ProviderSubscriptionID)
	if err != nil {
		return connector.SubscriptionSnapshot{}, err
	}
	return s.snapshot()
}

// CancelSubscription cancels now or at the end of the billing period. Until the
// customer pays, the only id is the checkout transaction's: that is canceled, so
// it cannot be paid later. If it was paid already, the subscription it created
// is canceled; while Paddle has not created it yet the error is temporary.
func (p *paddle) CancelSubscription(ctx context.Context, ref connector.SubscriptionRef, atPeriodEnd bool) error {
	id := ref.ProviderSubscriptionID
	if strings.HasPrefix(id, "txn_") {
		t, err := p.getTransaction(ctx, id)
		if err != nil {
			return err
		}
		if t, err = p.cancelUnpaid(ctx, t); err != nil {
			return err
		}
		if !t.paid() {
			return nil
		}
		if id = t.SubscriptionID; id == "" {
			return fmt.Errorf("%w: paddle: checkout %s is paid, but its subscription does not exist yet", connector.ErrTemporary, t.ID)
		}
	}
	if !strings.HasPrefix(id, "sub_") {
		return connector.ErrNotFound
	}
	when := "immediately"
	if atPeriodEnd {
		when = "next_billing_period"
	}
	refused := p.do(ctx, "POST", "/subscriptions/"+url.PathEscape(id)+"/cancel", nil, map[string]string{"effective_from": when}, nil)
	if !errors.Is(refused, connector.ErrRejected) {
		return refused // nil when it was canceled
	}
	// Paddle refuses to cancel a canceled subscription, which is no error here.
	if s, err := p.getSubscription(ctx, id); err == nil && s.Status == "canceled" {
		return nil
	}
	return refused
}

// UpdateSubscriptionAmount replaces the subscription's item with a non-catalog
// price of the new amount on the same product and cadence, effective from the
// next billing period with no proration (do_not_bill).
func (p *paddle) UpdateSubscriptionAmount(ctx context.Context, ref connector.SubscriptionRef, amount int64) error {
	if amount <= 0 {
		return errors.New("paddle: the amount must be positive")
	}
	s, err := p.getSubscription(ctx, ref.ProviderSubscriptionID)
	if err != nil {
		return err
	}
	if len(s.Items) != 1 || s.Items[0].Price.BillingCycle == nil || s.Items[0].Price.ProductID == "" {
		return fmt.Errorf("%w: the subscription does not have exactly one recurring item", connector.ErrUnsupported)
	}
	it := s.Items[0].Price
	cur := strings.ToUpper(firstNonEmpty(it.UnitPrice.CurrencyCode, s.CurrencyCode))
	amt, err := amountString(amount, cur)
	if err != nil {
		return err
	}
	price := p.recurringPrice(firstNonEmpty(it.Name, "Subscription"), firstNonEmpty(it.Description, "Paymux subscription"), amt, cur,
		it.BillingCycle.Interval, it.BillingCycle.Frequency)
	price["product_id"] = it.ProductID
	in := map[string]any{
		"items":                  []any{map[string]any{"quantity": 1, "price": price}},
		"proration_billing_mode": "do_not_bill",
	}
	return p.do(ctx, "PATCH", "/subscriptions/"+url.PathEscape(s.ID), nil, in, nil)
}

var _ connector.SubscriptionManager = (*paddle)(nil)
