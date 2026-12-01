# Dashboard Phone Layout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the dashboard usable on a phone (390px wide): a list shows each row's key facts without sideways scrolling, and the toolbars and filters fit the screen.

**Architecture:** This is CSS plus one renderer change, with no new markup in the Go templates. On narrow screens, list tables turn into stacked cards. To do that, the React renderer gives every body cell a `data-label` taken from its column header; `.policy-table` already uses the same pattern on the settings page. Tables that really are grids (country and currency matrices) opt out and keep scrolling sideways. A permanent Playwright spec at 390px guards the result.

**Tech Stack:** React dashboard renderer (`frontend/dashboard/src/render.tsx`), CSS (`frontend/dashboard/src/workspace.css`, `web/static/css/dash.css`), Go templates for opt-out attributes, Playwright (`frontend/dashboard/e2e`).

**Spec:** None. The user reported "ui not optimised for phone"; this plan is built from what was measured below.

## What was measured (390×844, seeded e2e hub, 2026-12-01)

- No page scrolls sideways as a whole. Every list table, though, sits in a scroller that is 356px wide while the table is forced to at least 650px (`workspace.css:875`, `.react-content [data-slot="table"] { min-width: 650px }`). The columns a phone user needs most sit off-screen.
  - Payments: 923px wide. Amount, Method, Attempts, Customer and Created are hidden; only Payment, App and Status show.
  - Audit is 898px and Account sessions are 852px. Subscriptions, Invoices, Payment links, Disputes, Logs, Providers, Apps, Users, Roles, Alerts, Tax entities, Appearance, Reconciliation (all 3 tables) and FX (both tables) are each 650px.
  - Analytics: the country table is 854px, and its section (`section.react-content`) itself overflows (380/696).
- Status filter chips (`div.toolbar-chips`) are clipped with no cue that there is more. Payments: 249/2264px; also Subscriptions and Disputes.
- Overview range presets (`nav.range-presets`, 354/413) are clipped: "YTD" is cut.
- The settings section nav (`nav.setting-nav`, 356/411) and its tab list (356/1137) scroll sideways with no cue.
- The Payments filter form takes the whole first screen (app, two dates, search, Filter, Save filter) before any payment shows.
- In status cells, several badges wrap onto ragged lines (for example "Succeeded · 19 Low · CVV · AVS · flag").
- The payment page (`/dashboard/payments/{id}`) already reads well. Leave it alone apart from the shared fixes.
- `/dashboard/events` did not finish loading within 15s in the seeded hub at any width. This is not about phones; look into it separately (see Out of scope).

## Global Constraints

- Phone breakpoint: `max-width: 640px`, the existing small breakpoint in both stylesheets. Desktop and tablet layouts (>640px) must not change. Check this with a desktop screenshot of Payments before and after.
- No changes to the Go templates' table markup beyond adding the opt-out attribute `data-phone="scroll"`. The labels come from the renderer, so every list gets cards without editing each template.
- Keep `.policy-table` working as it does now; it is the model to follow.
- Accessibility: the cards stay a real `<table>` (CSS `display: block`), so screen readers still get headers. A `data-label::before` label is decoration: mark it with `aria-hidden` semantics by using CSS content only, never extra DOM text.
- Both themes (light and dark) and custom themes use only existing tokens (`--border`, `--muted-foreground`, and so on). Add no new colours.
- Never add AI attribution or `Co-authored-by` trailers (`AGENTS.md`).
- Do not run `make kill` or `make dev` while testing: `make kill` also stops the live Paymux on this machine. Use the e2e hub (`PAYMUX_E2E_PORT=8197`, `PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/google-chrome`, `PAYMUX_E2E_SKIP_FRONTEND_BUILD=1` after the first build).

## Review Focus

1. A cell whose column has an empty header (action buttons, checkboxes) gets no label and must not leave an empty label line.
2. A table with a `colspan` row (an "empty" or "no results" row, or group headers) must still render as one full-width line, not a card with a wrong label.
3. Long unbroken values (payment ids, GSTINs, URLs, IPs in Audit) must wrap or ellipsize inside the card, never widen the page.
4. Clickable rows (`table-nav`, keyboard row navigation and the peek pane) still work: tapping a card opens the same thing as clicking the row.
5. A table with an opt-out (`data-phone="scroll"`) keeps its sideways scroll and shows the edge fade.

---

### Task 1: Column labels on every body cell

**Files:**
- Modify: `frontend/dashboard/src/render.tsx` (the generic `table` branch near line 396, which renders the `thead`/`tbody`/`tr`/`th`/`td` nodes)
- Test: `frontend/dashboard/src/render.test.tsx`, or the nearest existing renderer test file

**Interfaces:**
- Produces: every `<td>` in a `<tbody>` of a generic table carries `data-label="<header text>"`. The header text comes from the `<th>` at the same column index of the table's first header row, counting `colspan`. Cells that already have a `data-label`, cells under an empty header, and cells in a row with a single cell spanning all columns get no label.

- [ ] **Step 1: Write the failing test.** Render a table node with headers `Payment | | Amount` and one row `pay_1 | <button> | 10.00 USD`. Assert that the cells' `data-label` are `"Payment"`, absent, and `"Amount"`. Add a second row `<td colspan=3>No payments</td>` and assert it has no `data-label`. Add a header using `colspan=2` and assert that the labels shift correctly.
- [ ] **Step 2:** Run `bun run --cwd frontend test -- render` and see it fail.
- [ ] **Step 3: Implement it.** While rendering a `table` node, collect the header texts, expanded by `colspan`, from the first `thead tr`. Pass them down so the `td` branch can set `data-label` by column index, also expanded by the preceding cells' `colspan`. Leave `PolicyTable` unchanged.
- [ ] **Step 4:** Run the test and see it pass. Then run the whole frontend unit suite.
- [ ] **Step 5:** Commit with `dashboard: every list cell knows its column's name`.

