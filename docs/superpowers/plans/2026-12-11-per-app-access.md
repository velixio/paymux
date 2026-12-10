# Per-app access Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A dashboard user can be limited to a set of apps; they see and act on only those apps, everywhere (dashboard, live events, MCP).

**Architecture:** `users.app_scope` + `user_app_access` table; the session and the MCP caller carry the user's app list; every dashboard list passes it to the existing store `AppIDs` filters, every by-id route checks the record's app, org-wide pages are refused for scoped users.

**Tech Stack:** Go 1.27, `net/http` mux, Postgres + SQLite (both migration dirs), Go html templates in `web/templates`.

**Spec:** docs/superpowers/specs/2026-12-11-per-app-access-design.md

## Global Constraints

- Default for every existing and new user: `app_scope = 'all'` — behaviour identical to today.
- `app_scope = 'apps'` with an empty list sees **nothing** (never "all").
- Admins (role `admin`) are always `all`: restricting an admin is refused (HTTP 400 with message "Admins always see every app."); changing a user's role to admin sets scope back to `all`.
- A record of another app answers exactly like a missing record (same 404 page/status), never 403.
- An org-wide route for a scoped user answers 403 `forbidden` (same as a missing permission) and is absent from the nav.
- Every migration exists in both `internal/migrations/postgres/` and `internal/migrations/sqlite/` with the next number, `0067_user_app_access.sql`.
- Tests use `storetest.EachMigrated` like the existing dashboard tests; helpers in `internal/dashboard/dashboard_test.go` (`newEnv`, `seedUser`, `loginAs`, `pageOK`, `post`, `csrfOf`, `has`).
- No AI attribution in commits.

## Review Focus

1. `?app=<other app id>` in any list URL by a scoped user → that app's rows must NOT appear (treat as empty), not the param overriding the scope. Test in Task 4.
2. Nav badge counts (disputes needing response) for a scoped user count only their apps. Test in Task 4.
3. Live events resumed with `Last-Event-ID` of another app's event → no other-app events are delivered. Test in Task 6.
4. A scoped user's MCP grant created with "all apps" → only their apps; after the admin removes an app, the existing grant immediately stops seeing it. Test in Task 7.
5. Removing the last app from a scoped user → they see empty lists, not everything. Test in Task 1 (store) and Task 4 (page).

---

### Task 1: Schema and store

**Files:**
- Create: `internal/migrations/postgres/0067_user_app_access.sql`, `internal/migrations/sqlite/0067_user_app_access.sql`
- Modify: `internal/store/auth.go` (`UserRow` :18, `userCols`, `scanUser`, `CreateUser`, `SessionByTokenHash` :249 — it scans user columns by hand, keep in sync)
- Create: `internal/store/user_apps.go`, test `internal/store/user_apps_test.go`

**Interfaces — Produces:**
- `UserRow.AppScope string` (`"all"` | `"apps"`)
- `func (db *DB) UserAppIDs(ctx context.Context, userID string) ([]string, error)` — sorted
- `func (db *DB) SetUserAppAccess(ctx context.Context, userID, scope string, appIDs []string) error` — one write tx: sets `users.app_scope`, replaces rows; rejects scope not in {all, apps} with an error; with scope `all` deletes all rows.
- `SetUserRole(ctx, id, "admin")` also sets `app_scope='all'` and deletes the rows.

SQL: `ALTER TABLE users ADD COLUMN app_scope TEXT NOT NULL DEFAULT 'all'`; `CREATE TABLE user_app_access (user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, app_id TEXT NOT NULL REFERENCES apps(id) ON DELETE CASCADE, created_at <same timestamp type users.created_at uses in that dialect> NOT NULL, PRIMARY KEY (user_id, app_id))`.

- [ ] Test `TestUserAppAccess`: new user → `AppScope=="all"`, `UserAppIDs` empty; `SetUserAppAccess(u,"apps",[a2,a1])` → scope apps, ids `[a1,a2]`; `SetUserAppAccess(u,"apps",nil)` → scope `"apps"` and empty (NOT all); `SetUserAppAccess(u,"bogus",nil)` errors; `SetUserRole(u,"admin")` → scope all, ids empty; `SessionByTokenHash` returns the user with `AppScope`.
- [ ] Run `go test ./internal/store/ -run TestUserAppAccess` → FAIL, implement, → PASS; run `go test ./internal/store/ ./internal/migrations/...` → PASS.
- [ ] Commit `store: user app access (app_scope and user_app_access)`.

