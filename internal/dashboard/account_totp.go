package dashboard

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/auth"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/qrcode"
	"github.com/velixio/paymux/internal/store"
)

// newTOTPTTL is how long a new authenticator secret waits, unconfirmed, for its
// first code. Until a code from the new app is accepted, the old one stays.
const newTOTPTTL = 15 * time.Minute

type newTOTP struct {
	secret, uri string
	at          time.Time
}

// newTOTPs holds at most one unconfirmed secret per session, in memory only:
// a restart forgets it and the person starts the change again.
type newTOTPs struct {
	mu sync.Mutex
	m  map[string]newTOTP
}

// get returns the session's unconfirmed secret, if one is still fresh.
func (p *newTOTPs) get(sessionID string, now time.Time) (newTOTP, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.m[sessionID]
	if !ok || now.Sub(t.at) > newTOTPTTL {
		delete(p.m, sessionID)
		return newTOTP{}, false
	}
	return t, true
}

func (p *newTOTPs) put(sessionID string, t newTOTP) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]newTOTP{}
	}
	for id, x := range p.m {
		if t.at.Sub(x.at) > newTOTPTTL {
			delete(p.m, id)
		}
	}
	p.m[sessionID] = t
}

func (p *newTOTPs) drop(sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, sessionID)
}

// accountTOTPPage shows a new secret as a QR code for the signed-in user to
// scan; their current authenticator keeps working until a code from the new
// one is confirmed. It needs a recent sign-in, like other sensitive changes.
func (d *Dashboard) accountTOTPPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderAccountTOTP(w, r, s, http.StatusOK, "")
}

func (d *Dashboard) renderAccountTOTP(w http.ResponseWriter, r *http.Request, s *session, status int, msg string) {
	now := d.o.Now()
	t, ok := d.newTOTP.get(s.ID, now)
	if !ok {
		secret, uri, err := auth.NewTOTPSecret(issuer, s.User.Email)
		if err != nil {
			d.fail(w, err)
			return
		}
		t = newTOTP{secret: secret, uri: uri, at: now}
		d.newTOTP.put(s.ID, t)
	}
	v := d.shell(r, s, "", "Two-factor authentication")
	v.Error, v.Email, v.TOTPOn = msg, s.User.Email, s.User.TOTPLastStep >= 0
	v.TOTPSecret, v.TOTPURI = t.secret, t.uri
	if code, err := qrcode.New(t.uri); err == nil {
		v.TOTPQRPath, v.TOTPQRBox = code.Path(), code.ViewBox()
	}
	d.render(w, status, "dash_account_totp", v)
}

// accountTOTPSubmit confirms the new authenticator with a code from it, then
// replaces the old secret and signs out the user's other sessions.
func (d *Dashboard) accountTOTPSubmit(w http.ResponseWriter, r *http.Request, s *session) {
	now := d.o.Now()
	email := strings.ToLower(strings.TrimSpace(s.User.Email))
	key := d.limitKey(email, r)
	if d.lim.locked(key, now) || d.acctTOTP.locked(email, now) {
		d.renderAccountTOTP(w, r, s, http.StatusTooManyRequests, msgLockedOut)
		return
	}
	t, ok := d.newTOTP.get(s.ID, now)
	if !ok {
		d.renderAccountTOTP(w, r, s, http.StatusOK, "That setup expired. Scan this new QR code and enter the code it shows.")
		return
	}
	code := strings.Join(strings.Fields(r.PostForm.Get("code")), "")
	step, valid := auth.ValidateTOTP(t.secret, code, now, -1)
	if !valid {
		d.lim.fail(key, now)
		d.acctTOTP.fail(email, now)
		d.renderAccountTOTP(w, r, s, http.StatusOK, msgBadCode)
		return
	}
	enc, err := d.o.Box.Seal([]byte(t.secret), totpAAD(s.User.ID))
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.o.DB.ReplaceUserTOTP(r.Context(), s.User.ID, enc, step); err != nil {
		d.fail(w, err)
		return
	}
	d.newTOTP.drop(s.ID)
	d.lim.reset(key)
	// Whoever held the old authenticator may hold a session too.
	if _, err := d.o.DB.DeleteUserSessionsExcept(r.Context(), s.User.ID, s.ID); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.noteTOTPSet(r, s.User, "user.totp_change"); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/account?n=totp", http.StatusSeeOther)
}

// noteTOTPSet records that the user attached an authenticator (first setup or
// a change): in the audit log with where it came from, and as an alert, so an
// admin notices one nobody expected.
func (d *Dashboard) noteTOTPSet(r *http.Request, u store.UserRow, action string) error {
	ip := d.clientIP(r)
	where := d.o.Geo.Locate(ip)
	after := map[string]string{"email": u.Email, "network": ipHint(ip)}
	if where != "" {
		after["location"] = where
	} else {
		where = "an unknown location"
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		return err
	}
	if err := d.o.DB.Write(r.Context(), func(tx store.Tx) error {
		return audit.Record(r.Context(), tx, audit.Entry{OrgID: org, Actor: audit.Actor{Type: audit.ActorUser, ID: u.ID}, Action: action, Target: u.ID,
			After: after, IP: ip})
	}); err != nil {
		return err
	}
	verb := "set up two-factor sign-in"
	if action == "user.totp_change" {
		verb = "changed their authenticator"
	}
	return d.o.Alerts.Record(r.Context(), notify.Alert{Severity: notify.SeverityInfo, Kind: "user.totp_set",
		Message: fmt.Sprintf("%s %s from %s (%s). If that was not them, reset their two-factor sign-in.", u.Email, verb, where, ipHint(ip)),
		Refs:    map[string]string{"user": u.ID, "at": d.o.Now().UTC().Format(time.RFC3339)}}, d.o.Now())
}
