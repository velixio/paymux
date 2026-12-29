package invoice_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func plainSeries(ent *store.TaxEntity, _ *store.AppTaxProfile) {
	ent.InvoicePrefix, ent.CreditNotePrefix = "ABC", "ABCCN"
	ent.NumberFormat, ent.SeriesReset = "{prefix}-{seq:4}", store.SeriesResetNever
}

// One running series for the whole entity: every app without its own prefix
// draws from it, and it does not restart on 1 April.
func TestEntityWideRunningSeries(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, plainSeries)
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertApp(ctx, tx, store.App{ID: "app_2", OrgID: store.DefaultOrgID, Name: "Other", Slug: "other",
				DefaultReturnURL: "https://other.example.com/return", CreatedAt: e.now}); err != nil {
				return err
			}
			return store.UpsertAppTaxProfile(ctx, tx, store.AppTaxProfile{AppID: "app_2", TaxEntityID: "te_1", IssueInvoices: true,
				SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true}, e.now)
		})
		if err != nil {
			t.Fatal(err)
		}
		e.setNow(time.Date(2027, 3, 31, 18, 29, 59, 0, time.UTC)) // last second of 2026-27 IST
		p1, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		e.scope = core.Scope{AppID: "app_2", Mode: "live"}
		p2, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		e.setNow(time.Date(2027, 3, 31, 18, 30, 0, 0, time.UTC)) // 1 April 2027 IST
		p3, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		e.scope = core.Scope{AppID: "app_1", Mode: "live"}
		p4, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		got := []string{only(t, e, p1.ID).Number, only(t, e, p2.ID).Number, only(t, e, p3.ID).Number, only(t, e, p4.ID).Number}
		if want := []string{"ABC-0001", "ABC-0002", "ABC-0003", "ABC-0004"}; !slices.Equal(got, want) {
			t.Errorf("numbers = %v want %v", got, want)
		}
		if fy := only(t, e, p3.ID).FiscalYear; fy != "2728" {
			t.Errorf("fiscal year of the April invoice = %s", fy)
		}
		e.refund(p4, 11800)
		if cns := e.creditNotes(p4.ID); len(cns) != 1 || cns[0].Number != "ABCCN-0001" {
			t.Errorf("credit notes = %+v", cns)
		}
	})
}

// Changing the format or the reset policy continues the count of the prefix:
// no number is reused.
func TestChangingTheNumberingContinuesTheCount(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		p1, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		p2, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		ent, err := e.inv.FindTaxEntity(ctx, "te_1")
		if err != nil {
			t.Fatal(err)
		}
		in := invoice.TaxEntityInput{LegalName: ent.LegalName, GSTIN: ent.GSTIN, Address: ent.Address, InvoicePrefix: "INV", CreditNotePrefix: "CN",
			NumberFormat: "{prefix}-{seq:4}", SeriesReset: store.SeriesResetNever}
		if _, err := e.inv.UpdateTaxEntity(ctx, operator, "te_1", in); err != nil {
			t.Fatal(err)
		}
		p3, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		// and back to a yearly reset: the year's series is behind the running one
		in.SeriesReset = store.SeriesResetFiscalYear
		if _, err := e.inv.UpdateTaxEntity(ctx, operator, "te_1", in); err != nil {
			t.Fatal(err)
		}
		p4, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		got := []string{only(t, e, p1.ID).Number, only(t, e, p2.ID).Number, only(t, e, p3.ID).Number, only(t, e, p4.ID).Number}
		if want := []string{"INV/2627/000001", "INV/2627/000002", "INV-0003", "INV-0004"}; !slices.Equal(got, want) {
			t.Errorf("numbers = %v want %v", got, want)
		}
	})
}

func TestNumberFormatValidation(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		// The app's own prefix fits {prefix}-{seq:4} but not the default format.
		e := newEnv(t, db, func(_ *store.TaxEntity, p *store.AppTaxProfile) { p.InvoicePrefix = "LONGP" })
		base := invoice.TaxEntityInput{LegalName: "Acme Notes Pvt Ltd", GSTIN: supplierGSTIN}
		for name, c := range map[string]struct{ format, reset, want string }{
			"unknown token":       {"{prefix}-{year}-{seq}", "", "unknown token"},
			"no sequence":         {"{prefix}-0001", "", "exactly one"},
			"bad reset":           {"{prefix}-{seq:4}", "monthly", "series reset"},
			"too long":            {"{prefix}/{fy}/ABCDEF/{seq:1}", "", "must fit"},
			"app prefix too long": {"{prefix}/{fy}/{seq:6}", "", "an app's invoice prefix \"LONGP\""},
		} {
			in := base
			in.NumberFormat, in.SeriesReset = c.format, c.reset
			if _, err := e.inv.UpdateTaxEntity(ctx, operator, "te_1", in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: err = %v, want %q", name, err, c.want)
			}
		}
		in := base
		in.NumberFormat = "{prefix}-{seq:4}"
		if _, err := e.inv.UpdateTaxEntity(ctx, operator, "te_1", in); err != nil {
			t.Fatal(err)
		}
	})
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		// An app prefix is checked against its entity's format.
		e := newEnv(t, db)
		_, err := e.inv.SetAppTaxProfile(ctx, operator, invoice.AppTaxInput{AppID: "app_1", TaxEntityID: "te_1", IssueInvoices: true,
			GSTRateBP: 1800, InvoicePrefix: "LONGP"})
		if err == nil || !strings.Contains(err.Error(), "number format") {
			t.Errorf("LONGP under the default format: %v", err)
		}
	})
}

