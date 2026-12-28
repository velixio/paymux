package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Customer is a row of customers.
type Customer struct {
	ID, OrgID, AppID, Mode, ExternalRef, Name, Email, Phone string
	Billing                                                 Billing
	CreatedAt                                               time.Time
	// BlockedAt is when the customer was blocked from paying; zero when not.
	BlockedAt     time.Time
	BlockedReason string
	// Managed customers are the ones an operator keeps to send invoices to:
	// the bank account they usually pay into, the days they have to pay, and
	// whether they may pay online instead. SetCustomerTerms stores these.
	Managed       bool
	BankAccountID string
	DueDays       int
	PayOnline     bool
}

// Billing holds the customer's billing details.
type Billing struct {
	LegalName, GSTIN, Line1, Line2, City, StateCode, PostalCode, Country string
}

// UpsertCustomer inserts c, or, when c.ExternalRef is set and a customer with
// that reference exists in the app and mode, updates it. It returns the id of
// the stored customer.
func UpsertCustomer(ctx context.Context, tx Tx, c Customer, now time.Time) (string, error) {
	if c.ExternalRef != "" {
		var id string
		err := tx.QueryRowContext(ctx, "SELECT id FROM customers WHERE app_id = ? AND mode = ? AND external_ref = ?",
			c.AppID, c.Mode, c.ExternalRef).Scan(&id)
		switch {
		case err == nil:
			_, err = tx.ExecContext(ctx, `UPDATE customers SET name = ?, email = ?, phone = ?, billing_legal_name = ?,
				billing_gstin = ?, billing_line1 = ?, billing_line2 = ?, billing_city = ?, billing_state_code = ?,
				billing_postal_code = ?, billing_country = ?, updated_at = ? WHERE id = ?`,
				nullIfEmpty(c.Name), nullIfEmpty(c.Email), nullIfEmpty(c.Phone), nullIfEmpty(c.Billing.LegalName),
				nullIfEmpty(c.Billing.GSTIN), nullIfEmpty(c.Billing.Line1), nullIfEmpty(c.Billing.Line2),
				nullIfEmpty(c.Billing.City), nullIfEmpty(c.Billing.StateCode), nullIfEmpty(c.Billing.PostalCode),
				nullIfEmpty(c.Billing.Country), ms(now), id)
			return id, err
		case notFound(err) != ErrNotFound:
			return "", err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO customers (id, org_id, app_id, mode, external_ref, name, email, phone,
		billing_legal_name, billing_gstin, billing_line1, billing_line2, billing_city, billing_state_code,
		billing_postal_code, billing_country, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.OrgID, c.AppID, c.Mode, nullIfEmpty(c.ExternalRef), nullIfEmpty(c.Name), nullIfEmpty(c.Email),
		nullIfEmpty(c.Phone), nullIfEmpty(c.Billing.LegalName), nullIfEmpty(c.Billing.GSTIN),
		nullIfEmpty(c.Billing.Line1), nullIfEmpty(c.Billing.Line2), nullIfEmpty(c.Billing.City),
		nullIfEmpty(c.Billing.StateCode), nullIfEmpty(c.Billing.PostalCode), nullIfEmpty(c.Billing.Country),
		ms(now), ms(now))
	return c.ID, err
}

const customerCols = `id, org_id, app_id, mode, COALESCE(external_ref,''), COALESCE(name,''),
	COALESCE(email,''), COALESCE(phone,''), COALESCE(billing_legal_name,''), COALESCE(billing_gstin,''),
	COALESCE(billing_line1,''), COALESCE(billing_line2,''), COALESCE(billing_city,''),
	COALESCE(billing_state_code,''), COALESCE(billing_postal_code,''), COALESCE(billing_country,''), created_at,
	COALESCE(blocked_at,0), COALESCE(blocked_reason,''), managed, bank_account_id, due_days, pay_online`

func scanCustomer(row interface{ Scan(...any) error }) (Customer, error) {
	var c Customer
	var created, blocked int64
	var managed, online int
	err := row.Scan(&c.ID, &c.OrgID, &c.AppID, &c.Mode, &c.ExternalRef, &c.Name, &c.Email, &c.Phone, &c.Billing.LegalName,
		&c.Billing.GSTIN, &c.Billing.Line1, &c.Billing.Line2, &c.Billing.City, &c.Billing.StateCode,
		&c.Billing.PostalCode, &c.Billing.Country, &created, &blocked, &c.BlockedReason, &managed, &c.BankAccountID, &c.DueDays, &online)
	if err != nil {
		return Customer{}, notFound(err)
	}
	c.CreatedAt, c.Managed, c.PayOnline = fromMS(created), managed == 1, online == 1
	if blocked != 0 {
		c.BlockedAt = fromMS(blocked)
	}
	return c, nil
}

// GetCustomer loads a customer by id.
func GetCustomer(ctx context.Context, q Queryer, id string) (Customer, error) {
	return scanCustomer(q.QueryRowContext(ctx, "SELECT "+customerCols+" FROM customers WHERE id = ?", id))
}

// SetCustomerTerms makes c a managed customer with its bank account and terms.
func SetCustomerTerms(ctx context.Context, tx Tx, c Customer, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE customers SET managed = 1, bank_account_id = ?, due_days = ?, pay_online = ?, updated_at = ? WHERE id = ?`,
		c.BankAccountID, c.DueDays, boolInt(c.PayOnline), ms(now), c.ID)
	return err
}

// ManagedCustomers lists the managed customers of an app and mode by name.
func ManagedCustomers(ctx context.Context, q Queryer, appID, mode string) ([]Customer, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+customerCols+" FROM customers WHERE app_id = ? AND mode = ? AND managed = 1 ORDER BY name, id", appID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Customer
	for rows.Next() {
		c, err := scanCustomer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetCustomerBlock blocks the customer from paying (reason set) or unblocks
// them (reason empty). It reports whether the stored state changed.
func SetCustomerBlock(ctx context.Context, tx Tx, id, reason string, now time.Time) (bool, error) {
	var res sql.Result
	var err error
	if reason == "" {
		res, err = tx.ExecContext(ctx, `UPDATE customers SET blocked_at = NULL, blocked_reason = NULL, updated_at = ?
			WHERE id = ? AND blocked_at IS NOT NULL`, ms(now), id)
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE customers SET blocked_at = ?, blocked_reason = ?, updated_at = ?
			WHERE id = ? AND blocked_at IS NULL`, ms(now), reason, ms(now), id)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ProviderAccount is a row of provider_accounts (config is opaque here).
type ProviderAccount struct {
	ID, OrgID, Mode, Connector, Name, Status string
	ConfigEnc                                []byte
	StatementDescriptor, ProviderGSTIN       string
	AcceptedCurrencies, EnabledPurposes      []string
	// MerchantOfRecord says the provider sells as merchant of record for this
	// account, as its live connector reported when the account was created.
	MerchantOfRecord bool
	// HoldAll is the operator's wish that the provider holds every new payment
	// for Paymux's decision (connector.HoldManager).
	HoldAll bool
	// NotMerchantOfRecord is the operator's override: the provider is not
	// merchant of record on this account, so Paymux issues the GST invoices.
	NotMerchantOfRecord bool
	CreatedAt           time.Time
}

// InsertProviderAccount inserts pa. Nil currency or purpose lists store [] and
// ["one_time"].
func InsertProviderAccount(ctx context.Context, tx Tx, pa ProviderAccount) error {
	cur, _ := json.Marshal(nonNilSlice(pa.AcceptedCurrencies))
	purposes := pa.EnabledPurposes
	if purposes == nil {
		purposes = []string{"one_time"}
	}
	pur, _ := json.Marshal(purposes)
	_, err := tx.ExecContext(ctx, `INSERT INTO provider_accounts (id, org_id, mode, connector, name, config_enc, status,
		statement_descriptor, provider_gstin, accepted_currencies, enabled_purposes, merchant_of_record, not_merchant_of_record, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, pa.ID, pa.OrgID, pa.Mode, pa.Connector, pa.Name, pa.ConfigEnc,
		pa.Status, nullIfEmpty(pa.StatementDescriptor), nullIfEmpty(pa.ProviderGSTIN), string(cur), string(pur),
		boolInt(pa.MerchantOfRecord), boolInt(pa.NotMerchantOfRecord), ms(pa.CreatedAt), ms(pa.CreatedAt))
	return err
}

const providerAccountCols = `id, org_id, mode, connector, name, config_enc, status, COALESCE(statement_descriptor,''),
	COALESCE(provider_gstin,''), accepted_currencies, enabled_purposes, merchant_of_record, hold_all, not_merchant_of_record, created_at`

func scanProviderAccount(row interface{ Scan(...any) error }) (ProviderAccount, error) {
	var pa ProviderAccount
	var cur, pur string
	var created int64
	var mor, hold, notMoR int
	err := row.Scan(&pa.ID, &pa.OrgID, &pa.Mode, &pa.Connector, &pa.Name, &pa.ConfigEnc, &pa.Status,
		&pa.StatementDescriptor, &pa.ProviderGSTIN, &cur, &pur, &mor, &hold, &notMoR, &created)
	if err != nil {
		return ProviderAccount{}, notFound(err)
	}
	pa.MerchantOfRecord = mor == 1
	pa.HoldAll = hold == 1
	pa.NotMerchantOfRecord = notMoR == 1
	if err := json.Unmarshal([]byte(cur), &pa.AcceptedCurrencies); err != nil {
		return ProviderAccount{}, err
	}
	if err := json.Unmarshal([]byte(pur), &pa.EnabledPurposes); err != nil {
		return ProviderAccount{}, err
	}
	pa.CreatedAt = fromMS(created)
	return pa, nil
}

// GetProviderAccount loads a provider account by id.
func GetProviderAccount(ctx context.Context, q Queryer, id string) (ProviderAccount, error) {
	return scanProviderAccount(q.QueryRowContext(ctx, "SELECT "+providerAccountCols+" FROM provider_accounts WHERE id = ?", id))
}

// UpdateProviderAccount writes the mutable fields of pa (config included).
func UpdateProviderAccount(ctx context.Context, tx Tx, pa ProviderAccount, now time.Time) error {
	cur, _ := json.Marshal(nonNilSlice(pa.AcceptedCurrencies))
	pur, _ := json.Marshal(nonNilSlice(pa.EnabledPurposes))
	res, err := tx.ExecContext(ctx, `UPDATE provider_accounts SET name = ?, config_enc = ?, status = ?,
		statement_descriptor = ?, provider_gstin = ?, accepted_currencies = ?, enabled_purposes = ?, updated_at = ?
		WHERE id = ?`, pa.Name, pa.ConfigEnc, pa.Status, nullIfEmpty(pa.StatementDescriptor), nullIfEmpty(pa.ProviderGSTIN),
		string(cur), string(pur), ms(now), pa.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// LinkAppProviderAccount lets an app use a provider account. Repeats are no-ops.
func LinkAppProviderAccount(ctx context.Context, tx Tx, appID, providerAccountID string) error {
	if err := requireAccountAppMode(ctx, tx, appID, providerAccountID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_provider_accounts (app_id, provider_account_id) VALUES (?, ?)
		ON CONFLICT (app_id, provider_account_id) DO NOTHING`, appID, providerAccountID)
	return err
}

// ListAppProviderAccounts returns the accounts an app may use in one mode.
func ListAppProviderAccounts(ctx context.Context, q Queryer, appID, mode string) ([]ProviderAccount, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+providerAccountCols+` FROM provider_accounts
		WHERE mode = ? AND id IN (SELECT provider_account_id FROM app_provider_accounts WHERE app_id = ?) ORDER BY id`, mode, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderAccount
	for rows.Next() {
		pa, err := scanProviderAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pa)
	}
	return out, rows.Err()
}

// ListEveryProviderAccount returns all provider accounts of all orgs, config
// included (encrypted). It exists for start-up work that needs every secret.
func ListEveryProviderAccount(ctx context.Context, q Queryer) ([]ProviderAccount, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+providerAccountCols+` FROM provider_accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderAccount
	for rows.Next() {
		pa, err := scanProviderAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pa)
	}
	return out, rows.Err()
}

// UpdateCustomer writes all mutable fields of c.
func UpdateCustomer(ctx context.Context, tx Tx, c Customer, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE customers SET name = ?, email = ?, phone = ?, billing_legal_name = ?,
		billing_gstin = ?, billing_line1 = ?, billing_line2 = ?, billing_city = ?, billing_state_code = ?,
		billing_postal_code = ?, billing_country = ?, updated_at = ? WHERE id = ?`,
		nullIfEmpty(c.Name), nullIfEmpty(c.Email), nullIfEmpty(c.Phone), nullIfEmpty(c.Billing.LegalName),
		nullIfEmpty(c.Billing.GSTIN), nullIfEmpty(c.Billing.Line1), nullIfEmpty(c.Billing.Line2),
		nullIfEmpty(c.Billing.City), nullIfEmpty(c.Billing.StateCode), nullIfEmpty(c.Billing.PostalCode),
		nullIfEmpty(c.Billing.Country), ms(now), c.ID)
	return err
}

// SetProviderAccountHold records whether the provider account should hold
// every new payment for Paymux's decision.
func SetProviderAccountHold(ctx context.Context, tx Tx, id string, on bool, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE provider_accounts SET hold_all = ?, updated_at = ? WHERE id = ?`, boolInt(on), ms(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// SetProviderAccountNotMoR records whether the provider is not merchant of
// record on the account, so Paymux issues GST invoices for its payments.
func SetProviderAccountNotMoR(ctx context.Context, tx Tx, id string, on bool, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE provider_accounts SET not_merchant_of_record = ?, updated_at = ? WHERE id = ?`, boolInt(on), ms(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// requireAccountAppMode returns ErrModeMismatch when provider account
// accountID and app appID both exist and are of different modes.
func requireAccountAppMode(ctx context.Context, q Queryer, appID, accountID string) error {
	var mode string
	if err := q.QueryRowContext(ctx, "SELECT mode FROM provider_accounts WHERE id = ?", accountID).Scan(&mode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return requireAppMode(ctx, q, appID, mode)
}
