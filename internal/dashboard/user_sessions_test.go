package dashboard

import (
	"net/url"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestAgo(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		10 * time.Second: "just now", time.Minute: "1 minute ago", 5*time.Minute + 30*time.Second: "5 minutes ago",
		time.Hour: "1 hour ago", 3 * time.Hour: "3 hours ago", 50 * time.Hour: "2 days ago",
	} {
		if got := ago(now, now.Add(-d)); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestDeviceName(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36":               "Chrome on Windows",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15":        "Safari on macOS",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0 Mobile":        "Chrome on iPhone",
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                    "Firefox on Linux",
		"Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Mobile Safari/537.36 EdgA/131 Edg/131": "Edge on Android",
		"curl/8.5.0": "curl", "": "Unknown device", "SomeBot": "Other device",
	} {
		if got := deviceName(ua); got != want {
			t.Errorf("deviceName(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestAdminSeesAndEndsAUsersSessions(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.roleClient("admin")
		e.roleClient("viewer") // signs the viewer in: one live session
		viewer, err := db.UserByEmail(ctx, "viewer@example.com")
		if err != nil {
			t.Fatal(err)
		}
		sess, err := db.ListUserSessions(ctx, viewer.ID)
		if err != nil || len(sess) != 1 {
			t.Fatalf("viewer sessions = %d, %v", len(sess), err)
		}
		sid := sess[0].ID

		has(t, e.pageOK(admin, "/dashboard/users"), "1 active", "/dashboard/users/"+viewer.ID+"#sessions")
		page := e.pageOK(admin, "/dashboard/users/"+viewer.ID)
		has(t, page, "Sessions", "1 active", "IP address", "Location", "First activity", "Last activity", "just now",
			"/dashboard/users/"+viewer.ID+"/sessions/"+sid+"/revoke", "Sign out this session")
		tok := csrfOf(t, page)

		// Another user's session id ends nothing.
		adminRow, _ := db.UserByEmail(ctx, "admin@example.com")
		mine, _ := db.ListUserSessions(ctx, adminRow.ID)
		r, _ := e.post(admin, "/dashboard/users/"+viewer.ID+"/sessions/"+mine[0].ID+"/revoke", url.Values{"csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/users/"+viewer.ID+"?n=sessiongone#sessions" {
			t.Errorf("foreign session = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		if left, _ := db.ListUserSessions(ctx, adminRow.ID); len(left) != 1 {
			t.Errorf("admin's own session was ended")
		}

		r, _ = e.post(admin, "/dashboard/users/"+viewer.ID+"/sessions/"+sid+"/revoke", url.Values{"csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/users/"+viewer.ID+"?n=sessionended#sessions" {
			t.Errorf("revoke = %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		if left, _ := db.ListUserSessions(ctx, viewer.ID); len(left) != 0 {
			t.Errorf("session still there: %d", len(left))
		}
		if got := e.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'user.session_revoke' AND target = '` + viewer.ID + `'`); got != 1 {
			t.Errorf("audit rows = %d", got)
		}
		has(t, e.pageOK(admin, "/dashboard/users/"+viewer.ID+"?n=sessionended"), "Session signed out.", "0 active", "Not signed in anywhere.")
	})
}

func TestIdleSessionsAreNotCounted(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.roleClient("admin")
		e.roleClient("viewer")
		viewer, _ := db.UserByEmail(ctx, "viewer@example.com")
		// The viewer has been idle past the 12 h limit.
		stale := e.clk.Now().Add(-13 * time.Hour).UnixMilli()
		if err := db.Write(ctx, func(tx store.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE user_id = ?`, stale, viewer.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		has(t, e.pageOK(admin, "/dashboard/users"), "none")
		page := e.pageOK(admin, "/dashboard/users/"+viewer.ID)
		has(t, page, "0 active", "Not signed in anywhere.")
	})
}

func TestOnlyUserManagersEndOthersSessions(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		op := e.roleClient("operator")
		e.roleClient("viewer")
		viewer, _ := db.UserByEmail(ctx, "viewer@example.com")
		sess, _ := db.ListUserSessions(ctx, viewer.ID)
		tok := e.authedCSRF(op)
		if r, _ := e.post(op, "/dashboard/users/"+viewer.ID+"/sessions/"+sess[0].ID+"/revoke", url.Values{"csrf": {tok}}); r.StatusCode != 403 {
			t.Errorf("operator revoke = %d, want 403", r.StatusCode)
		}
		if left, _ := db.ListUserSessions(ctx, viewer.ID); len(left) != 1 {
			t.Errorf("operator ended a session")
		}
	})
}
