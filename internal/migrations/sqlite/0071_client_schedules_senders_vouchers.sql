-- The addresses invoices are emailed from, and which one each app uses.
CREATE TABLE mail_senders (
    id           TEXT PRIMARY KEY,
    org_id       TEXT NOT NULL,
    from_addr    TEXT NOT NULL,
    host         TEXT NOT NULL,
    port         INTEGER NOT NULL,
    username     TEXT NOT NULL DEFAULT '',
    password_enc BLOB,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);
CREATE TABLE app_mail_senders (
    app_id    TEXT PRIMARY KEY REFERENCES apps(id),
    sender_id TEXT NOT NULL REFERENCES mail_senders(id)
);

-- Invoices issued every month. Dates are IST days (YYYY-MM-DD).
CREATE TABLE invoice_schedules (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL,
    app_id          TEXT NOT NULL REFERENCES apps(id),
    mode            TEXT NOT NULL CHECK (mode IN ('test','live')),
    customer_id     TEXT NOT NULL REFERENCES customers(id),
    bank_account_id TEXT NOT NULL REFERENCES provider_accounts(id),
    amount          INTEGER NOT NULL CHECK (amount > 0),
    currency        TEXT NOT NULL,
    description     TEXT NOT NULL,
    day             INTEGER NOT NULL CHECK (day BETWEEN 1 AND 28),
    start_on        TEXT NOT NULL,
    end_on          TEXT NOT NULL DEFAULT '',
    paused          INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX invoice_schedules_customer ON invoice_schedules (customer_id);
-- One invoice for each schedule and month (YYYY-MM): the key is what stops a second.
CREATE TABLE invoice_schedule_runs (
    schedule_id TEXT NOT NULL REFERENCES invoice_schedules(id),
    month       TEXT NOT NULL,
    payment_id  TEXT NOT NULL REFERENCES payments(id),
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (schedule_id, month)
);

-- Vouchers for payouts received from a payment provider. They are records of
-- money moved, not GST documents: their numbers and amounts are in no GST report.
CREATE TABLE payout_vouchers (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL,
    mode          TEXT NOT NULL CHECK (mode IN ('test','live')),
    tax_entity_id TEXT NOT NULL REFERENCES tax_entities(id),
    fiscal_year   TEXT NOT NULL,
    seq           INTEGER NOT NULL,
    number        TEXT NOT NULL,
    received_on   TEXT NOT NULL,
    payer         TEXT NOT NULL,
    payer_address TEXT NOT NULL DEFAULT '',
    reference     TEXT NOT NULL,
    bank_ref      TEXT NOT NULL DEFAULT '',
    currency      TEXT NOT NULL,
    gross         INTEGER NOT NULL,
    refunds       INTEGER NOT NULL DEFAULT 0,
    fees          INTEGER NOT NULL DEFAULT 0,
    net           INTEGER NOT NULL CHECK (net > 0),
    invoice_from  TEXT NOT NULL,
    invoice_to    TEXT NOT NULL,
    supplier      TEXT NOT NULL,
    voided_at     INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    UNIQUE (tax_entity_id, mode, fiscal_year, seq)
);
-- A payout is recorded once; voiding its voucher frees the reference.
CREATE UNIQUE INDEX payout_vouchers_reference ON payout_vouchers (tax_entity_id, mode, payer, reference) WHERE voided_at = 0;
