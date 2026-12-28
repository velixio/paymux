package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/config"
	"github.com/velixio/paymux/internal/fxref"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/migrations"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

const (
	taxEntityUsage = `usage: paymux tax-entity add --gstin GSTIN --legal-name NAME [--state CODE] [--trade-name N] [--pan PAN]
           [--address TEXT] [--lut NUMBER --lut-from YYYY-MM-DD --lut-to YYYY-MM-DD]
           [--invoice-prefix INV] [--credit-note-prefix CN] [--number-format '{prefix}-{yy}-{seq:4}']
           [--series-reset fiscal_year|never] [--signatory NAME] [--footer TEXT] [--support-email EMAIL]`
	appTaxUsage = `usage: paymux app tax --app SLUG --tax-entity ID|GSTIN [--sac 998315] [--rate 1800] [--inclusive=true]
           [--issue-invoices=true] [--invoice-prefix P] [--credit-note-prefix P]`
	reportUsage = `usage: paymux report gst --entity ID|GSTIN --month YYYY-MM --out DIR`
	taxUsage    = `usage: paymux tax backfill-invoices --from YYYY-MM-DD [--to YYYY-MM-DD] [--skip ID,ID] [--apply]
       paymux tax issue-invoice --payment ID [--country CC] [--apply]
       paymux tax issue-credit-note --refund ID [--apply]
       paymux tax set-next --entity ID|GSTIN --kind invoice|credit_note --next N [--prefix P]
       paymux tax fx import FILE.csv   (rows of date,currency,rate: INR per one unit, from FBIL's archive)`
	fxUsage = `usage: paymux fx set --currency USD --date YYYY-MM-DD --rate 83.2500 [--source manual|provider]`
)

// openInvoice loads the config, opens and migrates the store and builds an
// invoice service that can enqueue jobs but does not run them. On SQLite it
// needs the data-dir lock, so stop "paymux serve" first (or use Postgres).
func openInvoice(ctx context.Context, env func(string) (string, bool), name string, stderr io.Writer) (*invoice.Service, *store.DB, bool) {
	cfg, err := config.Load(env)
	if err != nil {
		fmt.Fprintf(stderr, "paymux %s: %v\n", name, err)
		return nil, nil, false
	}
	db, err := store.Open(ctx, cfg.DatabaseURL, cfg.DataDir, slog.New(slog.NewTextHandler(stderr, nil)))
	if err != nil {
		fmt.Fprintf(stderr, "paymux %s: %v\n", name, err)
		return nil, nil, false
	}
	if err := db.Migrate(ctx, migrations.FS); err != nil {
		db.Close()
		fmt.Fprintf(stderr, "paymux %s: %v\n", name, err)
		return nil, nil, false
	}
	return invoice.New(invoice.Options{DB: db, Jobs: jobs.New(db, jobs.Options{})}), db, true
}

func parseDay(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, tax.IST)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: date %q must be YYYY-MM-DD", invoice.ErrInvalid, s)
	}
	return t, nil
}

func fail(stderr io.Writer, name string, err error) int {
	fmt.Fprintf(stderr, "paymux %s: %v\n", name, err)
	if errors.Is(err, invoice.ErrInvalid) {
		return 2
	}
	return 1
}

