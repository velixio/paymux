-- payment_indian_addresses keeps the Indian billing address a payment was made
-- with. A customer has one address, which a later order replaces; GST is due on
-- the sale made to the Indian one whatever the customer's address says later.
-- A payment with no row was not made with an Indian address on record.
CREATE TABLE payment_indian_addresses (
    payment_id  TEXT PRIMARY KEY REFERENCES payments(id),
    name        TEXT NOT NULL,
    legal_name  TEXT NOT NULL,
    gstin       TEXT NOT NULL,
    line1       TEXT NOT NULL,
    line2       TEXT NOT NULL,
    city        TEXT NOT NULL,
    state_code  TEXT NOT NULL,
    postal_code TEXT NOT NULL
);
INSERT INTO payment_indian_addresses (payment_id, name, legal_name, gstin, line1, line2, city, state_code, postal_code)
    SELECT p.id, COALESCE(c.name, ''), COALESCE(c.billing_legal_name, ''), COALESCE(c.billing_gstin, ''),
        COALESCE(c.billing_line1, ''), COALESCE(c.billing_line2, ''), COALESCE(c.billing_city, ''),
        COALESCE(c.billing_state_code, ''), COALESCE(c.billing_postal_code, '')
    FROM payments p JOIN customers c ON c.id = p.customer_id
    WHERE UPPER(c.billing_country) = 'IN' AND UPPER(p.country) IN ('IN', '');
