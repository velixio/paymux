package invoice

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/store"
)

// registerColumns are the columns of accountant_register.csv, in order.
var registerColumns = []string{"ist_date", "invoice_number", "payment_id", "provider", "method", "buyer_country", "supply_type", "currency",
	"gross", "usd_gross", "inr_rate", "inr_rate_date", "inr_gross", "fee_supplier", "fee_label", "fee_currency", "fee_amount", "fee_inr",
	"gst_on_fees", "net", "net_inr", "refunds", "refunds_inr", "credit_notes", "settlement_id", "settlement_date"}

// regPayment is a paid payment with what the register lists of it.
type regPayment struct {
	store.RegisterPayment
	inv  *store.Invoice
	cns  []store.CreditNote
	fees []store.PaymentFee
}

type regRate struct {
	rate, date string
	ok         bool
}

// regSum totals a column; a value that is unknown (a rate still pending)
// makes the whole total unknown, which shows as blank rather than a figure
// that leaves a payment out.
type regSum struct {
	v    int64
	n    int
	gone bool
}

func (s *regSum) add(v int64, known bool) {
	s.n++
	if !known {
		s.gone = true
		return
	}
	s.v += v
}

func (s regSum) str(cur string) string {
	if s.n == 0 || s.gone {
		return ""
	}
	return minorStr(s.v, cur)
}

// regTotal is the totals row of one payment currency.
type regTotal struct {
	cur                                                 string
	gross, usd, inrGross, fee, feeINR, gst, net, netINR regSum
	refunds, refundsINR                                 regSum
	feeCur, gstCur                                      map[string]bool
}

// feeSupplier names who charged a fee: Whop is a foreign company, so the
// supplier says so (the operator owes GST on its services by reverse charge,
// which Paymux does not compute); other providers are named by connector.
func feeSupplier(connector string) string {
	if strings.HasPrefix(connector, "whop") {
		return "Whop (foreign)"
	}
	if connector == "" {
		return ""
	}
	return strings.ToUpper(connector[:1]) + connector[1:]
}

// accountantRegister builds accountant_register.csv: every payment paid in the
// month (by the date the invoice backfill and the exceptions use), one row per
// provider fee line, in its own currency, in INR and in USD, then a totals row
// per currency. Foreign amounts are converted at the invoice's FX rate (or,
// with no invoice or rate yet, the rate of the payment's IST date); while a
// rate is pending the INR cells are blank and inr_rate says "pending".
// usd_gross of a payment not in USD is derived: inr_gross divided by the USD
// rate of the same date, rounded to cents. A totals INR cell is blank while
// any of its payments is pending.
func (s *Service) accountantRegister(ctx context.Context, ent store.TaxEntity, from, to time.Time) (csvTable, error) {
	var pays []regPayment
	err := s.db.Read(ctx, func(q store.Querier) error {
		rps, err := store.RegisterPayments(ctx, q, ent.ID, from, to)
		if err != nil {
			return err
		}
		for _, rp := range rps {
			p := regPayment{RegisterPayment: rp}
			invs, err := store.InvoicesForPayment(ctx, q, rp.PaymentID)
			if err != nil {
				return err
			}
			if len(invs) > 0 {
				p.inv = &invs[0]
			}
			if p.cns, err = store.CreditNotesForPayment(ctx, q, rp.PaymentID); err != nil {
				return err
			}
			if p.fees, err = store.ListPaymentFeeLines(ctx, q, rp.PaymentID); err != nil {
				return err
			}
			pays = append(pays, p)
		}
		return nil
	})
	if err != nil {
		return csvTable{}, err
	}

	t := csvTable{name: "accountant_register.csv"}
	t.add(registerColumns...)
	rates := map[string]regRate{}
	rateOn := func(cur, date string) (regRate, error) {
		k := cur + " " + date
		if r, ok := rates[k]; ok {
			return r, nil
		}
		rate, rd, ok, err := s.RateFor(ctx, cur, date)
		if err != nil {
			return regRate{}, err
		}
		rates[k] = regRate{rate, rd, ok}
		return rates[k], nil
	}
	totals := map[string]*regTotal{}
	for _, p := range pays {
		rows, err := registerRows(p, rateOn, totals)
		if err != nil {
			return csvTable{}, err
		}
		for _, r := range rows {
			t.add(r...)
		}
	}
	curs := make([]string, 0, len(totals))
	for c := range totals {
		curs = append(curs, c)
	}
	sort.Strings(curs)
	for _, c := range curs {
		t.add(totals[c].row()...)
	}
	return t, nil
}

