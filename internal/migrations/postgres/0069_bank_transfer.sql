-- The IST day (YYYY-MM-DD) a manually recorded bank transfer reached the bank
-- account; '' for every other attempt. The invoice is dated when the operator
-- accepts the money, which can be later.
ALTER TABLE payment_attempts ADD COLUMN received_on TEXT NOT NULL DEFAULT '';
