package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Times are unix ms in SQL and time.Time here; the zero time means unset.

func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

func timeOrZero(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return fromMS(v)
}

func encodeList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func decodeList(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	var l []string
	if err := json.Unmarshal([]byte(s), &l); err != nil {
		return nil, fmt.Errorf("decode list: %w", err)
	}
	return l, nil
}

// OAuthClientRow is a dynamically registered OAuth client. ApprovedAt is zero
// until a user has approved it.
type OAuthClientRow struct {
	ID, Name              string
	RedirectURIs          []string
	CreatedIP             string
	CreatedAt, ApprovedAt time.Time
}

const oauthClientCols = `id, name, redirect_uris, created_ip, created_at, approved_at`

// InsertOAuthClient stores a new client inside tx.
func InsertOAuthClient(ctx context.Context, tx Tx, c OAuthClientRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_clients (`+oauthClientCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, encodeList(c.RedirectURIs), c.CreatedIP, ms(c.CreatedAt), msOrZero(c.ApprovedAt))
	if err != nil {
		return fmt.Errorf("insert oauth client: %w", err)
	}
	return nil
}

// GetOAuthClient returns the client, or ErrNotFound.
func GetOAuthClient(ctx context.Context, q Queryer, id string) (OAuthClientRow, error) {
	var c OAuthClientRow
	var uris string
	var created, approved int64
	err := q.QueryRowContext(ctx, `SELECT `+oauthClientCols+` FROM oauth_clients WHERE id = ?`, id).
		Scan(&c.ID, &c.Name, &uris, &c.CreatedIP, &created, &approved)
	if err != nil {
		return OAuthClientRow{}, notFound(err)
	}
	if c.RedirectURIs, err = decodeList(uris); err != nil {
		return OAuthClientRow{}, err
	}
	c.CreatedAt, c.ApprovedAt = fromMS(created), timeOrZero(approved)
	return c, nil
}

// ApproveOAuthClient marks the client approved at at (the first approval wins).
func ApproveOAuthClient(ctx context.Context, tx Tx, id string, at time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET approved_at = ? WHERE id = ? AND approved_at = 0`, ms(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM oauth_clients WHERE id = ?`, id).Scan(&one); err != nil {
			return notFound(err)
		}
	}
	return nil
}

// OAuthGrantRow is what a user approved for a client: an org, scopes, apps and
// one mode. RevokedAt and LastUsedAt are zero until set.
type OAuthGrantRow struct {
	ID, OrgID, UserID, ClientID, Mode, RevokedBy, LastUsedIP string
	Scopes, AppIDs                                           []string
	CreatedAt, ExpiresAt, RevokedAt, LastUsedAt              time.Time
}

const oauthGrantCols = `id, org_id, user_id, client_id, scopes, app_ids, mode, created_at, expires_at, revoked_at, revoked_by, last_used_at, last_used_ip`

func scanOAuthGrant(row interface{ Scan(...any) error }) (OAuthGrantRow, error) {
	var g OAuthGrantRow
	var scopes, apps string
	var created, expires, revoked, used int64
	if err := row.Scan(&g.ID, &g.OrgID, &g.UserID, &g.ClientID, &scopes, &apps, &g.Mode,
		&created, &expires, &revoked, &g.RevokedBy, &used, &g.LastUsedIP); err != nil {
		return OAuthGrantRow{}, err
	}
	var err error
	if g.Scopes, err = decodeList(scopes); err != nil {
		return OAuthGrantRow{}, err
	}
	if g.AppIDs, err = decodeList(apps); err != nil {
		return OAuthGrantRow{}, err
	}
	g.CreatedAt, g.ExpiresAt = fromMS(created), fromMS(expires)
	g.RevokedAt, g.LastUsedAt = timeOrZero(revoked), timeOrZero(used)
	return g, nil
}

// InsertOAuthGrant stores a new grant inside tx.
func InsertOAuthGrant(ctx context.Context, tx Tx, g OAuthGrantRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants (`+oauthGrantCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.OrgID, g.UserID, g.ClientID, encodeList(g.Scopes), encodeList(g.AppIDs), g.Mode,
		ms(g.CreatedAt), ms(g.ExpiresAt), msOrZero(g.RevokedAt), g.RevokedBy, msOrZero(g.LastUsedAt), g.LastUsedIP)
	if err != nil {
		return fmt.Errorf("insert oauth grant: %w", err)
	}
	return nil
}

// GetOAuthGrant returns the grant, or ErrNotFound. It does not judge
// revocation or expiry.
func GetOAuthGrant(ctx context.Context, q Queryer, id string) (OAuthGrantRow, error) {
	g, err := scanOAuthGrant(q.QueryRowContext(ctx, `SELECT `+oauthGrantCols+` FROM oauth_grants WHERE id = ?`, id))
	if err != nil {
		return OAuthGrantRow{}, notFound(err)
	}
	return g, nil
}

// ListOAuthGrants returns the org's grants, newest first; a non-empty userID
// narrows them to that user's.
func ListOAuthGrants(ctx context.Context, q Queryer, orgID, userID string) ([]OAuthGrantRow, error) {
	query := `SELECT ` + oauthGrantCols + ` FROM oauth_grants WHERE org_id = ?`
	args := []any{orgID}
	if userID != "" {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OAuthGrantRow
	for rows.Next() {
		g, err := scanOAuthGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RevokeOAuthGrant revokes an active grant. It reports false when the grant
// does not exist or was already revoked.
func RevokeOAuthGrant(ctx context.Context, tx Tx, id, by string, at time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ?, revoked_by = ? WHERE id = ? AND revoked_at = 0`, ms(at), by, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// TouchOAuthGrant records that the grant was used at at from ip.
func TouchOAuthGrant(ctx context.Context, tx Tx, id string, at time.Time, ip string) error {
	_, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ?, last_used_ip = ? WHERE id = ?`, ms(at), ip, id)
	return err
}

// revokeUserOAuthGrants revokes every active grant of the user: whatever signs
// the user out everywhere ends their MCP connections too.
func revokeUserOAuthGrants(ctx context.Context, tx Tx, userID string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ?, revoked_by = ? WHERE user_id = ? AND revoked_at = 0`, ms(at), userID, userID)
	return err
}

// OAuthCodeRow is a single-use authorization code; only its hash is stored.
type OAuthCodeRow struct {
	Hash, GrantID, RedirectURI, CodeChallenge string
	ExpiresAt, UsedAt                         time.Time
}

// InsertOAuthCode stores a new authorization code inside tx.
func InsertOAuthCode(ctx context.Context, tx Tx, c OAuthCodeRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_codes (hash, grant_id, redirect_uri, code_challenge, expires_at, used_at) VALUES (?, ?, ?, ?, ?, 0)`,
		c.Hash, c.GrantID, c.RedirectURI, c.CodeChallenge, ms(c.ExpiresAt))
	if err != nil {
		return fmt.Errorf("insert oauth code: %w", err)
	}
	return nil
}

// UseOAuthCode marks the code used at at and returns it. An unknown or
// already used code answers ErrNotFound. Expiry is the caller's to judge.
func UseOAuthCode(ctx context.Context, tx Tx, hash string, at time.Time) (OAuthCodeRow, error) {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at = ? WHERE hash = ? AND used_at = 0`, ms(at), hash)
	if err != nil {
		return OAuthCodeRow{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return OAuthCodeRow{}, ErrNotFound
	}
	var c OAuthCodeRow
	var expires, used int64
	err = tx.QueryRowContext(ctx, `SELECT hash, grant_id, redirect_uri, code_challenge, expires_at, used_at FROM oauth_codes WHERE hash = ?`, hash).
		Scan(&c.Hash, &c.GrantID, &c.RedirectURI, &c.CodeChallenge, &expires, &used)
	if err != nil {
		return OAuthCodeRow{}, notFound(err)
	}
	c.ExpiresAt, c.UsedAt = fromMS(expires), timeOrZero(used)
	return c, nil
}

// OAuthTokenRow is an access or refresh token; only its hash is stored. Kind
// is "access" or "refresh"; ParentHash names the refresh token it came from.
type OAuthTokenRow struct {
	Hash, GrantID, Kind, ParentHash string
	ExpiresAt, UsedAt               time.Time
}

const oauthTokenCols = `hash, grant_id, kind, parent_hash, expires_at, used_at`

func scanOAuthToken(row interface{ Scan(...any) error }) (OAuthTokenRow, error) {
	var t OAuthTokenRow
	var expires, used int64
	if err := row.Scan(&t.Hash, &t.GrantID, &t.Kind, &t.ParentHash, &expires, &used); err != nil {
		return OAuthTokenRow{}, err
	}
	t.ExpiresAt, t.UsedAt = fromMS(expires), timeOrZero(used)
	return t, nil
}

// InsertOAuthToken stores a new token inside tx.
func InsertOAuthToken(ctx context.Context, tx Tx, t OAuthTokenRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_tokens (`+oauthTokenCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
		t.Hash, t.GrantID, t.Kind, t.ParentHash, ms(t.ExpiresAt), msOrZero(t.UsedAt))
	if err != nil {
		return fmt.Errorf("insert oauth token: %w", err)
	}
	return nil
}

// OAuthTokenByHash returns the token, or ErrNotFound. It does not judge
// expiry or the grant's state.
func OAuthTokenByHash(ctx context.Context, q Queryer, hash string) (OAuthTokenRow, error) {
	t, err := scanOAuthToken(q.QueryRowContext(ctx, `SELECT `+oauthTokenCols+` FROM oauth_tokens WHERE hash = ?`, hash))
	if err != nil {
		return OAuthTokenRow{}, notFound(err)
	}
	return t, nil
}

// UseRefreshToken marks the refresh token used at at. When it was already
// used, nothing changes and reused is true (the caller revokes the grant). An
// unknown hash, or one that is not a refresh token, answers ErrNotFound.
func UseRefreshToken(ctx context.Context, tx Tx, hash string, at time.Time) (row OAuthTokenRow, reused bool, err error) {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET used_at = ? WHERE hash = ? AND kind = 'refresh' AND used_at = 0`, ms(at), hash)
	if err != nil {
		return OAuthTokenRow{}, false, err
	}
	n, _ := res.RowsAffected()
	row, err = scanOAuthToken(tx.QueryRowContext(ctx, `SELECT `+oauthTokenCols+` FROM oauth_tokens WHERE hash = ? AND kind = 'refresh'`, hash))
	if err != nil {
		return OAuthTokenRow{}, false, notFound(err)
	}
	return row, n == 0, nil
}

// MCPIPAllowRow is one CIDR an org allows MCP callers from.
type MCPIPAllowRow struct {
	CIDR, Note, CreatedBy string
	CreatedAt             time.Time
}

// ListMCPIPAllow returns the org's allowlist, ordered by CIDR.
func ListMCPIPAllow(ctx context.Context, q Queryer, orgID string) ([]MCPIPAllowRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT cidr, note, created_by, created_at FROM mcp_ip_allow WHERE org_id = ? ORDER BY cidr`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPIPAllowRow
	for rows.Next() {
		var r MCPIPAllowRow
		var created int64
		if err := rows.Scan(&r.CIDR, &r.Note, &r.CreatedBy, &created); err != nil {
			return nil, err
		}
		r.CreatedAt = fromMS(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceMCPIPAllow replaces the org's allowlist with rows.
func ReplaceMCPIPAllow(ctx context.Context, tx Tx, orgID string, rows []MCPIPAllowRow) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_ip_allow WHERE org_id = ?`, orgID); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_ip_allow (org_id, cidr, note, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
			orgID, r.CIDR, r.Note, r.CreatedBy, ms(r.CreatedAt)); err != nil {
			return fmt.Errorf("insert mcp ip allow: %w", err)
		}
	}
	return nil
}

// LockMCPRefundCounter serialises MCP refunds of one org and currency until tx
// ends: it creates the counter row if missing, then locks it (FOR UPDATE on
// Postgres; SQLite has a single writer).
func LockMCPRefundCounter(ctx context.Context, tx Tx, orgID, currency string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_refund_usage (org_id, currency) VALUES (?, ?) ON CONFLICT (org_id, currency) DO NOTHING`, orgID, currency); err != nil {
		return err
	}
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM mcp_refund_usage WHERE org_id = ? AND currency = ?`+tx.Dialect().ForUpdate(), orgID, currency).Scan(&one)
}

// SumMCPRefunds totals the amounts of the org's MCP-initiated refunds in the
// mode and currency created at or after since, counting pending and succeeded ones.
func SumMCPRefunds(ctx context.Context, q Queryer, orgID, mode, currency string, since time.Time) (int64, error) {
	var sum sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT SUM(amount) FROM refunds
		WHERE org_id = ? AND mode = ? AND currency = ? AND initiated_by = 'mcp' AND status IN ('pending','succeeded') AND created_at >= ?`,
		orgID, mode, currency, ms(since)).Scan(&sum)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return sum.Int64, nil
}

// DeleteExpiredOAuth removes codes and tokens past their expiry and clients
// left unapproved for 24 hours with no grant. It returns how many rows went.
func DeleteExpiredOAuth(ctx context.Context, tx Tx, now time.Time) (int, error) {
	total := 0
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM oauth_codes WHERE expires_at < ?`, []any{ms(now)}},
		{`DELETE FROM oauth_tokens WHERE expires_at < ?`, []any{ms(now)}},
		{`DELETE FROM oauth_clients WHERE approved_at = 0 AND created_at < ?
			AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = oauth_clients.id)`, []any{ms(now.Add(-24 * time.Hour))}},
	} {
		res, err := tx.ExecContext(ctx, q.sql, q.args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, nil
}

// OAuthCodeByHash returns the code whether or not it was used, or ErrNotFound.
// It lets a replayed code be traced to its grant.
func OAuthCodeByHash(ctx context.Context, q Queryer, hash string) (OAuthCodeRow, error) {
	var c OAuthCodeRow
	var expires, used int64
	err := q.QueryRowContext(ctx, `SELECT hash, grant_id, redirect_uri, code_challenge, expires_at, used_at FROM oauth_codes WHERE hash = ?`, hash).
		Scan(&c.Hash, &c.GrantID, &c.RedirectURI, &c.CodeChallenge, &expires, &used)
	if err != nil {
		return OAuthCodeRow{}, notFound(err)
	}
	c.ExpiresAt, c.UsedAt = fromMS(expires), timeOrZero(used)
	return c, nil
}