// registerRate is the rate a payment's own amounts are converted at.
func registerRate(p regPayment, date string, rateOn func(cur, date string) (regRate, error)) (regRate, error) {
	switch {
	case p.Currency == "INR":
		return regRate{"1", date, true}, nil
	case p.inv != nil && p.inv.FXRate != "":
		d := istDate(p.inv.IssuedAt)
		if i := strings.LastIndex(p.inv.FXSource, ":"); i >= 0 && len(p.inv.FXSource)-i-1 == len("2006-01-02") {
			d = p.inv.FXSource[i+1:] // a holiday rate: the date it was published for
		}
		return regRate{p.inv.FXRate, d, true}, nil
	}
	return rateOn(p.Currency, date)
}

func registerRows(p regPayment, rateOn func(cur, date string) (regRate, error), totals map[string]*regTotal) ([][]string, error) {
	cur, date := p.Currency, istDate(p.PaidAt)
	gross := p.Amount
	if p.AmountReceived > 0 {
		gross = p.AmountReceived
	}
	rate, err := registerRate(p, date, rateOn)
	if err != nil {
		return nil, err
	}
	// inr converts an amount of any currency to paise at the payment's date.
	inr := func(minor int64, c string) (int64, bool, error) {
		r := rate
		if c != cur {
			var err error
			if r, err = rateOn(c, date); err != nil {
				return 0, false, err
			}
		}
		if c != "INR" && !r.ok {
			return 0, false, nil
		}
		v, err := ToINR(minor, c, r.rate)
		return v, err == nil, err
	}
	grossINR, grossOK, err := inr(gross, cur)
	if err != nil {
		return nil, err
	}
	usd, usdOK := gross, true
	if cur != "USD" {
		usd, usdOK = 0, false
		if u, err := rateOn("USD", date); err != nil {
			return nil, err
		} else if grossOK && u.ok {
			if usd, err = ConvertMinor(grossINR, "INR", "", "USD", u.rate); err != nil {
				return nil, err
			}
			usdOK = true
		}
	}

	// Fee lines: the provider's itemised ones, else what its settlement booked for the attempt.
	type line struct {
		label, cur string
		amount     int64
	}
	var lines []line
	for _, f := range p.fees {
		l := f.Label
		if l == "" {
			l = f.Code
		}
		lines = append(lines, line{l, f.Currency, f.Amount})
	}
	feeCur := p.SettlementCurrency
	if feeCur == "" {
		feeCur = "INR"
	}
	if len(lines) == 0 && (p.Fee != 0 || p.FeeTax != 0) {
		lines = append(lines, line{"Payment processing", feeCur, p.Fee})
	}
	var gst int64 // the GST on the fees: Whop's lines carry none
	if !strings.HasPrefix(p.Connector, "whop") {
		gst = p.FeeTax
	}

	tot := totals[cur]
	if tot == nil {
		tot = &regTotal{cur: cur, feeCur: map[string]bool{}, gstCur: map[string]bool{}}
		totals[cur] = tot
	}
	netKnown, netINRKnown := true, grossOK
	net, netINR := gross, grossINR
	var feeCells [][]string // fee_supplier .. gst_on_fees, per row
	for i, l := range lines {
		fi, fiOK, err := inr(l.amount, l.cur)
		if err != nil {
			return nil, err
		}
		g, gInr, gOK := int64(0), int64(0), true
		if i == 0 {
			g = gst
			if gInr, gOK, err = inr(gst, feeCur); err != nil {
				return nil, err
			}
		}
		// the fee and its GST in the payment's currency, through INR
		if l.cur == cur {
			net -= l.amount
		} else if c, ok, err := convert(l.amount, l.cur, cur, rateOn, rate, date); err != nil {
			return nil, err
		} else if ok {
			net -= c
		} else {
			netKnown = false
		}
		if g != 0 {
			if feeCur == cur {
				net -= g
			} else if c, ok, err := convert(g, feeCur, cur, rateOn, rate, date); err != nil {
				return nil, err
			} else if ok {
				net -= c
			} else {
				netKnown = false
			}
		}
		if fiOK && gOK {
			netINR -= fi + gInr
		} else {
			netINRKnown = false
		}
		feeCells = append(feeCells, []string{feeSupplier(p.Connector), l.label, l.cur, minorStr(l.amount, l.cur), rupees(fi, fiOK), minorStr(g, feeCur)})
		tot.fee.add(l.amount, true)
		tot.feeINR.add(fi, fiOK)
		tot.gst.add(g, true)
		tot.feeCur[l.cur], tot.gstCur[feeCur] = true, true
	}
	if len(feeCells) == 0 {
		feeCells = [][]string{{"", "", "", "", "", ""}}
	}

	refundsINR, refundsOK, err := inr(p.AmountRefunded, cur)
	if err != nil {
		return nil, err
	}
	tot.gross.add(gross, true)
	tot.usd.add(usd, usdOK)
	tot.inrGross.add(grossINR, grossOK)
	tot.net.add(net, netKnown)
	tot.netINR.add(netINR, netINRKnown)
	tot.refunds.add(p.AmountRefunded, true)
	tot.refundsINR.add(refundsINR, refundsOK)

	var invNo, supply, country string
	country = p.Country
	if p.inv != nil {
		invNo, supply = p.inv.Number, p.inv.SupplyType
		var rcp Recipient
		if err := json.Unmarshal(p.inv.Recipient, &rcp); err == nil && rcp.Country != "" {
			country = rcp.Country
		}
	}
	var cns []string
	for _, c := range p.cns {
		cns = append(cns, c.Number)
	}
	rateCell, rateDate := "pending", ""
	if rate.ok {
		rateCell, rateDate = rate.rate, rate.date
	}
	usdCell := ""
	if usdOK {
		usdCell = minorStr(usd, "USD")
	}
	settledOn := ""
	if !p.SettledAt.IsZero() {
		settledOn = istDate(p.SettledAt)
	}
	var out [][]string
	for _, fc := range feeCells {
		row := []string{date, invNo, p.PaymentID, p.Connector, p.Method, country, supply, cur, minorStr(gross, cur), usdCell, rateCell, rateDate,
			rupees(grossINR, grossOK)}
		row = append(row, fc[:5]...)
		gstCell := fc[5]
		if fc[0] == "" {
			gstCell = ""
		}
		row = append(row, gstCell)
		row = append(row, optional(net, cur, netKnown), rupees(netINR, netINRKnown), minorStr(p.AmountRefunded, cur), rupees(refundsINR, refundsOK),
			strings.Join(cns, " "), p.SettlementID, settledOn)
		out = append(out, row)
	}
	return out, nil
}