### Task 2: List tables become cards on phones

**Files:**
- Modify: `frontend/dashboard/src/workspace.css` (replace the `min-width: 650px` rule at line 875 inside the `max-width: 640px` block)
- Modify: the Go templates for the tables that should stay grids. Add `data-phone="scroll"` to the `<table>` for Analytics' country table, the Overview currency details table and the FX tables. Find them with `grep -n "<table" internal/dashboard/templates/dash_{analytics,overview,fx}*.html`.

**Interfaces:**
- Consumes: `data-label` from Task 1.
- Produces: CSS only. At ≤640px, `.react-content [data-slot="table"]:not([data-phone="scroll"]):not(.policy-table)`:
  - hides its `thead`, but keeps it for screen readers using the existing visually-hidden pattern, not `display: none`;
  - shows each `tr` as a card (`display: grid; grid-template-columns: 1fr auto;`, a border-bottom from `--border`, padding 12px 16px);
  - puts the first cell on the left of the top line as the card's title, in bold;
  - puts the cell whose label is `Status`, `State` or `Result` on the right of the top line. Do this by matching `td[data-label="Status" i]` and the other two, with no per-page classes;
  - shows the remaining labelled cells as `label value` pairs on a two-column line (`td[data-label]::before { content: attr(data-label) }`, styled like `.policy-table`'s label), spanning the full width;
  - gives cells `min-width: 0; overflow-wrap: anywhere`, so long ids wrap.
- Opted-out tables keep `min-width: 650px` and their scroller.

- [ ] **Step 1: Write the failing e2e spec** `frontend/dashboard/e2e/phone.spec.ts`. Sign in the way `payment-timeline.spec.ts` does, set the viewport to 390×844, and for each of `payments`, `subscriptions`, `invoices`, `audit`, `logs`, `users` and `account`:
  - assert that no element with `[data-slot="table"]:not([data-phone="scroll"])` has `scrollWidth > clientWidth + 1`;
  - on `payments`, assert that the first row's Amount text (`td[data-label="Amount"]`) is visible inside the viewport.
- [ ] **Step 2:** Run `PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/google-chrome PAYMUX_E2E_PORT=8197 bunx playwright test --config playwright.dashboard.config.ts phone` from `frontend/` and see it fail.
- [ ] **Step 3: Implement the CSS and the opt-outs.**
- [ ] **Step 4:** Run the spec and see it pass. Take 390px screenshots of Payments, Audit and Users in light and dark, and look at them. Take a 1280px screenshot of Payments and compare it with `main`: there should be no change.
- [ ] **Step 5:** Run the whole dashboard browser suite (`bun run --cwd frontend test:dashboard`). Row navigation and peek must still pass.
- [ ] **Step 6:** Commit with `dashboard: on a phone a list shows each row as a card`.

### Task 3: Toolbars and filters that fit

**Files:**
- Modify: `frontend/dashboard/src/workspace.css` and `web/static/css/dash.css` (whichever one owns each selector; check with `grep -n`)
- Modify: `frontend/dashboard/src/screen-toolbar.tsx`, only if the filter form needs a disclosure element the markup doesn't have
- Test: extend `frontend/dashboard/e2e/phone.spec.ts`

**Interfaces:**
- Produces, at ≤640px:
  - **Status chips (`.toolbar-chips`), range presets (`nav.range-presets`), settings nav (`nav.setting-nav`) and the settings tab list:** each stays one scrollable row, shows an edge fade (`mask-image: linear-gradient(to right, #000 85%, transparent)`) when it overflows, and scrolls the active item into view on load (`scrollIntoView({inline: "nearest"})` in the existing toolbar code).
  - **Overview range presets:** all 7 fit (smaller padding and `gap`) and need no scrolling at 390px.
  - **Payments filter form:** collapsed behind a "Filters" button showing the number of active filters, with the search field still visible. It opens in place. This applies to the Payments, Subscriptions and Disputes toolbars, which share the toolbar component.

- [ ] **Step 1: Write the failing assertions.**
  - On `overview`, `nav.range-presets` has `scrollWidth <= clientWidth + 1`.
  - On `payments`, the first table row's top is within the first 844px of the page (the filter form no longer pushes it below the fold), and `.toolbar-chips` has the fade class or style when it overflows.
- [ ] **Step 2:** Run them and see them fail.
- [ ] **Step 3: Implement it.**
- [ ] **Step 4:** Run the phone spec and the whole dashboard suite. Compare a 1280px screenshot with the one from Task 2: there should be no change.
- [ ] **Step 5:** Commit with `dashboard: toolbars and filters fit a phone`.

### Task 4: Status badges in a card

**Files:**
- Modify: `frontend/dashboard/src/workspace.css` or `web/static/css/dash.css` (the status cell's badge group)

- [ ] **Step 1:** In the card layout, show the status cell's badges as a `flex-wrap: wrap; gap: 4px; justify-content: flex-end` group, so a long set ("Succeeded · 19 Low · CVV · AVS · flag") wraps neatly on the right instead of making ragged lines. Check this on the seeded `pay_e2e_033` row at 390px.
- [ ] **Step 2:** Take a screenshot to check it, then run the phone spec.
- [ ] **Step 3:** Commit with `dashboard: a payment's badges wrap neatly on a phone`.

## Out of scope

- `/dashboard/events` not loading within 15s in the seeded hub, at any width. Investigate it on its own; it is not a phone problem.
- Redesigning the payment page; it already works at 390px.
- Native app or PWA work.
