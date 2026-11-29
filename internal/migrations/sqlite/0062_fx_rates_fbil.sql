-- fx_rates.source also takes 'fbil', the daily FBIL reference rate fetched by
-- the fx.reference_fetch job or imported from FBIL's archive.
CREATE TABLE fx_rates_new (
    org_id      TEXT NOT NULL,
    currency    TEXT NOT NULL,
    rate_date   TEXT NOT NULL,
    rate_to_inr TEXT NOT NULL,
    source      TEXT NOT NULL CHECK (source IN ('manual','provider','fbil')),
    created_at  BIGINT NOT NULL,
    PRIMARY KEY (org_id, currency, rate_date)
);

INSERT INTO fx_rates_new (org_id, currency, rate_date, rate_to_inr, source, created_at)
SELECT org_id, currency, rate_date, rate_to_inr, source, created_at FROM fx_rates;

DROP TABLE fx_rates;
ALTER TABLE fx_rates_new RENAME TO fx_rates;