### Task 2: authz and session scope

**Files:** Modify `internal/authz/authz.go`, `internal/dashboard/dashboard.go` (`session` :683, `currentSession` return :773, `actor()` :781, `shell` nav), test `internal/authz/authz_test.go`, `internal/dashboard/app_access_test.go` (new).

**Interfaces — Produces:**
- `authz.Actor` gains `Scoped bool; Apps []string`. `CanWith`: for `KindUser` with `Scoped`, when `res.AppID != ""` and not in `Apps` → false (before role checks). Admin is never Scoped (session builds it so).
- `func (a Actor) SeesApp(id string) bool` — true if not Scoped or id in Apps.
- dashboard `session` gains `Scoped bool; Apps []string`, filled in `currentSession` from `UserRow.AppScope` + `UserAppIDs` (skip the query when scope is all or role is admin).
- `func (s *session) appIDs() []string` — nil when not scoped; when scoped returns `Apps` or, if empty, `[]string{"\x00none"}` (a sentinel that matches no app, so empty never means all in store filters).
- `func (s *session) seesApp(id string) bool`.
- `func (d *Dashboard) orgWide(h authedHandler) authedHandler` — scoped session → `http.Error(w,"forbidden",403)`; else h.
- Nav: `shell` omits for scoped sessions the keys `reconciliation, reports, alerts, audit, providers, settings, tax-entities, fx, appearance, users, roles, update`.

- [ ] Tests: authz unit (`Scoped` operator on res.AppID other → false, own → true, res.AppID "" → role decides); dashboard `TestScopedUserNavHidesOrgPages` (scoped operator's overview page lacks `/dashboard/providers` link; admin's has it).
- [ ] Commit `authz: scoped users see only their apps`.

### Task 3: Org-wide routes refused; admin sets access on Users page

**Files:** Modify every `m.HandleFunc` registration of the org-wide routes below to wrap the handler `d.orgWide(...)` inside `d.authed(...)`; modify `internal/dashboard/users_http.go`, `web/templates/dash_users.html`; test `internal/dashboard/app_access_test.go`.

Org-wide routes (all methods, all sub-paths): `/reconciliation*`, `/reports*`, `/alerts*`, `/audit`, `/providers*`, `/oauth/callback`, `/settings*` (incl. ai-connections), `/tax-entities*`, `/fx`, `/appearance*`, `/users*`, `/roles*`, `/update*`, `POST /apps` (create app).

Users page: per non-admin row, a form `POST /dashboard/users/{id}/apps` with radio `scope` (`all`|`apps`) and checkbox `app` per app in the current mode list (`ListAppsInMode`), pre-checked from `UserAppIDs`. Handler `userApps` wrapped `d.authed(authz.UserManage, d.recent(...))`: refuse admin target (400, "Admins always see every app."), refuse app ids not in the org, call `SetUserAppAccess`, audit `user.app_access` with before/after `{"scope":..,"apps":"a,b"}`, redirect `/dashboard/users`. Users list shows "All apps" or the app names.

- [ ] Tests `TestScopedUserOrgPagesForbidden` (table over one GET per route group → 403 for scoped operator, 200 for admin), `TestAdminSetsUserApps` (post scope apps + one app → store has it; audit row `user.app_access`; restricting an admin → 400, unchanged).
- [ ] Commit `dashboard: org-wide pages are admin/unscoped only; Users page sets app access`.

### Task 4: Lists, overview, analytics and badges filtered

**Files:** `payments.go` (paymentsPage :171), `subscriptions.go` (:121), `invoices.go` (:108), `paylinks.go` (:51), `disputes.go` (renderDisputes :141 Go-side filter; `disputeCount` :478), `revenue.go` (`revenueData` :653, `revenueCSV`), `analytics.go` (:118, :314, :335), `audit_overview.go` overviewPage :82, `logs.go` (`scopeLogs` :139), `apps.go` appsPage :140; store: `AnalyticsFilter` (`store/analytics.go:9`) gains `AppIDs []string`, `PaymentLinkFilter`/`OrgListParams` gains `AppIDs`, `CountDisputesNeedingResponse` gains `appIDs []string`.

