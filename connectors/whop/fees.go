package whop

import (
	"context"
	"fmt"
	"math/big"
	"net/url"
	"strings"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

// ledgerLine is one row of Whop's financial activity (its ledger).
type ledgerLine struct {
	LineType string `json:"line_type"`
	// Amount is signed, in units of 1/Currency.Precision of the currency.
	Amount   string `json:"amount"`
	Currency struct {
		Code      string `json:"code"`
		Precision string `json:"precision"`
	} `json:"currency"`
	PostedAt string `json:"posted_at"`
	Source   struct {
		ID string `json:"id"`
	} `json:"source"`
}

type ledgerPage struct {
	Data     []ledgerLine `json:"data"`
	PageInfo struct {
		HasNextPage bool   `json:"has_next_page"`
		EndCursor   string `json:"end_cursor"`
	} `json:"page_info"`
}

// maxLedgerPages bounds one payment's ledger walk (100 lines a page).
const maxLedgerPages = 10

// ListPaymentFees reads the fee lines of one Whop payment from the company's
// ledger, which, unlike the payment, also carries refund and dispute fees.
func (w *whop) ListPaymentFees(ctx context.Context, ref connector.PaymentRef) ([]connector.FeeLine, error) {
	if ref.ProviderPaymentID == "" {
		return nil, fmt.Errorf("whop: fees need the payment id")
	}
	q := url.Values{"account_id": {w.cfg.CompanyID}, "payment_id": {ref.ProviderPaymentID}, "limit": {"100"}}
	var out []connector.FeeLine
	for n := 0; n < maxLedgerPages; n++ {
		var pg ledgerPage
		if err := w.do(ctx, "GET", "/financial_activity", q, nil, &pg, nil); err != nil {
			return nil, err
		}
		for _, l := range pg.Data {
			f, ok, err := feeLine(l)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, f)
			}
		}
		if !pg.PageInfo.HasNextPage || pg.PageInfo.EndCursor == "" {
			return out, nil
		}
		q.Set("cursor", pg.PageInfo.EndCursor)
	}
	return out, nil
}

// feeLine turns a ledger row into a fee, or reports it is not one. A fee row
// takes money out of the balance, so its sign is flipped: charged is positive.
func feeLine(l ledgerLine) (connector.FeeLine, bool, error) {
	t := l.LineType
	if !strings.Contains(t, "fee") {
		return connector.FeeLine{}, false, nil
	}
	cur := strings.ToUpper(l.Currency.Code)
	amt, err := ledgerMinor(l.Amount, l.Currency.Precision, cur)
	if err != nil {
		return connector.FeeLine{}, false, fmt.Errorf("whop: ledger %s: %w", t, err)
	}
	kind := connector.FeePayment
	switch {
	case strings.Contains(t, "dispute"):
		kind = connector.FeeDispute
	case strings.Contains(t, "refund"), strings.Contains(t, "return"):
		kind = connector.FeeRefund
	case strings.Contains(t, "withdrawal"), strings.Contains(t, "payout"), strings.Contains(t, "transfer"):
		kind = connector.FeeOther
	}
	return connector.FeeLine{Kind: kind, Code: t, Label: feeLabel(t), Amount: -amt, Currency: cur,
		SourceID: l.Source.ID, At: parseTime(l.PostedAt)}, true, nil
}

// ledgerMinor converts amount/precision (a power of ten) to minor units of
// cur, rounding half away from zero.
func ledgerMinor(amount, precision, cur string) (int64, error) {
	a, ok := new(big.Int).SetString(strings.TrimSpace(amount), 10)
	if !ok {
		return 0, fmt.Errorf("amount %q", amount)
	}
	p, ok := new(big.Int).SetString(strings.TrimSpace(precision), 10)
	if !ok || p.Sign() <= 0 {
		return 0, fmt.Errorf("precision %q", precision)
	}
	exp, err := money.Exponent(cur)
	if err != nil {
		return 0, err
	}
	num := new(big.Int).Mul(a, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil))
	q, r := new(big.Int).QuoRem(num, p, new(big.Int))
	if new(big.Int).Mul(new(big.Int).Abs(r), big.NewInt(2)).Cmp(p) >= 0 {
		q.Add(q, big.NewInt(int64(num.Sign())))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("amount %q out of range", amount)
	}
	return q.Int64(), nil
}

var feeLabels = map[string]string{
	"payment_processing_percentage_fee": "Processing (%)",
	"payment_processing_fixed_fee":      "Processing (fixed)",
	"cross_border_percentage_fee":       "Cross-border",
	"orchestration_percentage_fee":      "Orchestration",
	"fraud_prevention_fee":              "Fraud prevention",
	"fx_percentage_fee":                 "Currency conversion",
	"three_ds_fixed_fee":                "3D Secure",
	"billing_percentage_fee":            "Billing",
	"whop_processing_fee":               "Whop fee",
	"payment_refund_fee":                "Refund fee",
	"psp_refund_fee":                    "Refund fee (processor)",
	"payment_return_fee":                "Return fee",
	"payment_dispute_fee":               "Dispute fee",
	"dispute_alert_fee":                 "Dispute alert",
	"dispute_representment_fee":         "Dispute representment",
	"dispute_management_fee":            "Dispute management",
	"psp_dispute_fee":                   "Dispute fee (processor)",
}

// feeLabel names a ledger line type for people.
func feeLabel(t string) string {
	if l, ok := feeLabels[t]; ok {
		return l
	}
	s := strings.ReplaceAll(strings.TrimSuffix(t, "_fee"), "_", " ")
	if s == "" {
		return t
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
