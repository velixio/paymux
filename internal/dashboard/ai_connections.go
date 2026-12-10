package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/oauth"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

const (
	aiPath         = prefix + "/settings/ai-connections"
	maxIPAllowRows = 100
)

var aiNotices = map[string]string{
	"revoked": "Connection revoked. Its tokens stop working at once.",
	"ip":      "IP allowlist saved.",
	"caps":    "Refund caps saved.",
}

type aiConnRow struct {
	ID, Client, RedirectHost, User, Scopes, Mode, Apps string
	Created, LastUsed, LastIP, Expires                 string
}

type aiCapRow struct{ Currency, PerRefund, Daily string }

type aiConnView struct {
	Rows     []aiConnRow
	IsAdmin  bool
	MyIP     string
	IPText   string // the allowlist as typed: one "cidr note" per line
	IPWarn   bool
	CapRows  []aiCapRow
	ShowUser bool
}

func (d *Dashboard) aiConnPage(w http.ResponseWriter, r *http.Request, s *session) {
	d.renderAIConn(w, r, s, http.StatusOK, "", nil, nil)
}

// renderAIConn draws the page. ipText and caps, when set, echo a rejected form.
func (d *Dashboard) renderAIConn(w http.ResponseWriter, r *http.Request, s *session, status int, errMsg string, ipText *string, caps []aiCapRow) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	admin := s.can(authz.SettingsAdmin) && !s.Scoped // a scoped user never sees the org-wide view
	v := d.shell(r, s, "settings", "AI connections")
	v.Error, v.Notice = errMsg, aiNotices[r.URL.Query().Get("n")]
	v.SettingsSection = "ai"
	v.ShowAIConn = true
	av := &aiConnView{IsAdmin: admin, ShowUser: admin, MyIP: d.clientIP(r)}
	v.AIConn = av

	owner := s.User.ID
	if admin {
		owner = ""
	}
	var grants []store.OAuthGrantRow
	var allow []store.MCPIPAllowRow
	clients := map[string]store.OAuthClientRow{}
	var perCap, dayCap map[string]int64
	err = d.o.DB.Read(ctx, func(q store.Querier) (err error) {
		if grants, err = store.ListOAuthGrants(ctx, q, org, owner); err != nil {
			return err
		}
		for _, g := range grants {
			if _, ok := clients[g.ClientID]; ok {
				continue
			}
			c, err := store.GetOAuthClient(ctx, q, g.ClientID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			clients[g.ClientID] = c
		}
		if !admin {
			return nil
		}
		if allow, err = store.ListMCPIPAllow(ctx, q, org); err != nil {
			return err
		}
		if perCap, err = capsOf(ctx, q, org, capPerRefundKey); err != nil {
			return err
		}
		dayCap, err = capsOf(ctx, q, org, capDailyKey)
		return err
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	appName := map[string]string{}
	if s.Scoped { // a grant names only the apps this user can see
		var apps []store.App
		if err := d.o.DB.Read(ctx, func(q store.Querier) (err error) { apps, err = store.ListApps(ctx, q, org); return }); err != nil {
			d.fail(w, err)
			return
		}
		for _, a := range s.visibleApps(apps) {
			appName[a.ID] = a.Name
		}
	}
	emails := map[string]string{s.User.ID: s.User.Email}
	if admin {
		users, err := d.o.DB.ListUsers(ctx)
		if err != nil {
			d.fail(w, err)
			return
		}
		for _, u := range users {
			emails[u.ID] = u.Email
		}
	}
	now := d.o.Now()
	for _, g := range grants {
		if !g.RevokedAt.IsZero() || !now.Before(g.ExpiresAt) {
			continue
		}
		c := clients[g.ClientID]
		row := aiConnRow{ID: g.ID, Client: c.Name, User: emails[g.UserID], Scopes: strings.Join(g.Scopes, ", "), Mode: g.Mode,
			Apps: "all apps", Created: d.fmtTimeShort(g.CreatedAt), Expires: d.fmtTimeShort(g.ExpiresAt), LastUsed: "never"}
		if len(c.RedirectURIs) > 0 {
			row.RedirectHost = redirectHost(c.RedirectURIs[0])
		}
		if s.Scoped {
			row.Apps = "all my apps"
		}
		if len(g.AppIDs) > 0 {
			var shown []string
			for _, id := range g.AppIDs {
				if !s.Scoped {
					shown = append(shown, id)
				} else if n, ok := appName[id]; ok {
					shown = append(shown, n)
				}
			}
			row.Apps = "none of my apps"
			if len(shown) > 0 {
				row.Apps = strings.Join(shown, ", ")
			}
		}
		if !g.LastUsedAt.IsZero() {
			row.LastUsed, row.LastIP = d.fmtTimeShort(g.LastUsedAt), g.LastUsedIP
		}
		av.Rows = append(av.Rows, row)
	}
	if !admin {
		d.render(w, status, "dash_ai_connections", v)
		return
	}
	var lines []string
	for _, a := range allow {
		lines = append(lines, strings.TrimSpace(a.CIDR+" "+a.Note))
	}
	av.IPText = strings.Join(lines, "\n")
	av.IPWarn = len(allow) > 0 && !oauth.AllowedIP(allow, av.MyIP)
	if ipText != nil {
		av.IPText = *ipText
		av.IPWarn = false
	}
	if caps != nil {
		av.CapRows = caps
	} else {
		var cur []string
		for c := range perCap {
			cur = append(cur, c)
		}
		for c := range dayCap {
			if !slices.Contains(cur, c) {
				cur = append(cur, c)
			}
		}
		slices.Sort(cur)
		for _, c := range cur {
			row := aiCapRow{Currency: c}
			if n, ok := perCap[c]; ok {
				row.PerRefund = majorUnits(n, c)
			}
			if n, ok := dayCap[c]; ok {
				row.Daily = majorUnits(n, c)
			}
			av.CapRows = append(av.CapRows, row)
		}
		av.CapRows = append(av.CapRows, aiCapRow{})
	}
	d.render(w, status, "dash_ai_connections", v)
}

func (d *Dashboard) aiConnRevoke(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	var g store.OAuthGrantRow
	err = d.o.DB.Read(ctx, func(q store.Querier) (err error) { g, err = store.GetOAuthGrant(ctx, q, r.PathValue("id")); return })
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		d.fail(w, err)
		return
	}
	// Missing, another org's and another user's grant all answer 404, so grant
	// ids cannot be probed.
	if err != nil || !d.inOrg(ctx, g.OrgID) || g.UserID != s.User.ID && !(s.can(authz.SettingsAdmin) && !s.Scoped) {
		http.NotFound(w, r)
		return
	}
	// Tokens are judged against their grant, so ending the grant ends them.
	err = d.o.DB.Write(ctx, func(tx store.Tx) error {
		done, err := store.RevokeOAuthGrant(ctx, tx, g.ID, s.User.ID, d.o.Now())
		if err != nil || !done {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: s.auditActor(), Action: "oauth.revoke", Target: g.ID,
			After: map[string]any{"client": g.ClientID, "user": g.UserID}, IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, aiPath+"?n=revoked", http.StatusSeeOther)
}

func (d *Dashboard) aiConnIPAllow(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	text := r.PostForm.Get("allow")
	now := d.o.Now()
	var rows []store.MCPIPAllowRow
	seen := map[string]bool{}
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		entry, note := line, ""
		if i := strings.IndexFunc(line, unicode.IsSpace); i >= 0 {
			entry, note = line[:i], line[i:]
		}
		p, err := oauth.ParseAllowEntry(entry)
		if err != nil {
			d.renderAIConn(w, r, s, http.StatusBadRequest, "Line "+itoa(i+1)+": "+err.Error(), &text, nil)
			return
		}
		if seen[p.String()] {
			continue
		}
		seen[p.String()] = true
		rows = append(rows, store.MCPIPAllowRow{CIDR: p.String(), Note: strings.TrimSpace(note), CreatedBy: s.User.ID, CreatedAt: now})
	}
	if len(rows) > maxIPAllowRows {
		d.renderAIConn(w, r, s, http.StatusBadRequest, "At most "+itoa(maxIPAllowRows)+" entries.", &text, nil)
		return
	}
	err = d.o.DB.Write(ctx, func(tx store.Tx) error {
		old, err := store.ListMCPIPAllow(ctx, tx, org)
		if err != nil {
			return err
		}
		if err := store.ReplaceMCPIPAllow(ctx, tx, org, rows); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: s.auditActor(), Action: "mcp.ip_allow", Target: org,
			Before: allowCIDRs(old), After: allowCIDRs(rows), IP: d.clientIP(r)})
	})
	if err != nil {
		d.fail(w, err)
		return
	}
	http.Redirect(w, r, aiPath+"?n=ip", http.StatusSeeOther)
}

