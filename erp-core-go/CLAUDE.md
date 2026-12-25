# erp-core-go — context for Claude Code

This file is read automatically by Claude Code at the start of every session in
this repo. It exists so you don't have to re-explain this project from
scratch — read it, then read `docs/phase0_1_design.md` for the technical
detail before making changes.

## What this is

The Go transactional core of a configurable, AI-powered, cloud-native
Universal Retail & Wholesale ERP (multi-industry: sports, grocery, pharmacy,
chemicals, steel, jewelry, apparel, electronics, ...) built through
configurable masters and business rules, not industry-specific code. This
repo owns the performance-critical transactional path: auth, sales/billing,
inventory/stock reservation, and (later) offline sync and notification
dispatch. See `docs/tech_stack_decision.md` §3.1 for why Go owns this slice
specifically, and `docs/tech_stack_decision.md` §10 for how this repo fits
alongside the other three planned repos (`erp-business-py`, `erp-web-admin`,
`erp-pos-flutter` — the last one is a sibling repo, see `../erp-pos-flutter`).

**Read `docs/phase0_1_design.md` before writing code that touches the
schema, auth, or sales flow — it is the single most relevant document in
this repo and stays the source of truth as new work lands.** `docs/` also
has `tech_stack_decision.md` (full stack rationale) and `phased_roadmap.md`
(phase-by-phase plan, including current status per phase).

## Non-negotiable constraints — do not silently relitigate these

- **Auth stays custom-built.** The user explicitly decided against
  Keycloak/a managed IdP despite the higher solo-builder effort and risk:
  *"I agree your flagged point effort and risk but i need all this in my
  control in my service so keep this as same."* The OIDC-standard interface
  boundary (every other service talks to auth only via JWT
  validation/standard endpoints, never internal function calls) is what
  keeps a future swap *possible*, not a signal to push for one now. Don't
  re-raise this unless the user brings it up.
- **Multi-tenancy is Postgres RLS, shared DB, `merchant_id` on every
  tenant-scoped table.** Never touch a tenant-scoped table outside
  `db.WithTenant(ctx, tenantID, fn)` — see `internal/db/db.go`'s comment for
  why, and `docs/phase0_1_design.md` §2.1 for the verified fail-closed
  property (no tenant context set → query errors, never leaks cross-tenant
  data).
- **Money is always `NUMERIC(14,2)` in Postgres**, never `FLOAT`/`float64`
  in a schema column. Go-side arithmetic uses `float64` in a couple of
  documented spots where the result lands back in a `NUMERIC` column and
  rounds cleanly — that's an accepted, already-reviewed tradeoff, not an
  invitation to introduce float64 storage anywhere new.
- **Stock reservation is optimistic-locked** via `stock_levels.version` —
  see `internal/sales/reservation.go`. Don't replace this with row locks
  without a real reason; it was chosen for concurrent-cart scale.
- **Every write the client might retry needs an idempotency key** —
  `sales_orders.idempotency_key` is the existing pattern (`ON CONFLICT ...
  DO UPDATE ... RETURNING`, and a status-based short-circuit at checkout).
  Follow it for new mutating endpoints in this offline-first system.

## Verification status — read this before trusting anything blindly

This repo was originally built in a sandboxed environment with **no
network access** to `proxy.golang.org`, so real dependencies (`pgx`, `chi`,
`golang-jwt/jwt`, `golang.org/x/crypto/bcrypt`) could never be fetched
there. Everything was verified as rigorously as that constraint allowed:

- **All SQL was verified against a live, seeded PostgreSQL 16 instance** —
  including RLS cross-tenant isolation, the optimistic-locking retry logic
  (success / insufficient-stock / stale-version cases), the idempotent
  checkout replay path, and (most recently) the two `/dev/*` password
  endpoints' exact statement sequence, including a deliberate wrong-tenant
  negative test.
- **Go code was type-checked** (`go build`/`go vet`) against faithful local
  stub packages standing in for the four real dependencies — this caught
  several real bugs (a missing import, missing `::text` casts on `NUMERIC`
  scans, a potential slice-bounds panic) but is not the same as a real
  build.
- **What was never verified: a real `go build`/`go test` against the actual
  dependencies, and Flutter/Dart entirely** (different repo, same
  constraint).

