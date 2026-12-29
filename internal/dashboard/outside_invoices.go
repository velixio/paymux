package dashboard

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
)

// outsideView is an invoice issued in another tool, or the form to add one.
type outsideView struct {
	New, CanEdit                              bool
	ID, Entity, Source, Number, IssuedOn      string
	Buyer, Currency, Amount, Note, Total, PDF string
	Today                                     string
}

const outsidePrefix = prefix + "/outside-invoices"

func (d *Dashboard) routesOutsideInvoices() {
	m := d.mux
	m.HandleFunc("GET "+outsidePrefix+"/new", d.authed(authz.SettingsWrite, d.orgWide(d.outsideNew)))
	m.HandleFunc("POST "+outsidePrefix, d.authed(authz.SettingsWrite, d.orgWide(d.outsideCreate)))
	m.HandleFunc("GET "+outsidePrefix+"/{id}", d.authed(authz.PaymentRead, d.orgWide(d.outsidePage)))
	m.HandleFunc("GET "+outsidePrefix+"/{id}/pdf", d.authed(authz.PaymentRead, d.orgWide(d.outsidePDF)))
	m.HandleFunc("POST "+outsidePrefix+"/{id}/remove", d.authed(authz.SettingsWrite, d.orgWide(d.outsideRemove)))
}

func (d *Dashboard) outsideNew(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderOutsideForm(w, r, s, http.StatusOK, outsideView{Currency: "USD"}, "")
}

func (d *Dashboard) renderOutsideForm(w http.ResponseWriter, r *http.Request, s *session, status int, f outsideView, errMsg string) {
	v := d.shell(r, s, "invoices", "Add an invoice issued elsewhere")
	var err error
	if v.Entities, err = d.entityOpts(r, s); err != nil {
		d.fail(w, err)
		return
	}
	f.New, f.CanEdit, f.Today = true, true, d.today()
	v.Outside, v.Error = &f, errMsg
	d.render(w, status, "dash_outside_invoice", v)
}

func (d *Dashboard) outsideCreate(w http.ResponseWriter, r *http.Request, s *session) {
	get := func(k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }
	f := outsideView{Entity: get("entity"), Source: get("source"), Number: get("number"), IssuedOn: get("issued_on"), Buyer: get("buyer"),
		Currency: get("currency"), Amount: get("amount"), Note: get("note")}
	again := func(msg string) { d.renderOutsideForm(w, r, s, http.StatusBadRequest, f, msg) }
	total, err := majorToMinor(f.Amount, f.Currency)
	if err != nil {
		again("Enter the total as an amount such as 2,500.00.")
		return
	}
	pdf, err := formFile(r, "pdf", invoice.MaxOutsidePDFBytes)
	if err != nil {
		d.fail(w, err)
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	id, err := d.o.Invoice.AddOutside(r.Context(), s.auditActor(), store.OutsideInvoice{OrgID: org, Mode: d.mode(r, s), TaxEntityID: f.Entity, Source: f.Source,
		Number: f.Number, IssuedOn: f.IssuedOn, Buyer: f.Buyer, Currency: f.Currency, Total: total, Note: f.Note}, pdf)
	if msg := refused(err); msg != "" {
		again(msg)
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, outsidePrefix+"/"+id, http.StatusSeeOther)
}

// formFile reads an uploaded file, up to one byte more than limit so that the
// caller can tell a file that is too large. No file gives nil.
func formFile(r *http.Request, name string, limit int64) ([]byte, error) {
	if r.MultipartForm == nil || len(r.MultipartForm.File[name]) == 0 {
		return nil, nil
	}
	fh, err := r.MultipartForm.File[name][0].Open()
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return io.ReadAll(io.LimitReader(fh, limit+1))
}

// outside loads the request's invoice if it is the org's and of the mode
// shown, or answers the request itself.
func (d *Dashboard) outside(w http.ResponseWriter, r *http.Request, s *session) (store.OutsideInvoice, bool) {
	var o store.OutsideInvoice
	err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		o, err = store.GetOutsideInvoice(r.Context(), q, r.PathValue("id"))
		return
	})
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && (!d.inOrg(r.Context(), o.OrgID) || o.Mode != d.mode(r, s)):
		http.NotFound(w, r)
	case err != nil:
		d.fail(w, err)
	default:
		return o, true
	}
	return o, false
}

func (d *Dashboard) outsidePage(w http.ResponseWriter, r *http.Request, s *session) {
	o, ok := d.outside(w, r, s)
	if !ok {
		return
	}
	v := d.shell(r, s, "invoices", "Invoice "+o.Number)
	ents, err := d.entityOpts(r, s)
	if err != nil {
		d.fail(w, err)
		return
	}
	ov := &outsideView{CanEdit: s.can(authz.SettingsWrite), ID: o.ID, Source: o.Source, Number: o.Number, IssuedOn: o.IssuedOn, Buyer: o.Buyer,
		Note: o.Note, Total: fmtMoney(o.Total, o.Currency), PDF: outsidePrefix + "/" + o.ID + "/pdf"}
	for _, e := range ents {
		if e.ID == o.TaxEntityID {
			ov.Entity = e.Name
		}
	}
	v.Outside = ov
	d.render(w, http.StatusOK, "dash_outside_invoice", v)
}

func (d *Dashboard) outsidePDF(w http.ResponseWriter, r *http.Request, s *session) {
	if o, ok := d.outside(w, r, s); ok {
		d.servePDF(w, r, o.PDFBlob, fileSafe(o.Number))
	}
}

func (d *Dashboard) outsideRemove(w http.ResponseWriter, r *http.Request, s *session) {
	o, ok := d.outside(w, r, s)
	if !ok {
		return
	}
	if err := d.o.Invoice.RemoveOutside(r.Context(), s.auditActor(), o.ID); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/invoices", http.StatusSeeOther)
}

// fileSafe makes a number typed by hand safe as a file name, in a header and in
// an archive.
func fileSafe(number string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			return c
		}
		return '-'
	}, number)
}

// ulidOf is the part of an id that orders it by time, whatever its prefix.
func ulidOf(id string) string { _, u, _ := strings.Cut(id, "_"); return u }

// cursorFor is a list cursor for ids of another prefix.
func cursorFor(idPrefix, after string) string {
	if after == "" {
		return ""
	}
	return idPrefix + "_" + ulidOf(after)
}
