package paypal

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

type dispute struct {
	ID           string `json:"dispute_id"`
	Status       string `json:"status"`
	State        string `json:"dispute_state"`
	Stage        string `json:"dispute_life_cycle_stage"`
	Reason       string `json:"reason"`
	Amount       amount `json:"dispute_amount"`
	Transactions []struct {
		SellerTransactionID string `json:"seller_transaction_id"`
	} `json:"disputed_transactions"`
	Outcome struct {
		Code string `json:"outcome_code"`
	} `json:"dispute_outcome"`
	SellerDue  string `json:"seller_response_due_date"`
	CreateTime string `json:"create_time"`
}

func (d dispute) status() connector.DisputeStatus {
	if d.Status == "RESOLVED" {
		switch d.Outcome.Code {
		case "RESOLVED_BUYER_FAVOUR":
			return connector.DisputeLost
		case "RESOLVED_SELLER_FAVOUR", "RESOLVED_WITH_PAYOUT", "CANCELED_BY_BUYER": // the payment is kept
			return connector.DisputeWon
		case "ACCEPTED":
			return connector.DisputeAccepted
		}
		return connector.DisputeClosed
	}
	if d.Status == "WAITING_FOR_SELLER_RESPONSE" || d.State == "REQUIRED_ACTION" {
		return connector.DisputeNeedsResponse
	}
	return connector.DisputeUnderReview // and anything new
}

func (d dispute) snapshot() (connector.DisputeSnapshot, error) {
	amt, err := d.Amount.minor()
	if err != nil {
		return connector.DisputeSnapshot{}, fmt.Errorf("paypal: dispute %s: %w", d.ID, err)
	}
	s := connector.DisputeSnapshot{ProviderDisputeID: d.ID, Status: d.status(), RawStatus: d.Status, Phase: strings.ToLower(d.Stage),
		Reason: strings.ToLower(d.Reason), Amount: amt, Currency: strings.ToUpper(d.Amount.Currency), DueBy: parseTime(d.SellerDue), CreatedAt: parseTime(d.CreateTime)}
	if d.Outcome.Code != "" {
		s.RawStatus += "/" + d.Outcome.Code
	}
	if len(d.Transactions) > 0 {
		s.ProviderPaymentID = d.Transactions[0].SellerTransactionID // the capture
	}
	return s, nil
}

// FetchDispute returns one dispute.
func (p *paypal) FetchDispute(ctx context.Context, ref connector.DisputeRef) (connector.DisputeSnapshot, error) {
	if !idRE.MatchString(ref.ProviderDisputeID) {
		return connector.DisputeSnapshot{}, connector.ErrNotFound
	}
	var d dispute
	if err := p.api.do(ctx, "GET", "/v1/customer/disputes/"+escape(ref.ProviderDisputeID), nil, nil, &d, ""); err != nil {
		return connector.DisputeSnapshot{}, err
	}
	if d.ID != ref.ProviderDisputeID {
		return connector.DisputeSnapshot{}, fmt.Errorf("%w: dispute %q is not %q", connector.ErrNotFound, d.ID, ref.ProviderDisputeID)
	}
	return d.snapshot()
}

// disputeWindow is how far back PayPal lists disputes (180 days, less a margin).
const disputeWindow = 179 * 24 * time.Hour

// ListDisputes lists the disputes that changed in the range. The list leaves
// out the payment and the outcome, so each one is read.
func (p *paypal) ListDisputes(ctx context.Context, tr connector.TimeRange, cur connector.Cursor) (connector.Page[connector.DisputeSnapshot], error) {
	pg := connector.Page[connector.DisputeSnapshot]{Items: []connector.DisputeSnapshot{}}
	from, to := time.UnixMilli(tr.From).UTC(), time.UnixMilli(tr.To).UTC()
	if oldest := p.deps.Now().UTC().Add(-disputeWindow); from.Before(oldest) {
		from = oldest
	}
	if !from.Before(to) {
		return pg, nil
	}
	const layout = "2006-01-02T15:04:05.000Z"
	q := url.Values{"update_time_after": {from.Format(layout)}, "update_time_before": {to.Format(layout)}, "page_size": {"50"}}
	if cur != "" {
		q.Set("next_page_token", string(cur))
	}
	var l struct {
		Items []dispute `json:"items"`
		Links []link    `json:"links"`
	}
	if err := p.api.do(ctx, "GET", "/v1/customer/disputes", q, nil, &l, ""); err != nil {
		return pg, err
	}
	for _, d := range l.Items {
		s, err := p.FetchDispute(ctx, connector.DisputeRef{ProviderDisputeID: d.ID})
		if err != nil {
			return pg, err
		}
		pg.Items = append(pg.Items, s)
	}
	if u, err := url.Parse(linkOf(l.Links, "next")); err == nil && len(l.Items) > 0 {
		pg.Next = connector.Cursor(u.Query().Get("next_page_token"))
	}
	return pg, nil
}

var _ connector.DisputeReader = (*paypal)(nil)
