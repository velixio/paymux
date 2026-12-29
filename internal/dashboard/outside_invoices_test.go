package dashboard

import (
	"archive/zip"
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestInvoicesIssuedElsewhere(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		alpha, ent := e.taxApp("alpha", supplierGSTIN)
		first := e.invoicesOf(e.pay(alpha, 118000, "INR", intraB2C).ID)[0]
		admin := e.roleClient("admin")
		e.setMode(admin, "live")
		const page = "/dashboard/outside-invoices"
		tok := csrfOf(t, e.pageOK(admin, page+"/new"))
		pdf := []byte("%PDF-1.4 the original")
		// The number the hub would give its next invoice.
		next := first.Number[:len(first.Number)-1] + "2"
		form := func(kv ...string) map[string]string {
			f := map[string]string{"csrf": tok, "entity": ent.ID, "source": "Othertool", "number": next, "issued_on": "2027-01-02",
				"buyer": "Globex Ltda", "currency": "USD", "amount": "7,700.00", "note": "wire"}
			for i := 0; i < len(kv); i += 2 {
				f[kv[i]] = kv[i+1]
			}
			return f
		}
		for name, c := range map[string]struct {
			f    map[string]string
			file []byte
			want string
		}{
			"number of the hub's own invoice": {form("number", first.Number), pdf, "already an invoice " + first.Number},
			"not a PDF":                       {form(), []byte("<html>"), "not a PDF"},
			"no file":                         {form(), nil, "PDF file"},
			"too large":                       {form(), append([]byte("%PDF-"), make([]byte, 2<<20)...), "2 MB or smaller"},
			"later than today":                {form("issued_on", "2099-01-01"), pdf, "not later than today"},
			"no amount":                       {form("amount", "x"), pdf, "Enter the total"},
			"zero":                            {form("amount", "0"), pdf, "positive amount"},
			"no buyer":                        {form("buyer", " "), pdf, "the buyer"},
			"other company":                   {form("entity", "te_nope"), pdf, "Choose the company"},
		} {
			field := "pdf"
			if c.file == nil {
				field = ""
			}
			r, body := e.postMultipart(admin, page, c.f, field, "i.pdf", c.file)
			if r.StatusCode != 400 || !strings.Contains(body, c.want) {
				t.Errorf("%s: %d, want 400 with %q", name, r.StatusCode, c.want)
			}
		}
		// Another organisation's company is refused, and nothing is stored.
		other := ent
		other.ID, other.OrgID, other.GSTIN = "te_foreign", "org_other", gstin(t, "29AAPFU0939F1Z")
		if err := db.Write(ctx, func(tx store.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO orgs (id, name, created_at) VALUES ('org_other', 'Other', ?)`, e.clk.Now().UnixMilli()+1); err != nil {
				return err
			}
			return store.InsertTaxEntity(ctx, tx, other)
		}); err != nil {
			t.Fatal(err)
		}
		if r, body := e.postMultipart(admin, page, form("entity", other.ID), "pdf", "i.pdf", pdf); r.StatusCode != 400 || !strings.Contains(body, "Choose the company") {
			t.Errorf("another organisation's company: %d", r.StatusCode)
		}
		var stored int
		if err := db.Read(ctx, func(q store.Querier) error {
			return q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM outside_invoices) + (SELECT COUNT(*) FROM blobs WHERE kind = 'outside_invoice_pdf')`).Scan(&stored)
		}); err != nil || stored != 0 {
			t.Errorf("refused invoices left %d rows (%v)", stored, err)
		}

		r, body := e.postMultipart(admin, page, form(), "pdf", "i.pdf", pdf)
		if r.StatusCode != 303 {
			t.Fatalf("add: %d\n%s", r.StatusCode, body)
		}
		at := r.Header.Get("Location")
		if r, body := e.postMultipart(admin, page, form(), "pdf", "i.pdf", pdf); r.StatusCode != 400 || !strings.Contains(body, "already an invoice") {
			t.Errorf("the same number twice: %d", r.StatusCode)
		}
		has(t, e.pageOK(admin, at), "Othertool", next, "Globex Ltda", "7700.00 USD", "wire", "not in the GST reports", at+"/pdf?view=1")
		if r, got := e.get(admin, at+"/pdf?view=1"); r.StatusCode != 200 || got != string(pdf) || r.Header.Get("Content-Type") != "application/pdf" ||
			!strings.HasPrefix(r.Header.Get("Content-Disposition"), "inline;") {
			t.Errorf("pdf: %d %v", r.StatusCode, r.Header)
		}

		// The hub passes over the number.
		second := e.invoicesOf(e.pay(alpha, 118000, "INR", intraB2C).ID)[0]
		if want := first.Number[:len(first.Number)-1] + "3"; second.Number != want {
			t.Errorf("the next invoice is %s, want %s (%s is used elsewhere)", second.Number, want, next)
		}
		e.runJobs()

		// Listed with the others, under the same filters.
		list := func(q string) string { return e.pageOK(admin, "/dashboard/invoices"+q) }
		has(t, list(""), `href="`+at+`"`, "Issued in Othertool", "02 Jan 2027", "January 2027</a>: 3 invoices (1 issued elsewhere)")
		has(t, list("?q=globex"), `href="`+at+`"`)
		has(t, list("?month=2027-01"), `href="`+at+`"`)
		lacks(t, list("?month=2026-12"), `href="`+at+`"`)
		lacks(t, list("?app="+alpha.ID), `href="`+at+`"`)
		lacks(t, list("?type=credit_note"), `href="`+at+`"`)

		// In the month's download, unchanged.
		_, z := e.get(admin, "/dashboard/invoices/month.zip?month=2027-01")
		zr, err := zip.NewReader(bytes.NewReader([]byte(z)), int64(len(z)))
		if err != nil || len(zr.File) != 3 {
			t.Fatalf("zip: %v", err)
		}
		fh, err := zr.Open("invoices/" + fileSafe(next) + ".pdf")
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		_, _ = got.ReadFrom(fh)
		if got.String() != string(pdf) {
			t.Error("the archive changed the PDF")
		}

		// Not in the GST reports.
		set, err := e.inv.Reports(ctx, ent.ID, "2027-01")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range set.Files {
			if strings.Contains(string(f.CSV), "Globex") {
				t.Errorf("%s names an invoice issued elsewhere", f.Name)
			}
		}

		// Who may see and change it; test mode does not show it.
		viewer := e.roleClient("viewer")
		e.setMode(viewer, "live")
		lacks(t, e.pageOK(viewer, at), "/remove")
		if r, _ := e.get(viewer, page+"/new"); r.StatusCode != 403 {
			t.Errorf("viewer's form: %d", r.StatusCode)
		}
		scoped := e.scopedTo("scoped@example.com", "operator", alpha.ID)
		e.setMode(scoped, "live")
		lacks(t, e.pageOK(scoped, "/dashboard/invoices"), at, "outside-invoices")
		for _, p := range []string{at, at + "/pdf"} {
			if r, _ := e.get(scoped, p); r.StatusCode != 403 {
				t.Errorf("a user of one app: %s %d", p, r.StatusCode)
			}
		}
		e.setMode(viewer, "test")
		if r, _ := e.get(viewer, at); r.StatusCode != 404 {
			t.Errorf("test mode: %d", r.StatusCode)
		}

		if r, _ := e.postMultipart(admin, at+"/remove", map[string]string{"csrf": tok}, "", "", nil); r.StatusCode != 303 {
			t.Fatalf("remove: %d", r.StatusCode)
		}
		lacks(t, list(""), at)
		if r, _ := e.get(admin, at+"/pdf"); r.StatusCode != 404 {
			t.Errorf("the PDF after removal: %d", r.StatusCode)
		}
	})
}

