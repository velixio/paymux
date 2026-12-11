package dashboard

import (
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/qrcode"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

var enrolSecretRE = regexp.MustCompile(`<code id="totp-secret">([A-Z2-7]+)</code>`)

func (e *env) users() Users { return Users{DB: e.db, Now: e.clk.Now} }

// checkQR fails unless body shows the secret's setup link as a QR code, and
// returns the secret.
func checkQR(t *testing.T, body string) string {
	t.Helper()
	m := enrolSecretRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no secret on the page:\n%s", body)
	}
	uri := regexp.MustCompile(`id="totp-uri">([^<]+)<`).FindStringSubmatch(body)
	if uri == nil || !strings.Contains(html.UnescapeString(uri[1]), "secret="+m[1]) {
		t.Fatalf("setup link missing or for another key: %v", uri)
	}
	code, err := qrcode.New(html.UnescapeString(uri[1]))
	if err != nil || !strings.Contains(body, `<path d="`+code.Path()+`"`) || !strings.Contains(body, "Scan this QR code") {
		t.Fatalf("the QR code of the setup link is not on the page (%v)", err)
	}
	return m[1]
}

// A new user sets up two-factor sign-in themselves: right after the password
// they get the QR code and the code box, with no code from an admin.
func TestFirstSignInShowsTheQRCodeAtOnce(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		id, _ := e.seedUser("newbie@example.com", "viewer", false)
		if r, _ := e.passwordStep(e.c, "newbie@example.com", goodPW); r.StatusCode != 303 {
			t.Fatalf("password step: %d", r.StatusCode)
		}
		_, page := e.get(e.c, "/dashboard/login/totp")
		secret := checkQR(t, page)
		if strings.Contains(page, "enrol_code") {
			t.Error("the page still asks for an enrolment code")
		}
		// A reload shows the same key: the app scanned first keeps working.
		if _, again := e.get(e.c, "/dashboard/login/totp"); checkQR(t, again) != secret {
			t.Error("the secret changed on reload")
		}
		r, body := e.post(e.c, "/dashboard/login/totp", url.Values{"code": {"000000"}, "csrf": {csrfOf(t, page)}})
		if sessionCookie(r) != nil || !strings.Contains(body, "Invalid code") {
			t.Fatalf("a wrong code was accepted: %d", r.StatusCode)
		}
		r, _ = e.post(e.c, "/dashboard/login/totp", url.Values{"code": {totpFor(secret, e.clk.Now(), 0)}, "csrf": {csrfOf(t, body)}})
		if r.StatusCode != 303 || sessionCookie(r) == nil {
			t.Fatalf("confirm: %d", r.StatusCode)
		}
		if u, _ := db.UserByID(ctx, id); u.TOTPLastStep < 0 {
			t.Error("still not enrolled")
		}
	})
}

