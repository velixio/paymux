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
	"gst_on_fees", "net", "net_inr", "refunds", "refunds_inr", "credit_notes", "settlement_id", "settlement_date", "received_on"}

// regPayment is a paid payment with what the register lists of it.
type regPayment struct {
	store.RegisterPayment
	inv     *store.Invoice
	cns     []store.CreditNote
	fees    []store.PaymentFee
	refunds []store.Refund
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
	if s.gone {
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
	var pays, refundOnly []regPayment
	err := s.db.Read(ctx, func(q store.Querier) error {
		rps, err := store.RegisterPayments(ctx, q, ent.ID, from, to)
		if err != nil {
			return err
		}
		paid := map[string]bool{}
		for _, rp := range rps {
			paid[rp.PaymentID] = true
		}
		// Payments paid in another month that had a refund or credit note this month.
		ids, err := store.RefundPaymentsInRange(ctx, q, ent.ID, from, to)
		if err != nil {
			return err
		}
		var later []string
		for _, id := range ids {
			if !paid[id] {
				paid[id] = true
				later = append(later, id)
			}
		}
		more, err := store.RegisterPaymentsByID(ctx, q, ent.ID, later)
		if err != nil {
			return err
		}
		load := func(rp store.RegisterPayment) (regPayment, error) {
			p := regPayment{RegisterPayment: rp}
			invs, err := store.InvoicesForPayment(ctx, q, rp.PaymentID)
			if err != nil {
				return p, err
			}
			if len(invs) > 0 {
				p.inv = &invs[0]
			}
			if p.cns, err = store.CreditNotesForPayment(ctx, q, rp.PaymentID); err != nil {
				return p, err
			}
			if p.fees, err = store.ListPaymentFeeLines(ctx, q, rp.PaymentID); err != nil {
				return p, err
			}
			p.refunds, err = store.ListRefunds(ctx, q, rp.PaymentID)
			return p, err
		}
		for _, rp := range rps {
			p, err := load(rp)
			if err != nil {
				return err
			}
			pays = append(pays, p)
		}
		for _, rp := range more {
			p, err := load(rp)
			if err != nil {
				return err
			}
			refundOnly = append(refundOnly, p)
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
	type group struct {
		date, payment string
		rows          [][]string
	}
	var groups []group
	for _, p := range pays {
		rows, err := registerRows(p, p.eventsIn(from, to), rateOn, totals)
		if err != nil {
			return csvTable{}, err
		}
		groups = append(groups, group{istDate(p.PaidAt), p.PaymentID, rows})
	}
	for _, p := range refundOnly {
		for _, ev := range p.eventsIn(from, to) {
			row, err := refundRow(p, ev, rateOn, totals)
			if err != nil {
				return csvTable{}, err
			}
			groups = append(groups, group{istDate(ev.at), p.PaymentID, [][]string{row}})
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].date != groups[j].date {
			return groups[i].date < groups[j].date
		}
		return groups[i].payment < groups[j].payment
	})
	for _, g := range groups {
		for _, r := range g.rows {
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

// regEvent is a refund or a credit note without one (a lost dispute) of a
// payment, dated by its credit note when it has one, else by the refund.
type regEvent struct {
	at     time.Time
	amount int64
	cn     string
}

// eventsIn lists the payment's refund events dated in [from, to).
func (p regPayment) eventsIn(from, to time.Time) []regEvent {
	var out []regEvent
	add := func(e regEvent) {
		if !e.at.Before(from) && e.at.Before(to) {
			out = append(out, e)
		}
	}
	used := map[string]bool{}
	for _, r := range p.refunds {
		if r.Status != "succeeded" {
			continue
		}
		e := regEvent{at: r.UpdatedAt, amount: r.Amount}
		for _, c := range p.cns {
			if c.RefundID == r.ID {
				e.at, e.cn = c.IssuedAt, c.Number
				used[c.ID] = true
				break
			}
		}
		add(e)
	}
	for _, c := range p.cns {
		if !used[c.ID] {
			add(regEvent{at: c.IssuedAt, amount: c.Total, cn: c.Number})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out
}

// eventINR converts a refund event to paise: at the invoice's rate when it has
// one (as the sales register converts its credit notes), else at the rate of
// the refund's IST date.
func eventINR(p regPayment, ev regEvent, rateOn func(cur, date string) (regRate, error)) (int64, regRate, bool, error) {
	r, err := registerRate(p, istDate(ev.at), rateOn)
	if err != nil || (p.Currency != "INR" && !r.ok) {
		return 0, r, false, err
	}
	v, err := ToINR(ev.amount, p.Currency, r.rate)
	return v, r, err == nil, err
}

func (t *regTotal) addRefunds(p regPayment, evs []regEvent, rateOn func(cur, date string) (regRate, error)) (amount int64, inr int64, inrOK bool, cns []string, last regRate, err error) {
	inrOK = true
	for _, ev := range evs {
		v, r, ok, e := eventINR(p, ev, rateOn)
		if e != nil {
			return 0, 0, false, nil, last, e
		}
		amount += ev.amount
		inr += v
		inrOK = inrOK && ok
		last = r
		if ev.cn != "" {
			cns = append(cns, ev.cn)
		}
	}
	if len(evs) > 0 {
		t.refunds.add(amount, true)
		t.refundsINR.add(inr, inrOK)
	}
	return
}

func (p regPayment) identity(date string) []string {
	var invNo, supply string
	country := p.Country
	if p.inv != nil {
		invNo, supply = p.inv.Number, p.inv.SupplyType
		var rcp Recipient
		if err := json.Unmarshal(p.inv.Recipient, &rcp); err == nil && rcp.Country != "" {
			country = rcp.Country
		}
	}
	return []string{date, invNo, p.PaymentID, p.Connector, p.Method, country, supply, p.Currency}
}

func (p regPayment) total(totals map[string]*regTotal) *regTotal {
	t := totals[p.Currency]
	if t == nil {
		t = &regTotal{cur: p.Currency, feeCur: map[string]bool{}, gstCur: map[string]bool{}}
		totals[p.Currency] = t
	}
	return t
}

// refundRow is the row a refund event adds to the register of the month it was
// issued in, when the payment itself was paid in another month: the payment's
// identity, the refund columns, and nothing in the amount columns, so the
// totals count the refund and not the payment again.
func refundRow(p regPayment, ev regEvent, rateOn func(cur, date string) (regRate, error), totals map[string]*regTotal) ([]string, error) {
	_, _, _, _, rate, err := p.total(totals).addRefunds(p, []regEvent{ev}, rateOn)
	if err != nil {
		return nil, err
	}
	v, _, ok, err := eventINR(p, ev, rateOn)
	if err != nil {
		return nil, err
	}
	rateCell, rateDate := "pending", ""
	if rate.ok {
		rateCell, rateDate = rate.rate, rate.date
	}
	row := p.identity(istDate(ev.at))
	row = append(row, "", "", rateCell, rateDate, "", "", "", "", "", "", "", "", "", minorStr(ev.amount, p.Currency), rupees(v, ok), ev.cn, "", "", p.ReceivedOn)
	return row, nil
}

func registerRows(p regPayment, evs []regEvent, rateOn func(cur, date string) (regRate, error), totals map[string]*regTotal) ([][]string, error) {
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
		if c == "INR" {
			return minor, true, nil // paise need no rate
		}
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

	tot := p.total(totals)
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

	refunds, refundsINR, refundsOK, cns, _, err := tot.addRefunds(p, evs, rateOn)
	if err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		refundsOK = rate.ok // nothing refunded: 0.00, in INR too unless the rate is still pending
	}
	tot.gross.add(gross, true)
	tot.usd.add(usd, usdOK)
	tot.inrGross.add(grossINR, grossOK)
	tot.net.add(net, netKnown)
	tot.netINR.add(netINR, netINRKnown)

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
		row := append(p.identity(date), minorStr(gross, cur), usdCell, rateCell, rateDate, rupees(grossINR, grossOK))
		row = append(row, fc[:5]...)
		gstCell := fc[5]
		if fc[0] == "" {
			gstCell = ""
		}
		row = append(row, gstCell)
		row = append(row, optional(net, cur, netKnown), rupees(netINR, netINRKnown), minorStr(refunds, cur), rupees(refundsINR, refundsOK),
			strings.Join(cns, " "), p.SettlementID, settledOn, p.ReceivedOn)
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
	// With no fee lines the totals are 0.00; with fees in several currencies the
	// fee_amount and fee_currency cells are blank (fee_inr still adds them up).
	feeAmt, gst := "", ""
	if fc != "" || len(t.feeCur) == 0 {
		feeAmt = t.fee.str(firstNonEmpty(fc, t.cur))
	}
	if gc != "" || len(t.gstCur) == 0 {
		gst = t.gst.str(firstNonEmpty(gc, t.cur))
	}
	return []string{"total", "", "", "", "", "", "", t.cur, t.gross.str(t.cur), t.usd.str("USD"), "", "", t.inrGross.str("INR"), "", "", fc,
		feeAmt, t.feeINR.str("INR"), gst, t.net.str(t.cur), t.netINR.str("INR"), t.refunds.str(t.cur), t.refundsINR.str("INR"), "", "", "", ""}
}
