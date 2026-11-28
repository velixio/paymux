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

// Disputes. Paddle is the merchant of record and fights chargebacks itself;
// the seller cannot respond or send evidence through the API, so only
// DisputeReader is implemented. Paddle reports a dispute as adjustments of the
// disputed transaction: chargeback_warning (an early warning), chargeback (the
// money is taken back) and chargeback_reverse (Paddle won it).
//
// One dispute is one transaction's chargeback, named "cb_<transaction id>", so
// every adjustment about it (the warning, the chargeback, its reversal) is the
// same dispute. Paddle sends no event when a chargeback is finally lost: a
// chargeback with no reversal is under review until chargebackFinalAfter has
// passed, and lost after that (card schemes close disputes within about 120
// days).
//
// Written from the Paddle Billing documentation. TODO(spec): confirm the
// actions and statuses of chargeback adjustments in the sandbox (the webhook
// simulator sends adjustment.created with action chargeback).

const (
	disputePrefix        = "cb_"
	chargebackFinalAfter = 120 * 24 * time.Hour
)

func isChargeback(action string) bool {
	return action == "chargeback" || action == "chargeback_warning" || action == "chargeback_reverse"
}

// disputeOf folds a transaction's adjustments into its dispute. ok is false
// when none of them is about a chargeback.
func disputeOf(txn string, adjs []adjustment, now time.Time) (snap connector.DisputeSnapshot, ok bool, err error) {
	var warning, chargeback, reverse *adjustment
	for i := range adjs {
		a := &adjs[i]
		if a.TransactionID != txn {
			continue
		}
		switch a.Action {
		case "chargeback_warning":
			warning = a
		case "chargeback":
			chargeback = a
		case "chargeback_reverse":
			reverse = a
		}
	}
	main := chargeback
	if main == nil {
		main = warning
	}
	if main == nil {
		main = reverse
	}
	if main == nil {
		return connector.DisputeSnapshot{}, false, nil
	}
	amt, err := minor(main.Totals.Total)
	if err != nil {
		return connector.DisputeSnapshot{}, false, err
	}
	snap = connector.DisputeSnapshot{ProviderDisputeID: disputePrefix + txn, ProviderPaymentID: txn, Reason: main.Reason,
		Amount: amt, Currency: strings.ToUpper(main.CurrencyCode), CreatedAt: parseTime(main.CreatedAt), Phase: "chargeback"}
	if warning != nil {
		if at := parseTime(warning.CreatedAt); at > 0 && (snap.CreatedAt == 0 || at < snap.CreatedAt) {
			snap.CreatedAt = at
		}
	}
	switch {
	case reverse != nil:
		snap.Status, snap.RawStatus = connector.DisputeWon, "chargeback_reverse"
	case chargeback != nil:
		snap.Status, snap.RawStatus = connector.DisputeUnderReview, "chargeback"
		if at := parseTime(chargeback.CreatedAt); at > 0 && now.Sub(time.UnixMilli(at)) > chargebackFinalAfter {
			snap.Status = connector.DisputeLost
		}
	default:
		snap.Status, snap.RawStatus, snap.Phase = connector.DisputeUnderReview, "chargeback_warning", "inquiry"
	}
	return snap, true, nil
}

// adjustmentsOf lists every adjustment of one transaction.
func (p *paddle) adjustmentsOf(ctx context.Context, txn string) ([]adjustment, error) {
	var all []adjustment
	after := ""
	for range 20 { // a transaction has a handful of adjustments; this bounds a misbehaving API
		q := url.Values{"transaction_id": {txn}, "per_page": {"50"}}
		if after != "" {
			q.Set("after", after)
		}
		var out struct {
			Data []adjustment `json:"data"`
			Meta struct {
				Pagination struct {
					HasMore bool `json:"has_more"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := p.do(ctx, "GET", "/adjustments", q, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		if !out.Meta.Pagination.HasMore || len(out.Data) == 0 {
			return all, nil
		}
		after = out.Data[len(out.Data)-1].ID
	}
	return all, nil
}

func (p *paddle) dispute(ctx context.Context, txn string) (connector.DisputeSnapshot, error) {
	adjs, err := p.adjustmentsOf(ctx, txn)
	if err != nil {
		return connector.DisputeSnapshot{}, err
	}
	snap, ok, err := disputeOf(txn, adjs, p.deps.Now())
	if err != nil {
		return connector.DisputeSnapshot{}, err
	}
	if !ok {
		return connector.DisputeSnapshot{}, fmt.Errorf("%w: transaction %s has no chargeback", connector.ErrNotFound, txn)
	}
	return snap, nil
}

// FetchDispute reads a transaction's chargeback adjustments.
func (p *paddle) FetchDispute(ctx context.Context, ref connector.DisputeRef) (connector.DisputeSnapshot, error) {
	txn, ok := strings.CutPrefix(ref.ProviderDisputeID, disputePrefix)
	if !ok || !strings.HasPrefix(txn, "txn_") {
		return connector.DisputeSnapshot{}, fmt.Errorf("%w: %q is not a Paddle dispute id", connector.ErrNotFound, ref.ProviderDisputeID)
	}
	return p.dispute(ctx, txn)
}

// ListDisputes lists the disputes whose chargeback adjustments were created in
// the range, newest first. Paddle cannot filter adjustments by date or by
// several actions, so it pages through adjustments by id (which sort by
// creation) and stops at the start of the range.
func (p *paddle) ListDisputes(ctx context.Context, tr connector.TimeRange, cur connector.Cursor) (connector.Page[connector.DisputeSnapshot], error) {
	q := url.Values{"order_by": {"id[DESC]"}, "per_page": {"50"}}
	if cur != "" {
		q.Set("after", string(cur))
	}
	var out struct {
		Data []adjustment `json:"data"`
		Meta struct {
			Pagination struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		} `json:"meta"`
	}
	if err := p.do(ctx, "GET", "/adjustments", q, nil, &out); err != nil {
		return connector.Page[connector.DisputeSnapshot]{}, err
	}
	pg := connector.Page[connector.DisputeSnapshot]{Items: []connector.DisputeSnapshot{}}
	seen := map[string]bool{}
	older := false
	for _, a := range out.Data {
		at := parseTime(a.CreatedAt)
		if tr.From > 0 && at > 0 && at < tr.From {
			older = true
			break
		}
		if (tr.To > 0 && at >= tr.To) || !isChargeback(a.Action) || a.TransactionID == "" || seen[a.TransactionID] {
			continue
		}
		seen[a.TransactionID] = true
		snap, err := p.dispute(ctx, a.TransactionID)
		if errors.Is(err, connector.ErrNotFound) {
			continue
		}
		if err != nil {
			return connector.Page[connector.DisputeSnapshot]{}, err
		}
		pg.Items = append(pg.Items, snap)
	}
	if out.Meta.Pagination.HasMore && !older && len(out.Data) > 0 {
		pg.Next = connector.Cursor(out.Data[len(out.Data)-1].ID)
	}
	return pg, nil
}

var _ connector.DisputeReader = (*paddle)(nil)
