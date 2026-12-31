-- The currency of fee and fee_tax. Empty: that of the payment. Razorpay takes
-- its fee in rupees whatever the buyer paid in.
ALTER TABLE payment_attempts ADD COLUMN fee_currency TEXT NOT NULL DEFAULT '';
UPDATE payment_attempts SET fee_currency = 'INR'
    WHERE fee IS NOT NULL AND provider_account_id IN (SELECT id FROM provider_accounts WHERE connector = 'razorpay');
