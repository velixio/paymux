package dashboard

import (
	"archive/zip"
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestInvoicePDFOpensInTheBrowser(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		app, _ := e.taxApp("alpha", supplierGSTIN)
		p := e.pay(app, 118000, "INR", intraB2C)
		inv := e.invoicesOf(p.ID)[0]
		c := e.roleClient("viewer")
		e.setMode(c, "live")
		view := `/dashboard/invoices/` + inv.ID + `/pdf?view=1`
		lacks(t, e.pageOK(c, "/dashboard/invoices"), view) // not rendered yet
		e.refundSucceeded(p, 10000)
		e.runJobs()
		cnView := "/dashboard/credit-notes/" + e.creditNotesOf(p.ID)[0].ID + "/pdf?view=1"

		has(t, e.pageOK(c, "/dashboard/invoices"), `href="`+view+`" target="_blank"`)
		has(t, e.pageOK(c, "/dashboard/invoices/"+inv.ID), `href="`+view+`" target="_blank"`)
		for path, want := range map[string]string{view: "inline;", cnView: "inline;",
			strings.TrimSuffix(view, "?view=1"): "attachment;", strings.TrimSuffix(cnView, "?view=1"): "attachment;"} {
			r, body := e.get(c, path)
			if r.StatusCode != 200 || !strings.HasPrefix(body, "%PDF-") || !strings.HasPrefix(r.Header.Get("Content-Disposition"), want) {
				t.Errorf("%s: %d %q, want %s", path, r.StatusCode, r.Header.Get("Content-Disposition"), want)
			}
		}
		if r, _ := e.get(e.client(), view); r.StatusCode != 303 {
			t.Errorf("signed out: %d", r.StatusCode)
		}
	})
}

func TestInvoicesMonthZip(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		alpha, _ := e.taxApp("alpha", supplierGSTIN)
		beta, ent2 := e.taxApp("beta", gstin(t, "29AAPFU0939F1Z"))
		p1 := e.pay(alpha, 118000, "INR", intraB2C)
		p2 := e.pay(alpha, 118000, "INR", intraB2C)
		p3 := e.pay(beta, 59000, "INR", interB2C)
		c := e.roleClient("viewer")
		e.setMode(c, "live")
		const zipURL = "/dashboard/invoices/month.zip?month=2027-01"
		if r, body := e.get(c, zipURL); r.StatusCode != 409 || !strings.Contains(body, "3 PDFs") {
			t.Errorf("before the PDFs are rendered: %d %q", r.StatusCode, body)
		}
		e.refundSucceeded(p1, 10000)
		e.runJobs()

		has(t, e.pageOK(c, "/dashboard/invoices"), `href="`+zipURL+`"`, "January 2027</a>: 3 invoices, 1 credit note<")
		has(t, e.pageOK(c, "/dashboard/invoices?entity="+ent2.ID), "entity="+ent2.ID+"&amp;month=2027-01", "January 2027</a>: 1 invoice, 0 credit notes")

		file := func(n string) string { return strings.ReplaceAll(n, "/", "-") + ".pdf" }
		inv := func(p store.Payment) string { return "invoices/" + file(e.invoicesOf(p.ID)[0].Number) }
		for query, want := range map[string][]string{
			"":                   {inv(p1), inv(p2), "credit-notes/" + file(e.creditNotesOf(p1.ID)[0].Number), inv(p3)},
			"&entity=" + ent2.ID: {inv(p3)},
			"&app=" + alpha.ID:   {inv(p1), inv(p2), "credit-notes/" + file(e.creditNotesOf(p1.ID)[0].Number)},
		} {
			r, body := e.get(c, zipURL+query)
			if r.StatusCode != 200 || r.Header.Get("Content-Type") != "application/zip" ||
				!strings.Contains(r.Header.Get("Content-Disposition"), "invoices-2027-01.zip") {
				t.Fatalf("%q: %d %v", query, r.StatusCode, r.Header)
			}
			zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range zr.File {
				rc, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || !bytes.HasPrefix(b, []byte("%PDF-")) {
					t.Errorf("%s is not a PDF: %v", f.Name, err)
				}
				got = append(got, f.Name)
			}
			slices.Sort(got)
			slices.Sort(want)
			if len(got) != len(want) {
				t.Errorf("%q: files %v, want %v", query, got, want)
			}
			for i := range min(len(got), len(want)) {
				// two entities with one number get the document's id appended
				if !strings.HasPrefix(got[i], strings.TrimSuffix(want[i], ".pdf")) {
					t.Errorf("%q: files %v, want %v", query, got, want)
					break
				}
			}
		}
		for query, code := range map[string]int{"?month=jan": 400, "": 400, "?month=2026-12": 404} {
			if r, _ := e.get(c, "/dashboard/invoices/month.zip"+query); r.StatusCode != code {
				t.Errorf("%q: %d, want %d", query, r.StatusCode, code)
			}
		}
		// Test mode has no documents, so the live ones must not leak into it.
		e.setMode(c, "test")
		if r, _ := e.get(c, zipURL); r.StatusCode != 404 {
			t.Errorf("test mode: %d", r.StatusCode)
		}
	})
}