**Now that this repo is on a machine with normal network access, the very
first thing to do is the real version of that check:**

```bash
go mod tidy
go build ./...
go vet ./...
go test ./...
```

Treat any failure here as a real bug to fix, not a stub-fidelity artifact —
but also don't be surprised if everything passes cleanly; the stub
type-checking was faithful to each package's real exported API surface.

## Current state (see `docs/phased_roadmap.md` for the full phase list)

**Built and verified (Phase 0 done, Phase 1 in progress):**
- `POST /auth/login` — merchant_code → tenant resolution → RLS-scoped user
  lookup → bcrypt verify → JWT issue
- `GET /products/barcode/{code}` — the POS scan endpoint
- Full cart lifecycle: `POST /sales/orders` (open cart, idempotent) →
  `POST /sales/orders/{id}/lines` (add line + auto-reserve stock) →
  `POST /sales/orders/{id}/checkout` (idempotent, validates payment total,
  finalizes) → `GET /sales/orders/{id}` (aggregates only — see gap below)
- CORS middleware (`internal/httpserver/cors.go`) — needed because a
  browser's preflight `OPTIONS` was hitting chi's default 405 before any
  real request landed; native mobile/desktop clients were never affected
- Two dev-only, unauthenticated password endpoints
  (`internal/authn/dev_handlers.go`), gated behind
  `DEV_AUTH_TOOLS_ENABLED` (default `false`; `true` in the shipped
  `docker-compose.yml` only) — **must stay `false` outside local dev**,
  see `docs/phase0_1_design.md` §5.3 for the full reasoning

**Known gap, not yet closed:** `GET /sales/orders/{id}`'s `loadOrder()`
returns order-level aggregates only, not the joined `sales_order_lines`.
The Flutter client currently works around this by tracking added lines
locally per-device (see `../erp-pos-flutter/lib/state/session.dart`'s
`CartLineDisplay` doc comment) — fine for one terminal, not for a second
device reloading someone else's cart. Fix: join `sales_order_lines` (+
`product_variants` for name/sku) into `loadOrder`, or add a dedicated
`GET /sales/orders/{id}/lines`.

**Flagged, deliberately not yet done — see the `NOTE:` comment in
`internal/authn/handlers.go`:** failed-login attempts aren't incremented on
a wrong password, so the 5-attempt/15-minute lockout the schema and login
handler are already built to check never actually triggers. Don't ship
Phase 1 without this — it's a straightforward `UPDATE` inside the existing
`WithTenant` pattern.

