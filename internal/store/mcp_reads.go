package store

import (
	"context"
	"strings"
	"time"
)

// placeholders is n comma-separated query placeholders.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func anyStrings(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// PageFilter selects rows of an org and mode for a paged list, optionally only
// those of some apps (empty AppIDs means every app).
type PageFilter struct {
	OrgID, Mode string
	AppIDs      []string
	// Status keeps rows of that status; PaymentID rows of that payment; Search
	// is a literal, case-insensitive substring (customers only).
	Status, PaymentID, Search string
}

// PageCursor is the position after the last row of a page, newest first.
// The zero value starts at the newest row.
type PageCursor struct {
	CreatedAt time.Time
	ID        string
}

func (f PageFilter) where(c PageCursor) (string, []any) {
	cond, args := "org_id = ?", []any{f.OrgID}
	add := func(s string, a ...any) {
		cond += " AND " + s
		args = append(args, a...)
	}
	if f.Mode != "" {
		add("mode = ?", f.Mode)
	}
	if len(f.AppIDs) > 0 {
		add("app_id IN ("+placeholders(len(f.AppIDs))+")", anyStrings(f.AppIDs)...)
	}
	if f.Status != "" {
		add("status = ?", f.Status)
	}
	if f.PaymentID != "" {
		add("payment_id = ?", f.PaymentID)
	}
	if !c.CreatedAt.IsZero() || c.ID != "" {
		add("(created_at < ? OR (created_at = ? AND id < ?))", ms(c.CreatedAt), ms(c.CreatedAt), c.ID)
	}
	return cond, args
}

// PageRefunds lists refunds newest first in one query.
func PageRefunds(ctx context.Context, q Queryer, f PageFilter, c PageCursor, limit int) ([]Refund, error) {
	cond, args := f.where(c)
	rows, err := q.QueryContext(ctx, "SELECT "+refundCols+" FROM refunds WHERE "+cond+" ORDER BY created_at DESC, id DESC LIMIT ?",
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Refund
	for rows.Next() {
		r, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PageDisputes lists disputes newest first in one query.
func PageDisputes(ctx context.Context, q Queryer, f PageFilter, c PageCursor, limit int) ([]Dispute, error) {
	cond, args := f.where(c)
	return listDisputes(ctx, q, "SELECT "+disputeCols+" FROM disputes WHERE "+cond+" ORDER BY created_at DESC, id DESC LIMIT ?",
		append(args, limit)...)
}

// PageCustomers lists customers newest first in one query. Search matches the
// email, name or external reference.
func PageCustomers(ctx context.Context, q Queryer, f PageFilter, c PageCursor, limit int) ([]Customer, error) {
	cond, args := f.where(c)
	if s := strings.TrimSpace(f.Search); s != "" {
		like := "%" + likeEscape(s) + "%"
		cond += ` AND (LOWER(COALESCE(email,'')) LIKE ? ESCAPE '\' OR LOWER(COALESCE(name,'')) LIKE ? ESCAPE '\' OR LOWER(COALESCE(external_ref,'')) LIKE ? ESCAPE '\')`
		args = append(args, like, like, like)
	}
	rows, err := q.QueryContext(ctx, "SELECT "+customerCols+" FROM customers WHERE "+cond+" ORDER BY created_at DESC, id DESC LIMIT ?",
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Customer
	for rows.Next() {
		cu, err := scanCustomer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cu)
	}
	return out, rows.Err()
}

// PaymentCounts is the payments created in a window, by current state.
type PaymentCounts struct {
	Currency                                   string
	Created, Paid, Failed, Waiting, Incomplete int64
}

// CountPaymentsByCurrency counts the payments of an org and mode (optionally of
// some apps) created in [from, to), per currency, with the buckets the
// dashboard's analytics page uses.
func CountPaymentsByCurrency(ctx context.Context, q Queryer, orgID, mode string, appIDs []string, from, to time.Time) ([]PaymentCounts, error) {
	query := `SELECT currency, COUNT(*),
		COALESCE(SUM(CASE WHEN status = 'succeeded' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status IN ('created','requires_action','processing','needs_review') THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status IN ('expired','canceled') THEN 1 ELSE 0 END),0)
		FROM payments WHERE org_id = ? AND mode = ? AND created_at >= ? AND created_at < ?`
	args := []any{orgID, mode, ms(from), ms(to)}
	if len(appIDs) > 0 {
		query += " AND app_id IN (" + placeholders(len(appIDs)) + ")"
		args = append(args, anyStrings(appIDs)...)
	}
	rows, err := q.QueryContext(ctx, query+" GROUP BY currency ORDER BY currency", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaymentCounts
	for rows.Next() {
		var p PaymentCounts
		if err := rows.Scan(&p.Currency, &p.Created, &p.Paid, &p.Failed, &p.Waiting, &p.Incomplete); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