// A new entity gets the default format; an existing one keeps its stored
// format when an edit leaves the field blank.
func TestNumberFormatDefaults(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		ent, err := e.inv.AddTaxEntity(ctx, operator, invoice.TaxEntityInput{LegalName: "Other Pvt Ltd", GSTIN: validGSTIN(t, "29AAACB1234C1Z")})
		if err != nil {
			t.Fatal(err)
		}
		if ent.NumberFormat != "{prefix}-{yy}-{seq:4}" {
			t.Errorf("new entity's format = %q", ent.NumberFormat)
		}
		cur, err := e.inv.UpdateTaxEntity(ctx, operator, "te_1", invoice.TaxEntityInput{LegalName: "Acme Notes Pvt Ltd", GSTIN: supplierGSTIN})
		if err != nil {
			t.Fatal(err)
		}
		if cur.NumberFormat != "{prefix}/{fy}/{seq:6}" {
			t.Errorf("format after a blank edit = %q", cur.NumberFormat)
		}
		p, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		if n := only(t, e, p.ID).Number; n != "INV/2627/000001" {
			t.Errorf("number = %s", n)
		}
	})
}

// The year in a number is the financial year's in IST, not the calendar's.
func TestNumberFormatHyphenatedPrefixAcrossApril(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, abcSeries)
		var got []string
		for _, at := range []time.Time{time.Date(2027, 1, 15, 6, 0, 0, 0, time.UTC),
			time.Date(2027, 3, 31, 18, 29, 59, 0, time.UTC), time.Date(2027, 3, 31, 18, 30, 0, 0, time.UTC)} {
			e.setNow(at)
			p, _ := e.pay(11800, "INR", intraB2C, "pa_1")
			got = append(got, only(t, e, p.ID).Number)
		}
		if want := []string{"ABC-INV-27-0001", "ABC-INV-27-0002", "ABC-INV-28-0001"}; !slices.Equal(got, want) {
			t.Errorf("numbers = %v want %v", got, want)
		}
	})
}

func abcSeries(ent *store.TaxEntity, _ *store.AppTaxProfile) {
	ent.InvoicePrefix, ent.CreditNotePrefix = "ABC-INV", "ABC-CN"
	ent.NumberFormat = "{prefix}-{yy}-{seq:4}"
}

// A series already in use elsewhere continues from the number the operator
// sets, for this financial year only.
func TestSetNextNumber(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, abcSeries)
		set := func(n int64) error { return e.inv.SetNextNumber(ctx, operator, "te_1", "invoice", "ABC-INV", n) }
		if err := set(600); err != nil {
			t.Fatal(err)
		}
		if err := set(6); err != nil { // a typo is corrected before anything is issued
			t.Fatal(err)
		}
		var got []string
		for i := 0; i < 2; i++ {
			p, _ := e.pay(11800, "INR", intraB2C, "pa_1")
			got = append(got, only(t, e, p.ID).Number)
		}
		for _, n := range []int64{0, 5, 7, 100000} {
			if err := set(n); !errors.Is(err, invoice.ErrInvalid) {
				t.Errorf("next number %d: %v", n, err)
			}
		}
		e.setNow(time.Date(2027, 3, 31, 18, 30, 0, 0, time.UTC)) // 1 April 2027 IST
		p, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		got = append(got, only(t, e, p.ID).Number)
		if want := []string{"ABC-INV-27-0006", "ABC-INV-27-0007", "ABC-INV-28-0001"}; !slices.Equal(got, want) {
			t.Errorf("numbers = %v want %v", got, want)
		}
		for name, err := range map[string]error{
			"kind":   e.inv.SetNextNumber(ctx, operator, "te_1", "receipt", "ABC-INV", 9),
			"prefix": e.inv.SetNextNumber(ctx, operator, "te_1", "invoice", "NOPE", 9),
			"entity": e.inv.SetNextNumber(ctx, operator, "te_x", "invoice", "ABC-INV", 9),
		} {
			if !errors.Is(err, invoice.ErrInvalid) {
				t.Errorf("unknown %s: %v", name, err)
			}
		}
		var aud []store.AuditRow
		_ = db.Read(ctx, func(q store.Querier) (err error) {
			aud, err = store.ListAudit(ctx, q, store.DefaultOrgID, "tax_series.next_number", 10)
			return
		})
		// Both rows can carry the same millisecond, so their order is not checked.
		if len(aud) != 2 || !slices.ContainsFunc(aud, func(a store.AuditRow) bool {
			return strings.Contains(a.Before, `"next_number":600,`) && strings.Contains(a.After, `"next_number":6,`)
		}) {
			t.Errorf("audit = %+v", aud)
		}
	})
}

