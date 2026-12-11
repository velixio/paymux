package dashboard

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/velixio/paymux/internal/authz"

	"github.com/velixio/paymux/internal/store"
)

var notices = map[string]string{
	"created":      "User created. They will set up two-factor authentication at first login, within 72 hours. Share the password privately.",
	"role":         "Role updated.",
	"apps":         "App access updated.",
	"disabled":     "User disabled and signed out.",
	"enabled":      "User enabled.",
	"signedout":    "Signed out everywhere.",
	"sessionended": "Session signed out.",
	"sessiongone":  "That session had already ended.",
	"totpreset":    "Two-factor sign-in reset and the user signed out. They set up a new authenticator at their next sign-in, within 72 hours.",
	"setupopen":    "They can set up two-factor sign-in at their next sign-in, within 72 hours.",
	"sso":          "Single sign-on allowed. Their next sign-in through the identity provider with this e-mail is linked to the account.",
}

func (d *Dashboard) usersPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderUsers(w, r, s, http.StatusOK, "")
}

func (d *Dashboard) renderUsers(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg string) {
	list, err := d.o.DB.ListUsers(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "users", "Users")
	v.Error, v.Notice = errMsg, notices[r.URL.Query().Get("n")]
	v.CanManage = s.can(authz.UserManage)
	v.SSO = d.ssoEnabled()
	if v.Roles, err = d.roleNames(r.Context()); err != nil {
		d.fail(w, err)
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	maps, ok := d.userAppMaps(w, r, s, org)
	if !ok {
		return
	}
	v.ModeApps = maps.mode
	for _, u := range list {
		row, err := d.userRowFor(r.Context(), s, u, maps)
		if err != nil {
			d.fail(w, err)
			return
		}
		if v.CanManage {
			live, err := d.liveSessions(r.Context(), u.ID)
			if err != nil {
				d.fail(w, err)
				return
			}
			row.Sessions = len(live)
		}
		v.Users = append(v.Users, row)
	}
	d.render(w, status, "dash_users", v)
}

// appMaps is what the users pages need to name and offer apps.
type appMaps struct {
	mode           []appChoice // the current mode's apps, one per live/test pair
	names, twinOfM map[string]string
}

func (d *Dashboard) userAppMaps(w http.ResponseWriter, r *http.Request, s *session, org string) (appMaps, bool) {
	var all, inMode []store.App
	if err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		if all, err = store.ListApps(r.Context(), q, org); err != nil {
			return err
		}
		inMode, err = store.ListAppsInMode(r.Context(), q, org, d.mode(r, s))
		return err
	}); err != nil {
		d.fail(w, err)
		return appMaps{}, false
	}
	m := appMaps{names: map[string]string{}, twinOfM: map[string]string{}}
	for _, a := range all {
		m.names[a.ID], m.twinOfM[a.ID] = a.Name, a.TwinID
	}
	for _, a := range inMode {
		m.mode = append(m.mode, appChoice{ID: a.ID, Name: a.Name})
	}
	return m, true
}

// userRowFor is one user as the pages show them, with the apps they may see.
func (d *Dashboard) userRowFor(ctx context.Context, s *session, u store.UserRow, m appMaps) (userRow, error) {
	row := userRow{ID: u.ID, Email: u.Email, Role: u.Role, Disabled: u.Disabled,
		Enrolled: u.TOTPLastStep >= 0, Created: u.CreatedAt.UTC().Format("2006-01-02"), IsSelf: u.ID == s.User.ID,
		AppNames: "All apps"}
	if u.AppScope != "apps" || u.Role == string(authz.RoleAdmin) {
		return row, nil
	}
	ids, err := d.o.DB.UserAppIDs(ctx, u.ID)
	if err != nil {
		return row, err
	}
	row.Scoped, row.Checked = true, map[string]bool{}
	var ns []string
	listed := map[string]bool{}
	for _, id := range ids {
		row.Checked[id] = true
		if t := m.twinOfM[id]; t != "" {
			row.Checked[t] = true // access to an app covers its twin
		}
		if !listed[m.twinOfM[id]] { // a live/test pair is named once
			ns = append(ns, m.names[id])
		}
		listed[id] = true
	}
	row.AppNames = "No apps"
	if len(ns) > 0 {
		row.AppNames = strings.Join(ns, ", ")
	}
	return row, nil
}

// userPage is the page for managing one user.
func (d *Dashboard) userPage(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	d.renderUser(w, r, s, u, http.StatusOK, "")
}

