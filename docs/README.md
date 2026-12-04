# Paymux documentation

Paymux is a self-hosted payment hub between your applications and payment providers. It gives each application one API for payments and related operations while preserving provider-specific capabilities and limitations.

These guides describe the implementation in this repository. Connector capability declarations are not evidence of live-provider certification: consult the [provider verification checklist](provider-verification.md) before production use.

## Start here

1. [Installation](installation.md): build or download the hub and understand the separate public website.
2. [Simulator quickstart](quickstart.md): create an app, receive an event, make a test payment, and issue a refund without a bank account.
3. [Integration guide](api-guide.md): authentication, scopes, amounts, errors, pagination, and idempotency.
4. [JavaScript SDK](javascript-sdk.md): backend API, verified webhooks, and browser checkout.
5. [Payments and routing](payments.md): payment versus attempt state, route selection, checkout, and refunds.
6. [Webhooks](webhooks.md): signature verification, duplicate delivery, ordering, and replay.

## Operate the product

- [Dashboard guide](dashboard.md): apps, providers, roles, settings, and operational workflows.
- [Dashboard themes](themes.md): the bundled themes, making your own from a few colours, choosing one, export and import.
- [Subscriptions and invoicing](billing.md): recurring billing modes, proration, GST document flow, and limitations.
- [Configuration reference](configuration.md): deployment variables, secrets, SMTP, SSO, and hooks.
- [Deployment and recovery runbook](runbook.md): Linux, containers, TLS, backups, restore, and monitoring.
- [Security](security.md): boundaries, credentials, dashboard access, domains, and outbound delivery.
- [Security audit, October 2026](security-audit.md): confirmed findings, fixes, and open risks; its [remediation plan](security-remediation-plan.md) covers every open item.
- [Upgrade guide](upgrades.md): backups, migrations, updater, and rollback.
- [Troubleshooting](troubleshooting.md): symptoms, checks, and recovery paths.

## Providers and extension points

- [Capability matrix](capabilities.md): generated from connector declarations.
- [Connector development](connectors.md): implement a Go connector or remote service.
- [Provider verification](provider-verification.md): remaining real-account checks.
- [Hooks and framework mode](extending.md): extend the hub using Go or JavaScript.
- [Performance](performance.md): measured workload and benchmark commands.
- [Testing and coverage](testing.md): test suites, reports, and the repository-wide 100% target.
- [Dependency notes](dependencies.md): build and runtime dependencies.
- [Glossary](glossary.md): canonical product terminology.
- [Features](features.md): the complete feature list.
- [Access control](access-control.md): roles, API key scopes, payouts, logs, key rotation and single sign-on.
- [Connecting an AI client (MCP)](mcp.md): the OAuth MCP endpoint, consent, scopes, refund caps, the IP allowlist and revocation.
- [Development](development.md): building, testing, architecture rules and the public website.

## API reference and examples

The running **payment hub** serves its API reference at `/docs` and the machine-readable contract at `/docs/openapi.yaml`. The separate **public website** also has a `/docs` path, which serves these guides; it does not proxy your hub or expose an API.

Use [OpenAPI](openapi.yaml) for exact request and response fields. Backends can use the independent [Go merchant SDK](../sdk/go/README.md) or [JavaScript SDK](javascript-sdk.md); the JavaScript package also opens the selected provider without a Paymux-hosted page. The [raw HTTP example](../examples/api-client/main.go) has no SDK dependency. The signed webhook receiver, in [Python](../examples/webhook-receiver/receiver.py), [Go](../examples/webhook-receiver-go/main.go) and [JavaScript](../examples/webhook-receiver-js/receiver.mjs), demonstrates signature checks and a durable inbox. The [framework example](../examples/framework/main.go) extends the hub itself; it is not an application HTTP client.

Coding agents and other automated tools can discover the concise [LLM index](../llms.txt) and the complete [merchant integration contract](../llms-full.txt). The public website serves the same files at `/llms.txt` and `/llms-full.txt`.

## Documentation maintenance

Guide Markdown in `docs/` is also rendered by `cmd/paymux-home/`; edit the source once. The website catalog explicitly selects public guides. Keep code links and examples tied to the checked-in API contract, and run `bun run check:docs`, `bun run typecheck`, and `bun run test:home` after changing content or navigation. Internal planning documents are not part of the public catalog.
