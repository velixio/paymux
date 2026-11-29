-- crypto_invoices keeps every invoice a crypto provider issued for a payment:
-- the coin, network, address and exact amount the buyer was told to send, and
-- when Paymux first and last showed it. A buyer who switches coins gets a new
-- invoice and the old one stays here, so a late transfer to it can be traced.
CREATE TABLE crypto_invoices (
    provider_account_id TEXT NOT NULL,
    invoice_id TEXT NOT NULL,
    payment_id TEXT NOT NULL REFERENCES payments(id),
    attempt_id TEXT NOT NULL,
    currency TEXT NOT NULL,
    network TEXT NOT NULL,
    address TEXT NOT NULL,
    amount TEXT NOT NULL,
    status TEXT NOT NULL,
    expires_at BIGINT,
    first_seen BIGINT NOT NULL,
    last_seen BIGINT NOT NULL,
    PRIMARY KEY (provider_account_id, invoice_id)
);
CREATE INDEX crypto_invoices_payment ON crypto_invoices (payment_id, first_seen);
