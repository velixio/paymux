package dashboard

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/vpncheck"
)

// vpnCheckView is the VPN check section of the settings.
type vpnCheckView struct {
	vpncheck.Status
	UsedS, LimitS, LeftS         string
	LastOKS, LastErrorS, WarnByS string
	CanWrite, TestOK             bool
}

func (d *Dashboard) vpnCheckView(r *http.Request, s *session) (*vpnCheckView, error) {
	if d.o.VPNCheck == nil {
		return nil, nil
	}
	st, err := d.o.VPNCheck.Status(r.Context())
	if err != nil {
		return nil, err
	}
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("2 Jan 2006, 15:04 UTC")
	}
	return &vpnCheckView{Status: st, UsedS: groupDigits(st.Used), LimitS: groupDigits(st.DailyLimit), LeftS: groupDigits(st.Left),
		LastOKS: at(st.LastOKAt), LastErrorS: at(st.LastErrorAt), WarnByS: strings.Join(st.WarnBy, " and "),
		CanWrite: s.can(authz.SettingsWrite), TestOK: r.URL.Query().Get("vpn_test") == "ok"}, nil
}

// groupDigits writes n with a comma between thousands.
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func (d *Dashboard) vpnCheckSave(w http.ResponseWriter, r *http.Request, s *session) {
	if d.o.VPNCheck == nil {
		http.NotFound(w, r)
		return
	}
	limit, err := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("daily_limit")))
	if err != nil {
		d.renderSettings(w, r, s, http.StatusBadRequest, "the daily limit must be a whole number")
		return
	}
	err = d.o.VPNCheck.Save(r.Context(), s.auditActor(), r.PostForm.Get("enabled") != "", r.PostForm.Get("api_key"), limit)
	var invalid vpncheck.ErrInvalid
	if errors.As(err, &invalid) {
		d.renderSettings(w, r, s, http.StatusBadRequest, invalid.Error())
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/settings/vpn-check", http.StatusSeeOther)
}

func (d *Dashboard) vpnCheckTest(w http.ResponseWriter, r *http.Request, s *session) {
	if d.o.VPNCheck == nil {
		http.NotFound(w, r)
		return
	}
	if err := d.o.VPNCheck.Test(r.Context()); err != nil {
		msg := strings.TrimPrefix(strings.TrimPrefix(err.Error(), "iprep: "), "vpncheck: ")
		switch {
		case errors.Is(err, iprep.ErrBadKey):
			msg = "vpnapi.io refused the API key. Copy it again from vpnapi.io and save it."
		case errors.Is(err, iprep.ErrLimit):
			msg = "The key is accepted, but its lookups for today are used up."
		}
		d.renderSettings(w, r, s, http.StatusBadRequest, msg)
		return
	}
	http.Redirect(w, r, prefix+"/settings/vpn-check?vpn_test=ok", http.StatusSeeOther)
}