Rule for every list: set the filter's `AppIDs = s.appIDs()`; if `?app=` is given and `!s.seesApp(app)`, treat it as the sentinel (no rows). App choice dropdowns (`ListAppsInMode` results) filtered by `s.seesApp`. Logs for scoped: `AppIDs=s.appIDs()`, `IncludeUnscoped=false`. Overview "first payment/ledger" dates and FX may stay org-wide (dates only, no amounts) — my call.

- [ ] Test `TestScopedUserListsOnlyTheirApps`: two apps A, B each with one payment, subscription, invoice, payment link, dispute, log; scoped operator on A: each list page contains A's id and not B's; `?app=B` shows neither; overview/analytics/revenue CSV totals equal A's alone; dispute badge counts A's only; apps page lists A only; scoped user with empty app list sees none of either.
- [ ] Commit `dashboard: lists, totals and badges follow the user's apps`.

### Task 5: By-id routes hide other apps' records

**Files:** every by-id handler from the inventory: payments.go (paymentPage, sync, approve/reject/fraud/allow/customer-block via `reviewedPayment` :1130, webhook, webhooks/replay, refund, simulators via `simulatorTarget`), `replaySubmit` :847 (resolve the delivery's event/app), subscriptions.go (page, cancel, amount, checkout-link, simulate-renewal), disputes.go (`loadDispute` :223 covers page/evidence/accept/status/credit-note; `disputeManual` checks the payment), invoices.go/einvoice.go (`GetInvoice`/`GetCreditNote` callers, `loadInvoiceInOrg`), logs.go `logPage` :219, apps.go `loadApp` :197 (covers all /apps/{id}/*), `linkDeactivate` (look up the link's app first), `linkCreate` (form app must be seen).

Rule: right after the load, `if !s.seesApp(x.AppID) { <the handler's existing not-found response> }`. Put it in the shared loaders where one exists.

- [ ] Test `TestScopedUserCannotOpenOtherAppRecords`: for B's payment, subscription, dispute, invoice, credit note (if fixture exists), log, app page, and one POST each (refund, subscription cancel, link deactivate, endpoint create on app B) → status equals the status for a nonexistent id, and B's data unchanged; same requests on A succeed.
- [ ] Commit `dashboard: records of other apps answer as not found`.

### Task 6: Live events

**Files:** `internal/dashboard/live.go` (:36, loop ~:110), `internal/store/webhooks.go` (`LatestDashboardEventCursor` :77, `DashboardEventCursor` :91, `DashboardEventsPage` :108) gain `appIDs []string` (nil = all), filtering `app_id IN (...)`.

- [ ] Test `TestScopedLiveEventsOnlyTheirApps`: events for A and B; scoped user's stream (read the first page, as existing live tests do) contains A's object id only; with `Last-Event-ID` = B's event id the stream starts fresh and still never sends B.
- [ ] Commit `dashboard: live events follow the user's apps`.

### Task 7: MCP and consent

**Files:** `internal/dashboard/mcp_auth.go` (Caller built :157–165), `internal/dashboard/oauth_consent.go` (app choices :273–300).

Rule: when the grant's user is scoped, `Caller.AppIDs` = intersection of grant apps (empty = all) and the user's current apps; if that intersection is empty use the sentinel `"\x00none"` so nothing is visible. Consent page lists only apps the user sees.

- [ ] Test `TestScopedUserMCPSeesOnlyTheirApps`: scoped user grants "all apps"; `list_payments` returns A only; admin removes A from the user → next `list_payments` returns nothing; `get_payment` of B → not found.
- [ ] Commit `mcp: a user's app access binds their AI connections`.

### Task 8: Docs and full suite

- [ ] Add a short "Per-app access" section to the users/roles docs page under `docs/` (find the existing roles doc), describing All apps / Only these apps and that admins see everything.
- [ ] `go vet ./... && go test ./...` → PASS. `cd frontend && bun run test` if any frontend file changed.
- [ ] Commit `docs: per-app access`.
