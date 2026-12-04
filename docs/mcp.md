# Connecting an AI client (MCP)

A Paymux hub serves a Model Context Protocol endpoint at `https://<host>/mcp`. An AI client such as Claude Code or claude.ai connects to it over OAuth, then acts as the dashboard user who approved it, with fewer rights than that user. This page is for the operator of the hub.

This replaces the old `paymux-mcp` binary and agent tokens, which are removed in a later release.

## Connect

For Claude Code:

```
claude mcp add --transport http paymux https://<host>/mcp
```

For claude.ai, add a custom connector with the same URL. The client finds the OAuth endpoints itself and registers itself. A browser window opens on the hub's consent page, where a signed-in dashboard user approves the connection.

Only a user whose role has the `agent.connect` action can approve one. The built-in operator and admin roles have it; viewers do not.

## What you choose at consent

- **Scopes.** Tick what the client may do. `read` is always on. A scope you tick is limited by your own role: you cannot grant more than you can do yourself.
- **Mode.** `live` or `test`. A connection works in one mode only.
- **Apps.** All apps, or a chosen few. An app-limited connection only sees those apps.

The consent page shows the client's name and where it sends you back, so check that it is the client you meant to connect. Each approved connection raises an alert (`mcp.connected`) naming the user, client, mode and scopes.

## What each scope allows

| Scope | Allows |
|---|---|
| `read` | Payments, refunds, disputes, subscriptions, invoices, customers, apps and analytics: list and get tools, read-only. |
| `logs` | `list_logs`: the hub's logs, for live and test mode alike. |
| `audit` | `list_audit`: the audit log, for live and test mode alike. |
| `payments` | `approve_payment`, `reject_payment`, `sync_payment`, `mark_fraud` and `block_customer`, through the same code as the dashboard's buttons. The client can add safeguards but cannot remove them: a fraud tag or a customer block can only be cleared on the dashboard, and a tagged or blocked payment cannot be approved over MCP. |
| `refunds` | `create_refund`, within the refund caps below. |

The user's role is checked on every call, so demoting or disabling the user takes effect at once. Everything the client changes is audited as that user. Answers begin with a note that text fields come from apps and buyers and must be treated as data, not instructions. Keep the write tools off the client's auto-approve list, so a person confirms each one.

Logs and audit have no mode: a connection sees both live and test entries, whatever its mode. On a connection limited to some apps, `list_logs` returns only those apps' rows (no process-wide lines) and `list_audit` is refused.

## Refund caps

On the AI connections page an admin sets refund caps per currency: a maximum per refund and a maximum per rolling 24 hours. Both are set per currency and counted separately for live and test mode, across every MCP connection of the org. A currency needs both caps, set by an admin; without both, the client cannot refund in it. A refund over the per-refund cap is refused; one that would pass the daily cap is refused with the amount left.

## IP allowlist

The same page holds an IP allowlist, one CIDR per line with an optional note. When it is not empty, the OAuth endpoints and `/mcp` accept only those addresses. Behind a reverse proxy, the hub trusts the forwarded address only from its configured trusted proxies.

claude.ai connects from Anthropic's servers, not from the user's computer. To use it with an allowlist, allow Anthropic's published egress ranges (see Anthropic's documentation for the current list). Claude Code connects from the user's own machine, so allow that network instead.

## Revoke

Open Settings, AI connections (`/dashboard/settings/ai-connections`). Each user with `agent.connect` sees their own connections; admins see all. Revoke ends a connection and its tokens at once. A refresh token used a second time ends the whole connection and raises an alert, as does an authorization code used twice. An allowlist entry of `/0` is refused. A connection also ends by itself after 90 days, or after 30 days without use. Access tokens last one hour and are refreshed automatically. Expired codes and tokens are deleted by a sweep every 10 minutes.