func TestSetNextCreditNoteNumber(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, abcSeries)
		if err := e.inv.SetNextNumber(ctx, operator, "te_1", "credit_note", "ABC-CN", 3); err != nil {
			t.Fatal(err)
		}
		p, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		e.refund(p, 11800)
		if n := only(t, e, p.ID).Number; n != "ABC-INV-27-0001" {
			t.Errorf("invoice = %s", n)
		}
		if cns := e.creditNotes(p.ID); len(cns) != 1 || cns[0].Number != "ABC-CN-27-0003" {
			t.Errorf("credit notes = %+v", cns)
		}
	})
}

// A full series never holds a payment or a refund back.
func TestSeriesFull(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, abcSeries)
		for kind, prefix := range map[string]string{"invoice": "ABC-INV", "credit_note": "ABC-CN"} {
			top := int64(99999)
			if kind == "credit_note" {
				top = 999999
			}
			if err := e.inv.SetNextNumber(ctx, operator, "te_1", kind, prefix, top); err != nil {
				t.Fatal(err)
			}
		}
		p1, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		if n := only(t, e, p1.ID).Number; n != "ABC-INV-27-99999" {
			t.Errorf("last number = %s", n)
		}
		p2, _ := e.pay(11800, "INR", intraB2C, "pa_1")
		if p2.Status != "succeeded" || len(e.invoices(p2.ID)) != 0 {
			t.Errorf("payment on a full series: %s, %d invoices", p2.Status, len(e.invoices(p2.ID)))
		}
		if _, err := e.inv.IssueLate(ctx, operator, p2.ID, "", true); err == nil || !strings.Contains(err.Error(), "full") {
			t.Errorf("issue late on a full series: %v", err)
		}
		e.refund(p1, 5900)
		missed := e.refund(p1, 5900)
		if _, err := e.inv.IssueLateCreditNote(ctx, operator, missed.ID, true); err == nil || !strings.Contains(err.Error(), "full") {
			t.Errorf("credit note on a full series: %v", err)
		}
		if cns := e.creditNotes(p1.ID); len(cns) != 1 || cns[0].Number != "ABC-CN-27-999999" {
			t.Errorf("credit notes = %+v", cns)
		}
		e.runJobs()
		kinds := e.alerts.kinds()
		for kind, want := range map[string]int{invoice.AlertSeriesNearlyFull: 2, invoice.AlertSeriesFull: 2} {
			n := 0
			for _, k := range kinds {
				if k == kind {
					n++
				}
			}
			if n != want {
				t.Errorf("%s raised %d times, want %d (%v)", kind, n, want, kinds)
			}
		}

		// With room again, both missed documents can be issued.
		ent, err := e.inv.FindTaxEntity(ctx, "te_1")
		if err != nil {
			t.Fatal(err)
		}
		err = db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE tax_entities SET invoice_prefix = 'NEW', credit_note_prefix = 'NC' WHERE id = ?", ent.ID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if r, err := e.inv.IssueLate(ctx, operator, p2.ID, "", true); err != nil || r.Number != "NEW-27-0001" {
			t.Errorf("late invoice %q, %v", r.Number, err)
		}
		for _, apply := range []bool{false, true} { // the dry run shows the number and writes nothing
			if r, err := e.inv.IssueLateCreditNote(ctx, operator, missed.ID, apply); err != nil || r.Number != "NC-27-0001" || r.Amount != "59.00" {
				t.Errorf("late credit note (apply %v) %+v, %v", apply, r, err)
			}
			if n := len(e.creditNotes(p1.ID)); (n == 2) != apply {
				t.Errorf("apply %v: %d credit notes", apply, n)
			}
		}
		if _, err := e.inv.IssueLateCreditNote(ctx, operator, missed.ID, true); err == nil || !strings.Contains(err.Error(), "NC-27-0001") {
			t.Errorf("a second time: %v", err)
		}
	})
}
