-- agent_tokens are bearer credentials an operator mints on the host (paymux
-- agent-token create) for a local agent such as paymux-mcp. Each acts as its
-- user, narrowed to its scopes and one mode. Only the SHA-256 of the token is
-- kept. Times are unix ms; revoked_at and last_used_at are 0 until set.
CREATE TABLE agent_tokens (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id),
    name TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    scopes TEXT NOT NULL,
    mode TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    revoked_at BIGINT NOT NULL DEFAULT 0,
    last_used_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX agent_tokens_user ON agent_tokens (user_id);
