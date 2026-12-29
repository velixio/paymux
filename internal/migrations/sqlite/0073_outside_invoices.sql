-- Invoices the company issued in another tool, kept with their original PDF.
-- They are listed and downloaded with Paymux's own invoices but are in no GST
-- report, and Paymux never gives their numbers to an invoice of its own.
CREATE TABLE outside_invoices (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL,
    mode          TEXT NOT NULL CHECK (mode IN ('test','live')),
    tax_entity_id TEXT NOT NULL REFERENCES tax_entities(id),
    source        TEXT NOT NULL,
    number        TEXT NOT NULL,
    issued_on     TEXT NOT NULL,
    buyer         TEXT NOT NULL,
    currency      TEXT NOT NULL,
    total         INTEGER NOT NULL CHECK (total > 0),
    note          TEXT NOT NULL DEFAULT '',
    pdf_blob_id   TEXT NOT NULL REFERENCES blobs(id),
    created_at    INTEGER NOT NULL,
    UNIQUE (tax_entity_id, number)
);
