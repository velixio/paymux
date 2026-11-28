-- payments.capture_by is when the provider captures or drops a held card
-- authorization on its own (unix ms); 0 when the payment is not held or the
-- provider names no time.
ALTER TABLE payments ADD COLUMN capture_by BIGINT NOT NULL DEFAULT 0;

-- provider_accounts.hold_all is the operator's wish that the provider holds
-- every new payment of the account for Paymux's decision (connector.HoldManager).
ALTER TABLE provider_accounts ADD COLUMN hold_all INTEGER NOT NULL DEFAULT 0;