// The two kinds share one list: paging through it shows each row once.
func TestInvoiceListPagesThroughBothKinds(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		alpha, ent := e.taxApp("alpha", supplierGSTIN)
		admin := e.roleClient("admin")
		e.setMode(admin, "live")
		tok := csrfOf(t, e.pageOK(admin, "/dashboard/outside-invoices/new"))
		for _, n := range []string{"X-1", "X-2", "X-3"} {
			e.pay(alpha, 118000, "INR", intraB2C)
			if r, body := e.postMultipart(admin, "/dashboard/outside-invoices", map[string]string{"csrf": tok, "entity": ent.ID, "source": "Othertool",
				"number": n, "issued_on": "2027-01-02", "buyer": "Globex", "currency": "USD", "amount": "10"}, "pdf", "i.pdf", []byte("%PDF-1.4")); r.StatusCode != 303 {
				t.Fatalf("add: %d\n%s", r.StatusCode, body)
			}
		}
		row := regexp.MustCompile(`<tr><td><a href="([^"]+)"`)
		seen := map[string]int{}
		next, pages := "/dashboard/invoices", 0
		for ; next != "" && pages < 10; pages++ { // two rows a page
			body := e.pageOK(admin, next)
			for _, m := range row.FindAllStringSubmatch(body, -1) {
				seen[m[1]]++
			}
			next = ""
			if m := regexp.MustCompile(`href="([^"]*after=[^"]*)"`).FindStringSubmatch(body); m != nil {
				next = strings.ReplaceAll(m[1], "&amp;", "&")
			}
		}
		if len(seen) != 6 || pages != 3 {
			t.Errorf("%d rows on %d pages, want 6 on 3: %v", len(seen), pages, seen)
		}
		for href, n := range seen {
			if n != 1 {
				t.Errorf("%s listed %d times", href, n)
			}
		}
	})
}
