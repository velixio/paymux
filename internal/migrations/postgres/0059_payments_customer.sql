-- The payment page lists the customer's other payments, newest first.
CREATE INDEX payments_customer ON payments (customer_id, created_at);
