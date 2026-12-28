-- The VPN check of buyer IPs (vpnapi.io): its settings and today's use of the
-- daily limit. enabled is NULL until someone saves the settings; until then the
-- check follows PAYMUX_VPNAPI_KEY. Days are UTC (YYYY-MM-DD), as the service
-- counts them; a warned_* day is the last one that problem was reported on.
CREATE TABLE vpn_check (
    org_id         TEXT PRIMARY KEY,
    enabled        INTEGER,
    api_key_enc    BLOB,
    daily_limit    INTEGER NOT NULL DEFAULT 1000 CHECK (daily_limit > 0),
    used_day       TEXT NOT NULL DEFAULT '',
    used_count     INTEGER NOT NULL DEFAULT 0,
    limit_day      TEXT NOT NULL DEFAULT '',
    failures       INTEGER NOT NULL DEFAULT 0,
    last_error     TEXT NOT NULL DEFAULT '',
    last_error_at  INTEGER NOT NULL DEFAULT 0,
    last_ok_at     INTEGER NOT NULL DEFAULT 0,
    warned_low     TEXT NOT NULL DEFAULT '',
    warned_limit   TEXT NOT NULL DEFAULT '',
    warned_key     TEXT NOT NULL DEFAULT '',
    warned_failing TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL DEFAULT 0
);