// renderUser is one user's page.
func (d *Dashboard) renderUser(w http.ResponseWriter, r *http.Request, s *session, u store.UserRow, status int, errMsg string) {
	v := d.shell(r, s, "users", u.Email)
	v.Error, v.Notice = errMsg, notices[r.URL.Query().Get("n")]
	v.CanManage = s.can(authz.UserManage)
	v.SSO = d.ssoEnabled()
	var err error
	if v.Roles, err = d.roleNames(r.Context()); err != nil {
		d.fail(w, err)
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	maps, ok := d.userAppMaps(w, r, s, org)
	if !ok {
		return
	}
	v.ModeApps = maps.mode
	if v.Managed, err = d.userRowFor(r.Context(), s, u, maps); err != nil {
		d.fail(w, err)
		return
	}
	if v.CanManage {
		if v.UserSessions, err = d.userSessionViews(r.Context(), s, u.ID); err != nil {
			d.fail(w, err)
			return
		}
		v.GeoCredit, v.GeoLink = d.o.Geo.Attribution()
		if v.TOTPInfo, v.TOTPAction, err = d.totpStatus(r, org, u); err != nil {
			d.fail(w, err)
			return
		}
	}
	d.render(w, status, "dash_user", v)
}

// totpStatus describes a user's second factor for the user page, and names the
// button an admin may press ("" for none: admins are reset from the CLI).
func (d *Dashboard) totpStatus(r *http.Request, org string, u store.UserRow) (info, action string, err error) {
	if u.TOTPLastStep >= 0 {
		var last store.AuditRow
		var ok bool
		err = d.o.DB.Read(r.Context(), func(q store.Querier) error {
			last, ok, err = store.LatestAuditFor(r.Context(), q, org, u.ID, "user.totp_enrolled", "user.totp_change")
			return err
		})
		if err != nil {
			return "", "", err
		}
		info = "On."
		if ok {
			info = "Set up " + d.fmtTimeHuman(last.At)
			if loc := d.o.Geo.Locate(last.IP); loc != "" {
				info += " from " + loc
			}
			info += "."
		}
		action = "Reset 2FA"
	} else {
		until, ok, err := d.o.DB.TOTPSetupUntil(r.Context(), u.ID)
		if err != nil {
			return "", "", err
		}
		if ok && until.After(d.o.Now()) {
			info = "Not set up yet. They can set it up at sign-in until " + d.fmtTimeHuman(until) + "."
		} else {
			info = "Not set up, and the time to set it up has passed."
			action = "Reopen setup"
		}
	}
	if u.Role == RoleAdmin {
		action = ""
	}
	return info, action, nil
}

func (d *Dashboard) userCreate(w http.ResponseWriter, r *http.Request, s *session) {
	u, err := d.users.Create(r.Context(), r.PostForm.Get("email"), r.PostForm.Get("role"), r.PostForm.Get("password"))
	if errors.Is(err, ErrInvalid) {
		d.renderUsers(w, r, s, http.StatusBadRequest, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
		return
	}
	if err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "user.create", u.ID, nil, map[string]string{"email": u.Email, "role": u.Role}); err != nil {
		d.fail(w, err)
		return
	}
	// They set up two-factor sign-in themselves, at their first sign-in.
	http.Redirect(w, r, prefix+"/users?n=created", http.StatusSeeOther)
}

// target loads the user named in the URL, answering 404 itself when missing.
func (d *Dashboard) target(w http.ResponseWriter, r *http.Request) (store.UserRow, bool) {
	u, err := d.o.DB.UserByID(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return u, false
	}
	if err != nil {
		d.fail(w, err)
		return u, false
	}
	return u, true
}

func (d *Dashboard) userRole(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	role := r.PostForm.Get("role")
	known, err := d.o.DB.RoleExists(r.Context(), role)
	if err != nil {
		d.fail(w, err)
		return
	}
	switch {
	case !known:
		d.renderUser(w, r, s, u, http.StatusBadRequest, "Unknown role.")
		return
	case u.ID == s.User.ID:
		d.renderUser(w, r, s, u, http.StatusBadRequest, "You cannot change your own role.")
		return
	}
	if err := d.o.DB.SetUserRole(r.Context(), u.ID, role); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "user.role", u.ID, map[string]string{"role": u.Role}, map[string]string{"role": role}); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n=role", http.StatusSeeOther)
}

