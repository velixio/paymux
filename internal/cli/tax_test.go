package cli

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

// checksum completes a 14-character GSTIN prefix with its check character.
func checksum(t *testing.T, prefix14 string) byte {
	t.Helper()
	for _, c := range "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		if tax.ValidGSTIN(prefix14+string(c)) == nil {
			return byte(c)
		}
	}
	t.Fatalf("no checksum for %s", prefix14)
	return 0
}

const cliGSTIN = "27AAPFU0939F1ZV"

func TestTaxEntityAndAppTaxCommands(t *testing.T) {
	dir := t.TempDir()
	if code, _, errs := runIn(dir, "app", "create", "--name", "Acme Notes", "--slug", "an"); code != 0 {
		t.Fatalf("app create: %d %s", code, errs)
	}
	code, out, errs := runIn(dir, "tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "Acme Notes Pvt Ltd", "--state", "27",
		"--lut", "AD270226000001A", "--lut-from", "2026-04-01", "--lut-to", "2027-03-31", "--signatory", "A. Signatory")
	if code != 0 || !strings.Contains(out, "created tax entity te_") || !strings.Contains(out, cliGSTIN) {
		t.Fatalf("tax-entity add: %d out=%q err=%q", code, out, errs)
	}
	// The same GSTIN twice is refused.
	if code, _, errs := runIn(dir, "tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "Again"); code != 2 || !strings.Contains(errs, "already exists") {
		t.Errorf("duplicate: %d %q", code, errs)
	}

	code, out, errs = runIn(dir, "app", "tax", "--app", "an", "--tax-entity", cliGSTIN, "--sac", "998315", "--rate", "1800", "--inclusive")
	if code != 0 || !strings.Contains(out, "SAC 998315") || !strings.Contains(out, "inclusive=true") {
		t.Fatalf("app tax: %d out=%q err=%q", code, out, errs)
	}

	ctx := context.Background()
	readDB(t, dir, func(q store.Querier) {
		e, err := store.FindTaxEntityByGSTIN(ctx, q, store.DefaultOrgID, cliGSTIN)
		if err != nil || e.LUTNumber != "AD270226000001A" || e.LUTValidTo.IsZero() || e.PAN != "AAPFU0939F" || e.StateCode != "27" ||
			e.InvoicePrefix != "INV" || e.SignatoryName != "A. Signatory" {
			t.Errorf("entity = %+v err=%v", e, err)
		}
		app, _ := store.GetAppBySlug(ctx, q, store.DefaultOrgID, "an")
		p, err := store.GetAppTaxProfile(ctx, q, app.ID)
		if err != nil || p.TaxEntityID != e.ID || !p.IssueInvoices || p.SACCode != "998315" || p.GSTRateBP != 1800 || !p.PricesIncludeTax {
			t.Errorf("profile = %+v err=%v", p, err)
		}
	})

	// Exclusive pricing and a re-run replaces the profile.
	if code, _, errs := runIn(dir, "app", "tax", "--app", "an", "--tax-entity", cliGSTIN, "--rate", "500", "--inclusive=false"); code != 0 {
		t.Fatalf("app tax again: %d %s", code, errs)
	}
	readDB(t, dir, func(q store.Querier) {
		app, _ := store.GetAppBySlug(ctx, q, store.DefaultOrgID, "an")
		if p, _ := store.GetAppTaxProfile(ctx, q, app.ID); p.PricesIncludeTax || p.GSTRateBP != 500 {
			t.Errorf("profile = %+v", p)
		}
	})
}

