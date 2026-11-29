-- fx_rates.source also takes 'fbil', the daily FBIL reference rate fetched by
-- the fx.reference_fetch job or imported from FBIL's archive.
ALTER TABLE fx_rates DROP CONSTRAINT fx_rates_source_check;
ALTER TABLE fx_rates ADD CONSTRAINT fx_rates_source_check CHECK (source IN ('manual','provider','fbil'));