// Documents are dated in IST: one issued on 31 January at 18:31 UTC is dated
// 1 February. The month table and the archive must agree on that.
func TestInvoiceMonthsAreIST(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		alpha, _ := e.taxApp("alpha", supplierGSTIN)
		at := func(s string) {
			t.Helper()
			to, err := time.Parse(time.RFC3339, s)
			if err != nil || to.Before(e.clk.Now()) {
				t.Fatalf("cannot move the clock from %v to %s", e.clk.Now(), s)
			}
			e.clk.Add(to.Sub(e.clk.Now()))
		}
		at("2027-01-31T18:29:00Z")
		jan := e.invoicesOf(e.pay(alpha, 118000, "INR", intraB2C).ID)[0]
		at("2027-01-31T18:31:00Z")
		feb := e.invoicesOf(e.pay(alpha, 118000, "INR", intraB2C).ID)[0]
		e.runJobs()
		c := e.roleClient("viewer")
		e.setMode(c, "live")
		has(t, e.pageOK(c, "/dashboard/invoices"), "January 2027</a>: 1 invoice,", "February 2027</a>: 1 invoice,")
		for month, inv := range map[string]store.Invoice{"2027-01": jan, "2027-02": feb} {
			_, body := e.get(c, "/dashboard/invoices/month.zip?month="+month)
			zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			if want := "invoices/" + strings.ReplaceAll(inv.Number, "/", "-") + ".pdf"; len(zr.File) != 1 || zr.File[0].Name != want {
				t.Errorf("%s: %d files, want only %s", month, len(zr.File), want)
			}
		}
	})
}

func TestInvoicesMonthZipKeepsToTheUsersApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		alpha, _ := e.taxApp("alpha", supplierGSTIN)
		beta, _ := e.taxApp("beta", gstin(t, "29AAPFU0939F1Z"))
		e.pay(alpha, 118000, "INR", intraB2C)
		e.pay(beta, 59000, "INR", interB2C)
		e.runJobs()
		c := e.scopedTo("scoped@example.com", "viewer", alpha.ID)
		e.setMode(c, "live")
		has(t, e.pageOK(c, "/dashboard/invoices"), "January 2027</a>: 1 invoice,")
		const zipURL = "/dashboard/invoices/month.zip?month=2027-01"
		_, body := e.get(c, zipURL)
		if zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body))); err != nil || len(zr.File) != 1 {
			t.Errorf("a user of one app got more than its document: %v", err)
		}
		if r, _ := e.get(c, zipURL+"&app="+beta.ID); r.StatusCode != 404 {
			t.Errorf("another app's archive: %d", r.StatusCode)
		}
	})
}
