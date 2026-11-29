-- provider_accounts.not_merchant_of_record is the operator's override for an
-- account of a merchant-of-record connector whose provider is not merchant of
-- record on that account: its payments then get Paymux's GST invoices.
ALTER TABLE provider_accounts ADD COLUMN not_merchant_of_record INTEGER NOT NULL DEFAULT 0;
