package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// AuditRow is a row of audit_log. Before and After are already-redacted JSON.
type AuditRow struct {
	ID, OrgID, ActorType, ActorID, Action, Target string
	Before, After, IP                             string
	At                                            time.Time
}

// InsertAudit appends an audit row.
func InsertAudit(ctx context.Context, tx Tx, r AuditRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_log (id, org_id, actor_type, actor_id, action, target, before, after, ip, at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.OrgID, r.ActorType, nullIfEmpty(r.ActorID), r.Action,
		nullIfEmpty(r.Target), nullIfEmpty(r.Before), nullIfEmpty(r.After), nullIfEmpty(r.IP), ms(r.At))
	return err
}

// ListAudit returns the newest audit rows of an org first, optionally
// restricted to one action.
func ListAudit(ctx context.Context, q Queryer, orgID, action string, limit int) ([]AuditRow, error) {
	query := `SELECT id, org_id, actor_type, COALESCE(actor_id,''), action, COALESCE(target,''),
		COALESCE(before,''), COALESCE(after,''), COALESCE(ip,''), at FROM audit_log WHERE org_id = ?`
	args := []any{orgID}
	if action != "" {
		query += " AND action = ?"
		args = append(args, action)
	}
	query += " ORDER BY at DESC, id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var at int64
		if err := rows.Scan(&r.ID, &r.OrgID, &r.ActorType, &r.ActorID, &r.Action, &r.Target, &r.Before, &r.After, &r.IP, &at); err != nil {
			return nil, err
		}
		r.At = fromMS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestAuditFor is the newest audit row of an org about target with one of
// the actions; ok is false when there is none.
func LatestAuditFor(ctx context.Context, q Queryer, orgID, target string, actions ...string) (r AuditRow, ok bool, err error) {
	if len(actions) == 0 {
		return r, false, nil
	}
	query := `SELECT id, org_id, actor_type, COALESCE(actor_id,''), action, COALESCE(target,''),
		COALESCE(before,''), COALESCE(after,''), COALESCE(ip,''), at FROM audit_log WHERE org_id = ? AND target = ? AND action IN (?` +
		strings.Repeat(", ?", len(actions)-1) + `) ORDER BY at DESC, id DESC LIMIT 1`
	args := []any{orgID, target}
	for _, a := range actions {
		args = append(args, a)
	}
	var at int64
	err = q.QueryRowContext(ctx, query, args...).Scan(&r.ID, &r.OrgID, &r.ActorType, &r.ActorID, &r.Action, &r.Target, &r.Before, &r.After, &r.IP, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditRow{}, false, nil
	}
	if err != nil {
		return AuditRow{}, false, err
	}
	r.At = fromMS(at)
	return r, true, nil
}

// PurgeAudit deletes up to limit audit rows of an org older than before and
// returns how many it deleted.
func PurgeAudit(ctx context.Context, tx Tx, orgID string, before time.Time, limit int) (int, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE id IN (
		SELECT id FROM audit_log WHERE org_id = ? AND at < ? ORDER BY at LIMIT ?)`, orgID, ms(before), limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// AuditPage selects one page of an org's audit rows, newest first by (at, id).
// Action and Target match exactly; Since is inclusive; a non-zero Before is a
// keyset cursor: only rows older than (Before, BeforeID).
type AuditPage struct {
	OrgID, Action, Target string
	Since, Before         time.Time
	BeforeID              string
}

// PageAudit returns up to limit rows of the page described by f.
func PageAudit(ctx context.Context, q Queryer, f AuditPage, limit int) ([]AuditRow, error) {
	query := `SELECT id, org_id, actor_type, COALESCE(actor_id,''), action, COALESCE(target,''),
		COALESCE(before,''), COALESCE(after,''), COALESCE(ip,''), at FROM audit_log WHERE org_id = ?`
	args := []any{f.OrgID}
	add := func(cond string, a ...any) {
		query += " AND " + cond
		args = append(args, a...)
	}
	if f.Action != "" {
		add("action = ?", f.Action)
	}
	if f.Target != "" {
		add("target = ?", f.Target)
	}
	if !f.Since.IsZero() {
		add("at >= ?", ms(f.Since))
	}
	if !f.Before.IsZero() {
		add("(at < ? OR (at = ? AND id < ?))", ms(f.Before), ms(f.Before), f.BeforeID)
	}
	rows, err := q.QueryContext(ctx, query+" ORDER BY at DESC, id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var at int64
		if err := rows.Scan(&r.ID, &r.OrgID, &r.ActorType, &r.ActorID, &r.Action, &r.Target, &r.Before, &r.After, &r.IP, &at); err != nil {
			return nil, err
		}
		r.At = fromMS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}
