-- What the provider says the payment was worth in USD (cents) when it was
-- charged. NULL: not asked yet; 0: the provider names none.
ALTER TABLE payment_attempts ADD COLUMN usd_amount INTEGER;
CREATE INDEX idx_payment_attempts_usd_unasked ON payment_attempts (provider_account_id, updated_at)
    WHERE usd_amount IS NULL AND status = 'captured' AND currency_received <> 'USD';
