package dashboard

import (
	"archive/zip"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/store"
)

// docMonth is a month whose documents can be downloaded together.
type docMonth struct {
	Label, Href           string
	Invoices, CreditNotes int // Invoices includes Outside
	Outside               int // issued in another tool
}

// docMonths lists the months with documents, under the page's entity and app
// filters (a download holds both kinds of document, whatever the list shows).
func (d *Dashboard) docMonths(ctx context.Context, f store.DocFilter) ([]docMonth, error) {
	f.Flag, f.Q, f.From, f.To = "", "", time.Time{}, time.Time{}
	var months []store.DocMonth
	if err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { months, err = store.DocumentMonths(ctx, q, f); return }); err != nil {
		return nil, err
	}
	out := make([]docMonth, 0, len(months))
	for _, m := range months {
		t, err := time.Parse("2006-01", m.Month)
		if err != nil {
			return nil, err
		}
		v := url.Values{"month": {m.Month}}
		if f.EntityID != "" {
			v.Set("entity", f.EntityID)
		}
		if f.AppID != "" {
			v.Set("app", f.AppID)
		}
		out = append(out, docMonth{Label: t.Format("January 2006"), Href: prefix + "/invoices/month.zip?" + v.Encode(),
			Invoices: m.Invoices + m.Outside, CreditNotes: m.CreditNotes, Outside: m.Outside})
	}
	return out, nil
}

// monthFile is one PDF of a month's archive.
type monthFile struct{ name, blobID string }

// monthPage is how many documents are read at a time.
const monthPage = 500

// monthFiles lists the PDFs of every matching document and counts the
// documents whose PDF is not rendered yet.
func (d *Dashboard) monthFiles(ctx context.Context, f store.DocFilter) (files []monthFile, waiting int, err error) {
	seen := map[string]bool{}
	add := func(folder, id, number, blobID string) {
		if blobID == "" {
			waiting++
			return
		}
		name := folder + "/" + strings.ReplaceAll(number, "/", "-")
		if seen[name] { // two tax entities may use the same number
			name += "-" + id
		}
		seen[name] = true
		files = append(files, monthFile{name + ".pdf", blobID})
	}
	err = d.o.DB.Read(ctx, func(q store.Querier) error {
		for after := ""; ; {
			rows, err := store.SearchInvoices(ctx, q, f, after, monthPage)
			if err != nil {
				return err
			}
			for _, i := range rows {
				add("invoices", i.ID, i.Number, i.PDFBlobID)
				after = i.ID
			}
			if len(rows) < monthPage {
				break
			}
		}
		for after := ""; ; {
			rows, err := store.SearchOutsideInvoices(ctx, q, f, after, monthPage)
			if err != nil {
				return err
			}
			for _, o := range rows {
				add("invoices", o.ID, fileSafe(o.Number), o.PDFBlob)
				after = o.ID
			}
			if len(rows) < monthPage {
				break
			}
		}
		for after := ""; ; {
			rows, err := store.SearchCreditNotes(ctx, q, f, after, monthPage)
			if err != nil {
				return err
			}
			for _, c := range rows {
				add("credit-notes", c.ID, c.Number, c.PDFBlobID)
				after = c.ID
			}
			if len(rows) < monthPage {
				return nil
			}
		}
	})
	slices.SortFunc(files, func(a, b monthFile) int { return strings.Compare(a.name, b.name) })
	return files, waiting, err
}

// invoicesMonthZip downloads the stored PDFs of every invoice and credit note
// dated in one month.
func (d *Dashboard) invoicesMonthZip(w http.ResponseWriter, r *http.Request, s *session) {
	ctx, qv := r.Context(), r.URL.Query()
	month := qv.Get("month")
	from, to, err := monthBounds(month)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	mode := d.mode(r, s)
	files, waiting, err := d.monthFiles(ctx, store.DocFilter{OrgID: org, EntityID: qv.Get("entity"), AppID: qv.Get("app"),
		AppIDs: s.appIDs(), Mode: mode, From: from, To: to})
	switch {
	case err != nil:
		d.fail(w, err)
		return
	case waiting > 0:
		// An archive that silently misses documents is worse than none.
		w.Header().Set("Retry-After", "10")
		http.Error(w, fmt.Sprintf("%d PDFs of this month are still being prepared. Try again in a moment.", waiting), http.StatusConflict)
		return
	case len(files) == 0:
		http.Error(w, "No invoices or credit notes are dated in this month.", http.StatusNotFound)
		return
	}
	name := "invoices-" + month
	if mode != "live" {
		name += "-" + mode
	}
	// Streamed, one PDF in memory at a time (see reportZip).
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"`, name))
	zw := zip.NewWriter(w)
	for _, f := range files {
		pdf, err := d.o.Invoice.PDF(ctx, f.blobID)
		if err == nil {
			err = writeZipFile(zw, f.name, from, pdf)
		}
		if err != nil {
			// Not closed: the client must see a broken archive, not a short one.
			d.o.Logger.Error("dashboard: invoices zip", "err", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		d.o.Logger.Error("dashboard: invoices zip", "err", err)
	}
}

func writeZipFile(zw *zip.Writer, name string, stamp time.Time, data []byte) error {
	fw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: stamp})
	if err != nil {
		return err
	}
	_, err = fw.Write(data)
	return err
}

// pdfDisposition is the Content-Disposition of a PDF: a download, or shown in
// the browser when the request asks to view it (?view=1).
func pdfDisposition(r *http.Request) string {
	if r.URL.Query().Get("view") == "1" {
		return "inline"
	}
	return "attachment"
}