// userApps sets which apps a user sees: every app, or only the ticked ones.
func (d *Dashboard) userApps(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	scope := r.PostForm.Get("scope")
	if scope != "all" && scope != "apps" {
		d.renderUser(w, r, s, u, http.StatusBadRequest, "Unknown app access.")
		return
	}
	if u.Role == string(authz.RoleAdmin) && scope != "all" {
		d.renderUser(w, r, s, u, http.StatusBadRequest, "Admins always see every app.")
		return
	}
	org, err := d.orgID(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	var all, inMode []store.App
	if err := d.o.DB.Read(r.Context(), func(q store.Querier) (err error) {
		if all, err = store.ListApps(r.Context(), q, org); err != nil {
			return err
		}
		inMode, err = store.ListAppsInMode(r.Context(), q, org, d.mode(r, s))
		return err
	}); err != nil {
		d.fail(w, err)
		return
	}
	inOrg := map[string]bool{}
	for _, a := range all {
		inOrg[a.ID] = true
	}
	before, err := d.o.DB.UserAppIDs(r.Context(), u.ID)
	if err != nil {
		d.fail(w, err)
		return
	}
	var ids []string
	seen := map[string]bool{}
	for _, id := range r.PostForm["app"] {
		if !inOrg[id] {
			d.renderUser(w, r, s, u, http.StatusBadRequest, "Unknown app.")
			return
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	// The form lists only the current mode's apps: keep access to the other mode's.
	shown := map[string]bool{}
	for _, a := range inMode {
		shown[a.ID] = true
	}
	for _, id := range before {
		if !shown[id] && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if scope == "all" {
		ids = nil
	}
	if err := d.o.DB.SetUserAppAccess(r.Context(), u.ID, scope, ids); err != nil {
		d.fail(w, err)
		return
	}
	prev := map[string]string{"scope": u.AppScope, "apps": strings.Join(before, ",")}
	if err := d.record(r.Context(), r, s, "user.app_access", u.ID, prev, map[string]string{"scope": scope, "apps": strings.Join(ids, ",")}); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n=apps", http.StatusSeeOther)
}

// userReset2FA clears a user's second factor and signs them out everywhere;
// they set up a new authenticator at their next sign-in. An admin's second
// factor is reset only from the command line (paymux user reset-2fa), so a
// stolen admin session cannot take over another admin; your own is changed on
// the account page.
func (d *Dashboard) userReset2FA(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	switch {
	case u.ID == s.User.ID:
		d.renderUser(w, r, s, u, http.StatusBadRequest, "Change your own two-factor sign-in on the account page.")
		return
	case u.Role == RoleAdmin:
		d.renderUser(w, r, s, u, http.StatusForbidden, "An admin's two-factor sign-in can only be reset from the command line: paymux user reset-2fa.")
		return
	}
	if err := d.o.DB.ResetUserTOTP(r.Context(), u.ID); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.users.OpenTOTPSetup(r.Context(), u.ID); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.o.DB.DeleteUserSessions(r.Context(), u.ID); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "user.totp_reset", u.ID, nil, map[string]string{"email": u.Email}); err != nil {
		d.fail(w, err)
		return
	}
	n := "totpreset"
	if u.TOTPLastStep < 0 {
		n = "setupopen"
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n="+n, http.StatusSeeOther)
}

// userSSOLink lets an account that has a password be reached by single sign-on:
// the next sign-in through the identity provider with that e-mail binds to it.
func (d *Dashboard) userSSOLink(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	if !d.ssoEnabled() {
		d.renderUser(w, r, s, u, http.StatusBadRequest, "Single sign-on is not set up.")
		return
	}
	if err := d.o.DB.AllowSSOLink(r.Context(), u.ID, s.User.ID, d.o.Now()); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "user.sso_link_allow", u.ID, nil, nil); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n=sso", http.StatusSeeOther)
}

func (d *Dashboard) userDisable(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	disable := r.PostForm.Get("action") != "enable"
	if disable && u.ID == s.User.ID {
		d.renderUser(w, r, s, u, http.StatusBadRequest, "You cannot disable your own account.")
		return
	}
	if err := d.o.DB.SetUserDisabled(r.Context(), u.ID, disable); err != nil {
		d.fail(w, err)
		return
	}
	n := "enabled"
	if disable {
		n = "disabled"
		if err := d.o.DB.DeleteUserSessions(r.Context(), u.ID); err != nil {
			d.fail(w, err)
			return
		}
	}
	action := "user.enable"
	if disable {
		action = "user.disable"
	}
	if err := d.record(r.Context(), r, s, action, u.ID, nil, nil); err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, prefix+"/users/"+u.ID+"?n="+n, http.StatusSeeOther)
}
