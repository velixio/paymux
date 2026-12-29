-- The provider a payment link is paid with (a connector name); empty when the
-- routing rules decide.
ALTER TABLE payment_links ADD COLUMN connector TEXT NOT NULL DEFAULT '';
