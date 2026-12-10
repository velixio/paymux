package dashboard

import (
	"errors"
	"net/http"
	"strings"

	"github.com/velixio/paymux/internal/authz"

	"github.com/velixio/paymux/internal/store"
)

var notices = map[string]string{
	"created":   "User created. They will set up two-factor authentication at first login.",
	"role":      "Role updated.",
	"apps":      "App access updated.",
	"disabled":  "User disabled and signed out.",
	"enabled":   "User enabled.",
	"signedout": "Signed out everywhere.",
	"sso":       "Single sign-on allowed. Their next sign-in through the identity provider with this e-mail is linked to the account.",
}

func (d *Dashboard) usersPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderUsers(w, r, s, http.StatusOK, "")
}

func (d *Dashboard) renderUsers(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg string) {
	d.renderUsersCode(w, r, s, status, errMsg, "", "")
}

// renderUsersCode is the users page, with an enrolment code shown once when one
// was just issued.
func (d *Dashboard) renderUsersCode(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg, code, codeFor string) {
	list, err := d.o.DB.ListUsers(r.Context())
	if err != nil {
		d.fail(w, err)
		return
	}
	v := d.shell(r, s, "users", "Users")
	v.Error, v.Notice = errMsg, notices[r.URL.Query().Get("n")]
	v.EnrolCode, v.EnrolFor = code, codeFor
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
	names, twinOf := map[string]string{}, map[string]string{}
	for _, a := range all {
		names[a.ID], twinOf[a.ID] = a.Name, a.TwinID
	}
	for _, a := range inMode {
		v.ModeApps = append(v.ModeApps, appChoice{ID: a.ID, Name: a.Name})
	}
	for _, u := range list {
		row := userRow{ID: u.ID, Email: u.Email, Role: u.Role, Disabled: u.Disabled,
			Enrolled: u.TOTPLastStep >= 0, Created: u.CreatedAt.UTC().Format("2006-01-02"), IsSelf: u.ID == s.User.ID,
			AppNames: "All apps"}
		if u.AppScope == "apps" && u.Role != string(authz.RoleAdmin) {
			ids, err := d.o.DB.UserAppIDs(r.Context(), u.ID)
			if err != nil {
				d.fail(w, err)
				return
			}
			row.Scoped, row.Checked = true, map[string]bool{}
			var ns []string
			listed := map[string]bool{}
			for _, id := range ids {
				row.Checked[id] = true
				if t := twinOf[id]; t != "" {
					row.Checked[t] = true // access to an app covers its twin
				}
				if !listed[twinOf[id]] { // a live/test pair is named once
					ns = append(ns, names[id])
				}
				listed[id] = true
			}
			row.AppNames = "No apps"
			if len(ns) > 0 {
				row.AppNames = strings.Join(ns, ", ")
			}
		}
		v.Users = append(v.Users, row)
	}
	d.render(w, status, "dash_users", v)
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
	code, err := d.users.IssueEnrolmentToken(r.Context(), u.ID)
	if err != nil {
		d.fail(w, err)
		return
	}
	// Shown once, here: only the hash is kept.
	d.renderUsersCode(w, r, s, http.StatusOK, "", code, u.Email)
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
		d.renderUsers(w, r, s, http.StatusBadRequest, "Unknown role.")
		return
	case u.ID == s.User.ID:
		d.renderUsers(w, r, s, http.StatusBadRequest, "You cannot change your own role.")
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
	http.Redirect(w, r, prefix+"/users?n=role", http.StatusSeeOther)
}

// userApps sets which apps a user sees: every app, or only the ticked ones.
func (d *Dashboard) userApps(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	scope := r.PostForm.Get("scope")
	if scope != "all" && scope != "apps" {
		d.renderUsers(w, r, s, http.StatusBadRequest, "Unknown app access.")
		return
	}
	if u.Role == string(authz.RoleAdmin) && scope != "all" {
		d.renderUsers(w, r, s, http.StatusBadRequest, "Admins always see every app.")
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
			d.renderUsers(w, r, s, http.StatusBadRequest, "Unknown app.")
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
	http.Redirect(w, r, prefix+"/users?n=apps", http.StatusSeeOther)
}

// userEnrolment issues a new one-time code for a user who has not set up
// two-factor sign-in (or whose second factor was reset).
func (d *Dashboard) userEnrolment(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	if u.TOTPLastStep >= 0 {
		d.renderUsers(w, r, s, http.StatusBadRequest, "This user already has two-factor sign-in. Reset it first (paymux user reset-2fa) if they lost their device.")
		return
	}
	code, err := d.users.IssueEnrolmentToken(r.Context(), u.ID)
	if err != nil {
		d.fail(w, err)
		return
	}
	// A new code starts the enrolment over: whatever the user is signed in with is over.
	if err := d.o.DB.DeleteUserSessions(r.Context(), u.ID); err != nil {
		d.fail(w, err)
		return
	}
	if err := d.record(r.Context(), r, s, "user.enrolment_code", u.ID, nil, nil); err != nil {
		d.fail(w, err)
		return
	}
	d.renderUsersCode(w, r, s, http.StatusOK, "", code, u.Email)
}

// userSSOLink lets an account that has a password be reached by single sign-on:
// the next sign-in through the identity provider with that e-mail binds to it.
func (d *Dashboard) userSSOLink(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	if !d.ssoEnabled() {
		d.renderUsers(w, r, s, http.StatusBadRequest, "Single sign-on is not set up.")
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
	http.Redirect(w, r, prefix+"/users?n=sso", http.StatusSeeOther)
}

func (d *Dashboard) userDisable(w http.ResponseWriter, r *http.Request, s *session) {
	u, ok := d.target(w, r)
	if !ok {
		return
	}
	disable := r.PostForm.Get("action") != "enable"
	if disable && u.ID == s.User.ID {
		d.renderUsers(w, r, s, http.StatusBadRequest, "You cannot disable your own account.")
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
	http.Redirect(w, r, prefix+"/users?n="+n, http.StatusSeeOther)
}
