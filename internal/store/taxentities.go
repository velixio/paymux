package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Series reset policies of a tax entity.
const (
	SeriesResetFiscalYear = "fiscal_year" // each fiscal year starts at 1
	SeriesResetNever      = "never"       // the count runs on across years
)

// LegacyNumberFormat is the format of an entity stored without one, and the
// column default. New entities get tax.DefaultNumberFormat when created.
const LegacyNumberFormat = "{prefix}/{fy}/{seq:6}"

// withNumberingDefaults fills an unset number format and reset policy.
func (e TaxEntity) withNumberingDefaults() TaxEntity {
	if e.NumberFormat == "" {
		e.NumberFormat = LegacyNumberFormat
	}
	if e.SeriesReset == "" {
		e.SeriesReset = SeriesResetFiscalYear
	}
	return e
}

// SeriesYear is the fiscal_year key of a document series: fy, or "" for a
// series that never resets.
func (e TaxEntity) SeriesYear(fy string) string {
	if e.SeriesReset == SeriesResetNever {
		return ""
	}
	return fy
}

// TaxEntity is a row of tax_entities: one legal entity / GSTIN.
type TaxEntity struct {
	ID, OrgID, LegalName, TradeName, GSTIN, PAN, Address, StateCode string
	// LUT is the letter of undertaking; zero times mean none.
	LUTNumber                                             string
	LUTValidFrom, LUTValidTo                              time.Time
	InvoicePrefix, CreditNotePrefix, LogoBlobID           string
	SignatoryName, FooterNote, SupportEmail, TurnoverBand string
	// NumberFormat is the template of document numbers (tax.FormatDocumentNumber);
	// SeriesReset is SeriesResetFiscalYear or SeriesResetNever.
	NumberFormat, SeriesReset string
	CreatedAt, UpdatedAt      time.Time
	// DSCSubject and DSCNotAfter describe the digital signature certificate
	// uploaded for the entity, if any; the sealed file is EntityDSC.
	DSCSubject  string
	DSCNotAfter time.Time
}

const taxEntityCols = `id, org_id, legal_name, trade_name, gstin, pan, address, state_code, COALESCE(lut_number,''),
	COALESCE(lut_valid_from,0), COALESCE(lut_valid_to,0), invoice_prefix, credit_note_prefix, COALESCE(logo_blob_id,''),
	signatory_name, footer_note, support_email, turnover_band, created_at, updated_at, dsc_subject, COALESCE(dsc_not_after,0),
	number_format, series_reset`

func zeroMS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ms(t)
}

func fromMSZero(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return fromMS(v)
}

func scanTaxEntity(row interface{ Scan(...any) error }) (TaxEntity, error) {
	var e TaxEntity
	var from, to, created, updated, dscNotAfter int64
	err := row.Scan(&e.ID, &e.OrgID, &e.LegalName, &e.TradeName, &e.GSTIN, &e.PAN, &e.Address, &e.StateCode, &e.LUTNumber,
		&from, &to, &e.InvoicePrefix, &e.CreditNotePrefix, &e.LogoBlobID, &e.SignatoryName, &e.FooterNote,
		&e.SupportEmail, &e.TurnoverBand, &created, &updated, &e.DSCSubject, &dscNotAfter, &e.NumberFormat, &e.SeriesReset)
	if err != nil {
		return TaxEntity{}, notFound(err)
	}
	e.DSCNotAfter = fromMSZero(dscNotAfter)
	e.LUTValidFrom, e.LUTValidTo = fromMSZero(from), fromMSZero(to)
	e.CreatedAt, e.UpdatedAt = fromMS(created), fromMS(updated)
	return e, nil
}