func optional(v int64, cur string, ok bool) string {
	if !ok {
		return ""
	}
	return minorStr(v, cur)
}

// convert converts minor units of from into to through INR; ok is false while
// a rate is pending. The payment's own rate is the one of its currency.
func convert(minor int64, from, to string, rateOn func(cur, date string) (regRate, error), own regRate, date string) (int64, bool, error) {
	rateOf := func(c string) (regRate, error) {
		if c == "INR" {
			return regRate{"1", date, true}, nil
		}
		return rateOn(c, date)
	}
	f, err := rateOf(from)
	if err != nil || !f.ok {
		return 0, false, err
	}
	t := own
	if to == "INR" {
		t = regRate{"1", date, true}
	} else if !own.ok {
		return 0, false, nil
	}
	v, err := ConvertMinor(minor, from, f.rate, to, t.rate)
	return v, err == nil, err
}

func (t *regTotal) row() []string {
	one := func(m map[string]bool) string {
		if len(m) != 1 {
			return ""
		}
		for k := range m {
			return k
		}
		return ""
	}
	fc, gc := one(t.feeCur), one(t.gstCur)
	feeAmt, gst := "", ""
	if fc != "" {
		feeAmt = t.fee.str(fc)
	}
	if gc != "" {
		gst = t.gst.str(gc)
	}
	return []string{"total", "", "", "", "", "", "", t.cur, t.gross.str(t.cur), t.usd.str("USD"), "", "", t.inrGross.str("INR"), "", "", fc,
		feeAmt, t.feeINR.str("INR"), gst, t.net.str(t.cur), t.netINR.str("INR"), t.refunds.str(t.cur), t.refundsINR.str("INR"), "", "", ""}
}
