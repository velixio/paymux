-- apps.mode makes every app either a live app or a test app: its keys,
-- webhook endpoints, provider accounts and records are all of that mode, so
-- nothing done to a test app can touch live data. Existing apps are live; on
-- start Paymux gives each one a test twin and moves its test-mode rows there
-- (core.SplitAppModes).
ALTER TABLE apps ADD COLUMN mode TEXT NOT NULL DEFAULT 'live' CHECK (mode IN ('test','live'));

-- apps.twin_id is the app of the other mode for the same product (the
-- dashboard's mode switch moves between them). NULL means the app has not been
-- split yet; '' means it has no twin.
ALTER TABLE apps ADD COLUMN twin_id TEXT;