// InsertTaxEntity inserts e. A second entity with the same GSTIN in the org
// fails with ErrConflict.
func InsertTaxEntity(ctx context.Context, tx Tx, e TaxEntity) error {
	e = e.withNumberingDefaults()
	_, err := tx.ExecContext(ctx, `INSERT INTO tax_entities (id, org_id, legal_name, trade_name, gstin, pan, address,
		state_code, lut_number, lut_valid_from, lut_valid_to, invoice_prefix, credit_note_prefix, logo_blob_id,
		signatory_name, footer_note, support_email, turnover_band, created_at, updated_at, number_format, series_reset)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.OrgID, e.LegalName, e.TradeName, e.GSTIN, e.PAN, e.Address, e.StateCode, nullIfEmpty(e.LUTNumber),
		zeroMS(e.LUTValidFrom), zeroMS(e.LUTValidTo), e.InvoicePrefix, e.CreditNotePrefix, nullIfEmpty(e.LogoBlobID),
		e.SignatoryName, e.FooterNote, e.SupportEmail, e.TurnoverBand, ms(e.CreatedAt), ms(e.UpdatedAt),
		e.NumberFormat, e.SeriesReset)
	if IsUniqueViolation(err) {
		return fmt.Errorf("%w: a tax entity with this GSTIN already exists", ErrConflict)
	}
	return err
}

// GetTaxEntity loads a tax entity by id.
func GetTaxEntity(ctx context.Context, q Queryer, id string) (TaxEntity, error) {
	return scanTaxEntity(q.QueryRowContext(ctx, "SELECT "+taxEntityCols+" FROM tax_entities WHERE id = ?", id))
}

// FindTaxEntityByGSTIN loads the entity with the given GSTIN in an org.
func FindTaxEntityByGSTIN(ctx context.Context, q Queryer, orgID, gstin string) (TaxEntity, error) {
	return scanTaxEntity(q.QueryRowContext(ctx, "SELECT "+taxEntityCols+" FROM tax_entities WHERE org_id = ? AND gstin = ?", orgID, gstin))
}

// AppTaxProfile is a row of app_tax_profiles.
type AppTaxProfile struct {
	AppID, TaxEntityID              string
	IssueInvoices                   bool
	SACCode                         string
	GSTRateBP                       int
	PricesIncludeTax                bool
	InvoicePrefix, CreditNotePrefix string // optional per-app series prefixes
	CreatedAt, UpdatedAt            time.Time
}

// UpsertAppTaxProfile inserts or replaces the profile of an app.
func UpsertAppTaxProfile(ctx context.Context, tx Tx, p AppTaxProfile, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO app_tax_profiles (app_id, tax_entity_id, issue_invoices, sac_code,
		gst_rate_bp, prices_include_tax, invoice_prefix, credit_note_prefix, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (app_id) DO UPDATE SET tax_entity_id = excluded.tax_entity_id, issue_invoices = excluded.issue_invoices,
		sac_code = excluded.sac_code, gst_rate_bp = excluded.gst_rate_bp, prices_include_tax = excluded.prices_include_tax,
		invoice_prefix = excluded.invoice_prefix, credit_note_prefix = excluded.credit_note_prefix, updated_at = excluded.updated_at`,
		p.AppID, p.TaxEntityID, boolInt(p.IssueInvoices), p.SACCode, p.GSTRateBP, boolInt(p.PricesIncludeTax),
		nullIfEmpty(p.InvoicePrefix), nullIfEmpty(p.CreditNotePrefix), ms(now), ms(now))
	return err
}

// GetAppTaxProfile loads the profile of an app; ErrNotFound when the app has none.
func GetAppTaxProfile(ctx context.Context, q Queryer, appID string) (AppTaxProfile, error) {
	var p AppTaxProfile
	var issue, incl int
	var created, updated int64
	err := q.QueryRowContext(ctx, `SELECT app_id, tax_entity_id, issue_invoices, sac_code, gst_rate_bp, prices_include_tax,
		COALESCE(invoice_prefix,''), COALESCE(credit_note_prefix,''), created_at, updated_at
		FROM app_tax_profiles WHERE app_id = ?`, appID).
		Scan(&p.AppID, &p.TaxEntityID, &issue, &p.SACCode, &p.GSTRateBP, &incl, &p.InvoicePrefix, &p.CreditNotePrefix, &created, &updated)
	if err != nil {
		return AppTaxProfile{}, notFound(err)
	}
	p.IssueInvoices, p.PricesIncludeTax = issue == 1, incl == 1
	p.CreatedAt, p.UpdatedAt = fromMS(created), fromMS(updated)
	return p, nil
}

