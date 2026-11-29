-- payment_fees keeps each fee a provider charged for a payment as its own
-- books list it: processing, refund and dispute fees. Amounts are minor units,
-- positive when charged. fees_synced_at is when the attempt's fees were last
-- read from the provider (NULL: not yet).
CREATE TABLE payment_fees (
    attempt_id TEXT NOT NULL REFERENCES payment_attempts(id),
    payment_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    kind TEXT NOT NULL,
    code TEXT NOT NULL,
    label TEXT NOT NULL,
    amount BIGINT NOT NULL,
    currency TEXT NOT NULL,
    source_id TEXT NOT NULL,
    occurred_at BIGINT NOT NULL,
    PRIMARY KEY (attempt_id, seq)
);
CREATE INDEX payment_fees_payment ON payment_fees (payment_id);
ALTER TABLE payment_attempts ADD COLUMN fees_synced_at BIGINT;
