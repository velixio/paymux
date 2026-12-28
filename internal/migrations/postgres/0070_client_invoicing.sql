-- Customers an operator keeps to send invoices to (managed = 1), as opposed to
-- the buyers checkouts record. Their usual bank account and payment terms.
ALTER TABLE customers ADD COLUMN managed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE customers ADD COLUMN bank_account_id TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN due_days INTEGER NOT NULL DEFAULT 15;
ALTER TABLE customers ADD COLUMN pay_online INTEGER NOT NULL DEFAULT 0;
CREATE INDEX customers_managed ON customers (app_id, mode, name) WHERE managed = 1;

-- An invoice issued before it is paid: the IST day it is due (YYYY-MM-DD) and
-- the bank details as they were then (JSON). '' on every other invoice.
ALTER TABLE invoices ADD COLUMN due_on TEXT NOT NULL DEFAULT '';
ALTER TABLE invoices ADD COLUMN pay_to TEXT NOT NULL DEFAULT '';