// AppPrefixesOfEntity lists the distinct non-empty invoice and credit note
// prefixes the app tax profiles of an entity set for their own series.
func AppPrefixesOfEntity(ctx context.Context, q Queryer, entityID string) (invoice, creditNote []string, err error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT COALESCE(invoice_prefix,''), COALESCE(credit_note_prefix,'')
		FROM app_tax_profiles WHERE tax_entity_id = ?`, entityID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i, c string
		if err := rows.Scan(&i, &c); err != nil {
			return nil, nil, err
		}
		if i != "" {
			invoice = append(invoice, i)
		}
		if c != "" {
			creditNote = append(creditNote, c)
		}
	}
	return invoice, creditNote, rows.Err()
}

// NextDocumentNumber takes the next sequence number of a series inside the
// caller's transaction. The UPDATE locks the series row until commit, so
// concurrent issuers queue and the numbers stay gapless: a rolled-back
// transaction hands its number back. seriesYear is the fiscal year, or "" for
// a series that never resets (TaxEntity.SeriesYear).
//
// The number is never below one past the highest sequence already issued in
// the series' documents (any fiscal year when seriesYear is ""), so switching
// an entity's reset policy continues its count instead of reusing numbers.
func NextDocumentNumber(ctx context.Context, tx Tx, entityID, kind, prefix, seriesYear string) (int64, error) {
	if err := LockDocumentSeries(ctx, tx, entityID, kind, prefix, seriesYear); err != nil {
		return 0, err
	}
	floor, err := maxIssuedSeq(ctx, tx, entityID, kind, prefix, seriesYear)
	if err != nil {
		return 0, err
	}
	var next int64
	err = tx.QueryRowContext(ctx, `UPDATE document_series
		SET next_number = (CASE WHEN next_number > ? THEN next_number ELSE ? END) + 1
		WHERE tax_entity_id = ? AND kind = ? AND prefix = ? AND fiscal_year = ? RETURNING next_number - 1`,
		floor, floor+1, entityID, kind, prefix, seriesYear).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errors.New("store: document series vanished")
	}
	return next, err
}

// DocumentSeriesState returns the number the series takes next and the highest
// one it has issued (0 for none). Under LockDocumentSeries it is exact.
func DocumentSeriesState(ctx context.Context, q Queryer, entityID, kind, prefix, seriesYear string) (next, issued int64, err error) {
	if issued, err = maxIssuedSeq(ctx, q, entityID, kind, prefix, seriesYear); err != nil {
		return 0, 0, err
	}
	err = q.QueryRowContext(ctx, `SELECT next_number FROM document_series
		WHERE tax_entity_id = ? AND kind = ? AND prefix = ? AND fiscal_year = ?`, entityID, kind, prefix, seriesYear).Scan(&next)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}
	return max(next, issued+1), issued, nil
}

// SetNextDocumentNumber makes next the number the series takes next. The
// caller holds the series lock and has checked next against its state.
func SetNextDocumentNumber(ctx context.Context, tx Tx, entityID, kind, prefix, seriesYear string, next int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE document_series SET next_number = ?
		WHERE tax_entity_id = ? AND kind = ? AND prefix = ? AND fiscal_year = ?`, next, entityID, kind, prefix, seriesYear)
	return err
}

// maxIssuedSeq is the highest seq among the documents of a series, 0 for none.
func maxIssuedSeq(ctx context.Context, q Queryer, entityID, kind, prefix, seriesYear string) (int64, error) {
	table := "invoices"
	if kind == "credit_note" {
		table = "credit_notes"
	}
	query := `SELECT COALESCE(MAX(seq), 0) FROM ` + table + ` WHERE tax_entity_id = ? AND series_prefix = ?`
	args := []any{entityID, prefix}
	if seriesYear != "" {
		query += ` AND fiscal_year = ?`
		args = append(args, seriesYear)
	}
	var n int64
	err := q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// LockDocumentSeries creates the series if needed and locks its row until the
// transaction ends (FOR UPDATE on Postgres; SQLite has a single writer), so a
// caller can read the series' state and then take a number atomically.
func LockDocumentSeries(ctx context.Context, tx Tx, entityID, kind, prefix, seriesYear string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_series (tax_entity_id, kind, prefix, fiscal_year, next_number)
		VALUES (?, ?, ?, ?, 1) ON CONFLICT DO NOTHING`, entityID, kind, prefix, seriesYear); err != nil {
		return err
	}
	var next int64
	return tx.QueryRowContext(ctx, `SELECT next_number FROM document_series
		WHERE tax_entity_id = ? AND kind = ? AND prefix = ? AND fiscal_year = ?`+tx.Dialect().ForUpdate(),
		entityID, kind, prefix, seriesYear).Scan(&next)
}

// FXRate is a row of fx_rates; Rate is a decimal string (INR per 1 unit).
type FXRate struct {
	OrgID, Currency, Date, Rate, Source string
}

// UpsertFXRate stores the rate for a currency and IST calendar date (YYYY-MM-DD).
func UpsertFXRate(ctx context.Context, tx Tx, r FXRate, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO fx_rates (org_id, currency, rate_date, rate_to_inr, source, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (org_id, currency, rate_date) DO UPDATE SET rate_to_inr = excluded.rate_to_inr, source = excluded.source`,
		r.OrgID, r.Currency, r.Date, r.Rate, r.Source, ms(now))
	return err
}

// GetFXRate loads the rate for a currency and date; ErrNotFound when none.
func GetFXRate(ctx context.Context, q Queryer, orgID, currency, date string) (FXRate, error) {
	r := FXRate{OrgID: orgID, Currency: currency, Date: date}
	err := q.QueryRowContext(ctx, `SELECT rate_to_inr, source FROM fx_rates WHERE org_id = ? AND currency = ? AND rate_date = ?`,
		orgID, currency, date).Scan(&r.Rate, &r.Source)
	if err != nil {
		return FXRate{}, notFound(err)
	}
	return r, nil
}

