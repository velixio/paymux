package paddle

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/velixio/paymux/pkg/connector"
)

// feeTotals are the money fields of a transaction's or an adjustment's totals
// that matter for fees. Paddle sends amounts as strings of minor units.
type feeTotals struct {
	Fee          string `json:"fee"`
	RetainedFee  string `json:"retained_fee"`
	CurrencyCode string `json:"currency_code"`
}

// pick returns the payout totals when Paddle sent them (what the merchant is
// paid, in the payout currency), else the plain totals and the currency of the
// entity they belong to.
func pick(payout, totals feeTotals, cur string) (feeTotals, string) {
	if payout.Fee != "" || payout.CurrencyCode != "" {
		return payout, strings.ToUpper(firstNonEmpty(payout.CurrencyCode, cur))
	}
	return totals, strings.ToUpper(firstNonEmpty(totals.CurrencyCode, cur))
}

// maxAdjustmentPages bounds one transaction's adjustment walk (200 a page).
const maxAdjustmentPages = 10

type adjustmentList struct {
	Data []struct {
		ID           string    `json:"id"`
		Action       string    `json:"action"`
		Status       string    `json:"status"`
		CurrencyCode string    `json:"currency_code"`
		CreatedAt    string    `json:"created_at"`
		Totals       feeTotals `json:"totals"`
		PayoutTotals feeTotals `json:"payout_totals"`
	} `json:"data"`
	Meta struct {
		Pagination struct {
			HasMore bool `json:"has_more"`
		} `json:"pagination"`
	} `json:"meta"`
}

// ListPaymentFees reads the fee lines of one Paddle transaction: the fee Paddle
// took from the payment (payout_totals.fee, in the payout currency) and, for
// each approved refund, the part of that fee Paddle gave back, which is the
// refund's fee less the retained fee. A fully retained fee gives back nothing,
// so no line is made: the buyer is repaid in full and the merchant stays out
// the fee, which the net (received - refunded - fees) then shows as a loss.
// Credits and chargebacks are not read; pending and rejected adjustments are
// ignored.
func (p *paddle) ListPaymentFees(ctx context.Context, ref connector.PaymentRef) ([]connector.FeeLine, error) {
	id := firstNonEmpty(ref.ProviderPaymentID, ref.ProviderOrderID)
	if id == "" {
		return nil, fmt.Errorf("paddle: fees need the transaction id")
	}
	if !strings.HasPrefix(id, "txn_") {
		return nil, fmt.Errorf("%w: %q is not a Paddle transaction id", connector.ErrNotFound, id)
	}
	var tx struct {
		Data struct {
			ID           string `json:"id"`
			CurrencyCode string `json:"currency_code"`
			CreatedAt    string `json:"created_at"`
			Details      struct {
				Totals       feeTotals `json:"totals"`
				PayoutTotals feeTotals `json:"payout_totals"`
			} `json:"details"`
		} `json:"data"`
	}
	if err := p.do(ctx, "GET", "/transactions/"+url.PathEscape(id), nil, nil, &tx); err != nil {
		return nil, err
	}
	var out []connector.FeeLine
	t, cur := pick(tx.Data.Details.PayoutTotals, tx.Data.Details.Totals, tx.Data.CurrencyCode)
	fee, err := minor(t.Fee)
	if err != nil {
		return nil, err
	}
	if fee != 0 {
		out = append(out, connector.FeeLine{Kind: connector.FeePayment, Code: "paddle_fee", Label: "Paddle fee",
			Amount: fee, Currency: cur, SourceID: id, At: parseTime(tx.Data.CreatedAt)})
	}

	q := url.Values{"transaction_id": {id}, "per_page": {"200"}}
	for n := 0; n < maxAdjustmentPages; n++ {
		var pg adjustmentList
		if err := p.do(ctx, "GET", "/adjustments", q, nil, &pg); err != nil {
			return nil, err
		}
		for _, a := range pg.Data {
			if a.Action != "refund" || a.Status != "approved" {
				continue
			}
			at, acur := pick(a.PayoutTotals, a.Totals, a.CurrencyCode)
			af, err := minor(at.Fee)
			if err != nil {
				return nil, err
			}
			kept, err := minor(at.RetainedFee)
			if err != nil {
				return nil, err
			}
			back := af - kept
			if back < 0 {
				back = 0
			}
			if back == 0 {
				continue
			}
			out = append(out, connector.FeeLine{Kind: connector.FeeRefund, Code: "paddle_fee_returned", Label: "Fee returned on refund",
				Amount: -back, Currency: acur, SourceID: a.ID, At: parseTime(a.CreatedAt)})
		}
		if !pg.Meta.Pagination.HasMore || len(pg.Data) == 0 {
			break
		}
		q.Set("after", pg.Data[len(pg.Data)-1].ID)
	}
	return out, nil
}

var _ connector.FeeLister = (*paddle)(nil)
