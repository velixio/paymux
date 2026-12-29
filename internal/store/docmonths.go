package store

import (
	"context"
	"sort"
	"strconv"
	"time"
)

// DocMonth is a calendar month (IST) in which documents were issued.
type DocMonth struct {
	Month                 string // 2006-01
	Invoices, CreditNotes int
	Outside               int // invoices issued elsewhere, not in Invoices
}

// istOffsetMS is IST's fixed offset from UTC; documents are dated in IST.
const istOffsetMS = int64(5*time.Hour+30*time.Minute) / int64(time.Millisecond)

const dayMS = int64(24*time.Hour) / int64(time.Millisecond)

// DocumentMonths counts the invoices and credit notes matching f by the month
// they are dated, newest month first. Months without documents are left out.
func DocumentMonths(ctx context.Context, q Queryer, f DocFilter) ([]DocMonth, error) {
	cond, args := f.where("")
	byMonth := map[string]*DocMonth{}
	count := func(table string, add func(*DocMonth, int)) error {
		// Grouped by day in SQL (whole-number division, the same on both
		// databases) and by month here.
		rows, err := q.QueryContext(ctx, `SELECT day, COUNT(*) FROM (SELECT (issued_at + `+strconv.FormatInt(istOffsetMS, 10)+`) / `+strconv.FormatInt(dayMS, 10)+` AS day FROM `+table+` WHERE `+cond+`) d GROUP BY day`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var day int64
			var n int
			if err := rows.Scan(&day, &n); err != nil {
				return err
			}
			m := time.UnixMilli(day * dayMS).UTC().Format("2006-01")
			if byMonth[m] == nil {
				byMonth[m] = &DocMonth{Month: m}
			}
			add(byMonth[m], n)
		}
		return rows.Err()
	}
	if err := count("invoices", func(m *DocMonth, n int) { m.Invoices += n }); err != nil {
		return nil, err
	}
	if err := count("credit_notes", func(m *DocMonth, n int) { m.CreditNotes += n }); err != nil {
		return nil, err
	}
	if cond, args, ok := f.outside(""); ok {
		rows, err := q.QueryContext(ctx, `SELECT SUBSTR(issued_on, 1, 7), COUNT(*) FROM outside_invoices WHERE `+cond+` GROUP BY 1`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var m string
			var n int
			if err := rows.Scan(&m, &n); err != nil {
				return nil, err
			}
			if byMonth[m] == nil {
				byMonth[m] = &DocMonth{Month: m}
			}
			byMonth[m].Outside = n
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]DocMonth, 0, len(byMonth))
	for _, m := range byMonth {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Month > out[j].Month })
	return out, nil
}