// FXRateOnOrBefore loads the rate of the given date, else the latest one dated
// before it; the returned Date is the date the rate was published for.
// ErrNotFound when there is none.
func FXRateOnOrBefore(ctx context.Context, q Queryer, orgID, currency, date string) (FXRate, error) {
	r := FXRate{OrgID: orgID, Currency: currency}
	err := q.QueryRowContext(ctx, `SELECT rate_date, rate_to_inr, source FROM fx_rates
		WHERE org_id = ? AND currency = ? AND rate_date <= ? ORDER BY rate_date DESC LIMIT 1`,
		orgID, currency, date).Scan(&r.Date, &r.Rate, &r.Source)
	if err != nil {
		return FXRate{}, notFound(err)
	}
	return r, nil
}

// HasFXRateAfter reports whether a rate of the currency is dated after date.
func HasFXRateAfter(ctx context.Context, q Queryer, orgID, currency, date string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM fx_rates
		WHERE org_id = ? AND currency = ? AND rate_date > ? LIMIT 1) t`, orgID, currency, date).Scan(&n)
	return n > 0, err
}

// NewestFXRateDate is the date of the newest stored rate from source; ok is
// false when there is none.
func NewestFXRateDate(ctx context.Context, q Queryer, orgID, source string) (date string, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT rate_date FROM fx_rates WHERE org_id = ? AND source = ?
		ORDER BY rate_date DESC LIMIT 1`, orgID, source).Scan(&date)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return date, err == nil, err
}

// LiveInvoiceCurrencies lists the foreign currencies the org has live invoices in.
func LiveInvoiceCurrencies(ctx context.Context, q Queryer, orgID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT currency FROM invoices
		WHERE org_id = ? AND mode = 'live' AND currency <> 'INR' ORDER BY currency`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EntityDSC is the digital signature certificate of a tax entity. Enc is the
// PKCS#12 file and its password, sealed by the caller; the rest is readable.
type EntityDSC struct {
	Enc                  []byte
	Subject, Fingerprint string
	NotAfter, UploadedAt time.Time
}

// SetTaxEntityDSC stores (or replaces) the entity's DSC; ErrNotFound for an unknown entity.
func SetTaxEntityDSC(ctx context.Context, tx Tx, entityID string, d EntityDSC, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE tax_entities SET dsc_enc = ?, dsc_subject = ?, dsc_fingerprint = ?, dsc_not_after = ?,
		dsc_uploaded_at = ?, updated_at = ? WHERE id = ?`, d.Enc, d.Subject, d.Fingerprint, ms(d.NotAfter), ms(d.UploadedAt), ms(now), entityID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearTaxEntityDSC removes the entity's DSC; ErrNotFound for an unknown entity.
func ClearTaxEntityDSC(ctx context.Context, tx Tx, entityID string, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE tax_entities SET dsc_enc = NULL, dsc_subject = '', dsc_fingerprint = '', dsc_not_after = NULL,
		dsc_uploaded_at = NULL, updated_at = ? WHERE id = ?`, ms(now), entityID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetTaxEntityDSC loads the entity's DSC; ok is false when it has none.
func GetTaxEntityDSC(ctx context.Context, q Queryer, entityID string) (d EntityDSC, ok bool, err error) {
	var notAfter, uploaded int64
	err = q.QueryRowContext(ctx, `SELECT dsc_enc, dsc_subject, dsc_fingerprint, COALESCE(dsc_not_after,0), COALESCE(dsc_uploaded_at,0)
		FROM tax_entities WHERE id = ?`, entityID).Scan(&d.Enc, &d.Subject, &d.Fingerprint, &notAfter, &uploaded)
	if err != nil {
		return EntityDSC{}, false, notFound(err)
	}
	if len(d.Enc) == 0 {
		return EntityDSC{}, false, nil
	}
	d.NotAfter, d.UploadedAt = fromMSZero(notAfter), fromMSZero(uploaded)
	return d, true, nil
}

// TaxEntityIDsOfApps lists the distinct tax entities the app tax profiles of
// the given apps point at.
func TaxEntityIDsOfApps(ctx context.Context, q Queryer, appIDs []string) ([]string, error) {
	if len(appIDs) == 0 {
		return nil, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(appIDs)), ",")
	args := make([]any, len(appIDs))
	for i, id := range appIDs {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT tax_entity_id FROM app_tax_profiles WHERE app_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