func TestTaxCommandsRejectBadInput(t *testing.T) {
	dir := t.TempDir()
	runIn(dir, "app", "create", "--name", "A", "--slug", "a")
	runIn(dir, "tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "X")
	cases := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"bad GSTIN", []string{"tax-entity", "add", "--gstin", "27AAPFU0939F1ZW", "--legal-name", "X"}, 2, "GSTIN"},
		{"state mismatch", []string{"tax-entity", "add", "--gstin", "29ABCDE1234F1Z" + string(checksum(t, "29ABCDE1234F1Z")), "--legal-name", "X", "--state", "27"}, 2, "does not match"},
		{"long prefix", []string{"tax-entity", "add", "--gstin", "07ZZZZZ9999Z9Z" + string(checksum(t, "07ZZZZZ9999Z9Z")), "--legal-name", "X", "--invoice-prefix", "TOOLONGXY"}, 2, "prefix"},
		{"partial LUT", []string{"tax-entity", "add", "--gstin", "07ZZZZZ9999Z9Z" + string(checksum(t, "07ZZZZZ9999Z9Z")), "--legal-name", "X", "--lut", "N"}, 2, "LUT"},
		{"bad date", []string{"tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "X", "--lut-from", "17/10/2026"}, 2, "YYYY-MM-DD"},
		{"missing flags", []string{"tax-entity", "add", "--gstin", cliGSTIN}, 2, "usage"},
		{"bad sac", []string{"app", "tax", "--app", "a", "--tax-entity", cliGSTIN, "--sac", "12"}, 2, "SAC"},
		{"bad rate", []string{"app", "tax", "--app", "a", "--tax-entity", cliGSTIN, "--rate", "9999"}, 2, "rate"},
		{"unknown app", []string{"app", "tax", "--app", "nope", "--tax-entity", cliGSTIN}, 2, "no app"},
		{"unknown entity", []string{"app", "tax", "--app", "a", "--tax-entity", "29ZZZZZ0000Z1Z0"}, 2, "no tax entity"},
		{"report bad month", []string{"report", "gst", "--entity", cliGSTIN, "--month", "oct", "--out", t.TempDir()}, 2, "YYYY-MM"},
		{"report usage", []string{"report", "gst"}, 2, "usage"},
		{"backfill usage", []string{"tax", "backfill-invoices"}, 2, "usage"},
		{"backfill bad date", []string{"tax", "backfill-invoices", "--from", "1/10/2026"}, 2, "YYYY-MM-DD"},
		{"backfill bad end", []string{"tax", "backfill-invoices", "--from", "2026-10-01", "--to", "31/10/2026"}, 2, "YYYY-MM-DD"},
		{"backfill end before start", []string{"tax", "backfill-invoices", "--from", "2026-10-02", "--to", "2026-10-01"}, 2, "before"},
		{"issue-invoice usage", []string{"tax", "issue-invoice"}, 2, "usage"},
		{"issue-invoice unknown payment", []string{"tax", "issue-invoice", "--payment", "pay_nope"}, 2, "no payment"},
		{"issue-invoice bad country", []string{"tax", "issue-invoice", "--payment", "pay_nope", "--country", "USA"}, 2, "two-letter"},
		{"issue-credit-note usage", []string{"tax", "issue-credit-note"}, 2, "usage"},
		{"issue-credit-note unknown refund", []string{"tax", "issue-credit-note", "--refund", "ref_nope"}, 2, "no refund"},
		{"set-next usage", []string{"tax", "set-next", "--entity", cliGSTIN, "--next", "6"}, 2, "usage"},
		{"set-next bad kind", []string{"tax", "set-next", "--entity", cliGSTIN, "--kind", "receipt", "--next", "6"}, 2, "series kind"},
		{"set-next unknown entity", []string{"tax", "set-next", "--entity", "29ZZZZZ0000Z1Z0", "--kind", "invoice", "--next", "6"}, 2, "no tax entity"},
		{"fx import usage", []string{"tax", "fx", "import"}, 2, "usage"},
		{"fx import missing file", []string{"tax", "fx", "import", "/nonexistent/rates.csv"}, 1, "no such file"},
		{"tax unknown", []string{"tax", "nope"}, 2, "usage"},
		{"fx bad rate", []string{"fx", "set", "--currency", "USD", "--date", "2026-10-17", "--rate", "-1"}, 2, "rate"},
		{"fx inr", []string{"fx", "set", "--currency", "INR", "--date", "2026-10-17", "--rate", "1"}, 2, "foreign"},
	}
	for _, c := range cases {
		code, _, errs := runIn(dir, c.args...)
		if code != c.code || !strings.Contains(errs, c.want) {
			t.Errorf("%s: code=%d stderr=%q, want %d containing %q", c.name, code, errs, c.code, c.want)
		}
	}
}

func TestReportGSTAndFXSetWriteOutput(t *testing.T) {
	dir := t.TempDir()
	runIn(dir, "tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "X")
	if code, out, errs := runIn(dir, "fx", "set", "--currency", "USD", "--date", "2026-10-17", "--rate", "83.2500"); code != 0 || !strings.Contains(out, "83.2500") {
		t.Fatalf("fx set: %d %q %q", code, out, errs)
	}
	out := filepath.Join(t.TempDir(), "reports")
	code, stdout, errs := runIn(dir, "report", "gst", "--entity", cliGSTIN, "--month", "2026-10", "--out", out)
	if code != 0 {
		t.Fatalf("report: %d %s", code, errs)
	}
	for _, f := range []string{"sales_register.csv", "b2b.csv", "b2cl.csv", "b2cs.csv", "exp.csv", "cdnr.csv", "cdnur.csv", "sac_summary.csv", "documents_issued.csv", "exceptions.csv"} {
		b, err := os.ReadFile(filepath.Join(out, f))
		if err != nil || !strings.Contains(string(b), ",") {
			t.Errorf("%s: %v", f, err)
		}
		if !strings.Contains(stdout, f) {
			t.Errorf("stdout does not list %s", f)
		}
	}
}

// readDB opens the data dir's store just for fn, so the CLI can take the
// SQLite lock between calls.
func readDB(t *testing.T, dir string, fn func(q store.Querier)) {
	t.Helper()
	db, err := store.Open(context.Background(), "", dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_ = db.Read(context.Background(), func(q store.Querier) error { fn(q); return nil })
}

// The backfill is a dry run unless --apply is given; both print the reminder
// to keep live issuance off, and an empty database has nothing to issue.
func TestTaxBackfillInvoicesCommand(t *testing.T) {
	dir := t.TempDir()
	for _, apply := range []bool{false, true} {
		args := []string{"tax", "backfill-invoices", "--from", "2026-10-01"}
		if apply {
			args = append(args, "--apply")
		}
		code, out, errs := runIn(dir, args...)
		if code != 0 || !strings.Contains(out, "issuance switched off") || !strings.Contains(out, "0 invoices") {
			t.Fatalf("apply=%t: %d out=%q err=%q", apply, code, out, errs)
		}
		if got := strings.Contains(out, "dry run"); got == apply {
			t.Errorf("apply=%t: dry-run notice = %t", apply, got)
		}
	}
}

func TestTaxFXImportCommand(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(t.TempDir(), "rates.csv")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("date,currency,rate\n2026-10-01,USD,88.1000\n2026-10-02,USD,88.2000\n")
	code, out, errs := runIn(dir, "tax", "fx", "import", file)
	if code != 0 || !strings.Contains(out, "stored 2 FBIL rates") {
		t.Fatalf("import: %d out=%q err=%q", code, out, errs)
	}
	readDB(t, dir, func(q store.Querier) {
		r, err := store.GetFXRate(context.Background(), q, store.DefaultOrgID, "USD", "2026-10-02")
		if err != nil || r.Rate != "88.2000" || r.Source != "fbil" {
			t.Errorf("stored %+v %v", r, err)
		}
	})
	write("date,currency,rate\n2026-10-01,USD,abc\n")
	if code, _, errs := runIn(dir, "tax", "fx", "import", file); code != 1 || !strings.Contains(errs, "rate") {
		t.Errorf("bad rate: %d %q", code, errs)
	}
}

func TestTaxSetNext(t *testing.T) {
	dir := t.TempDir()
	runIn(dir, "tax-entity", "add", "--gstin", cliGSTIN, "--legal-name", "X", "--invoice-prefix", "ABC-INV")
	code, out, errs := runIn(dir, "tax", "set-next", "--entity", cliGSTIN, "--kind", "invoice", "--next", "6")
	if code != 0 || !strings.Contains(out, "ABC-INV-") || !strings.Contains(out, "-0006") {
		t.Fatalf("set-next: %d %q %s", code, out, errs)
	}
}
