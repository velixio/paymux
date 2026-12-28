package invoice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/domains"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/invoice/render"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
)

// AlertNotSent is raised when a client's invoice could not be emailed: the
// client is waiting for it to be able to pay.
const AlertNotSent = "invoice.not_sent"

var errNoSender = errors.New("no email sender is set up for this app: add one under Email senders, then resend")

// mailerFor is the mailer of an app and whether it sends anything.
func (s *Service) mailerFor(ctx context.Context, appID string) (notify.Mailer, bool, error) {
	if s.senders != nil {
		return s.senders.For(ctx, appID)
	}
	_, noop := s.mailer.(notify.NoopMailer)
	return s.mailer, !noop, nil
}

// deliverToClient emails a document of an invoice issued before payment,
// whatever invoice_delivery says: without it the client cannot pay. A failure
// is alerted once; a missing sender is not retried, as only a person can fix it.
func (s *Service) deliverToClient(ctx context.Context, kind, id string, parts docParts, c store.Customer, pdf []byte) error {
	var sends []store.DocumentSend
	if err := s.db.Read(ctx, func(q store.Querier) (err error) { sends, err = store.DocumentSends(ctx, q, kind, id); return }); err != nil {
		return err
	}
	for _, d := range sends {
		if d.Status == "sent" || d.Status == sendSuppressed {
			return nil
		}
	}
	err := error(nil)
	if strings.TrimSpace(c.Email) == "" {
		err = errors.New("the customer has no email address")
		rec := store.DocumentSend{ID: ids.New("snd"), Kind: kind, DocID: id, Status: "failed", Error: err.Error(), SentAt: s.now().UTC()}
		if e := s.db.Write(ctx, func(tx store.Tx) error { return store.InsertDocumentSend(ctx, tx, rec) }); e != nil {
			return e
		}
	} else {
		err = s.send(ctx, kind, id, parts, c, pdf)
	}
	if err == nil {
		return nil
	}
	alert := alertPayload{Kind: AlertNotSent, Message: fmt.Sprintf("%s was issued but not emailed: %v.", parts.number, err),
		Refs: map[string]string{"document": id, "payment": parts.paymentID, "number": parts.number}}
	if e := s.db.Write(ctx, func(tx store.Tx) error { return s.enqueueAlert(ctx, tx, AlertNotSent+":"+id, alert) }); e != nil {
		return e
	}
	if errors.Is(err, errNoSender) || strings.TrimSpace(c.Email) == "" {
		return nil
	}
	return err
}

// clientMail is the text a client's invoice is sent with.
func clientMail(name, supplier string, parts docParts) string {
	d := parts.doc
	var b strings.Builder
	fmt.Fprintf(&b, "Hello %s,\n\nPlease find invoice %s from %s attached as a PDF.\n\n", name, parts.number, supplier)
	fmt.Fprintf(&b, "Amount due: %s\nDue date: %s\n\n", render.AmountDue(d), d.Due.On.Format("2 January 2006"))
	fmt.Fprintf(&b, "The bank details are on the invoice. Please quote %s with your transfer.\n", parts.number)
	if d.Due.URL != "" {
		fmt.Fprintf(&b, "\nView the invoice online: %s\n", d.Due.URL)
	}
	return b.String()
}

// ServePay serves POST /i/{id}/pay?t=: it takes the holder of an unpaid
// invoice's link to the pay page. It is a POST because it replaces the pay
// page's secret, which a link preview must not do.
func (s *Service) ServePay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	id, token := r.PathValue("id"), r.URL.Query().Get("t")
	var inv store.Invoice
	err := s.db.Read(r.Context(), func(q store.Querier) (err error) { inv, err = store.GetInvoice(r.Context(), q, id); return })
	if errors.Is(err, store.ErrNotFound) || err == nil && (token == "" || !tokenMatches(token, inv.AccessTokenHash) || !domains.ServesApp(r.Context(), inv.AppID)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if s.payPage == nil || !payOnline(inv) {
		http.NotFound(w, r)
		return
	}
	secret, err := s.payPage(r.Context(), inv.PaymentID)
	switch {
	case errors.Is(err, core.ErrInvalidState), errors.Is(err, core.ErrInvalid):
		// Paid or canceled meanwhile: the invoice's page says so.
		http.Redirect(w, r, "/i/"+inv.ID+"?t="+url.QueryEscape(token), http.StatusSeeOther)
	case err != nil:
		http.Error(w, "internal error", http.StatusInternalServerError)
	default:
		http.Redirect(w, r, "/pay/"+inv.PaymentID+"?t="+url.QueryEscape(secret), http.StatusSeeOther)
	}
}
