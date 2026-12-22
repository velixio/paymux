# Per-app access for dashboard users — design

## Why

One Paymux hub serves several businesses (apps / sites, for example acme-desk).
Team members work on one business each. A person who handles acme-desk must
be able to do their job there (view, refund, manage disputes, as their role
allows) without learning anything about the other businesses on the hub:
not their payments, customers, revenue, or even that they exist.

## Goals

- An admin assigns each non-admin user a set of apps.
- The user's role (viewer, operator, custom roles) applies only inside those apps.
- Everything belonging to other apps is invisible to that user, everywhere:
  lists, detail pages, search, analytics/overview totals, exports/reports, live
  events, the side pane, the command bar, and the AI (MCP) connection they authorise.
- Admins always see every app.
- Existing users keep working exactly as today until an admin restricts them.

## Non-goals

- Separate organisations, per-client sign-in, or customer-facing logins.
- Per-app roles (a different role per app). One role per user, applied to their apps.
- Restricting API keys (already tied to one app).

## Anti-goals

- A restricted user learning another app's name, id, volume or customers
  through any page, total, error message, count badge, search hit or export.
- A restricted user reaching another app's record by typing its URL or id.

## Decisions

**Data model.** New table `user_app_access(user_id, app_id, created_at)`,
primary key (user_id, app_id), both sides cascade on delete. Plus a column
`users.app_scope` (`all` | `apps`, default `all`). `all` keeps today's
behaviour, so nothing changes on deploy. `apps` means "only the apps listed";
an empty list sees nothing. Admins are always `all`: the server refuses to
restrict an admin, and promoting a restricted user to admin clears the scope.
*(My call: an explicit scope column instead of "no rows = all", so removing
the last app cannot silently widen access to everything.)*

**Authorisation.** `authz.Actor` gains `Apps []string` and `Scoped bool`.
`CanWith`: for a scoped user, any action on a resource with an `AppID` not in
`Apps` is denied; actions with no app (org-wide) are denied unless listed as
allowed for scoped users (below). The session loads the scope once per request.

**Org-wide pages.** These mix every app's data or administer the hub, so a
scoped user does not see them (nav hidden, routes 403):
providers, reconciliation, settlements, ledger, tax entities, FX rates,
settings (org), appearance (org), users, roles, audit, alerts, update,
AI-connection admin. Their own account page, sessions and theme stay.
*(My call: hide rather than filter — those pages are not per-app today and
partial versions would leak totals.)*

**Per-app pages.** Overview, payments, payment links, subscriptions,
invoices, disputes, analytics, reports, customers, logs and apps are filtered
to the user's apps in the store query (an `AppIDs []string` filter beside the
existing `AppID`), never after the fact in the handler. The app switcher and
"all apps" choices list only their apps. A detail URL for another app's record
returns the ordinary 404, identical to a missing id.

**Live events, search, command bar, side pane, exports.** Same filter. Server
events for other apps are not sent to a scoped session.

**AI connection (MCP).** Tokens a scoped user authorises carry the same scope;
every MCP read and write tool applies it. `list_apps` shows only their apps.

**Admin UI.** On the Users page an admin sets a user's access: "All apps" or
"Only these apps" with a checkbox per app. Changing it is a sensitive action
(recent sign-in), audited as `user.app_access` with before/after app lists,
and ends nothing: the next request uses the new scope.

**Audit.** Actions by scoped users are recorded as today; the audit page is
admin-only for them anyway.

## Approaches considered

1. **Per-user app list, enforced in authz and store filters (chosen).** Fits the
   existing role system, small schema change, one place to check.
2. **Separate organisations per business.** True isolation, but every
   org-wide object (provider accounts, tax entities, settings) would need
   duplicating and users would switch orgs. Too heavy for "my team sees only
   their site".
3. **Per-app roles (role per user per app).** More flexible, but nobody asked
   for different roles per app; can be added later on top of (1).

## Left to the builder

- Exact list of store queries needing the `AppIDs` filter — find every query
  over an app-owned table (api_keys, app_domains, app_provider_accounts,
  app_settings, app_tax_profiles, credit_notes, customers, disputes, events,
  idempotency_keys, invoices, logs, mandates, payment_links, payments,
  payouts, refunds, subscriptions, webhook_endpoints) reachable from the
  dashboard or MCP.
- Tests: for each per-app page and MCP tool, a scoped user sees their app and
  never the other; each org-wide route is 403 for them; admins unaffected;
  `all`-scope users unaffected; restricting an admin is refused.
