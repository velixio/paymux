package store

import "context"

// SubFilter filters SearchSubscriptions.
type SubFilter struct {
	AppID, Mode, Status string
	// OrgID, when set, keeps subscriptions of that org; AppIDs, when set, of those apps.
	OrgID  string
	AppIDs []string
	// Search matches the subscription id or the customer's email, case-insensitively.
	Search string
}

// SearchSubscriptions returns matching subscriptions across apps, newest
// first (ids are time-ordered). afterID is an exclusive cursor.
func SearchSubscriptions(ctx context.Context, q Queryer, f SubFilter, afterID string, limit int) ([]Subscription, error) {
	where, args := "1 = 1", []any{}
	add := func(cond string, a ...any) {
		where += " AND " + cond
		args = append(args, a...)
	}
	if f.OrgID != "" {
		add("org_id = ?", f.OrgID)
	}
	if f.AppID != "" {
		add("app_id = ?", f.AppID)
	}
	if len(f.AppIDs) > 0 {
		add("app_id IN ("+placeholders(len(f.AppIDs))+")", anyStrings(f.AppIDs)...)
	}
	if f.Mode != "" {
		add("mode = ?", f.Mode)
	}
	if f.Status != "" {
		add("status = ?", f.Status)
	}
	if f.Search != "" {
		like := "%" + likeEscape(f.Search) + "%"
		add(`(LOWER(id) LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM customers c WHERE c.id = subscriptions.customer_id
			AND LOWER(COALESCE(c.email,'')) LIKE ? ESCAPE '\'))`, like, like)
	}
	if afterID != "" {
		add("id < ?", afterID)
	}
	return listSubs(ctx, q, where+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
}
