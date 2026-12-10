-- Per-app access for dashboard users. app_scope 'all' (the default) leaves a
-- user's reach unchanged; 'apps' limits them to the rows of user_app_access,
-- and an empty list then means no apps at all. Admins are always 'all'.
-- Times are unix ms.
ALTER TABLE users ADD COLUMN app_scope TEXT NOT NULL DEFAULT 'all';

CREATE TABLE user_app_access (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    app_id TEXT NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (user_id, app_id)
);
