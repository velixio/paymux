-- OAuth for the hub's MCP endpoint: dynamically registered clients, the grants
-- a user approves, single-use authorization codes and hashed access/refresh
-- tokens. Only SHA-256 hashes of codes and tokens are kept. Times are unix ms;
-- 0 means unset. Lists (redirect URIs, scopes, app ids) are JSON in TEXT.
CREATE TABLE oauth_clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    redirect_uris TEXT NOT NULL,
    created_ip TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    approved_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE oauth_grants (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES users(id),
    client_id TEXT NOT NULL REFERENCES oauth_clients(id),
    scopes TEXT NOT NULL,
    app_ids TEXT NOT NULL,
    mode TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    revoked_at BIGINT NOT NULL DEFAULT 0,
    revoked_by TEXT NOT NULL DEFAULT '',
    last_used_at BIGINT NOT NULL DEFAULT 0,
    last_used_ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX oauth_grants_org ON oauth_grants (org_id);
CREATE INDEX oauth_grants_user ON oauth_grants (user_id);

CREATE TABLE oauth_codes (
    hash TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES oauth_grants(id),
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    expires_at BIGINT NOT NULL,
    used_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE oauth_tokens (
    hash TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES oauth_grants(id),
    kind TEXT NOT NULL CHECK (kind IN ('access','refresh')),
    parent_hash TEXT NOT NULL DEFAULT '',
    expires_at BIGINT NOT NULL,
    used_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX oauth_tokens_grant ON oauth_tokens (grant_id);

-- Per-org CIDR allowlist for MCP callers; none listed means unrestricted.
CREATE TABLE mcp_ip_allow (
    org_id TEXT NOT NULL,
    cidr TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    PRIMARY KEY (org_id, cidr)
);

-- One row per (org, currency): the lock that serialises the MCP refund caps.
CREATE TABLE mcp_refund_usage (
    org_id TEXT NOT NULL,
    currency TEXT NOT NULL,
    PRIMARY KEY (org_id, currency)
);

-- Refunds made through MCP are recorded as initiated_by = 'mcp'. SQLite cannot
-- alter a CHECK, so refunds is rebuilt with the wider one (nothing references
-- it); its indexes and triggers are recreated as they were.
CREATE TABLE refunds_new (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL,
    app_id             TEXT NOT NULL,
    mode               TEXT NOT NULL CHECK (mode IN ('test','live')),
    payment_id         TEXT NOT NULL,
    attempt_id         TEXT NOT NULL,
    amount             BIGINT NOT NULL,
    currency           TEXT NOT NULL,
    status             TEXT NOT NULL,
    reason             TEXT,
    provider_ref       TEXT NOT NULL,
    provider_refund_id TEXT,
    initiated_by       TEXT NOT NULL CHECK (initiated_by IN ('api','dashboard','provider','system','mcp')),
    actor              TEXT,
    created_at         BIGINT NOT NULL,
    updated_at         BIGINT NOT NULL,
    poll_count         INTEGER NOT NULL DEFAULT 0,
    next_poll_at       BIGINT,
    idempotency_key    TEXT,
    UNIQUE (provider_ref)
);
INSERT INTO refunds_new (id, org_id, app_id, mode, payment_id, attempt_id, amount, currency, status, reason,
    provider_ref, provider_refund_id, initiated_by, actor, created_at, updated_at, poll_count, next_poll_at, idempotency_key)
SELECT id, org_id, app_id, mode, payment_id, attempt_id, amount, currency, status, reason,
    provider_ref, provider_refund_id, initiated_by, actor, created_at, updated_at, poll_count, next_poll_at, idempotency_key
FROM refunds;
DROP TABLE refunds;
ALTER TABLE refunds_new RENAME TO refunds;
CREATE INDEX refunds_payment ON refunds (payment_id);
CREATE INDEX refunds_attempt ON refunds (attempt_id);
CREATE INDEX refunds_provider_refund ON refunds (attempt_id, provider_refund_id);
CREATE UNIQUE INDEX refunds_idempotency ON refunds (app_id, mode, idempotency_key);
CREATE UNIQUE INDEX refunds_attempt_provider_refund_id ON refunds (attempt_id, provider_refund_id)
    WHERE provider_refund_id IS NOT NULL;
CREATE TRIGGER refunds_amount_insert BEFORE INSERT ON refunds
WHEN NEW.amount <= 0
BEGIN SELECT RAISE(ABORT, 'refunds: amount must be positive'); END;
CREATE TRIGGER refunds_amount_update BEFORE UPDATE ON refunds
WHEN NEW.amount <= 0
BEGIN SELECT RAISE(ABORT, 'refunds: amount must be positive'); END;

-- The 24-hour MCP refund sum (SumMCPRefunds) reads by org, mode, currency and initiator.
CREATE INDEX refunds_mcp_sum ON refunds (org_id, mode, currency, initiated_by, created_at);
