-- tax_entities.number_format is the template of the entity's invoice and
-- credit note numbers ({prefix}, {fy}, {seq:N}); series_reset says whether
-- each series restarts at 1 every fiscal year ('fiscal_year') or runs on
-- across years ('never'). A series that never resets is kept in
-- document_series under fiscal_year ''.
ALTER TABLE tax_entities ADD COLUMN number_format TEXT NOT NULL DEFAULT '{prefix}/{fy}/{seq:6}';
ALTER TABLE tax_entities ADD COLUMN series_reset TEXT NOT NULL DEFAULT 'fiscal_year' CHECK (series_reset IN ('fiscal_year','never'));
