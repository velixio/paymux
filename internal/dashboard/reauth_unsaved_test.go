package dashboard

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

// A form post refused for a stale sign-in is kept: the confirmation page says
// the change is waiting, and a plain confirmation page (a stale GET, or a link)
// promises nothing. A refused upload is not kept, so its page still says the
// change was not saved.
func TestReauthAfterAWriteSaysTheChangeIsWaiting(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		c := staleAdmin(t, e)
		tok := csrfOf(t, e.pageOK(c, "/dashboard/appearance"))
		r, _ := e.post(c, "/dashboard/appearance/theme", url.Values{"theme": {"default"}, "csrf": {tok}})
		loc := r.Header.Get("Location")
		if r.StatusCode != 303 || !strings.HasPrefix(loc, "/dashboard/reauth?") {
			t.Fatalf("stale write: %d %q, want a redirect to the confirmation page", r.StatusCode, loc)
		}
		p := e.pageOK(c, loc)
		has(t, p, "change is waiting", `name="resume" value="1"`)
		if strings.Contains(p, "was not saved") {
			t.Errorf("a kept change is reported as lost")
		}

		if p := e.pageOK(c, "/dashboard/reauth?next=%2Fdashboard%2Foverview"); strings.Contains(p, "was not saved") || strings.Contains(p, "is waiting") {
			t.Errorf("a plain confirmation page talks about a change")
		}

		// The dashboard's router rewrites the query it was given and quotes the
		// value (unsaved=%221%22); the notice still shows.
		has(t, e.pageOK(c, "/dashboard/reauth?next=%2Fdashboard%2Foverview&unsaved=%221%22"), "was not saved")
		has(t, e.pageOK(c, "/dashboard/reauth?next=%2Fdashboard%2Foverview&resume=%221%22"), "is waiting")
	})
}

// Confirming with the password applies the change that was refused, once: the
// person does not have to fill the form in again.
func TestReauthAppliesTheRefusedChange(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		_, secret := e.seedUser("root@example.com", "admin", true)
		bob, _ := e.seedUser("bob@example.com", "viewer", false)
		c := e.client()
		e.loginAs(c, "root@example.com", secret, true)
		e.clk.Add(11 * time.Hour)
		e.pageOK(c, "/dashboard/overview")
		e.clk.Add(2 * time.Hour)

		tok := csrfOf(t, e.pageOK(c, "/dashboard/users"))
		r, _ := e.post(c, "/dashboard/users/"+bob+"/role", url.Values{"role": {"operator"}, "csrf": {tok}})
		loc := r.Header.Get("Location")
		if r.StatusCode != 303 || !strings.HasPrefix(loc, "/dashboard/reauth?") {
			t.Fatalf("stale write: %d %q", r.StatusCode, loc)
		}
		if u, _ := db.UserByID(ctx, bob); u.Role != "viewer" {
			t.Fatalf("the refused change was applied before confirming: %s", u.Role)
		}
		page := e.pageOK(c, loc)
		next := regexp.MustCompile(`name="next" value="([^"]*)"`).FindStringSubmatch(page)
		form := url.Values{"csrf": {csrfOf(t, page)}, "next": {next[1]}, "resume": {"1"}, "code": {totpFor(secret, e.clk.Now(), 0)}}

		// A wrong password applies nothing and keeps the change waiting.
		form.Set("password", "not the password!!")
		if bad, _ := e.post(c, "/dashboard/reauth", form); bad.StatusCode == 303 {
			t.Fatal("a wrong password confirmed the session")
		}
		if u, _ := db.UserByID(ctx, bob); u.Role != "viewer" {
			t.Fatalf("a wrong password applied the change: %s", u.Role)
		}

		form.Set("password", goodPW)
		ok, _ := e.post(c, "/dashboard/reauth", form)
		if ok.StatusCode != 303 || strings.Contains(ok.Header.Get("Location"), "reauth") {
			t.Fatalf("confirm: %d %s", ok.StatusCode, ok.Header.Get("Location"))
		}
		if u, _ := db.UserByID(ctx, bob); u.Role != "operator" {
			t.Fatalf("after confirming, role = %s, want operator", u.Role)
		}

		// Used once: a second confirmation does not apply it again.
		if err := db.SetUserRole(ctx, bob, "viewer"); err != nil {
			t.Fatal(err)
		}
		e.clk.Add(13 * time.Hour)
		e.pageOK(c, "/dashboard/overview")
		form.Set("code", totpFor(secret, e.clk.Now(), 0))
		form.Set("csrf", csrfOf(t, e.pageOK(c, loc)))
		e.post(c, "/dashboard/reauth", form)
		if u, _ := db.UserByID(ctx, bob); u.Role != "viewer" {
			t.Errorf("the change was applied twice: %s", u.Role)
		}
	})
}

// The confirmation sends the person back to the page the form was on with its
// query: providers/new without ?connector= is not found.
func TestReauthAfterAWriteReturnsToTheFormPageWithItsQuery(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		c := staleAdmin(t, e)
		m := regexp.MustCompile(`/dashboard/providers/new\?connector=([a-z0-9_-]+)`).FindStringSubmatch(e.pageOK(c, "/dashboard/providers"))
		if m == nil {
			t.Fatal("no connector link on the providers page")
		}
		form := "/dashboard/providers/new?connector=" + m[1]
		tok := csrfOf(t, e.pageOK(c, form))
		req, _ := http.NewRequest("POST", e.srv.URL+"/dashboard/providers", strings.NewReader(url.Values{"connector": {m[1]}, "csrf": {tok}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Referer", e.srv.URL+form)
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != 303 || loc == nil || loc.Path != "/dashboard/reauth" || loc.Query().Get("next") != form {
			t.Fatalf("stale write: %d %q, want next=%s", r.StatusCode, r.Header.Get("Location"), form)
		}
	})
}