// Creating a user shows no code; the user page offers no code either.
func TestCreatingAUserIssuesNoCode(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.roleClient("admin")
		tok := csrfOf(t, e.pageOK(admin, "/dashboard/users"))
		r, _ := e.post(admin, "/dashboard/users", url.Values{"email": {"new@example.com"}, "role": {"viewer"}, "password": {goodPW}, "csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/users?n=created" {
			t.Fatalf("create: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		u, err := db.UserByEmail(ctx, "new@example.com")
		if err != nil {
			t.Fatal(err)
		}
		if has, _ := db.HasEnrolmentToken(ctx, u.ID); has {
			t.Error("an enrolment code was issued")
		}
		page := e.pageOK(admin, "/dashboard/users/"+u.ID)
		if strings.Contains(page, "Enrolment code") || strings.Contains(page, "/reset-2fa") {
			t.Error("the page of a user without 2FA offers a code or a reset")
		}
	})
}

// An admin resets another user's second factor; never an admin's (that is CLI
// only) and never their own (that is the account page).
func TestAdminResetsTwoFactorButNotForAdmins(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		admin := e.roleClient("admin")
		opID, opSecret := e.seedUser("op@example.com", "operator", true)
		op := e.client()
		e.login(op, "op@example.com", opSecret)
		otherAdmin, _ := e.seedUser("boss@example.com", "admin", true)

		page := e.pageOK(admin, "/dashboard/users/"+opID)
		if !strings.Contains(page, "/dashboard/users/"+opID+"/reset-2fa") {
			t.Fatal("no reset button for an enrolled operator")
		}
		if p := e.pageOK(admin, "/dashboard/users/"+otherAdmin); strings.Contains(p, "/reset-2fa") || !strings.Contains(p, "paymux user reset-2fa") {
			t.Error("an admin's page offers a reset in the UI or does not point to the CLI")
		}
		tok := csrfOf(t, page)
		r, _ := e.post(admin, "/dashboard/users/"+opID+"/reset-2fa", url.Values{"csrf": {tok}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/users/"+opID+"?n=totpreset" {
			t.Fatalf("reset: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		if u, _ := db.UserByID(ctx, opID); u.TOTPLastStep >= 0 || u.TOTPSecretEnc != nil {
			t.Error("the second factor was kept")
		}
		if e.live(op) {
			t.Error("the user was not signed out")
		}
		if auditCount(t, db, "user.totp_reset") != 1 {
			t.Error("the reset is not audited")
		}
		// Their next sign-in goes straight to a new QR code.
		e.passwordStep(op, "op@example.com", goodPW)
		_, p := e.get(op, "/dashboard/login/totp")
		checkQR(t, p)

		if r, _ := e.post(admin, "/dashboard/users/"+otherAdmin+"/reset-2fa", url.Values{"csrf": {tok}}); r.StatusCode != 403 {
			t.Errorf("an admin's 2FA was reset in the UI: %d", r.StatusCode)
		}
		if u, _ := db.UserByID(ctx, otherAdmin); u.TOTPLastStep < 0 {
			t.Error("the other admin lost their second factor")
		}
		if r, _ := e.post(admin, "/dashboard/users/usr_admin/reset-2fa", url.Values{"csrf": {tok}}); r.StatusCode != 400 {
			t.Errorf("own reset: %d", r.StatusCode)
		}
		viewer := e.roleClient("viewer")
		vt := csrfOf(t, e.pageOK(viewer, "/dashboard/payments"))
		if r, _ := e.post(viewer, "/dashboard/users/"+otherAdmin+"/reset-2fa", url.Values{"csrf": {vt}}); r.StatusCode != 403 {
			t.Errorf("a viewer reset 2FA: %d", r.StatusCode)
		}
	})
}

// Anyone signed in, admins included, can move to a new authenticator: the old
// one keeps working until a code from the new one is confirmed.
func TestUsersChangeTheirOwnAuthenticator(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		_, oldSecret := e.seedUser("root@example.com", "admin", true)
		c := e.client()
		e.login(c, "root@example.com", oldSecret)
		other := e.client()
		e.clk.Add(30 * time.Second)
		e.login(other, "root@example.com", oldSecret)

		if acct := e.pageOK(c, "/dashboard/account"); !strings.Contains(acct, `href="/dashboard/account/2fa"`) {
			t.Fatal("the account page has no link to change the authenticator")
		}
		page := e.pageOK(c, "/dashboard/account/2fa")
		secret := checkQR(t, page)
		if secret == oldSecret {
			t.Fatal("the current secret is shown again")
		}
		if again := e.pageOK(c, "/dashboard/account/2fa"); checkQR(t, again) != secret {
			t.Error("a reload changed the new secret before it was confirmed")
		}
		// A code from the old app does not confirm the new one.
		r, body := e.post(c, "/dashboard/account/2fa", url.Values{"code": {totpFor(oldSecret, e.clk.Now(), 1)}, "csrf": {csrfOf(t, page)}})
		if r.StatusCode != 200 || !strings.Contains(body, "Invalid code") {
			t.Fatalf("wrong code: %d", r.StatusCode)
		}
		r, _ = e.post(c, "/dashboard/account/2fa", url.Values{"code": {totpFor(secret, e.clk.Now(), 0)}, "csrf": {csrfOf(t, body)}})
		if r.StatusCode != 303 || r.Header.Get("Location") != "/dashboard/account?n=totp" {
			t.Fatalf("confirm: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
		if !e.live(c) || e.live(other) {
			t.Error("this session should stay and the other one end")
		}
		if auditCount(t, db, "user.totp_change") != 1 {
			t.Error("the change is not audited")
		}
		// From now on the new app signs in and the old one does not.
		e.clk.Add(time.Minute)
		c2 := e.client()
		e.passwordStep(c2, "root@example.com", goodPW)
		_, p := e.get(c2, "/dashboard/login/totp")
		if r, _ := e.post(c2, "/dashboard/login/totp", url.Values{"code": {totpFor(oldSecret, e.clk.Now(), 0)}, "csrf": {csrfOf(t, p)}}); sessionCookie(r) != nil {
			t.Error("the old authenticator still signs in")
		}
		e.clk.Add(30 * time.Second)
		e.login(e.client(), "root@example.com", secret)
	})
}

// A stale sign-in has to be confirmed before a new secret is shown, and an
// unconfirmed secret expires.
func TestChangingTheAuthenticatorNeedsARecentSignIn(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		_, secret := e.seedUser("viewer@example.com", "viewer", true)
		c := e.client()
		e.loginAs(c, "viewer@example.com", secret, true)
		page := e.pageOK(c, "/dashboard/account/2fa")
		e.clk.Add(16 * time.Minute)
		_, body := e.post(c, "/dashboard/account/2fa", url.Values{"code": {"123456"}, "csrf": {csrfOf(t, page)}})
		if !strings.Contains(body, "That setup expired") {
			t.Error("an expired setup was not started over")
		}
		e.clk.Add(11 * time.Hour)
		e.pageOK(c, "/dashboard/payments")
		e.clk.Add(2 * time.Hour) // 13 hours since the sign-in; the session was used 2 hours ago
		r, _ := e.get(c, "/dashboard/account/2fa")
		if r.StatusCode != 303 || !strings.HasPrefix(r.Header.Get("Location"), "/dashboard/reauth") {
			t.Errorf("stale sign-in: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})
}