func allowCIDRs(rows []store.MCPIPAllowRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.CIDR)
	}
	return out
}

func (d *Dashboard) aiConnRefundCaps(w http.ResponseWriter, r *http.Request, s *session) {
	ctx := r.Context()
	org, err := d.orgID(ctx)
	if err != nil {
		d.fail(w, err)
		return
	}
	cur, per, day := r.PostForm["currency"], r.PostForm["per_refund"], r.PostForm["daily"]
	var echo []aiCapRow
	for i := range cur {
		echo = append(echo, aiCapRow{Currency: cur[i], PerRefund: nth(per, i), Daily: nth(day, i)})
	}
	again := func(msg string) { d.renderAIConn(w, r, s, http.StatusBadRequest, msg, nil, echo) }
	perMap, dayMap := map[string]int64{}, map[string]int64{}
	for _, row := range echo {
		c := strings.ToUpper(strings.TrimSpace(row.Currency))
		p, dl := strings.TrimSpace(row.PerRefund), strings.TrimSpace(row.Daily)
		if c == "" && p == "" && dl == "" {
			continue
		}
		if _, err := money.Exponent(c); err != nil {
			again("\"" + c + "\" is not a currency this hub handles.")
			return
		}
		if p == "" || dl == "" {
			again(c + ": set both the per-refund and the daily cap, or clear both rows.")
			return
		}
		if _, dup := perMap[c]; dup {
			again(c + " is listed twice.")
			return
		}
		pm, perr := majorToMinor(p, c)
		dm, derr := majorToMinor(dl, c)
		if perr != nil || derr != nil || pm < 0 || dm < 0 {
			again(c + ": enter the caps as amounts such as 50.00.")
			return
		}
		perMap[c], dayMap[c] = pm, dm
	}
	for key, m := range map[string]map[string]int64{capPerRefundKey: perMap, capDailyKey: dayMap} {
		raw, _ := json.Marshal(m)
		if err := d.o.Settings.SetOrg(ctx, s.auditActor(), org, key, raw); err != nil {
			if msg, bad := settingErr(err); bad {
				again(msg)
				return
			}
			d.fail(w, err)
			return
		}
	}
	http.Redirect(w, r, aiPath+"?n=caps", http.StatusSeeOther)
}

func nth(l []string, i int) string {
	if i < len(l) {
		return l[i]
	}
	return ""
}