// runTaxEntity implements "paymux tax-entity add".
func runTaxEntity(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "add" {
		fmt.Fprintln(stderr, taxEntityUsage)
		return 2
	}
	fs := flag.NewFlagSet("paymux tax-entity add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var in invoice.TaxEntityInput
	var lut, lutFrom, lutTo string
	fs.StringVar(&in.GSTIN, "gstin", "", "GSTIN of the legal entity")
	fs.StringVar(&in.LegalName, "legal-name", "", "legal name")
	fs.StringVar(&in.StateCode, "state", "", "2-digit state code (default: from the GSTIN)")
	fs.StringVar(&in.TradeName, "trade-name", "", "trade name")
	fs.StringVar(&in.PAN, "pan", "", "PAN (default: from the GSTIN)")
	fs.StringVar(&in.Address, "address", "", "address printed on documents")
	fs.StringVar(&lut, "lut", "", "LUT reference number")
	fs.StringVar(&lutFrom, "lut-from", "", "LUT valid from (YYYY-MM-DD)")
	fs.StringVar(&lutTo, "lut-to", "", "LUT valid to (YYYY-MM-DD)")
	fs.StringVar(&in.InvoicePrefix, "invoice-prefix", "", "invoice number prefix (default INV)")
	fs.StringVar(&in.CreditNotePrefix, "credit-note-prefix", "", "credit note number prefix (default CN)")
	fs.StringVar(&in.NumberFormat, "number-format", "", "document number format: {prefix}, a year ({yy} 27, {fy} 2627, {start_year} 2026, {end_year} 2027), {seq:N} (default {prefix}-{yy}-{seq:4})")
	fs.StringVar(&in.SeriesReset, "series-reset", "", "fiscal_year (default: restart at 1 each April) or never")
	fs.StringVar(&in.SignatoryName, "signatory", "", "authorised signatory printed on documents")
	fs.StringVar(&in.FooterNote, "footer", "", "footer note")
	fs.StringVar(&in.SupportEmail, "support-email", "", "support email")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 || in.GSTIN == "" || in.LegalName == "" {
		fmt.Fprintln(stderr, taxEntityUsage)
		return 2
	}
	var err error
	in.LUTNumber = lut
	if in.LUTFrom, err = parseDay(lutFrom); err != nil {
		return fail(stderr, "tax-entity add", err)
	}
	if in.LUTTo, err = parseDay(lutTo); err != nil {
		return fail(stderr, "tax-entity add", err)
	}
	svc, db, ok := openInvoice(ctx, env, "tax-entity add", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	e, err := svc.AddTaxEntity(ctx, cliActor, in)
	if err != nil {
		return fail(stderr, "tax-entity add", err)
	}
	fmt.Fprintf(stdout, "created tax entity %s (%s, GSTIN %s, state %s)\n", e.ID, e.LegalName, e.GSTIN, e.StateCode)
	return 0
}

// runAppTax implements "paymux app tax".
func runAppTax(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("paymux app tax", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var slug, entity string
	in := invoice.AppTaxInput{SACCode: "998315", GSTRateBP: 1800, PricesIncludeTax: true, IssueInvoices: true}
	fs.StringVar(&slug, "app", "", "slug of the app")
	fs.StringVar(&entity, "tax-entity", "", "tax entity id or GSTIN")
	fs.StringVar(&in.SACCode, "sac", in.SACCode, "SAC code (6 digits)")
	fs.IntVar(&in.GSTRateBP, "rate", in.GSTRateBP, "GST rate in basis points (1800 = 18%)")
	fs.BoolVar(&in.PricesIncludeTax, "inclusive", in.PricesIncludeTax, "prices include tax (--inclusive=false: tax is added)")
	fs.BoolVar(&in.IssueInvoices, "issue-invoices", in.IssueInvoices, "issue tax invoices for this app")
	fs.StringVar(&in.InvoicePrefix, "invoice-prefix", "", "own invoice series prefix for this app")
	fs.StringVar(&in.CreditNotePrefix, "credit-note-prefix", "", "own credit note series prefix for this app")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || slug == "" || entity == "" {
		fmt.Fprintln(stderr, appTaxUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "app tax", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	var app store.App
	err := db.Read(ctx, func(q store.Querier) (err error) {
		app, err = store.GetAppBySlug(ctx, q, store.DefaultOrgID, slug)
		return
	})
	if errors.Is(err, store.ErrNotFound) {
		return fail(stderr, "app tax", fmt.Errorf("%w: no app with slug %q", invoice.ErrInvalid, slug))
	}
	if err != nil {
		return fail(stderr, "app tax", err)
	}
	ent, err := svc.FindTaxEntity(ctx, entity)
	if err != nil {
		return fail(stderr, "app tax", err)
	}
	in.AppID, in.TaxEntityID = app.ID, ent.ID
	p, err := svc.SetAppTaxProfile(ctx, cliActor, in)
	if err != nil {
		return fail(stderr, "app tax", err)
	}
	fmt.Fprintf(stdout, "app %s now invoices under %s: issue=%t SAC %s rate %d bp inclusive=%t\n",
		app.Slug, ent.LegalName, p.IssueInvoices, p.SACCode, p.GSTRateBP, p.PricesIncludeTax)
	return 0
}

// runReport implements "paymux report gst".
func runReport(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "gst" {
		fmt.Fprintln(stderr, reportUsage)
		return 2
	}
	fs := flag.NewFlagSet("paymux report gst", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var entity, month, out string
	fs.StringVar(&entity, "entity", "", "tax entity id or GSTIN")
	fs.StringVar(&month, "month", "", "month, YYYY-MM (IST)")
	fs.StringVar(&out, "out", "", "output directory")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 || entity == "" || month == "" || out == "" {
		fmt.Fprintln(stderr, reportUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "report gst", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	ent, err := svc.FindTaxEntity(ctx, entity)
	if err != nil {
		return fail(stderr, "report gst", err)
	}
	set, err := svc.Reports(ctx, ent.ID, month)
	if err == nil {
		err = set.Write(out)
	}
	if err != nil {
		return fail(stderr, "report gst", err)
	}
	for _, f := range set.Files {
		fmt.Fprintf(stdout, "wrote %s/%s\n", out, f.Name)
	}
	return 0
}

// runFX implements "paymux fx set": the manual daily FX rate entry.
func runFX(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "set" {
		fmt.Fprintln(stderr, fxUsage)
		return 2
	}
	fs := flag.NewFlagSet("paymux fx set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cur, date, rate, source string
	fs.StringVar(&cur, "currency", "", "ISO 4217 code, e.g. USD")
	fs.StringVar(&date, "date", "", "IST date, YYYY-MM-DD")
	fs.StringVar(&rate, "rate", "", "INR per 1 unit, e.g. 83.2500")
	fs.StringVar(&source, "source", "manual", "manual or provider")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 || cur == "" || date == "" || rate == "" {
		fmt.Fprintln(stderr, fxUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "fx set", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	if err := svc.SetFXRate(ctx, cliActor, cur, date, rate, source); err != nil {
		return fail(stderr, "fx set", err)
	}
	fmt.Fprintf(stdout, "stored %s rate %s for %s\n", cur, rate, date)
	return 0
}

// runTax implements "paymux tax backfill-invoices": the invoices of payments
// paid before invoicing was switched on, dated by the day each was paid and
// numbered in payment order. Without --apply it is a dry run that writes
// nothing.
func runTax(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "fx" {
		return runTaxFX(ctx, args[1:], env, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "issue-invoice" {
		return runTaxIssueInvoice(ctx, args[1:], env, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "issue-credit-note" {
		return runTaxIssueCreditNote(ctx, args[1:], env, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "set-next" {
		return runTaxSetNext(ctx, args[1:], env, stdout, stderr)
	}
	if len(args) == 0 || args[0] != "backfill-invoices" {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	fs := flag.NewFlagSet("paymux tax backfill-invoices", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var from, to, skip string
	var apply bool
	fs.StringVar(&from, "from", "", "backfill payments paid on or after this IST date, YYYY-MM-DD")
	fs.StringVar(&to, "to", "", "the last IST date to backfill, YYYY-MM-DD (default: no end)")
	fs.StringVar(&skip, "skip", "", "comma-separated payment ids to leave without an invoice, such as your own tests")
	fs.BoolVar(&apply, "apply", false, "issue the invoices (default: a dry run that writes nothing)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 || from == "" {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	start, err := parseDay(from)
	if err != nil {
		return fail(stderr, "tax backfill-invoices", err)
	}
	end, err := parseDay(to)
	if err != nil {
		return fail(stderr, "tax backfill-invoices", err)
	}
	if !end.IsZero() {
		if end.Before(start) {
			return fail(stderr, "tax backfill-invoices", fmt.Errorf("%w: --to is before --from", invoice.ErrInvalid))
		}
		end = end.AddDate(0, 0, 1) // the whole last day
	}
	svc, db, ok := openInvoice(ctx, env, "tax backfill-invoices", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	fmt.Fprintln(stdout, "Keep live invoice issuance switched off (paymux app tax --issue-invoices=false) until the backfill has run,")
	fmt.Fprintln(stdout, "so no invoice is numbered in between; switch it on again afterwards.")
	rep, err := svc.Backfill(ctx, cliActor, start, end, apply, splitIDs(skip)...)
	fmt.Fprintf(stdout, "%-16s %-10s %-12s %-4s %12s  %-18s %s\n", "PAYMENT", "PAID", "SUPPLY", "CUR", "AMOUNT", "NUMBER", "REASON")
	for _, r := range rep.Rows {
		fmt.Fprintf(stdout, "%-16s %-10s %-12s %-4s %12s  %-18s %s\n", r.PaymentID, r.PaidAt, r.Supply, r.Currency, r.Amount, r.Number, r.Reason)
	}
	verb := "would be issued"
	if apply {
		verb = "issued"
	}
	fmt.Fprintf(stdout, "%d invoices %s, %d skipped, %d exceptions (no_country, after_series: handle these by hand)\n", rep.Issued, verb, rep.Skipped, rep.Exceptions)
	if err != nil {
		return fail(stderr, "tax backfill-invoices", err)
	}
	if !apply {
		fmt.Fprintln(stdout, "dry run: nothing was written; add --apply to issue them")
	}
	return 0
}

// splitIDs reads a comma-separated list of ids.
func splitIDs(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

// runTaxIssueInvoice implements "paymux tax issue-invoice": the invoice of one
// paid payment the backfill refused (no_country, after_series), dated now. A
// dry run unless --apply; --country records the buyer's country on the
// customer's billing details first. The payment itself is never edited.
func runTaxIssueInvoice(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("paymux tax issue-invoice", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var payment, country string
	var apply bool
	fs.StringVar(&payment, "payment", "", "id of the paid payment to invoice")
	fs.StringVar(&country, "country", "", "the buyer's country (two letters), recorded on the customer's billing details")
	fs.BoolVar(&apply, "apply", false, "issue the invoice (default: a dry run that writes nothing)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || payment == "" {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "tax issue-invoice", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	r, err := svc.IssueLate(ctx, cliActor, payment, country, apply)
	if err != nil {
		return fail(stderr, "tax issue-invoice", err)
	}
	verb, cverb := "would be issued", "would be recorded"
	if apply {
		verb, cverb = "issued", "recorded"
	}
	if r.CountryRecorded {
		fmt.Fprintf(stdout, "buyer country %s %s on the customer's billing details\n", r.Country, cverb)
	}
	fmt.Fprintf(stdout, "invoice %s %s for payment %s: %s %s, %s, buyer country %s, dated %s (IST)\n",
		r.Number, verb, r.PaymentID, r.Currency, r.Amount, r.Supply, r.Country, r.IssuedAt.In(tax.IST).Format("2006-01-02"))
	if !apply {
		fmt.Fprintln(stdout, "dry run: nothing was written; add --apply to issue it")
	}
	return 0
}

// runTaxIssueCreditNote implements "paymux tax issue-credit-note": the credit
// note of one refund that got none because its series was full.
func runTaxIssueCreditNote(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("paymux tax issue-credit-note", flag.ContinueOnError)
	fs.SetOutput(stderr)
	refund := fs.String("refund", "", "id of the succeeded refund")
	apply := fs.Bool("apply", false, "issue the credit note (default: a dry run that writes nothing)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *refund == "" {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "tax issue-credit-note", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	r, err := svc.IssueLateCreditNote(ctx, cliActor, *refund, *apply)
	if err != nil {
		return fail(stderr, "tax issue-credit-note", err)
	}
	verb := "would be issued"
	if *apply {
		verb = "issued"
	}
	fmt.Fprintf(stdout, "credit note %s %s for refund %s of payment %s: %s %s, dated %s (IST)\n",
		r.Number, verb, r.RefundID, r.PaymentID, r.Currency, r.Amount, r.IssuedAt.In(tax.IST).Format("2006-01-02"))
	if !*apply {
		fmt.Fprintln(stdout, "dry run: nothing was written; add --apply to issue it")
	}
	return 0
}

// runTaxSetNext implements "paymux tax set-next": the number a series takes
// next, to continue one already used elsewhere.
func runTaxSetNext(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("paymux tax set-next", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var entity, kind, prefix string
	var next int64
	fs.StringVar(&entity, "entity", "", "tax entity id or GSTIN")
	fs.StringVar(&kind, "kind", "", "invoice or credit_note")
	fs.StringVar(&prefix, "prefix", "", "series prefix (default: the entity's own)")
	fs.Int64Var(&next, "next", 0, "the number the series takes next")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || entity == "" || kind == "" || next == 0 {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	svc, db, ok := openInvoice(ctx, env, "tax set-next", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	ent, err := svc.FindTaxEntity(ctx, entity)
	if err != nil {
		return fail(stderr, "tax set-next", err)
	}
	if prefix == "" {
		if prefix = ent.InvoicePrefix; kind == "credit_note" {
			prefix = ent.CreditNotePrefix
		}
	}
	if err := svc.SetNextNumber(ctx, cliActor, ent.ID, kind, prefix, next); err != nil {
		return fail(stderr, "tax set-next", err)
	}
	all, err := svc.ListSeries(ctx, ent.ID)
	if err != nil {
		return fail(stderr, "tax set-next", err)
	}
	for _, x := range all {
		if x.Kind == kind && x.Prefix == prefix {
			fmt.Fprintf(stdout, "the next %s of %s is %s\n", kind, ent.GSTIN, x.Number)
		}
	}
	return 0
}

// runTaxFX implements "paymux tax fx import FILE.csv": the FBIL reference
// rates of past days, which the daily job cannot fetch. Invoices waiting for a
// rate get it, holidays included; manual rates are kept.
func runTaxFX(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "import" {
		fmt.Fprintln(stderr, taxUsage)
		return 2
	}
	data, err := os.ReadFile(args[1])
	if err != nil {
		fmt.Fprintf(stderr, "paymux tax fx import: %v\n", err)
		return 1
	}
	svc, db, ok := openInvoice(ctx, env, "tax fx import", stderr)
	if !ok {
		return 1
	}
	defer db.Close()
	res, err := fxref.New(fxref.Options{DB: db, Invoices: svc}).ImportCSV(ctx, data)
	if err != nil {
		fmt.Fprintf(stdout, "stored %d rates before the error, kept %d manual rates\n", res.Stored, res.KeptManual)
		return fail(stderr, "tax fx import", err)
	}
	fmt.Fprintf(stdout, "stored %d FBIL rates, kept %d manual rates\n", res.Stored, res.KeptManual)
	return 0
}
