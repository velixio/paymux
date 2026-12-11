package dashboard

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/store"
)

// userSession is one live session of a user, as an admin sees it on the
// user's page: where and on what it signed in, and when it was last used.
type userSession struct {
	ID, Device, Location, IP, Network, UserAgent string
	First, FirstAgo, Last, LastAgo               string
	Confirmed, Expires                           string
	Remembered, Current                          bool
}

// live reports whether a stored session still signs its holder in: before its
// absolute end and not idle for longer than the policy allows.
func (lim sessionLimits) live(s store.SessionRow, now time.Time) bool {
	idle := lim.idle
	if s.Remember && lim.remember > 0 {
		idle = lim.remember
	}
	return now.Before(s.ExpiresAt) && now.Sub(s.LastSeenAt) <= idle
}

// liveSessions are the user's sessions that still sign them in, most recently
// used first.
func (d *Dashboard) liveSessions(ctx context.Context, userID string) ([]store.SessionRow, error) {
	rows, err := d.o.DB.ListUserSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	lim, now := d.sessionLimits(ctx), d.o.Now()
	var out []store.SessionRow
	for _, r := range rows {
		if lim.live(r, now) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastSeenAt.After(out[j].LastSeenAt) })
	return out, nil
}

func (d *Dashboard) userSessionViews(ctx context.Context, s *session, userID string) ([]userSession, error) {
	rows, err := d.liveSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	now := d.o.Now()
	out := make([]userSession, 0, len(rows))
	for _, x := range rows {
		loc := d.o.Geo.Locate(x.IP)
		if loc == "" {
			loc = "Unknown location"
		}
		out = append(out, userSession{ID: x.ID, Device: deviceName(x.UserAgent), Location: loc, IP: x.IP, Network: x.IPHint, UserAgent: x.UserAgent,
			First: d.fmtTimeHuman(x.CreatedAt), FirstAgo: ago(now, x.CreatedAt), Last: d.fmtTimeHuman(x.LastSeenAt), LastAgo: ago(now, x.LastSeenAt),
			Confirmed: d.fmtTime(x.AuthenticatedAt), Expires: d.fmtTime(x.ExpiresAt), Remembered: x.Remember, Current: x.ID == s.ID})
	}
	return out, nil
}

// fmtTimeHuman is the dashboard's displayed date style ("11 Dec 2026, 14:26"),
// for a date that shares its cell with other text.
func (d *Dashboard) fmtTimeHuman(t time.Time) string {
	return t.In(d.location()).Format("2 Jan 2006, 15:04")
}

// ago says how long before now t was, in the largest whole unit.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	if d < time.Minute {
		return "just now"
	}
	unit := func(n int, name string) string {
		if n == 1 {
			return "1 " + name + " ago"
		}
		return fmt.Sprintf("%d %ss ago", n, name)
	}
	switch {
	case d < time.Hour:
		return unit(int(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return unit(int(d/time.Hour), "hour")
	default:
		return unit(int(d/(24*time.Hour)), "day")
	}
}

// deviceName is "Browser on OS" from a user agent, as far as it can tell.
func deviceName(ua string) string {
	l := strings.ToLower(ua)
	browser := ""
	for _, b := range []struct{ key, name string }{
		{"edg/", "Edge"}, {"opr/", "Opera"}, {"samsungbrowser", "Samsung Internet"}, {"firefox/", "Firefox"},
		{"fxios", "Firefox"}, {"crios", "Chrome"}, {"chrome/", "Chrome"}, {"safari/", "Safari"}, {"curl/", "curl"},
	} {
		if strings.Contains(l, b.key) {
			browser = b.name
			break
		}
	}
	os := ""
	for _, o := range []struct{ key, name string }{
		{"iphone", "iPhone"}, {"ipad", "iPad"}, {"android", "Android"}, {"windows", "Windows"},
		{"mac os x", "macOS"}, {"macintosh", "macOS"}, {"cros", "ChromeOS"}, {"linux", "Linux"},
	} {
		if strings.Contains(l, o.key) {
			os = o.name
			break
		}
	}
	switch {
	case browser != "" && os != "":
		return browser + " on " + os
	case browser != "":
		return browser
	case os != "":
		return os
	case strings.TrimSpace(ua) == "":
		return "Unknown device"
	}
	return "Other device"
}

// userSessionRevoke signs one session of the user out.
func (d *Dashboard) userSessionRevoke(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	sid := r.PathValue("sid")
	found, err := d.o.DB.DeleteUserSession(r.Context(), u.ID, sid)
	if err != nil {
		d.fail(w, err)
		return
	}
	if !found {
		http.Redirect(w, r, prefix+"/users/"+u.ID+"?n=sessiongone#sessions", http.StatusSeeOther)
		return
	}
	if err := d.record(r.Context(), r, s, "user.session_revoke", u.ID, nil, map[string]any{"session": sid}); err != nil {
		d.fail(w, err)
		return
	}
	if sid == s.ID {
		d.clearCookie(w, cookieSession)
		http.Redirect(w, r, prefix+"/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n=sessionended#sessions", http.StatusSeeOther)
}
