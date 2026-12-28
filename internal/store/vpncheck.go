package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// VPNCheck is the VPN check of buyer IPs: its settings and today's use of the
// service's daily limit. Days are UTC, YYYY-MM-DD. Enabled is nil until the
// settings are saved.
type VPNCheck struct {
	OrgID                                          string
	Enabled                                        *bool
	APIKeyEnc                                      []byte
	DailyLimit                                     int
	UsedDay                                        string
	UsedCount                                      int
	LimitDay                                       string // the last day the service said the limit was reached
	Failures                                       int    // lookups failed in a row
	LastError                                      string
	LastErrorAt, LastOKAt                          time.Time
	WarnedLow, WarnedLimit, WarnedKey, WarnedFails string
}

// DefaultVPNCheckLimit is the daily limit of vpnapi.io's free plan.
const DefaultVPNCheckLimit = 1000

// GetVPNCheck returns the org's VPN check, with the defaults when none is stored.
func GetVPNCheck(ctx context.Context, q Queryer, orgID string) (VPNCheck, error) {
	c := VPNCheck{OrgID: orgID}
	var enabled sql.NullInt64
	var errAt, okAt int64
	err := q.QueryRowContext(ctx, `SELECT enabled, api_key_enc, daily_limit, used_day, used_count, limit_day, failures, last_error, last_error_at,
		last_ok_at, warned_low, warned_limit, warned_key, warned_failing FROM vpn_check WHERE org_id = ?`, orgID).
		Scan(&enabled, &c.APIKeyEnc, &c.DailyLimit, &c.UsedDay, &c.UsedCount, &c.LimitDay, &c.Failures, &c.LastError, &errAt,
			&okAt, &c.WarnedLow, &c.WarnedLimit, &c.WarnedKey, &c.WarnedFails)
	if errors.Is(err, sql.ErrNoRows) {
		return VPNCheck{OrgID: orgID, DailyLimit: DefaultVPNCheckLimit}, nil
	}
	if err != nil {
		return c, err
	}
	if enabled.Valid {
		on := enabled.Int64 != 0
		c.Enabled = &on
	}
	if errAt > 0 {
		c.LastErrorAt = fromMS(errAt)
	}
	if okAt > 0 {
		c.LastOKAt = fromMS(okAt)
	}
	return c, nil
}

// LockVPNCheck creates the org's row when missing, locks it until the
// transaction ends and returns it, so that lookups made at once count one by one.
func LockVPNCheck(ctx context.Context, tx Tx, orgID string) (VPNCheck, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO vpn_check (org_id) VALUES (?) ON CONFLICT (org_id) DO UPDATE SET org_id = excluded.org_id`, orgID); err != nil {
		return VPNCheck{}, err
	}
	return GetVPNCheck(ctx, tx, orgID)
}

// PutVPNCheck stores c, whose row LockVPNCheck locked in the same transaction.
func PutVPNCheck(ctx context.Context, tx Tx, c VPNCheck, now time.Time) error {
	var enabled any
	if c.Enabled != nil {
		enabled = b2i(*c.Enabled)
	}
	at := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return ms(t)
	}
	_, err := tx.ExecContext(ctx, `UPDATE vpn_check SET enabled = ?, api_key_enc = ?, daily_limit = ?, used_day = ?, used_count = ?, limit_day = ?,
		failures = ?, last_error = ?, last_error_at = ?, last_ok_at = ?, warned_low = ?, warned_limit = ?, warned_key = ?, warned_failing = ?, updated_at = ?
		WHERE org_id = ?`, enabled, c.APIKeyEnc, c.DailyLimit, c.UsedDay, c.UsedCount, c.LimitDay, c.Failures, c.LastError, at(c.LastErrorAt), at(c.LastOKAt),
		c.WarnedLow, c.WarnedLimit, c.WarnedKey, c.WarnedFails, ms(now), c.OrgID)
	return err
}
