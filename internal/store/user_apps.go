package store

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// UserAppIDs returns the ids of the apps a user is limited to, sorted. It is
// only meaningful when the user's AppScope is "apps".
func (db *DB) UserAppIDs(ctx context.Context, userID string) ([]string, error) {
	var ids []string
	err := db.Read(ctx, func(q Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT app_id FROM user_app_access WHERE user_id = ? ORDER BY app_id`, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// UserEffectiveAppIDs is UserAppIDs plus the test/live twin of each granted
// app, sorted: access to an app covers its twin. The stored rows are unchanged.
func (db *DB) UserEffectiveAppIDs(ctx context.Context, userID string) ([]string, error) {
	var ids []string
	err := db.Read(ctx, func(q Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT app_id FROM user_app_access WHERE user_id = ?
			UNION SELECT a.twin_id FROM apps a JOIN user_app_access u ON u.app_id = a.id WHERE u.user_id = ? AND COALESCE(a.twin_id, '') <> ''
			ORDER BY 1`, userID, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// SetUserAppAccess sets a user's app scope ("all" or "apps") and replaces the
// apps they are limited to, in one write. Scope "all" keeps no apps; scope
// "apps" with an empty list grants none.
func (db *DB) SetUserAppAccess(ctx context.Context, userID, scope string, appIDs []string) error {
	if scope != "all" && scope != "apps" {
		return fmt.Errorf("unknown app scope %q", scope)
	}
	ids := append([]string(nil), appIDs...)
	sort.Strings(ids)
	now := ms(time.Now())
	return db.Write(ctx, func(tx Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET app_scope = ? WHERE id = ?`, scope, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_app_access WHERE user_id = ?`, userID); err != nil {
			return err
		}
		if scope == "all" {
			return nil
		}
		for i, id := range ids {
			if i > 0 && ids[i-1] == id {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_app_access (user_id, app_id, created_at) VALUES (?, ?, ?)`, userID, id, now); err != nil {
				return err
			}
		}
		return nil
	})
}