**Next items, in dependency order** (full detail in
`docs/phased_roadmap.md`'s Phase 1 status section):
1. `DELETE /sales/orders/{id}/lines/{line_id}`
2. Failed-login lockout enforcement (see above)
3. `GET /sales/orders/{id}` full line detail
4. Manual/authorized discounts with tiered authorization
5. 15-minute reservation-expiry sweeper
6. Barcode & label generation, printer integration
7. PIN quick-login + device binding
8. Basic daily/stock/EOD reports

## Localization (2026-10-20)

The merchant's business clock is `app_merchant_tz()` in SQL and `locale.Location(ctx, tx)` in Go (`internal/locale`, `docs/phase0_1_design.md` §3.72). Never write `'Asia/Kolkata'` or a fixed IST zone in new date logic; platform billing (`subscriptions/limits.go`) is the one deliberate exception.

## Money through bank accounts (2026-10-20)

Use `accounting.PaymentLedgerCode(ctx, tx, method, bankAccountID)` / `BankLedgerCode` for any new payment that can go through a bank account: "" stays on Bank (1002). Cheques are written through `banking.Issue`, and receivable payments through `customers.ApplyReceivablePayment` (§3.73). Audit `Action` must be `create`/`update`/`delete` (a CHECK on `audit_logs`); put the detail in `Reason`.

## Expenses and partners (2026-10-25)

An expense posts through `expenses.Create` (Dr the head's account, Cr cash/bank/partner/2200). Money a partner pays for the shop credits their capital through `partners.Capital` + `partners.Record`; never post to a `3000-NN` account directly. A partner's profit share is `accounting.NetProfit` × ratio, worked out, not posted (§3.77).

## Leave, permission and payslips (2026-10-28)

Leave, permission and attendance-correction requests are decided through their own endpoints (`internal/hr/leave.go`, `permission.go`, `regularization.go`), by someone with hr.manage who is not the employee. Only an approved leave writes the attendance `leave_*` columns (`markLeaveDay`, undone by `unmarkLeave`); payroll reads them. A correction goes through `addSession` / `correctSession`, the same code as HR's own. Payslip PDFs are `documents.Payslip` (§3.78).

## Units, branch types and the farm (2026-10-29)

A product's stock, cost and price are in its unit (`products.unit_id`, §3.79); a barcode's `pack_qty` only says how much one scan adds. New line-entry endpoints call `catalog.CheckQuantity` inside their transaction and answer with `catalog.WriteQuantityError`. What a branch does is `branch_business_types` (§3.80): never hide an existing screen or endpoint behind a type; the farm (`internal/farm`, §3.81) is the only feature that needs one (`farmBranch`). Farm stock moves go through `farm.moveStock` and post through `farm.post` (1500 Livestock WIP ↔ 1200 Inventory).

## Animals, feed, medicine; price suggestions (2026-10-30)

- **Farm (§3.82):** every farm event goes through `recordEvent` (heads, the register, withdrawal); an animal on the register is one of its batch's heads, so anything that adds or removes heads is a `farm_events` row (`birth`, `addition`, `transfer_in/out`) and `aliveSQL` counts them. Produce is checked against open withdrawals by `withdrawalBlock`; only farm.manage overrides, with a reason. `moveStock` takes a reference type (`farm_event`, `farm_feed_mix`).
- **Price suggestions (§3.83):** `pricing.suggest` is pure (cost, MRP, GST basis, rule → price and status) and covered by the playbook test; a suggestion never writes a price on its own. Routes under `/pricing/suggest…` and `/pricing/suggestion-…` are the plan feature `price_suggestion`; settings and rules need `pricing.suggestion.manage` (Merchant Admin only).

## MRP on sales (2026-11-01)

`sales_order_lines.mrp` is filled by a trigger (migrations/081), so new line writers need nothing. A line's `mrp_discount` comes from `mrpDiscountSQL` / `mrpDiscountOf(alias)`; the order's savings from `savingsFor`. They are information only: never add them to a total. Whether screens and receipts show them is `branch_print_settings.show_mrp_discount` (§3.84).

## Credit collection and negative sales (2026-11-08)

A credit sale's payment, from anywhere, goes through `customers.ApplyReceivablePayment`; a till passes `POSTerminalID` so its cash counts in `accounting.ComputeCashFlow` (`CreditCollected`). A sale's payment status / pending amount is `paymentStatusSQL` / `pendingSQL` (`internal/sales/history.go`). Stock for a sale is reserved with `reserveStock`, which follows `app_allow_negative_stock(branch)`; anything that is not a sale uses `reserveStockAt(..., false)`. A checkout that leaves stock below zero opens a stock review item (§3.85).

## Shared barcodes, MRP lots, Phase 8 completion (2026-11-09)

- **Barcodes (§3.86):** a code may name several variants, so a lookup by code returns rows, not a row: use `scanOptions` (catalog) for what a scan means, and order any other `WHERE b.code = $1` deterministically. An MRP lot (`product_variants.mrp_parent_id`) has no barcode rows; join barcodes on `COALESCE(pv.mrp_parent_id, pv.id)` to show or print its code. Make lots only through `catalog.EnsureMRPLot`.
- **Pricing (§3.87):** a price rule has one scope of variant / category / collection; markdown steps (`markdown_plan_id`) change only through their plan. Scale labels decode through `decodeScale` with `loadScaleFormats`.

## Walk-in customer, invoice reader (2026-11-17)

- **Customer (§3.90):** a sale's customer changes only on a cart/held sale through `AttachCustomer` / `DetachCustomer`; both call `dropCustomerDiscounts` so loyalty points and customer-counted coupons never stay on a sale that isn't that customer's.
- **Invoice reader (§3.91):** `invoice_reader.go` is pure (PDF text rows -> `rawRow` -> `buildLines`), tested on real invoices in `testdata/`; the AI path (`invoice_ai.go`) must only produce `rawRow`s, so the supplier's template applies the same way to both. Its key comes from `ANTHROPIC_API_KEY` (compose reads a gitignored `.env`); never hardcode or log it. The reader is chosen by `INVOICE_READER_PROVIDER` (empty = Anthropic when keyed, else off; `ollama` = a local vision model, `llm.OllamaDocumentReader`, images only, a page per call merged by `mergeAIPages`, §3.96).

## Previous outstanding with the sale (2026-11-18)

A customer's earlier credit collected at checkout (`previous_due: {collect}`, §3.92) is taken from the non-credit tenders (`splitTenders`) before the sale's own payment checks, and paid oldest-first through `customers.ApplyReceivablePayment` with `CollectedWithOrderID`; the sale's own payments and journal never include it. Read it with `loadPreviousDue`, which (with `previousDueColumns`) keeps every sale working on a database without migrations/087.

## Customer enquiries and salary paid (2026-12-06)

Enquiries (`internal/enquiries`, §3.93) move only forward through `SetStatus` (reopen is its own endpoint) and every change writes a `customer_enquiry_events` row; permission checks are in-handler (`enquiries.create` / `enquiries.manage`). Salary paid goes through `CreateSalaryPayment` (Dr 5300 Salaries & Wages, Cr cash/bank): against a payslip it is capped at net pay less what was paid, and a month that has a payslip is always linked to it. Finalizing a run still posts no salary expense.

## Batch expiry and the expiry alert (2026-12-18)

A batch's expiry changes only through `UpdateBatchExpiry` (`PATCH /inventory/batches/{id}`, audited); a write-off is an ordinary `POST /inventory/adjustments` naming the batch. The expiry popup is `GET /inventory/expiry-alert` (`internal/inventory/expiry_alert.go`, §3.94): read-only, beside the sale path, never called from AddLine. Its status comes from the pure `classifyExpiry`; "expired" must stay the same test `AllocateBatchesFIFO` uses (`expiry_date < current_date + min_shelf_life_days`). The rule (`expiry_alert_settings`, `categories.expiry_alert_days`, migrations/089) is read through `loadExpiryRule`, which falls back to the defaults on a database without 089.

A product's expiry is entered on its batches (§3.95). Stock already on hand when tracking starts goes into opening batches only through `StartBatchTracking` (`internal/inventory/batch_tracking.go`), which moves no stock and posts nothing; never flip `track_batch` on a stocked variant any other way, or that stock stops selling.

## Repo layout

```
cmd/api/main.go              entry point: config → db → auth → router
internal/config               env-var configuration
internal/db                   pgxpool wrapper + WithTenant (the RLS pattern)
internal/authn                JWT issue/verify, login handler, auth middleware, dev-only password tooling
internal/catalog               barcode-scan handler
internal/sales                 cart → add line → checkout, optimistic-locking stock reservation
internal/httpserver            chi router wiring, CORS middleware
internal/httpx                 shared JSON response/error helpers
migrations/001_schema.sql      full Phase 0/1 DDL (verified against live Postgres)
migrations/002_seed.sql        one merchant/branch/user/product to develop against
docs/                          copies of the project's design docs (tech stack, roadmap, schema/API design)
docker-compose.yml             postgres + redis + this service
```

## Working conventions to keep

- `NUMERIC` columns need an explicit `::text` cast in SQL before scanning
  into a Go `string` — pgx doesn't do this conversion implicitly.
- Every handler that returns an error uses `httpx.Error`/`httpx.JSON`
  (`internal/httpx/respond.go`) so the error shape stays consistent:
  `{ "error": { "code", "message", "details" } }`.
- Run `gofmt -l .` (or `-w`) before considering anything done — this
  codebase has been kept `gofmt`-clean throughout.
- When you add a new tenant-scoped table or query, it goes through
  `DB.WithTenant`, full stop — that's the whole RLS safety property.
- Data access is hand-written SQL via `pgx` directly — no ORM/codegen layer
  yet (`docs/tech_stack_decision.md` §3.1 originally named `GORM`/`sqlc`;
  the as-built note there explains why that was deferred, and flags
  introducing `sqlc` at/before Phase 2 once the query surface grows). Don't
  add an ORM as a drive-by refactor without reading that note first.
- Every API error code actually in use is catalogued in
  `docs/phase0_1_design.md` §3 (just above §3.1) — add new mutating
  endpoints' codes there as you build them, so that table stays the real
  contract instead of drifting from the code.
