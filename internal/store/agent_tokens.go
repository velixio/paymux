package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AgentTokenRow is a bearer credential for a local agent (paymux-mcp). Only
// the hash of the token is stored. RevokedAt and LastUsedAt are zero until set.
type AgentTokenRow struct {
	ID, UserID, Name, TokenHash string
	Scopes                      []string
	Mode                        string
	CreatedAt, ExpiresAt        time.Time
	RevokedAt, LastUsedAt       time.Time
}

const agentTokenCols = `id, user_id, name, token_hash, scopes, mode, created_at, expires_at, revoked_at, last_used_at`

func scanAgentToken(row interface{ Scan(...any) error }) (AgentTokenRow, error) {
	var t AgentTokenRow
	var scopes string
	var created, expires, revoked, used int64
	if err := row.Scan(&t.ID, &t.UserID, &t.Name, &t.TokenHash, &scopes, &t.Mode, &created, &expires, &revoked, &used); err != nil {
		return AgentTokenRow{}, err
	}
	if scopes != "" {
		t.Scopes = strings.Split(scopes, ",")
	}
	t.CreatedAt, t.ExpiresAt = fromMS(created), fromMS(expires)
	if revoked > 0 {
		t.RevokedAt = fromMS(revoked)
	}
	if used > 0 {
		t.LastUsedAt = fromMS(used)
	}
	return t, nil
}

// InsertAgentToken stores a new agent token inside tx.
func InsertAgentToken(ctx context.Context, tx Tx, t AgentTokenRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_tokens (`+agentTokenCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0)`,
		t.ID, t.UserID, t.Name, t.TokenHash, strings.Join(t.Scopes, ","), t.Mode, ms(t.CreatedAt), ms(t.ExpiresAt))
	if err != nil {
		return fmt.Errorf("insert agent token: %w", err)
	}
	return nil
}

// revokeUserAgentTokens revokes every active token of the user: whatever
// signs the user out everywhere (a password change, a 2FA reset, "sign out
// other sessions") ends them too.
func revokeUserAgentTokens(ctx context.Context, tx Tx, userID string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at = 0`, ms(at), userID)
	return err
}

// AgentTokenByHash returns the token with this hash and its user, or
// ErrNotFound. It does not judge revocation, expiry or the user's state.
func (db *DB) AgentTokenByHash(ctx context.Context, hash string) (AgentTokenRow, UserRow, error) {
	var t AgentTokenRow
	err := db.Read(ctx, func(q Querier) (err error) {
		t, err = scanAgentToken(q.QueryRowContext(ctx, `SELECT `+agentTokenCols+` FROM agent_tokens WHERE token_hash = ?`, hash))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return AgentTokenRow{}, UserRow{}, ErrNotFound
	}
	if err != nil {
		return AgentTokenRow{}, UserRow{}, err
	}
	u, err := db.UserByID(ctx, t.UserID)
	if err != nil {
		return AgentTokenRow{}, UserRow{}, err
	}
	return t, u, nil
}

// ListAgentTokens returns every agent token, newest first.
func (db *DB) ListAgentTokens(ctx context.Context) ([]AgentTokenRow, error) {
	var out []AgentTokenRow
	err := db.Read(ctx, func(q Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT `+agentTokenCols+` FROM agent_tokens ORDER BY created_at DESC, id DESC`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanAgentToken(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// RevokeAgentToken revokes an active token at at. It reports false when the
// token does not exist or was already revoked.
func (db *DB) RevokeAgentToken(ctx context.Context, id string, at time.Time) (bool, error) {
	var ok bool
	err := db.Write(ctx, func(tx Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE agent_tokens SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, ms(at), id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	})
	return ok, err
}

// TouchAgentToken records that the token was used at at.
func (db *DB) TouchAgentToken(ctx context.Context, id string, at time.Time) error {
	return db.Write(ctx, func(tx Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE agent_tokens SET last_used_at = ? WHERE id = ?`, ms(at), id)
		return err
	})
}
