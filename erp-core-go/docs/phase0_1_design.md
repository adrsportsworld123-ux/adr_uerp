# Phase 0 / Phase 1 — Technical Design: Schema & API Contracts

**Companion file:** `phase0_1_database_schema.sql` (full DDL — tested against a live PostgreSQL 16 instance, including the row-level-security policies, before being handed to you). In this repo, that DDL is `migrations/001_schema.sql` — the two are identical.

---

## 1. Entity Relationship Overview

```mermaid
erDiagram
    MERCHANTS ||--o{ BRANCHES : has
    BRANCHES ||--o{ POS_TERMINALS : has
    MERCHANTS ||--o{ USERS : employs
    USERS }o--o{ ROLES : "assigned via user_roles"
    ROLES }o--o{ PERMISSIONS : "granted via role_permissions"

    MERCHANTS ||--o{ CATEGORIES : defines
    MERCHANTS ||--o{ PRODUCTS : owns
    PRODUCTS ||--o{ PRODUCT_VARIANTS : has
    PRODUCT_VARIANTS ||--o{ BARCODES : has
    PRODUCT_VARIANTS }o--|| TAX_SLABS : "taxed via product"

    BRANCHES ||--o{ SALES_ORDERS : records
    POS_TERMINALS ||--o{ SALES_ORDERS : creates
    USERS ||--o{ SALES_ORDERS : "cashier on"
    CUSTOMERS ||--o{ SALES_ORDERS : "placed by"
    SALES_ORDERS ||--o{ SALES_ORDER_LINES : contains
    PRODUCT_VARIANTS ||--o{ SALES_ORDER_LINES : "sold as"
    SALES_ORDERS ||--o{ PAYMENTS : "paid via"

    BRANCHES ||--o{ STOCK_LEVELS : tracks
    PRODUCT_VARIANTS ||--o{ STOCK_LEVELS : "stocked as"
    PRODUCT_VARIANTS ||--o{ STOCK_RESERVATIONS : "reserved as"
    SALES_ORDERS ||--o{ STOCK_RESERVATIONS : holds
    PRODUCT_VARIANTS ||--o{ STOCK_MOVEMENTS : "moved as"
    PRODUCT_VARIANTS ||--o{ SERIAL_NUMBERS : "tracked as"
```

---

## 2. Key Design Decisions

### 2.1 Multi-tenancy: shared DB + Postgres RLS
Every tenant-scoped table carries `merchant_id`, and Postgres Row-Level Security enforces isolation at the database layer — not just in application code. The Go core sets the tenant context as the *first* statement of every transaction, immediately after validating the JWT — via `set_config()`, not `SET LOCAL ... = $1` directly, because Postgres's `SET` command doesn't accept bind parameters over the extended query protocol (the driver would either reject it or you'd be tempted to string-concatenate the tenant ID in, which is an injection risk for a value that ultimately comes from a JWT claim):

```sql
SELECT set_config('app.tenant_id', $1, true);  -- true = local to this transaction, like SET LOCAL
```

**This was verified against a live Postgres instance**, including the important failure mode: if a request handler ever forgets to set `app.tenant_id`, every RLS-protected query on that connection **errors out** rather than silently returning all tenants' data. That's a deliberate fail-closed property. The Go implementation (`internal/db/db.go`) makes this structurally impossible to skip: a single `DB.WithTenant(ctx, tenantID, fn)` wrapper is the only sanctioned way any handler touches a tenant-scoped table, and a request with no tenant context gets an error, never a row — confirmed with a cross-tenant negative test during implementation, not just asserted.

**A related gap found while implementing the login handler:** the original schema had no way to resolve *which* tenant a login belongs to before querying for the user, since `users.email` is only unique per-merchant, not globally. Fixed by adding `merchants.code` (a short, human-typeable tenant key) — login now resolves the merchant by code first, then runs the user lookup inside that tenant's `WithTenant` context. This is reflected in the current `migrations/001_schema.sql`.

### 2.2 Money as `NUMERIC`, never `FLOAT`
All prices/totals are `NUMERIC(14,2)` — floating point has no place anywhere near GST calculations or ledger entries; rounding drift there is a compliance and trust problem, not a cosmetic one.

### 2.3 Stock reservation: `stock_levels` (aggregate) + `stock_reservations` (individual holds) + `stock_movements` (append-only ledger)
Three tables, not one, because they answer different questions:
- `stock_levels` — "how much is available right now" (the fast read path for the POS scan-to-cart flow)
- `stock_reservations` — "what's currently held in someone's cart," with a hard `expires_at` (15 minutes per the FRD) that a background sweeper job releases
- `stock_movements` — the immutable audit trail of every change, which `stock_levels` is really just a materialized, `version`-guarded cache of

The `version` column on `stock_levels` is your optimistic-locking token: a reservation attempt reads the current version, and the `UPDATE` includes `WHERE version = $read_version`, retrying on conflict rather than blocking. Under real concurrent-cart load this scales far better than row locks.

### 2.4 Sales order lifecycle: `cart → finalized → voided/refunded`
A `sales_orders` row is created the moment a cashier starts a transaction (status `cart`), not just at checkout. This matters for two things in your FRD: bill modification (pre-finalization edits are just updates to a `cart`-status order) and offline resilience (if the POS goes offline mid-sale, the cart already exists locally and syncs once connectivity returns).

### 2.5 Idempotency is designed in from the start, not bolted on
`sales_orders.idempotency_key` (client-generated, unique per merchant) exists specifically because the POS is offline-first: a device might retry a checkout call after a dropped connection without knowing whether the first attempt actually landed. The server treats a duplicate idempotency key as "already done" and returns the original result rather than double-charging or double-decrementing stock. `device_created_at` vs `synced_at` are kept separate so you can always tell the true order of events on the device versus when the server actually heard about it — essential for correct conflict resolution during sync.

### 2.6 Variants over a rigid size/color schema
`product_variants.attribute_combo` is JSONB (`{"Size":"M","Color":"Red"}`) rather than fixed `size`/`color` columns, because your BRS's whole premise is configurable masters across industries — jewelry needs purity/weight, electronics needs wattage/warranty period, sports needs size/color. The `attributes`/`attribute_values` tables define what's configurable per merchant; `attribute_combo` stores the actual combination per SKU. This is the concrete mechanism behind "configuration, not industry-specific code."

---

## 3. API Contracts (Phase 0/1 scope)

**Conventions:**
- Base path: `/api/v1`
- Auth: `Authorization: Bearer <jwt>` on every endpoint except `/auth/login` and `/auth/pin-login`. The JWT carries `merchant_id`, `branch_id` (nullable), `user_id`, and `roles` as claims.
- Error shape (consistent across all endpoints):
```json
{ "error": { "code": "STOCK_UNAVAILABLE", "message": "Requested quantity exceeds available stock", "details": {} } }
```
- All monetary fields are strings in JSON (e.g., `"149.00"`), not floats — mirrors the DB's `NUMERIC` choice and avoids client-side floating-point rounding.

**Error code reference (every code actually in use as of this build — kept in sync with the code, not aspirational):**

| Code | HTTP status | Where | Meaning |
|---|---|---|---|
| `INVALID_REQUEST` | 400 | any handler | Body didn't parse, or a required field was missing/invalid |
| `MISSING_TOKEN` | 401 | any protected endpoint | No `Authorization: Bearer` header present |
| `INVALID_TOKEN` | 401 | any protected endpoint, `POST /auth/refresh` | Token present but invalid, malformed, or expired. Both clients treat this (and `MISSING_TOKEN`) as the only session signals: silent refresh if the user is active, otherwise back to login (§3.29). `SESSION_EXPIRED` is a client-side code they synthesize — the server never sends it |
| `INVALID_CREDENTIALS` | 401 | `/auth/login` | Merchant code, email, or password didn't match (never says which, deliberately) |
| `ACCOUNT_INACTIVE` | 403 | `/auth/login` | User row exists but `status != 'active'` |
| `ACCOUNT_LOCKED` | 403 | `/auth/login` | `locked_until` is in the future (lockout *checking* is live; lockout *triggering* on repeated failures is not yet wired — see §4/roadmap) |
| `PRODUCT_NOT_FOUND` | 404 | `GET /products/barcode/{code}` | No barcode row matches |
| `NOT_FOUND` | 404 | sales endpoints, `/dev/set-password` | Order, line, or (merchant_code, email) pair doesn't resolve |
| `ORDER_NOT_EDITABLE` | 409 | add-line, delete-line, discounts, checkout | Order isn't in `cart` status anymore (already finalized/voided) |
| `STOCK_UNAVAILABLE` | 409 | add-line, checkout, `POST /quotations/{id}/convert` | Requested quantity exceeds what's available, or stock changed since the item was added (surfaced, never silently oversold). A branch that allows negative sales (§3.85) doesn't refuse |
| `PAYMENT_MISMATCH` | 400 | checkout | Sum of `payments[].amount` doesn't cover `grand_total` |
| `DISCOUNT_NOT_AUTHORIZED` | 403 | `POST /sales/orders/{id}/discounts` | Requested discount % exceeds what the presented `authorized_by`/`authorized_pin` permits for their role tier |
| `DEVICE_MISMATCH` | 403 | `POST /auth/pin-login` | Terminal is already device-bound and the presented `device_fingerprint` doesn't match |
| `TERMINAL_UNAVAILABLE` | 403 | `POST /auth/pin-login` | `pos_terminals.status != 'active'`, or (Phase 12) the terminal's branch is inactive; also `POST /pos-shifts` for a till that isn't an active POS (`channel = 'pos'`) till of this merchant in an active branch |
| `FORBIDDEN` | 403 | `POST /inventory/adjustments` | Caller's role isn't Branch Manager or Merchant Admin |
| `NEGATIVE_MARGIN` | 409 | `PATCH /pricing/variants/{id}`, `POST /pricing/scheduled-changes`, `PUT /pricing/scheduled-changes/{id}`, `POST /pricing/rules`, `PUT /pricing/rules/{id}` | New price sells below cost and `override` wasn't set — compared on the **net (pre-tax)** price for a GST-inclusive product (§3.29). For a rule, `details.below_cost_skus` lists every covered variant it would put below cost (§3.30) |
| `SEARCH_UNAVAILABLE` | 503 | `GET /products/search`, `POST /search/reindex` | OpenSearch isn't configured (`OPENSEARCH_URL` unset) or is unreachable — every other endpoint keeps working regardless (see §3.7) |
| `BARCODE_EXISTS` | 409 | `POST /products/variants/{id}/barcodes`, `POST /products`, `PUT /products/variants/{id}/original-barcode` (§3.83) | The supplied `code` (or `variants[].original_barcode`) is already assigned to another product, or it is a generated code (since §3.86 an original code may be shared by variants of one product; the trigger raises it under the old constraint name) |
| `NO_BARCODE` | 409 | `GET /products/variants/{id}/label` | The variant has no barcode assigned yet — assign one first |
| `COUPON_CODE_EXISTS` | 409 | `POST /coupons`, `PATCH /coupons/{id}` | The supplied `code` is already in use (`coupons` table's `UNIQUE (merchant_id, code)`) |
| `COUPON_NOT_FOUND` | 404 | `POST /sales/orders/{id}/coupons` | No active coupon with this code |
| `COUPON_NOT_VALID` | 409 | `POST /sales/orders/{id}/coupons` | Outside the coupon's validity window, branch restriction, or channel restriction |
| `COUPON_MIN_PURCHASE_NOT_MET` | 409 | `POST /sales/orders/{id}/coupons` | Order subtotal is below the coupon's `min_purchase_amount` |
| `COUPON_LIMIT_REACHED` | 409 | `POST /sales/orders/{id}/coupons` | Coupon's total or per-customer usage limit is exhausted |
| `COUPON_ALREADY_APPLIED` | 409 | `POST /sales/orders/{id}/coupons` | This order already has a coupon (`coupon_redemptions.sales_order_id` is `UNIQUE`) — one coupon per order |
| `INSUFFICIENT_LOYALTY_POINTS` | 409 | `POST /sales/orders/{id}/loyalty/redeem` | Customer's available (rolling-expiry-aware) point balance is less than the requested redemption |
| `CREDIT_HOLD` | 403 | `POST /sales/orders/{id}/checkout` | A `credit`-method payment was attempted for a customer with `credit_hold = true` |
| `CREDIT_LIMIT_EXCEEDED` | 409 | `POST /sales/orders/{id}/checkout` | A `credit`-method payment would put the customer's outstanding balance over their `credit_limit` |
| `PAYMENT_EXCEEDS_BALANCE` | 409 | `POST /customers/{id}/payments` | Payment amount exceeds the named invoice's remaining outstanding balance |
| `ALREADY_MATCHED` | 409 | bank/payment-gateway statement-line `match` endpoints | The named journal line/payment is already claimed by a different statement/settlement line |
| `NOT_MATCHED` | 409 | `POST /accounting/payment-gateway/settlement/lines/{id}/unmatch` | The settlement line isn't currently matched to anything |
| `ALREADY_RECONCILED` | 409 | `POST /cash-reconciliation` | This branch already has a cash reconciliation for this date |
| `VARIANCE_NOT_AUTHORIZED` | 403 | `POST /cash-reconciliation`, `POST /inventory/reconciliation` | A non-zero variance's `authorized_by`/`authorized_pin` didn't resolve to a Branch Manager/Merchant Admin |
| `SKU_EXISTS` | 409 | `POST /products`, `PATCH /products/variants/{id}`, `POST /products/{id}/variants` | One of the submitted variants' SKUs is already in use (`product_variants` table's `UNIQUE (merchant_id, sku)`) |
| `ATTRIBUTE_REQUIRED` | 400 | `POST /products`, `PATCH /products/{id}` (category change), `PATCH /products/variants/{id}`, `POST /products/{id}/variants` | The product's category declares this attribute required and a variant's `attribute_combo` is missing it |
| `ATTRIBUTE_INVALID_VALUE` | 400 | `POST /products`, `PATCH /products/variants/{id}`, `POST /products/{id}/variants` | A `select`-type attribute's value isn't in its controlled value list, or a `number`-type attribute's value doesn't parse as numeric |
| `INVALID_REFERENCE` | 400 | `POST /products`, `PATCH /products/{id}` | A category/brand/tax slab/collection id doesn't exist **for this merchant** (checked under RLS — a foreign key alone would accept another tenant's id) (§3.31) |
| `PLU_CODE_EXISTS` | 409 | `POST /products`, `PATCH /products/variants/{id}`, `POST /products/{id}/variants` | Another variant already uses this weighing-scale PLU code |
| `VARIANT_HAS_STOCK` | 409 | `PATCH /products/variants/{id}` | `track_batch` can only be switched while the variant holds no stock (and no batch quantity) anywhere |
| `PRODUCT_INACTIVE` | 409 | `GET /products/barcode/{code}`, add-line, `POST /quotations`, `POST /quotations/{id}/lines`, `POST /quotations/{id}/convert` | The product is inactive/discontinued, or that variant is — it can't be scanned, sold or quoted (§3.31) |
| `COLLECTION_NAME_EXISTS` | 409 | `POST /collections` | A collection with this name already exists for this merchant |
| `BATCH_REQUIRED` | 400 | `POST /purchase/grn/{id}/lines`, `POST /inventory/adjustments` (positive delta), `POST /inventory/reconciliation` (count above system qty) | The variant has `track_batch = true` and `batch_no` was omitted where stock is being added |
| `BATCH_INSUFFICIENT` | 409 | `POST /inventory/adjustments`, `POST /inventory/reconciliation`, `POST /purchase/returns` | A specific `batch_no` was named for a removal and that batch doesn't exist at the branch or has less remaining than requested |
| `STOCK_EXPIRED` | 409 | add-line, `PATCH /sales/orders/{id}/lines/{line_id}` (quantity increase), `POST /quotations/{id}/convert` | The requested quantity exceeds what's available in real, non-expired, batch-tracked stock — distinct from `STOCK_UNAVAILABLE` (stock_levels' own total is enough, but not enough of it is unexpired) |
| `PRESCRIPTION_REQUIRED` | 409 | checkout | One or more lines' variants declare a `Drug Schedule` other than `OTC` and no prescription is attached to the order |
| `ORDER_NOT_HELD` | 409 | `POST /sales/orders/{id}/recall` | The order's status isn't `held` — nothing to recall |
| `RESERVATION_MISMATCH` | 409 | checkout | Active reservations no longer cover every line's total quantity (a hold that outlived its extension, or any reservation that otherwise lapsed) — checkout refuses rather than finalizing without decrementing stock for the uncovered lines; recall the cart (or remove/re-add the affected lines) first |
| `RESERVATION_CART_OWNED` | 409 | `DELETE /inventory/reservations/{id}` | The named reservation has a `sales_order_id` — release it via `DELETE /sales/orders/{id}/lines/{line_id}` instead |
| `EINVOICE_CUSTOMER_REQUIRED` | 400 | `POST /sales/orders/{id}/e-invoice` | No customer attached to the order — e-invoicing is a B2B-only action |
| `EINVOICE_GSTIN_REQUIRED` | 400 | `POST /sales/orders/{id}/e-invoice` | The attached customer has no GSTIN on file |
| `EINVOICE_SUPPLIER_GSTIN_MISSING` | 409 | `POST /sales/orders/{id}/e-invoice`, `POST /sales/orders/{id}/e-way-bill` | Neither the selling branch nor the merchant has a GSTIN configured |
| `EINVOICE_ALREADY_CANCELLED` | 409 | `POST /sales/orders/{id}/e-invoice`, `.../cancel` | A cancelled IRN can never be reused (real NIC rule) — regeneration is refused, not silently allowed |
| `EINVOICE_CANCEL_WINDOW_EXPIRED` | 409 | `POST /sales/orders/{id}/e-invoice/cancel` | More than 24 hours have passed since generation — a real GSP would refuse this too |
| `EWAY_BILL_ALREADY_CANCELLED` | 409 | `POST /sales/orders/{id}/e-way-bill`, `.../cancel` | Same reasoning as `EINVOICE_ALREADY_CANCELLED`, for e-way bills |
| `EWAY_BILL_CANCEL_WINDOW_EXPIRED` | 409 | `POST /sales/orders/{id}/e-way-bill/cancel` | Rule 138(9)'s 24-hour cancel window has passed |
| `EMPLOYEE_CODE_EXISTS` | 409 | `POST /hr/employees` | The supplied `employee_code` is already in use for this merchant |
| `CLOCK_IN_REQUIRED` | 409 | `POST /hr/attendance/clock-out` | No clock-in recorded for today |
| `ALREADY_CLOCKED_OUT` | 409 | `POST /hr/attendance/clock-out` | Already clocked out today |
| `PAYROLL_RUN_FINALIZED` | 409 | `POST /payroll/runs`, `.../finalize` | The named period's payroll run is already finalized and can't be recomputed/re-finalized |
| `ROLE_IN_USE` | 409 | `DELETE /rbac/roles/{id}` | The role is currently assigned to one or more users — reassign them first |
| `LAST_RBAC_HOLDER` | 409 | `PATCH /rbac/roles/{id}/permissions`, `DELETE /rbac/users/{id}/roles/{role_id}` | This change would leave no user in the merchant able to manage roles and permissions |
| `LLM_UNAVAILABLE` | 503 | `POST /ai/ask`, `POST /ai/copilot/chat` | `LLM_PROVIDER` isn't configured — same graceful-disable posture as `SEARCH_UNAVAILABLE`; every other endpoint keeps working regardless (see §3.24) |
| `LLM_ERROR` | 502 | `POST /ai/ask`, `POST /ai/copilot/chat` | The configured provider (Ollama or Anthropic) returned an error or was unreachable — distinct from `INTERNAL_ERROR` since this is the external LLM call failing, not this service's own database/logic |
| `AI_INTENT_UNRECOGNIZED` | 422 | `POST /ai/ask` | The question didn't map to one of the fixed report intents this endpoint supports, or the model's classification didn't parse — never a reason to guess and run an unrelated report |
| `AI_BRANCH_REQUIRED` | 422 | `POST /ai/ask` | The matched intent needs a specific branch (`daily_sales`, `stock_summary`, `eod_cash`) but none was named in the question or resolved against this tenant's real branch list |
| `PRICE_LIST_NAME_EXISTS` | 409 | `POST /pricing/price-lists`, `PATCH /pricing/price-lists/{id}` | A price list with this name already exists for this merchant |
| `PRICE_LIST_IN_USE` | 409 | `DELETE /pricing/price-lists/{id}` | One or more customers are currently assigned to this price list — reassign them first |
| `DUPLICATE_NAME` | 409 | `POST`/`PATCH` `/categories`, `/brands`, `/tax-slabs` | Another record of that kind already uses the name (case-insensitive; per parent for categories) — enforced by unique indexes, `migrations/036` (§3.32) |
| `IN_USE` | 409 | `DELETE /categories/{id}`, `/brands/{id}`, `/tax-slabs/{id}`, `/promotions/{id}`, `/coupons/{id}` | Something still references the record; `details.dependencies` lists what and how many (the same list `GET /dependencies/{entity}/{id}` returns) — deactivate instead (§3.32) |
| `INACTIVE_REFERENCE` | 409 | `POST /products`, `PATCH /products/{id}` | A category/brand/tax slab being newly linked was deactivated. An existing link to a since-deactivated record is left alone (§3.32) |
| `INVALID_PAIRING_CODE` | 401 | `POST /pos-terminals/pair` | Merchant code or pairing code wrong, expired, already used, or the terminal/branch is inactive — deliberately one answer for all (§3.33) |
| `BRANCH_INACTIVE` | 409 | `POST /pos-terminals`, `POST /pos-terminals/{id}/pairing-code` | The branch is inactive — reactivate it first (§3.33) |
| `TERMINAL_INACTIVE` | 409 | `POST /pos-terminals/{id}/pairing-code` | The terminal is inactive — reactivate it first (§3.33) |
| `ORDER_NOT_RETURNABLE` | 409 | `POST /sales/orders/{id}/returns` | The order isn't `finalized`/`partially_refunded` (voided, fully refunded, or still a cart) (§3.34) |
| `RETURN_WINDOW_CLOSED` | 409 | `POST /sales/orders/{id}/returns` | Older than the merchant's `return_window_days` (§3.34) |
| `RETURN_NOT_APPROVED` | 403 | `POST /sales/orders/{id}/returns` | Approval is required and the approver code/PIN is missing, wrong, or not a Branch Manager/Merchant Admin — one answer for all (§3.34) |
| `RETURN_QUANTITY_EXCEEDED` | 409 | `POST /sales/orders/{id}/returns` | A line isn't on the order, or more than sold minus already returned (§3.34) |
| `CREDIT_REFUND_EXCEEDED` | 409 | `POST /sales/orders/{id}/returns` | `refund_method: credit` beyond the sale's unpaid credit, or no customer (§3.34) |
| `OPEN_PRICE_REQUIRED` | 422 | `POST /sales/orders/{id}/lines` | Open-price item added without `unit_price`; `details.open_price` (`min`, `max`, `approval_above`) and `details.suggested_price` let the till open its keypad (§3.35) |
| `OPEN_PRICE_OUT_OF_RANGE` | 422 | `POST /sales/orders/{id}/lines` | `unit_price` outside the variant's min/max, compared in paise; same `details` (§3.35) |
| `OPEN_PRICE_NOT_APPROVED` | 403 | `POST /sales/orders/{id}/lines` | Price above `approval_above` and the approver code/PIN is missing, wrong, or not a Branch Manager/Merchant Admin (§3.35) |
| `PRICE_NOT_EDITABLE` | 409 | `POST /sales/orders/{id}/lines` | `unit_price` sent for a fixed-price item (§3.35) |
| `SHIFT_ALREADY_OPEN` | 409 | `POST /pos-shifts` | The till already has an open shift (also a racing second open) (§3.36) |
| `SHIFT_CLOSED` | 409 | `POST /pos-shifts/{id}/cash-movements` | The shift is closed (§3.36) |
| `SHIFT_NOT_OPEN` | 409 | `POST /sales/orders/{id}/checkout` | `sales_settings.shifts_required` and the order's POS till has no open shift; the online storefront's virtual till is exempt (§3.36) |
| `DAY_ALREADY_RECONCILED` | 409 | `POST /pos-shifts` | The branch's cash for today was already counted as a whole-branch daily count (§3.36) |
| `SHIFTS_IN_USE` | 409 | `POST /cash-reconciliation` | The branch ran shifts on that date; each drawer was counted at shift close (§3.36) |
| `INSUFFICIENT_CASH` | 409 | `POST /pos-shifts/{id}/cash-movements` | A drop or paid-out larger than the drawer's expected cash (§3.36) |
| `CASH_MOVEMENT_NOT_APPROVED` | 403 | `POST /pos-shifts/{id}/cash-movements` | A paid-out without a valid Branch Manager/Merchant Admin code + PIN (§3.36) |
| `ALREADY_RESOLVED` | 409 | `POST /inventory/review/{id}/resolve` | The review item was already resolved (§3.37) |
| `PAYMENT_NOT_CORRECTABLE` | 409 | `POST /sales/orders/{id}/payments/{payment_id}/correct` | Not a captured cash/card/UPI payment on a completed sale, or the same method (§3.39) |
| `CORRECTION_NOT_APPROVED` | 403 | `POST /sales/orders/{id}/payments/{payment_id}/correct` | Missing or wrong Branch Manager/Merchant Admin code + PIN (§3.39) |
| `TAX_SLAB_MIXED` | 400 | `POST /tax-slabs` | A slab with both CGST/SGST and IGST: every component on a slab is charged, so it's one or the other (§3.39) |
| `PERIOD_LOCKED` | 409 | voucher create/edit/post/reverse, `POST /cash-reconciliation`, `POST /purchase/bills` and `.../payments` with a past date (any posting dated on or before `accounting_settings.locked_through`) | The period is locked (§3.41, §3.48) |
| `JV_APPROVAL_REQUIRED` | 409 | `POST /accounting/vouchers` (`action: post`) | Approval is on: submit instead (§3.41) |
| `JV_APPROVAL_OFF` | 409 | `POST /accounting/vouchers` (`action: submit`), `.../submit` | Approval is off: post directly (§3.41) |
| `VOUCHER_STATE` | 409 | voucher edit/delete/actions | The voucher's status doesn't allow it, e.g. editing a posted voucher or reversing twice (§3.41) |
| `SELF_APPROVAL` | 403 | `POST /accounting/vouchers/{id}/approve` | The maker can't approve their own voucher (§3.41) |
| `BRANCH_FORBIDDEN` | 403 | any protected route given `branch_id`, `from_branch_id` or `to_branch_id` (query or JSON body) | The branch is outside the caller's data scope (§3.42) |
| `DISCOUNT_ABOVE_POLICY` | 400 | `POST /sales/orders/{id}/discounts` | Above the last tier of the merchant's discount policy (§3.43); for a fixed amount the message names the rupee cap on that cart (§3.50) |
| `DISCOUNT_EXCEEDS_TOTAL` | 400 | `POST /sales/orders/{id}/discounts` (`mode: amount`) | The fixed amount is more than the cart has left after its other discounts; the message names the most allowed (§3.50) |
| `ADJUSTMENT_NOT_APPROVED` | 403 | `POST /inventory/adjustments` | Worth more than the policy's stock threshold (quantity × cost) without a valid approver code + PIN (§3.43) |
| `BELOW_COST_NOT_ALLOWED` | 403 | `PATCH /pricing/variants/{id}` (`override: true`) | The policy limits below-cost prices to a higher role (§3.43) |
| `SUBSCRIPTION_EXPIRED` | 402 | any write on a tenant route while the subscription is expired or cancelled (reads, exports, sign-out, `/subscription/*` and `/sync/push` still work) | The account is read-only until renewed (§3.44) |
| `FEATURE_NOT_IN_PLAN` | 403 | `/gst/*`, e-invoice and e-way bill, `/ai/*`, `/loyalty/*`, loyalty redemption, `/payroll/*`, statutory config and salary structures, `/report-builder/*`, `/pricing/suggest*` and `/pricing/suggestion-*` (§3.83) | The plan lacks the feature; `details.available_in` names the first plan with it (§3.44) |
| `PLAN_LIMIT_REACHED` | 403 | `POST /branches`, `POST /pos-terminals`, `POST /products`, the same `PATCH`es setting `status: active`, `POST /sales/orders`, `POST /quotations/{id}/convert` | One more would exceed the plan's limit; `details` has `limit_kind`, `used`, `limit`, `upgrade_to` (§3.44) |
| `RETENTION_LIMIT` | 403 | `/reports/*`, `/ai/*`, cash and inventory reconciliation history, report builder | A date before the plan's report history; statutory records are never limited (§3.44) |
| `SAME_PLAN` / `PLAN_NOT_OFFERED` | 409 | `POST /subscription/change` | Already on that plan (and not lapsed) / the plan is retired (§3.44) |
| `INVOICE_NOT_DUE` | 409 | `POST /subscription/invoices/{id}/pay`, console invoice actions | The invoice was voided (§3.44) |
| `MERCHANT_CODE_TAKEN` | 409 | `POST /platform/merchants` | The merchant code is in use (§3.45) |
| `INVALID_REPORT` | 400 | `/report-builder/*` | The spec names an unknown field, a wrong operator or aggregation, no or over-long date range (§3.46) |
| `REPORT_TOO_HEAVY` | 422 | `POST /report-builder/query`, `.../templates/{id}/run` | The preview hit its 15 s limit: narrow it or export it (§3.46) |
| `NOT_OWNER` | 403 | `PUT`/`DELETE /report-builder/templates/{id}` | Only the template's owner can change it; duplicate it instead (§3.46) |
| `RUN_NOT_READY` | 409 | `GET /report-builder/runs/{id}/download` | The export is still queued or running, or failed (§3.46) |
| `QUOTATION_NOT_DRAFT` | 409 | `POST /quotations/{id}/send`, `DELETE /quotations/{id}`, `PATCH /quotations/{id}`, `POST/PATCH/DELETE /quotations/{id}/lines[/{line_id}]` | Only a `draft` quotation can be sent, edited or deleted — once sent, `reject` is the correct next step |
| `QUOTATION_EMPTY` | 409 | `DELETE /quotations/{id}/lines/{line_id}` | That's the quote's only line — delete the quotation instead |
| `PRICE_RULE_IN_USE` | 409 | `DELETE /pricing/rules/{id}`, `PUT /pricing/rules/{id}` | The rule has priced at least one real sale line — deactivate it (`PATCH {"active": false}`) and create a new rule instead (§3.49) |
| `SCHEDULED_CHANGE_NOT_PENDING` | 409 | `POST /pricing/scheduled-changes/{id}/cancel`, `PUT /pricing/scheduled-changes/{id}` | Only a `pending` change can be cancelled or edited — an applied one is history, undone by a new change |
| `SCHEDULED_CHANGE_APPLIED` | 409 | `DELETE /pricing/scheduled-changes/{id}` | An applied change is the variant's price history and can't be deleted (§3.49) |
| `QUOTATION_NOT_SENT` | 409 | `POST /quotations/{id}/accept`, `.../reject` | Only a `sent` quotation can be accepted or rejected |
| `QUOTATION_NOT_ACCEPTED` | 409 | `POST /quotations/{id}/convert` | Only an `accepted` quotation can be converted into a real sales order |
| `INVALID_LOGO` | 400 | `PUT /branches/{id}/print-settings/logo` | Not a PNG/JPEG (sniffed from the bytes), outside 16–2000 px a side, or over 512 KB once re-encoded (§3.51) |
| `LOGO_TOO_LARGE` | 413 | `PUT /branches/{id}/print-settings/logo` | Upload over 2 MB (§3.51) |
| `INTERNAL_ERROR` | 500 | any handler | Unexpected failure (DB error, etc.) — message is intentionally generic; check server logs for detail |
| `RESTORE_CONFLICT` | 409 | `POST /recycle-bin/{entity}/{id}/restore` | A live record now holds the deleted one's name or code; rename one first |
| `OUTSIDE_GEOFENCE` | 409 | `POST /hr/attendance/clock-in`, `clock-out` | The merchant blocks punches outside the branch area; `details` has `distance_m` and `radius_m` |
| `LOCATION_REQUIRED` | 400 | `POST /hr/attendance/clock-in`, `clock-out` | The merchant requires a location (or blocks outside punches) and the punch had none and came from no paired terminal |
| `PUNCH_SOURCE_DISABLED` | 403 | `POST /hr/attendance/clock-in`, `clock-out` | The merchant turned off punching from this client (POS or web) |
| `ATTENDANCE_EXISTS` | 409 | `POST /hr/attendance/mark` | The employee already has a row that day; correct it with `PATCH /hr/attendance/{id}` |
| `IMPORT_INVALID` | 400 | `POST /purchase/imports/commit` | The invoice has errors (unknown category, missing MRP, totals off by ₹1 or more, already imported…); `details.preview` is the full preview with each error on its line |
| `IMPORT_CONFLICT` | 409 | `POST /purchase/imports/commit` | Creating a product collided (a barcode or SKU taken since the preview); nothing was saved |
| `ORDER_NOT_HELD` | 409 | `POST /sales/orders/{id}/void-held` | Only a held order can be voided this way (a completed sale uses `/void`) |
| `ORDER_NOT_RELEASABLE` | 409 | `POST /sales/orders/{id}/release` | Only an open cart or a held order can be released (a completed sale is voided) |
| `CART_IN_USE` | 409 | `POST /sales/orders/{id}/release` | Another cashier's cart was worked on within the 15-minute reservation window |
| `DAY_NOT_OVER` | 409 | `POST /reports/z-report/close` | Only a business day that has ended (IST) can be closed; today's Z report stays live |
| `SHIFT_STILL_OPEN` | 409 | `POST /reports/z-report/close` | A shift that was open during the day is still open; `details.open_shifts` names the tills |
| `DAY_ALREADY_CLOSED` | 409 | `POST /reports/z-report/close` | Someone closed the same day at the same moment (a plain retry replays with 200 instead) |
| `DASHBOARD_NOT_ALLOWED` | 403 | `GET /dashboard` | The caller's roles lack `dashboard.view`; the web shows its shortcuts instead |
| `ATTENDANCE_HAS_SESSIONS` | 409 | `PATCH /hr/attendance/{id}` | The day has several check-in sessions; correct their times with `PATCH /hr/attendance/sessions/{id}` |
| `SESSION_OVERLAP` | 409 | `PATCH /hr/attendance/sessions/{id}`, `POST /hr/attendance/{id}/sessions`, `PATCH /hr/attendance/{id}` | The times overlap another session of the same employee |
| `IN_USE` | 409 | every master `DELETE` | Something still uses the record (`details.dependencies`, or a rule in the message) — deactivate instead |
| `SYSTEM_ACCOUNT` | 409 | `PATCH`/`DELETE /accounting/accounts/{id}` | A system account can only be renamed |
| `SELF_DELETE` / `SELF_DEACTIVATE` | 409 | `DELETE`/`PATCH /hr/employees/{id}` | You can't delete or deactivate your own account |
| `LAST_RBAC_HOLDER` | 409 | `DELETE`/`PATCH /hr/employees/{id}` | No one else could manage roles and permissions |
| `LAST_BRANCH` | 409 | `DELETE /branches/{id}` | The merchant's only branch |
| `DUPLICATE` / `DUPLICATE_CODE` | 409 | `PATCH /hr/employees/{id}`, `PATCH /accounting/accounts/{id}` | Email/phone/employee code, or account code, already used (an account code also by a deleted account) |
| `PO_NOT_EDITABLE` | 409 | `/purchase/orders/{id}` lines, `issue`, `cancel`, `close` | Only a draft PO's lines change; issue needs a draft with lines; cancel needs draft/open; close needs partially received (§3.65) |
| `PO_NOT_RECEIVABLE` | 409 | `POST /purchase/orders/{id}/grn`, GRN add-line/complete | The PO isn't open or partially received (draft, completed, cancelled or closed) |
| `PO_OVER_RECEIPT` | 409 | `POST /purchase/orders/{id}/grn`, GRN add-line/complete | More than the PO line still has pending (counting other draft GRNs at entry; authoritative at completion) |
| `PO_LINE_MISMATCH` | 400 | `POST /purchase/orders/{id}/grn`, GRN add-line/complete | The item or `po_line_id` isn't on the GRN's purchase order |
| `PO_HAS_RECEIPTS` | 409 | `POST /purchase/orders/{id}/cancel`, `close` | A GRN exists against the PO (cancel), or a draft GRN is still open (close) |
| `GRN_ALREADY_BILLED` | 409 | `POST /purchase/bills` | The GRN already has a purchase bill; billing it again would book the payable twice |
| `PO_NOT_DELETABLE` | 409 | `DELETE /purchase/orders/{id}` | Only a draft or open PO can be deleted; a received, completed, closed or cancelled one stays on record (§3.66) |
| `GRN_NOT_DELETABLE` | 409 | `DELETE /purchase/grn/{id}` | Only a draft GRN can be deleted; a completed one is corrected with a purchase return |
| `GRN_HAS_RETURN` | 409 | `DELETE /purchase/grn/{id}` | A purchase return refers to this draft GRN |
| `ROUND_OFF_NOT_ALLOWED` | 400 | `POST /sales/orders/{id}/checkout` | A `round_off` was sent but round-off is off, or it's above the merchant's limit (≤ ₹5), positive, or the whole bill (§3.67) |
| `TAX_SPLIT_MISMATCH` | 400 | `POST /purchase/bills` | `cgst_amount + sgst_amount + igst_amount + cess_amount` doesn't add up to `tax_total` (§3.68) |
| `OPEN_PRICE_NOT_DISCOUNTABLE` | 409 | discounts, coupons, loyalty redemption | The cart's only lines are open-price items and the branch keeps them out of discounts (§3.70) |
| `DESCRIPTION_NOT_ALLOWED` | 400 | `POST .../lines`, `PUT .../lines/{line_id}/description` | A description was sent for an item that isn't open-price (§3.70) |
| `CANNOT_DEACTIVATE_SELF` / `LAST_USER_ADMIN` | 409 | `PATCH /users/{id}` | Deactivating yourself, or the last active user who can manage users (§3.70) |
| `EMPLOYEE_CODE_REQUIRED` | 409 | `PUT /users/{id}/pin`, `PUT /me/pin` | PIN sign-in is code + PIN, and the user has no employee code (§3.70) |
| `MERCHANT_INACTIVE` | 403 / 401 | `POST /auth/pin-login` (403), `POST /auth/refresh` (401) | The merchant was suspended or cancelled in the SaaS console (§3.73); the password login refuses it as `INVALID_CREDENTIALS`, as before |
| `BANK_ACCOUNT_INACTIVE` | 409 | bill / receivable payments, cheques, loans, statement import (§3.73) | The named bank account is switched off |
| `INVALID_STATE` | 409 | `/cheques/*`, `/employee-loans/*` (§3.73) | The cheque or loan is not in a state the action can happen from (a cleared cheque bounced, a used leaf, a post-dated cheque deposited early, more than a loan's balance) |
| `PAYROLL_RECOMPUTE_NEEDED` | 409 | `POST /payroll/runs/{id}/finalize` (§3.73) | A loan instalment a payslip deducts was repaid by hand since the run was computed: run the period again, then finalize |
| `PAYMENT_EXCEEDS_BALANCE` | 409 | `POST /customers/{id}/payments`, `POST /cheques/received/{id}/deposit`, `POST /sales/orders/{id}/credit-payments` (§3.85) | More than the credit invoice still owes |
| `MARKDOWN_RULE` | 409 | `PUT/DELETE /pricing/rules/{id}` (§3.87) | The rule is a step of a markdown plan: change or cancel the plan on its collection |
| `MARKDOWN_EXISTS` | 409 | `POST /collections/{id}/markdown-plans` (§3.87) | The collection already has a live plan for that branch scope |
| `PRICE_REQUIRED` | 409 | `GET /products/barcode/{code}` (§3.87) | A price-embedded scale label for an item with no selling price to turn the price into a quantity |
| `ORDER_NOT_EDITABLE` | 409 | `DELETE /sales/orders/{id}/customer` (§3.90) | A completed sale keeps its customer; only a cart or held sale goes back to walk-in |
| `NO_TEXT` | 422 | `POST /purchase/imports/read` (§3.91) | The PDF has no text (a scan); `details.ai_available` says whether the AI reader can read it |
| `NO_TABLE_FOUND` | 422 | `POST /purchase/imports/read` (§3.91) | No item table under the supplier's column headings; `details` carries `ai_available` and the template used |
| `PAYROLL_RUN_NOT_FINALIZED` | 409 | `POST /payroll/salary-payments` (§3.93) | The payslip's run, or a run for that employee and month, is still a draft: finalize it before paying the salary (an earlier payment is a salary advance, under Employee Loans) |
| `SALARY_OVERPAYMENT` / `SALARY_ALREADY_PAID` | 409 | `POST /payroll/salary-payments` (§3.93) | More than the payslip's net pay less what was already paid, or nothing is left to pay on it |
| `CHEQUE_CLEARED` | 409 | `POST /payroll/salary-payments/{id}/cancel` (§3.93) | The salary cheque has cleared, so the payment can't be cancelled |
| `AI_READER_UNAVAILABLE` | 503 | `POST /purchase/imports/read` (§3.91, §3.96) | Photos / a scanned PDF sent, but no AI reader is configured (`INVOICE_READER_PROVIDER` / `ANTHROPIC_API_KEY`) |
| `AI_READER_NEEDS_IMAGES` | 422 | `POST /purchase/imports/read` (§3.96) | A PDF sent to an AI reader that reads images only (a local Ollama model); the web admin then sends the pages as JPEGs. `details.ai_available` |
| `AI_READ_FAILED` | 502 | `POST /purchase/imports/read` (§3.91) | The AI reader answered with something that isn't the invoice |
| `PREVIOUS_DUE_CHANGED` | 409 | `POST /sales/orders/{id}/checkout` (§3.92) | `previous_due.collect` is more than the customer now owes on earlier sales (paid elsewhere meanwhile); read `GET .../previous-due` again |
| `NOT_AVAILABLE` | 409 | `PUT /inventory/expiry-rules`, `PUT /inventory/expiry-rules/categories/{id}` (§3.94) | The database predates migrations/089, so the expiry rule can't be saved; the alert still works with the default rule |
| `ALREADY_BATCH_TRACKED` | 409 | `POST /inventory/variants/{id}/start-batch-tracking` (§3.95) | The variant already tracks batches (also what a retry gets) |
| `STOCK_RESERVED` | 409 | `POST /inventory/variants/{id}/start-batch-tracking` (§3.95) | Some of the variant's stock is in an open cart, on lines that drew no batch |
| `NEGATIVE_STOCK` | 409 | `POST /inventory/variants/{id}/start-batch-tracking` (§3.95) | The variant's stock is below zero at a branch |
| `BRANCH_SCOPE_REQUIRED` | 403 | `POST /inventory/variants/{id}/start-batch-tracking` (§3.95) | The caller sees only some branches; starting tracking converts every branch's stock |
| `PREVIOUS_DUE_NOT_COVERED` | 400 | `POST /sales/orders/{id}/checkout` (§3.92) | The cash, card and UPI tenders don't reach `previous_due.collect` — credit can't pay credit |
| `PREVIOUS_DUE_UNAVAILABLE` | 503 | `POST /sales/orders/{id}/checkout` (§3.92) | `previous_due` sent before migrations/087 is applied; every other checkout works as before |
| `NOTHING_DUE` | 409 | `POST /sales/orders/{id}/credit-payments` (§3.85) | The sale has no credit left to pay (a cash sale, or already paid) |
| `MARKUP_RULE_IN_USE` | 409 | `PUT/DELETE /pricing/markup-rules/{id}` (§3.77) | The rule has priced sale lines: switch it off and make a new one |
| `PARTNER_EXISTS` | 409 | `POST/PATCH /partners` (§3.77) | Another partner has that name |
| `PARTNER_RETIRED` | 409 | partner pay-in/out, expenses and bill payments paid by a partner (§3.77) | The partner has retired; their history stays, no new entries |
| `HEAD_EXISTS` | 409 | `POST/PATCH /expense-heads` (§3.77) | An expense head with that name exists |
| `LEAVE_TYPE_EXISTS` | 409 | `POST/PATCH /hr/leave-types` (§3.78) | Another leave type has that code |
| `LEAVE_OVERLAP` | 409 | `POST /hr/leave-requests`, its approve (§3.78) | The dates overlap the employee's waiting or approved leave |
| `LEAVE_DAY_WORKED` | 409 | `POST /hr/leave-requests/{id}/approve` (§3.78) | The employee checked in on a day of a full-day leave: ask for a half day, or correct the attendance first |
| `PERMISSION_OVERLAP` | 409 | `POST /hr/permission-requests` (§3.78) | The times overlap another permission that day |
| `PERMISSION_TOO_LONG` | 400 | `POST /hr/permission-requests` (§3.78) | Longer than the merchant's longest permission (`permission_max_minutes`) |
| `REGULARIZATION_PENDING` | 409 | `POST /hr/regularizations` (§3.78) | A correction of that check-in session is already waiting |
| `MISSED_CHECK_OUT` | 409 | `POST /hr/regularizations` (§3.78) | An earlier check-in has no check-out (it overlaps everything after it): correct that one first |
| `REGULARIZE_LEAVE_DAY` | 409 | `POST /hr/regularizations`, its approve (§3.78) | The day is a full day of approved leave: cancel the leave first |
| `SESSION_GONE` | 409 | `POST /hr/regularizations/{id}/approve` (§3.78) | The check-in session the request corrects was removed |
| `REQUEST_NOT_PENDING` | 409 | approve / reject / cancel of a leave, permission or regularization (§3.78) | Already decided or cancelled (an approved leave or permission is cancelled by HR; an applied correction can't be) |
| `SELF_APPROVAL` | 403 | approve / reject of a leave, permission or regularization (§3.78) | Your own request: someone else with hr.manage decides |
| `PAYROLL_FINALIZED` | 409 | approving or cancelling (approved) leave and permission (§3.78) | That month's payroll is finalized; it can no longer change |
| `QTY_UNIT` | 400 | sale lines (add / change), quotation lines, PO lines, GRN lines, branch transfers, stock adjustments (§3.79) | A quantity finer than the product's unit: a fraction of a whole-number unit (Pcs), or more decimals than it has |
| `UNIT_EXISTS` | 409 | `POST/PATCH /units` (§3.79) | Another unit has that code |
| `UNIT_FIXED` | 409 | `PATCH /units/{id}` (§3.79) | A unit's kind and size, a standard unit's code, and Pieces being active don't change |
| `UNIT_IN_USE` | 409 | `PATCH /products/{id}` with `unit_id` (§3.79) | The product has stock movements or sales counted in its unit: send `unit_change_confirmed` (the numbers then mean the new unit) |
| `UNIT_KIND_MISMATCH` | 400 | a barcode's pack (§3.79) | A pack is a pack unit (Box, Bag, Tray …) or a unit of the product's own kind (g of a kg product), not another kind |
| `BRANCH_HAS_ACTIVE_BATCHES` | 409 | `PUT /branches/{id}/business-types` (§3.80) | Removing a farm type while the branch has an active batch of that species |
| `BRANCH_NOT_FARM` | 409 | farm sheds and batches (§3.81) | The branch has no farm business type |
| `SPECIES_NOT_ON_BRANCH` | 409 | farm sheds and batches (§3.81) | The branch doesn't farm that species |
| `HOUSE_EXISTS` | 409 | `POST/PATCH /farm/houses` (§3.81) | The branch already has a shed or pond by that name |
| `HOUSE_IN_USE` | 409 | `PATCH /farm/houses/{id}` (§3.81) | Changing the species of, or switching off, a shed with an active batch |
| `HOUSE_FULL` | 409 | `POST /farm/batches` (§3.81) | More animals than the shed holds |
| `MORE_THAN_ALIVE` | 409 | mortality, culls and harvests (§3.81) | More heads than the batch has alive |
| `FARM_STOCK_SHORT` | 409 | feed, medicine, placement from stock; cancelling produce (§3.81) | Not enough free stock of the item in the branch |
| `BATCH_CLOSED` | 409 | events and edits of a batch (§3.81) | The batch is closed |
| `EVENT_CANCELLED` / `EVENT_PLACEMENT` | 409 | `POST /farm/events/{id}/cancel` (§3.81) | Already cancelled / the placement is the batch itself |
| `SCHEDULE_IN_USE` | 409 | `PUT /farm/schedules/{id}` with items (§3.81) | A batch recorded items of the schedule: switch it off and make another |
| `WITHDRAWAL_PERIOD` | 409 | production events, milk recording, an animal harvested (§3.82) | The batch (or animal) was treated and its meat, milk or egg withdrawal hasn't ended; `details` has `produce_kind`, `until`, `treatment`, `treated_on`, `animal`. Someone with farm.manage may send `override_withdrawal` with `override_reason` (403 without it) |
| `ANIMAL_REQUIRED` | 409 | mortality, culls, harvests of a herd (§3.82) | Every remaining head is on the register: say which animal |
| `ANIMAL_NOT_ACTIVE` | 409 | an animal's events, breeding, moves (§3.82) | The animal has left the farm |
| `REGISTER_FULL` | 409 | `POST /farm/animals` with origin existing (§3.82) | All the herd's heads are on the register already; a new one is `purchased` |
| `TAG_EXISTS` | 409 | animals, a birth's young (§3.82) | Another animal has that tag |
| `BATCH_HAS_ANIMALS` | 409 | `POST /farm/batches/{id}/close` (§3.82) | Animals of the batch are still on the register |
| `EVENT_TRANSFER` / `EVENT_FROM_BREEDING` | 409 | `POST /farm/events/{id}/cancel` (§3.82) | A move is undone by moving back; a birth is cancelled on the mother's breeding record |
| `BIRTH_HAS_YOUNG` | 409 | `POST /farm/breeding/{id}/cancel` (§3.82) | Young of the birth are on the register |
| `MILK_ALREADY_RECORDED` | 409 | `POST /farm/batches/{id}/milk` (§3.82) | That animal's milking (date, session) is in already |
| `FARM_ITEM_EXISTS` / `RECIPE_EXISTS` / `MIX_CANCELLED` | 409 | farm items, feed recipes, feed mixes (§3.82) | The product is a farm item already / another recipe has the name / the mix is cancelled already |

### 3.1 Auth

| Method & Path | Purpose |
|---|---|
| `POST /auth/login` | `{ merchant_code, email, password }` → `{ access_token, refresh_token, expires_at, expires_in, user_id, roles }` — **as actually shipped**, flatter than originally sketched (`user_id`/`roles` fields rather than a nested `user` object; kept flat to avoid a client-breaking reshape once real clients existed). `expires_in` (seconds) reflects the role-tiered TTL below, not a fixed value. |
| `POST /auth/pin-login` | `{ pos_terminal_id, employee_code, pin, device_fingerprint }` → same token shape. Device binding: if the terminal already has a `device_fingerprint` on file, the request's must match (`403 DEVICE_MISMATCH`); if unbound, the first successful PIN login binds it (only on success, never on a failed attempt). |
| `POST /auth/refresh` | `{ refresh_token }` → new token shape (same as login). Rotates the refresh token on every use — the old one is revoked, a new one issued — so a stolen-and-reused token is detectable (its next refresh attempt fails, already revoked). |
| `POST /auth/logout` | `{ refresh_token }`, authenticated — revokes the presented refresh token. Requires the token's owning user to match the caller's access-token claims (defense in depth beyond the refresh token itself). |

**Session timeout tiers** (`internal/authn/session_tiers.go`), per `pos_frd_complete.md`'s "Timeout (Recommended)": role name (case-insensitive) → access-token TTL — `POS User` 15 min, `Branch Manager` 30 min, `Merchant Admin` 60 min, unrecognized role 15 min (the safe default, never the longer 24h ceiling `TokenIssuer.maxAccessTTL` still allows as an operator-configured hard cap). A user with multiple roles gets the longest matching tier. This replaces the flat 24h token every login used to issue regardless of role — found during the Phase 1 gap analysis (the FRD's tiering was never wired up).

### 3.1a UACL — role/permission administration (`internal/rbac`, closed 2026-09-24)

`roles`, `permissions`, `role_permissions`, and `user_roles` have existed since this file's very first schema (§2.1) and have been the real enforcement mechanism behind every `authn.RequirePermission(...)` call in this codebase since Phase 0 — but nothing before this could manage that mechanism. Every role/permission grant to date had been seeded directly by a migration file; there was no `POST /roles`, no way to assign a permission to a role, no way to give a user a second role. A merchant could not create the FRD's own named "Accountant"/"HR Manager"/"Sales Manager" roles (`pos_frd_complete.md` §12's role list) without a developer editing SQL.

Gated end to end by a new `rbac.manage` permission, **Merchant Admin only** — of everything in this system, controlling who can do what is the one surface that stays top-tier-only rather than also open to Branch Manager, the same reasoning `audit.view` already uses for a different kind of sensitive read.

| Method & Path | Purpose |
|---|---|
| `GET /rbac/permissions` | The full catalog of every permission code that exists in the application (global, not tenant-scoped — every merchant sees the same set of possible permissions, since `permissions.code` values are literally hardcoded into `authn.RequirePermission(...)` calls throughout the Go source). |
| `POST /rbac/roles` | `{name}` — a brand-new role with no permissions yet. |
| `GET /rbac/roles`, `GET /rbac/roles/{id}` | List/fetch, each including its full `permission_codes` array and `user_count` (assembled via two follow-up queries per role rather than one fan-out join, so the counts can't be thrown off by the multiplicative row blow-up a join across both child tables would cause). |
| `PATCH /rbac/roles/{id}` | Rename only — a role's permission set is edited separately. |
| `DELETE /rbac/roles/{id}` | Refuses (`409 ROLE_IN_USE`) if any user currently holds the role, rather than silently cascading into `user_roles` (the schema's own FK is `ON DELETE CASCADE`, which would otherwise revoke the role from every holder with zero warning) — reassign or remove those users first. |
| `PATCH /rbac/roles/{id}/permissions` | `{permission_ids: [...]}` — replaces the role's entire permission set (a full replace, matching this codebase's existing pattern for "the whole set is edited together" data like `pt_slabs`/commission tiers — the UI sends a checklist's current state, not a diff). Refuses (`409 LAST_RBAC_HOLDER`) a change that would leave no user in the merchant able to reach `rbac.manage` at all. |
| `POST /rbac/users/{id}/roles` | `{role_id}` — adds a role to a user without touching any role they already hold, the real multi-role primitive `user_roles`'s many-to-many shape has always supported. Distinct from `PATCH /hr/employees/{id}`'s `role_id` field, which stays a single-role convenience for the common onboarding case. Idempotent. |
| `DELETE /rbac/users/{id}/roles/{role_id}` | Same `409 LAST_RBAC_HOLDER` guard as the permissions-replace endpoint, from the other direction (removing a user's grant rather than a role's). |

New error codes: `ROLE_IN_USE` (409), `LAST_RBAC_HOLDER` (409).

**UI, built in this same pass:** `erp-web-admin`'s `/rbac` screen — role list with create/rename/delete, a permission checklist per role, and a user↔role assignment section (reusing `GET /hr/employees` for the picker rather than duplicating a user-listing endpoint). Verified with a real Playwright test (`e2e/rbac.spec.ts`) that creates a custom role, assigns it two real permissions, grants it to an existing employee *alongside* their existing role (confirmed via a direct API call that the employee's access genuinely changed, not just the UI checkbox), revokes it (confirmed access reverted), deletes the now-unused role, and confirms a POS User is denied the whole screen.

Verified live end to end against the real backend: created a custom "Accountant" role, assigned it `bank_reconciliation.manage` and `payroll.manage`, granted it to a POS User who then successfully called a `payroll.manage`-gated endpoint he couldn't before, without losing his original role; `DELETE` on that role correctly refused with `ROLE_IN_USE` while still assigned, then succeeded once revoked; attempting to revoke the system's only `rbac.manage` holder's access — via both `DELETE /rbac/users/{id}/roles/{role_id}` and via `PATCH .../permissions` stripping `rbac.manage` from the only role that grants it — was correctly refused both ways with `LAST_RBAC_HOLDER`, and the role's permissions were confirmed untouched after the refused attempt (the check runs before any mutation, inside the same transaction). One real, unrelated pre-existing bug this pass exposed and fixed while re-running the full Playwright suite afterward: `promotions.spec.ts` used a bare `getByText(/permission|forbidden/i)` to detect a permission-denied error, which — now that a sidebar link literally named "Roles & Permissions" exists — started matching the nav link too; fixed by scoping the assertion to the error paragraph's own CSS class, the same fix already applied earlier to two other specs with the identical class of fragility.

### 3.2 Catalog

| Method & Path | Purpose |
|---|---|
| `GET /products?category_id=&brand_id=&q=&page=&limit=` | Paginated catalog browse (admin/back-office use; POS uses barcode/search below) |
| `GET /products/{id}` | Full product + variants |
| `GET /products/barcode/{code}` | **The POS scan endpoint.** Resolves a scanned barcode straight to `{ product, variant, current_price, tax }` in one call — this is the ≤6-second flow's first hop, so it's a single indexed lookup, not a join-heavy query. |
| `POST /products` | **Built** (`internal/catalog/products_write.go`) — `{name, short_description?, hsn_code?, category_id?, brand_id?, tax_slab_id?, product_type?, variants: [{sku, attribute_combo?, cost_price?, mrp, selling_price, track_serial?}]}`. Gated by a new `catalog.manage` permission. This was the actual Phase 1 gap — this row and the one below sat as "still unbuilt" in this table since Phase 0/1 for four subsequent phases, found during an explicit "review previous phases for anything missing" audit: no code path anywhere could create a second product beyond the one hard-seeded in `migrations/002_seed.sql`. Seeds a zero-`on_hand` `stock_levels` row for every existing branch (see the bug note below). |
| `PATCH /products/{id}` | **Built.** Product-level metadata only (name/description/HSN/category/brand/tax slab/status) — variant pricing stays owned by `PATCH /pricing/variants/{id}` (Phase 2), not duplicated here. Gated by `catalog.manage`. |
| `GET/POST /categories`, `GET/POST /brands`, `GET/POST /tax-slabs` | **Built** (`internal/catalog/taxonomy.go`) — the three lookups `POST /products` needs that also had schema and seed data since `migrations/001_schema.sql` but zero API surface. List + create only, deliberately minimal (no update/delete, no category-hierarchy management beyond one optional `parent_id`) — unblocking product creation, not a full catalog-taxonomy feature. Writes gated by `catalog.manage`. |

### 3.3 Inventory

| Method & Path | Purpose |
|---|---|
| `GET /inventory?branch_id=&variant_id=` | `{ on_hand, reserved, available }` — **built** (`internal/inventory/handlers.go`) |
| `POST /inventory/reservations` | **Built** (2026-09-22, `internal/sales/manual_reservation.go`) — `{branch_id, variant_id, quantity, expires_in_minutes?}` holds stock with no `sales_order_id` at all (a phone/counter order promised before a cart exists), reusing the exact `reserveStock` optimistic-locking helper `POST /sales/orders/{id}/lines` already calls. Defaults to a 15-minute hold if `expires_in_minutes` is omitted. Gated by `inventory.adjust`, same as stock adjustments — this is an inventory-management action, not something every POS user should be able to do for an arbitrary quantity/duration. |
| `DELETE /inventory/reservations/{id}` | **Built**, same pass — releases an active, non-cart reservation early via `releaseReservation`. Refuses (`409 RESERVATION_CART_OWNED`) to touch a reservation whose `sales_order_id` is set — that one belongs to `DELETE /sales/orders/{id}/lines/{line_id}` (§3.4) instead, which also removes the order line the reservation backs. |
| `POST /inventory/adjustments` | `{ variant_id, branch_id, quantity_delta, reason }` — **built.** Writes a `stock_movements` row and an `audit_logs` row (before/after `on_hand`). Authorization: `authn.RequirePermission("inventory.adjust")` at the router level — the general permission-code mechanism, not a role-name check (see §6.5). |

### 3.4 Sales (the core POS transaction flow)

| Method & Path | Purpose |
|---|---|
| `POST /sales/orders` | Opens a new cart. Body: `{ branch_id, pos_terminal_id, idempotency_key }` → `{ order_id, status: "cart" }` |
| `POST /sales/orders/{id}/lines` | `{ variant_id, quantity }` — adds a line, **automatically creates a stock reservation** in the same call |
| `PATCH /sales/orders/{id}/lines/{line_id}` | `{ quantity }` — **built** (`internal/sales/update_line.go`). Adjusts the stock reservation by the delta rather than release-and-re-reserve. Resets `discount_amount` to 0 on the edited line — a discount applied before the edit was computed against the pre-edit subtotal, so re-apply `POST .../discounts` after changing quantity if needed. |
| `DELETE /sales/orders/{id}/lines/{line_id}` | Remove a line, releases its reservation — **built.** Matches the active reservation by (order, variant, quantity) since there's no direct FK from a line to its reservation — a known simplification if the same variant is ever added as two separate lines in one cart (see the handler's doc comment). |
| `POST /sales/orders/{id}/customer` | `{ customer_id }` or inline `{ name, phone, email }` — **built** (`internal/sales/customer.go`). Not restricted to `cart`-status orders — attaching a customer touches no totals or stock. |
| `POST /sales/orders/{id}/discounts` | `{ type: "manual"|"coupon", value, authorized_by, authorized_pin, reason }` — **built** (`internal/sales/discounts.go`). Enforces the FRD's tiers server-side: 0-5% no approval, 5-15% needs a Branch Manager's PIN, 15-25% a Merchant Admin's PIN. The FRD specifies OTP for the top tier; there's no notification channel yet to deliver one (Phase 3 territory), so PIN verification is used for both approval tiers as a documented, equivalent-strength substitute. Discount is distributed proportionally across existing lines and applied **pre-tax**: each line's tax is recomputed on its post-discount taxable value (re-joining `product_variants`/`tax_slabs` per line), matching GST treatment. |
| `POST /sales/orders/{id}/checkout` | `{ payments: [{method, amount}] }` — **the critical transaction, built.** Validates payment total ≥ grand total, converts reservations to a confirmed `stock_movements` sale entry, decrements `stock_levels`, sets `status = finalized`. Idempotent **by order status, not a request-level `idempotency_key`**: a `cart`-status order accepts checkout once; a `finalized` order returns its existing result on replay rather than reprocessing. (The `idempotency_key` shown in earlier drafts of this contract is what `POST /sales/orders` uses to dedupe the *open-cart* call, not checkout itself — checkout doesn't need its own key because the order's status transition already makes it safe to retry.) |
| `GET /sales/orders/{id}` | Full order detail — **closed.** `loadOrder()` now joins `sales_order_lines` + `product_variants` (name/sku) into the response's `lines` array, alongside the existing order-level aggregates. The Flutter client no longer tracks cart lines locally per-device as a result. |
| `GET /sales/orders/{id}/receipt` | Print-ready receipt payload — **built** (`internal/sales/receipt.go`): merchant/branch/cashier/customer info, lines, totals, captured payments. The actual ESC/POS printer driver consuming this payload is separate, hardware-dependent work and is still open. |
| `POST /sales/orders/{id}/void` | `{ reason }` — **built** (`internal/sales/void.go`). Only a `finalized` order can be voided; reverses stock (`on_hand` back up per line) and records a `stock_movements` row tagged `reference_type='void'`. Gated by `authn.RequirePermission("sales.void")`. |

### 3.5 Sync (offline-first — the piece that makes the FRD's core promise real)

| Method & Path | Purpose |
|---|---|
| `POST /sync/push` | Batch upload from a POS device that was offline: an array of orders/payments created locally, each carrying its own `idempotency_key` and `device_created_at`. Server processes each independently; a duplicate `idempotency_key` is a no-op, not an error — devices should always be able to retry a batch safely. |
| `GET /sync/pull?since=<timestamp>&branch_id=` | Incremental catalog, price, and stock-level changes for the device's local cache, so a POS that's been offline for hours can catch up without re-downloading the whole catalog |

**Both built** (`internal/sync/handlers.go`, `internal/sync/pull.go`) and verified live: idempotent replay of the same batch returns the original `order_id` with `status: "duplicate"` rather than reprocessing; an oversell (20 units pushed against 8 `on_hand`) is accepted, drives `on_hand` negative, and writes a `NEGATIVE_STOCK` `audit_logs` entry rather than being rejected; a batch with one good and one malformed order processes the good one independently (each order runs in its own transaction) and reports the bad one's error without losing the good one. `since` omitted on a pull returns a full snapshot (a fresh device's first sync); a future `since` correctly returns empty deltas.

**Why `/sync/push` takes a fully-formed order, not the same CreateOrder/AddLine/Checkout calls the online flow uses:** those calls each need a live connection (AddLine reserves stock immediately) — a genuinely offline device can't make them at all. So a locally-built sale is assembled entirely client-side (from a cached catalog snapshot) and pushed as one already-decided unit once connectivity returns, with the same idempotency-key contract as everything else in this codebase.
**Conflict rule for Phase 1:** last-writer-wins on `stock_levels` isn't safe (two offline devices could both think 1 unit is available). Instead, `/sync/push` re-runs the same reservation check server-side that `/inventory/reservations` would: if a synced sale would oversell, it's accepted (the sale already physically happened at the register) but flags `stock_levels.on_hand` negative and raises a `NEGATIVE_STOCK` alert for manual reconciliation — never silently reject a sale that already happened in the real world.

### 3.6 Dev-only tooling (not part of the product API surface — see §5.3)

| Method & Path | Purpose |
|---|---|
| `POST /dev/hash-password` | `{ password }` → `{ hash }`. Pure bcrypt computation, no DB access. Only registered when `DEV_AUTH_TOOLS_ENABLED=true`. |
| `POST /dev/set-password` | `{ merchant_code, email, new_password }` → `{ status, user_id, email }`. Sets one user's password directly. Only registered when `DEV_AUTH_TOOLS_ENABLED=true` — **must never be true outside a local/dev environment** (see §5.3 for why). |

### 3.7 Product Search (added in Phase 2 — the one sub-area that's new infrastructure, not new endpoints on the existing pattern)

| Method & Path | Purpose |
|---|---|
| `GET /products/search?q=&category_id=&brand_id=&min_price=&max_price=&page=&limit=` | OpenSearch-backed free-text search: fuzzy `multi_match` across name/SKU/HSN/category/brand, always filtered to the caller's `merchant_id` (see below), same filters `GET /products` (§3.2) already has. This is the ≤100ms-target endpoint the FRD names; `GET /products` stays the plain-Postgres exact/`ILIKE` browse view Pricing's screen uses. |
| `POST /search/reindex` | Rebuilds the caller's tenant's slice of the OpenSearch index from Postgres in one bulk call. Gated by `search.reindex` (Merchant Admin only, `migrations/010_search.sql`) since it's a bulk operation. |

Implementation (`internal/search/`) is a small hand-rolled REST client over OpenSearch's JSON API (`net/http`, no SDK dependency — see `tech_stack_decision.md` §3.1's as-built note). OpenSearch is a derived, rebuildable read model: Postgres stays the system of record, and a document is a denormalized snapshot of one `product_variants` row (its parent product's name/HSN, category/brand names inlined, since OpenSearch has no join). Document `_id` is the variant ID, so re-indexing one variant is a plain overwrite.

**Tenant isolation has no RLS equivalent here** — OpenSearch enforces nothing on its own. The entire boundary is `internal/search.Params.TenantID`, sourced only from `authn.FromContext(ctx)` claims and applied as a hard `term` filter on every query the client builds; there is no code path that lets a request parameter influence which tenant's documents a search can return. Verified live by writing a document under a different `merchant_id` straight into the index (bypassing the API entirely) and confirming a real tenant's search never surfaced it.

**Sync model, updated now that `POST/PATCH /products` are real** (§3.2 — closed in the audit pass documented in §3.19): `PATCH /pricing/variants/{id}` and a bulk-price-update's applied items still reindex their own affected variant after their Postgres write commits, same as before. `POST /products` does **not** reindex on create — a brand-new product with no barcode/search relevance yet isn't worth an incremental write, and `POST /search/reindex` remains the full-catalog catch-up path; run it after bulk-loading new products if search needs to see them before the next natural reindex trigger.

**Degrades gracefully by design:** `OPENSEARCH_URL` unset, or OpenSearch unreachable, makes `internal/search.Client.Enabled()` false — `EnsureIndex` at startup logs a warning instead of failing boot, and both search endpoints answer `503 SEARCH_UNAVAILABLE` instead of panicking or hanging. Verified live by stopping the `opensearch` container mid-session: both search endpoints degraded to 503 immediately while every unrelated endpoint kept working.

### 3.8 Barcode & Label Generation, printer integration (closed a Phase 1 "still open" item)

| Method & Path | Purpose |
|---|---|
| `POST /products/variants/{id}/barcodes` | `{code?, symbology?}` — the FRD's "Hybrid (Recommended): use supplier barcode if exists, else auto-generate" (`pos_frd_complete.md` §12). Pass `code` for a real supplier barcode (any of this schema's symbologies); omit it to auto-generate a sequential EAN-13 in GS1's reserved in-store-use prefix range (20-29), which can never collide with a real, globally-assigned EAN-13. |
| `GET /products/variants/{id}/label?template=standard\|compact` | Renders that variant's primary barcode as an ESC/POS print job (`Content-Type: application/vnd.escpos-raw`) — Phase 1's roadmap scope narrowed the FRD's four label templates down to these two (`standard` 50×30mm: name/barcode/MRP/SKU; `compact` 40×20mm: name/barcode/MRP). `409 NO_BARCODE` if the variant has no barcode assigned yet. |
| `GET /sales/orders/{id}/receipt/print` | The printer-ready rendering of `GET /sales/orders/{id}/receipt`'s payload (§3.4) — same underlying data (`loadReceiptData`, shared by both), so the two can never drift apart. |

Implementation is `internal/printing` — a real ESC/POS command-set driver (`Builder`), not a stub: init/align/bold/double-size/barcode/cut, chosen as the *one* printer integration Phase 1's roadmap scoped this to ("pick whichever brand you'll actually pilot with — Zebra or a generic ESC/POS printer"), since a single ESC/POS thermal printer commonly serves both the receipt and label role on a small retail counter. `internal/catalog`'s EAN-13 generator (`computeEAN13CheckDigit`) is checked against GS1's own published worked examples, not just internally-consistent arithmetic.

**Verification, and its one real limit:** there is no printer hardware or emulator in this environment — the same constraint that limited offline sync (`erp-pos-flutter`) to `sqflite_common_ffi` rather than an on-device test. The equivalent here: `internal/printing.Decode` parses generated byte streams back into structured commands, so `internal/printing`'s tests assert the *actual bytes a real printer would receive* (barcode symbology byte, barcode data, and every text run) are correct, not just that the code runs. Live-verified beyond the unit tests: a real finalized sales order's receipt was printed and hex-dumped — content, ESC/POS init/cut framing, and command bytes all confirmed correct by hand; a label for the seed variant was fetched in both templates and hex-dumped, confirming the exact `GS k` barcode command (symbology byte `0x43` = EAN-13, correct length byte, correct 13-digit code) a real printer would decode; barcode assignment was verified for all four paths (auto-generate, supplier-provided, invalid EAN-13 check digit rejected, duplicate code rejected with `409 BARCODE_EXISTS`). **On-device verification against real printer hardware remains open** — do that before trusting this in front of a real cashier, exactly the same caveat already on file for offline sync.

### 3.9 Reports (added during the Phase 1 hardening pass — not in this doc's original scope)

| Method & Path | Purpose |
|---|---|
| `GET /reports/daily-sales?branch_id=&date=` | Order count + subtotal/discount/tax/grand totals for finalized orders on that branch/date, plus a per-payment-method breakdown. |
| `GET /reports/stock-summary?branch_id=` | `on_hand`/`reserved`/`available` per variant for a branch, joined with product name/sku. |
| `GET /reports/eod-cash?branch_id=&date=` | Cash-method payment total + count for finalized orders on that branch/date — the roadmap's "EOD cash reconciliation." |

Follows the same conventions as everything else (`WithTenant`, `{"error":{...}}` shape, `NUMERIC` as string). Not in §3's original contract table since "Basic reports" was scoped at the roadmap level, not endpoint-by-endpoint, before this pass.

### 3.10 Customer Management (Phase 3, sub-area 1 — see `phased_roadmap.md`)

| Method & Path | Purpose |
|---|---|
| `POST /customers` | `{name, phone, email, customer_type?, address?, date_of_birth?, anniversary?, company_name?, gstin?}` — full CRM registration. `name`/`phone`/`email` are mandatory (`pos_frd_complete.md` §6); `customer_type` defaults to `b2c`, and `b2b` additionally requires `gstin`. Distinct from `POST /sales/orders/{id}/customer` (§3.4), which stays a lenient walk-in-creation shortcut (name/phone/email only, no validation) — unchanged by this sub-area. |
| `GET /customers?q=&customer_type=&segment=&page=&limit=` | Search/list with auto-computed segmentation. `q` matches name/phone/email (`ILIKE`). `segment` filters on the exact values the segmentation rule below produces. |
| `GET /customers/{id}` | Full profile + segment + up to 20 most recent finalized orders (order number, branch name, date, total) — no branch filter, since a customer profile and their purchase history are merchant-wide, not branch-scoped (`pos_frd_complete.md` §6's "Multi-location: Profile accessible at all branches, Purchase history consolidated" — already true of this schema; `branch_name` on each history row makes that visible rather than just assumed). |
| `PATCH /customers/{id}` | Partial update, same b2b-requires-gstin rule re-checked against the post-update state. |

**Auto-segmentation** (`internal/customers.segmentedCustomersCTE` — the one definition both `ListCustomers` and `GetCustomer` select from, so the two can't drift apart) is computed on read from real `sales_orders` history, never stored: `new` (zero finalized orders ever), `dormant` (last finalized order more than 6 months ago — takes precedence over vip/regular, since a customer stops being "vip" by disengaging even if their lifetime spend says otherwise), `vip` (lifetime spend > ₹100,000 OR more than 50 transactions), `regular` (10-50 transactions), else `new`. Matches `pos_frd_complete.md` §6's thresholds exactly.

**Deferred**, matching the roadmap's own scoping for this sub-area (see `migrations/011_customers.sql`'s header comment): credit facility/B2B payment terms (bundled with Phase 4's accounting depth), loyalty points earn/redeem and customer-level discounts (Promotions & Loyalty — this same phase's next sub-area).

Verified live: a brand-new customer correctly showed `new`; a customer given 12 synthetic finalized orders showed `regular` with the correct summed `total_spend`; a customer given one ₹150,000 order showed `vip`; a customer whose only order was backdated 8 months showed `dormant`; a B2B registration without a `gstin` was rejected, then accepted once one was supplied; `q`/`customer_type`/`segment` filters and pagination all confirmed against the live data above; `PATCH` correctly left unspecified fields untouched and re-validated the b2b/gstin rule on type changes.

### 3.11 Promotions & Loyalty (Phase 3, sub-area 2 — see `phased_roadmap.md`)

Every discount hierarchy layer below (`pos_frd_complete.md` §5: promotional, coupon, customer-level, loyalty redemption, manual) applies through one shared function, `sales.ApplyDiscountLayer` (`internal/sales/discount_layer.go`) — it distributes a resolved rupee amount proportionally across a set of lines' *current remaining* taxable value (not their original price) and adds it to `discount_amount`, so calling it more than once on the same order stacks layers instead of one silently overwriting another. This is a behavior change from Phase 1: `POST /sales/orders/{id}/discounts` (manual, hierarchy item 6) used to overwrite `discount_amount` outright, which was correct when it was the only discount source — now that promotions/coupons/loyalty can legitimately apply first, it had to become additive. A cart with only ever one manual discount call behaves identically to before (0 existing + share = share).

Scope notes (see `migrations/012_promotions_loyalty.sql`'s header comment for the full reasoning): "Bundles" (FRD's kit pricing) is not a promotion type — Phase 1's composite-product model (`product_components`) already covers it. Hierarchy item 1 ("base discounts") is folded into item 2 (promotional discounts) — this codebase has no separate standing-discount concept. Coupon payment-method restriction is deferred (payment method isn't known until checkout, after discounts already apply). "Time-based" promotions are a restriction (`days_of_week`/`time_start`/`time_end`) layered on any promo_type, not a separate one.

| Method & Path | Purpose |
|---|---|
| `POST /promotions` | `{name, promo_type, application_level?, product_id?, category_id?, target_segment?, config, stacking?, starts_at?, ends_at?, days_of_week?, time_start?, time_end?}` — gated by `promotions.manage`. `promo_type` is `percent`\|`fixed`\|`bogo`\|`volume`\|`min_value`; `application_level` (`order` default \|`product`\|`category`) determines which cart lines a promotion can match — `bogo`/`volume` require `product` or `category` (they're inherently scoped to a specific item). `target_segment` (`vip`\|`regular`\|`new`\|`dormant`) is how a promotion becomes hierarchy item 4's "customer-level discount" — it only matches an order whose customer (`internal/customers.FetchSegment`) is currently in that segment. `config`'s shape depends on `promo_type` — see the migration's column comment for the exact JSON per type. `stacking` (`exclusive` default \|`stackable`) governs `POST /sales/orders/{id}/promotions/apply`'s behavior below. |
| `GET /promotions?active=&promo_type=` | Open to any authenticated user (reads aren't the business risk, writes are — same as `GET /branches`). |
| `PATCH /promotions/{id}` | Gated by `promotions.manage`. No `DELETE` — deactivate via `active:false`, since past `sales_order_discounts.promotion_id` rows may still reference it. |
| `POST /coupons` | `{code, promo_type, value, min_purchase_amount?, usage_limit_total?, usage_limit_per_customer?, valid_from?, valid_until?, channels?, branch_id?}` — gated by `promotions.manage`. `promo_type` is `percent`\|`fixed` only (a coupon is always order-wide, unlike promotions). `409 COUPON_CODE_EXISTS` on a duplicate code. |
| `GET /coupons?active=` | Open to any authenticated user. |
| `PATCH /coupons/{id}` | Gated by `promotions.manage`; `active`/`valid_until` only — same no-`DELETE` reasoning as promotions. |
| `POST /sales/orders/{id}/promotions/apply` | Evaluates every active, in-window promotion against the cart's *current* state and applies them per `stacking`: if any eligible promotion is `exclusive`, only the single largest-discount one applies (every other eligible promotion, including stackable ones, is skipped for this call); otherwise every eligible `stackable` promotion applies, each computed against what the previous one left behind. Explicit, POS-triggered — not automatic on `AddLine` — matching this codebase's existing preference for explicit calls over implicit magic (the same reasoning `POST /sales/orders/{id}/discounts` already followed). Safe to call more than once on the same cart: an already-matched promotion whose lines have no taxable value left simply stops being eligible. |
| `POST /sales/orders/{id}/coupons` `{code}` | Validates every constraint `pos_frd_complete.md` §5's "Coupon Constraints" names except payment-method (see scope note above): validity window, min purchase, total/per-customer usage caps, branch, and channel (every order through this API is POS-channel, so a coupon scoped to only online/mobile is correctly never applicable here). One coupon per order (`409 COUPON_ALREADY_APPLIED` on a second attempt) — the FRD's hierarchy has exactly one "coupon codes" slot. |
| `GET /loyalty/config` | Open to any authenticated user (a cashier needs to quote the redeem rate). `earn_rupees_per_point` (default 100 — "₹100 = 1 point"), `redeem_points_per_rupee` (default 10 — "100 points = ₹10"), `expiry_months` (default 12), all per `pos_frd_complete.md` §5's stated defaults. |
| `PATCH /loyalty/config` | Gated by `loyalty.manage`. |
| `GET /customers/{id}/loyalty` | Available points (rolling-expiry-aware — see below) plus the raw ledger (last 50 entries) for audit/display. |
| `POST /sales/orders/{id}/loyalty/redeem` `{points}` | Hierarchy item 5. Applies through `ApplyDiscountLayer` like every other layer. `409 INSUFFICIENT_LOYALTY_POINTS` if `points` exceeds the customer's current available balance. Requires a customer already attached to the order (`400` otherwise). |

**Loyalty expiry is "rolling,"** per the FRD: a customer's *whole* balance lapses together if they go `expiry_months` without a new ledger entry (earn or redeem) — not a per-batch FIFO expiry. `internal/loyalty.AvailableBalance` computes this on read, every time, from `loyalty_ledger`'s own timestamps (no `expires_at` column, no sweeper) — the same "compute it, don't cache and risk staleness" choice already made for Customers' `segment` and Pricing's `margin_pct`.

**Earning happens automatically at checkout finalize** (`internal/sales.Handler.Checkout`, via the `LoyaltyEarner` interface `internal/loyalty.Handler` implements — see `internal/sales/handlers.go`'s doc comment for why that's an injected interface rather than a direct import: `internal/loyalty` already has to import `internal/sales` for `ApplyDiscountLayer`, so a direct `sales -> loyalty` import would cycle; router.go wires the concrete `*loyalty.Handler` in, the same field-injection shape `pricing.Handler.Search` already uses). Skipped — not an error, a checkout must never fail over loyalty bookkeeping — when the order has no customer, the merchant has no `loyalty_config` row, the earn rate resolves to zero points, or **the FRD's "cannot earn and redeem in same transaction" applies**: `EarnForOrder` checks for an existing `type='loyalty'` row in `sales_order_discounts` for that order and no-ops if found.

Verified live end to end (seeded merchant, a real cart against the seed cricket bat, ₹2299 → ₹2712.82 with GST): a category-scoped 10% `exclusive` promotion auto-applied via `POST .../promotions/apply` (₹229.90 off); a flat-₹100 coupon then stacked on top (`discount_total` correctly became ₹329.90, not a reset to ₹100); a second coupon attempt on the same order correctly got `409 COUPON_ALREADY_APPLIED`; a manual 5% discount then stacked again on top of both (`discount_total` → ₹444.85, matching hand computation); checkout finalized at the resulting `grand_total`; the customer correctly earned `floor(grand_total / 100) = 21` points; a second order redeeming those 21 points correctly discounted ₹2.10 and checked out; a `GET .../loyalty` call afterward correctly showed `0` available points (confirming the redeeming order's checkout did *not* also earn); a `bogo` promotion (`buy 2 get 1 free`) against 3 units of the same product correctly discounted exactly one unit's price; and a coupon with a ₹100,000 minimum purchase correctly rejected a small order with `409 COUPON_MIN_PURCHASE_NOT_MET`. `promotions.manage` confirmed denying a POS User with `403 FORBIDDEN`.

### 3.12 Notifications, expanded (Phase 3, sub-area 3 — see `phased_roadmap.md`)

Closes the roadmap's last open Phase 3 item: "move beyond basic email receipts to SMS/WhatsApp for receipts, low-stock alerts, payment reminders." `internal/notifications` is deliberately content-agnostic — it delivers a message and logs the attempt; the domain package that owns the trigger (`internal/sales` for receipts, `internal/inventory` for low-stock, `internal/purchase` for bill reminders) formats the actual body. See `migrations/013_notifications.sql`'s header comment for the one real scope substitution: "payment reminders" in FRD terms is about a B2B **customer's** own outstanding balance, which needs Phase 4's deferred credit-facility model — substituted with supplier **bill** reminders instead, using Phase 2's already-real `purchase_bills.due_date`.

**No real SMS/WhatsApp vendor integration** — that needs a chosen provider (Twilio, MSG91, Gupshup, ...) and real credentials, neither of which exist in this solo-builder sandbox. `internal/notifications.ConsoleProvider` (logs what would have been sent) is the same "real interface, dev-only stand-in for the piece needing credentials/hardware this environment doesn't have" pattern `DEV_AUTH_TOOLS_ENABLED` and `internal/printing`'s ESC/POS driver already established. Email is different and genuinely real: `SMTPProvider` speaks standard SMTP (Go stdlib `net/smtp`) against any server/relay (`SMTP_HOST`/`PORT`/`USERNAME`/`PASSWORD`/`FROM` env vars) — no vendor lock-in, degrades to the console provider if `SMTP_HOST` is unset, the same graceful-disable pattern `OPENSEARCH_URL` already uses.

| Method & Path | Purpose |
|---|---|
| `POST /sales/orders/{id}/receipt/notify` | Resends the just-finalized order's receipt to whatever contact info its customer has on file (email and/or phone). Open to any authenticated user, same as `GetReceipt` — it can only re-send an already-finalized order's own receipt, nothing else. `409 ORDER_NOT_EDITABLE` if the order isn't finalized yet. |
| `PATCH /inventory/reorder-point` | `{variant_id, branch_id, reorder_point}` — sets the threshold the low-stock sweeper alerts against. `stock_levels.reorder_point` has existed since `001_schema.sql` but was never settable through any endpoint before this (silently defaulted to 0 — never triggers — on every row). Gated by `inventory.adjust`, same permission `AdjustStock` uses. |
| `GET /notifications?category=&channel=&status=&page=&limit=` | Audit log of every notification this tenant has sent — gated by a new `notifications.view` permission (recipients/bodies are real customer PII, same reasoning `promotions.manage` already established for business-config writes). |

**Receipts** send automatically at the end of `Checkout` (best-effort — never fails the sale, matching the same principle already established for loyalty earn) to the customer's email (full itemized receipt) and phone (a short SMS/WhatsApp-length summary) if attached; a walk-in order with no customer attached simply sends nothing. Skipped identically to loyalty earn on an idempotent checkout replay (both live inside the same `status != "finalized"` branch).

**Low-stock alerts** run from a new periodic sweeper (`internal/inventory.RunLowStockSweeper`, mirroring `internal/sales.RunExpirySweeper`'s per-tenant `WithTenant` loop exactly), not event-driven off every stock-mutating call site — checkout, manual adjustment, and branch-transfer completion each move stock independently, and hooking all three would scatter this concern across three packages for no benefit at pilot-store scale. Dedup: `stock_levels.low_stock_alerted_at` is set the moment a row crosses at-or-below `reorder_point`, cleared the moment it recovers above — so a continuously-low variant alerts exactly once per "episode," not once per tick. Recipients are every Branch Manager/Merchant Admin user with an email on file.

**Payment reminders** (supplier bills, per the scope substitution above) run from their own sweeper (`internal/purchase.RunPaymentReminderSweeper`) against `purchase_bills` where `status IN ('unpaid','partially_paid')` and `due_date` is within 3 days or already past — using a time-based dedup (`last_reminder_sent_at` older than 24h) rather than low-stock's state-based one, since "due in 3 days" correctly becomes "due in 2 days," then "overdue," as real time passes; a fresh reminder each day is the intended behavior here, not something to suppress.

Verified live end to end: checking out a real order for a customer with both email and phone produced exactly two `receipt` notifications (`channel=email` and `channel=sms`, both `status=sent` via the console provider), and `POST .../receipt/notify` re-sent them on demand; setting a variant's `reorder_point` above its `on_hand` via the new endpoint, then running both sweepers, produced a `low_stock` email to both seeded manager users with the correct product/SKU/branch/quantities — a second sweep immediately after produced no duplicate (dedup confirmed), and lowering `reorder_point` back below `on_hand` then re-sweeping correctly cleared `low_stock_alerted_at` to `NULL`; a synthetic overdue unpaid bill produced a `payment_reminder` email to both managers with the correct bill/supplier/amount/due-date and "OVERDUE" wording, and a second immediate sweep produced no duplicate (24h dedup confirmed); `GET /notifications` confirmed denying a POS User with `403 FORBIDDEN`.

### 3.13 B2B Credit Facility (Phase 4, sub-area 1 — see `phased_roadmap.md`)

Closes two gaps this doc's own earlier sections flagged as deferred: `migrations/011_customers.sql`'s "credit facility/B2B payment terms (bundled with Phase 4's accounting depth)," and `migrations/013_notifications.sql`'s "customer-facing payment reminders stay deferred to Phase 4 with credit facility itself." Both close together here since the second genuinely needs the first (a reminder needs something to be a reminder *of*).

**The core mechanism:** `POST /sales/orders/{id}/checkout` now accepts `method: "credit"` in its `payments` array alongside `cash`/`card`/`upi` — that portion books to the `Receivable` account (`internal/accounting`'s chart of accounts has seeded this since Phase 2; nothing used it until now) instead of a cash/clearing account, tagged `party_type="customer"` so it shows up on `GET /accounting/party-ledger?party_type=customer&party_id=...` (built generic since Phase 2, this is its first real customer-side caller). `sales_orders.credit_amount`/`credit_paid` are a fast, denormalized mirror of `purchase_bills.amount_paid`'s own shape (Phase 2, payable side) — the ledger via `journal_lines` stays the actual source of truth, these columns are just what the auto-block check and aging report query instead of aggregating the whole ledger on every checkout.

| Method & Path | Purpose |
|---|---|
| `PATCH /customers/{id}/credit` | `{credit_limit?, payment_terms?, credit_hold?}` — gated by a new `credit.manage` permission. `payment_terms` is `due_on_receipt`\|`net_7`\|`net_15`\|`net_30`\|`net_60`\|`net_90`, resolved to a `due_date` at checkout time. `credit_hold` is a manual override, checked *before* the credit-limit math — staff can freeze a customer with a dispute even if they're technically still within limit. |
| `GET /customers/{id}/credit` | Outstanding total, aging buckets (`current`/`0-30`/`30-60`/`60-90`/`90+`, computed in Go from each open invoice's `due_date` vs today, not a SQL `CASE`), and the list of open (partially- or un-paid) credit sales. |
| `POST /customers/{id}/payments` | `{sales_order_id, amount, method, reference_no?}` — records a payment against one specific credit sale, mirroring `POST /purchase/bills/{id}/payments`' shape exactly (same overpayment epsilon check, same "not permission-gated, a routine operational entry" reasoning). `409 PAYMENT_EXCEEDS_BALANCE` if `amount` exceeds that invoice's remaining outstanding. |

**Auto-block** (`internal/sales.checkCreditAndComputeDueDate`, called from `Checkout` only when the payments array actually includes a `credit` portion): rejects with `403 CREDIT_HOLD` if the customer is on hold, or `409 CREDIT_LIMIT_EXCEEDED` if `(current outstanding + this sale's credit portion) > credit_limit` — current outstanding is computed fresh from `sales_orders` on every check, the same "compute on read" choice used throughout this codebase (segment, margin, loyalty balance) rather than a running total that could drift. A `credit` payment with no customer attached to the order fails fast with `400 INVALID_REQUEST` — there's no one to extend credit to.

**Payment reminders** (`internal/customers.RunReceivableReminderSweeper`) are the mirror image of `internal/purchase`'s supplier-bill sweeper — same per-tenant `WithTenant` loop, same 24h time-based dedup via a new `sales_orders.last_reminder_sent_at` column — but notify the **customer's own** email/phone about **their own** debt, not staff about the merchant's payables. Window is 7 days pre-due per `pos_frd_complete.md` §8's explicit number for this flow (simplified from that section's full "7 days before, on due date, 3 days after, weekly" cadence to "at most once per 24h while in the window or overdue," the same simplification already applied to the supplier-bill reminder).

**Not built here, matching the roadmap's own "if you have suppliers who need it" hedge**: formal PO approval workflow — genuinely optional per the roadmap's own wording, unlike the rest of Phase 4.

Verified live end to end (a B2B customer, credit_limit temporarily lowered to make the breach path reachable against the seed catalog's current price — see the note on stale e2e-mutated prices in this repo's test history): a credit sale within limit posted correctly and showed up in `GET .../credit`'s aging as `current`; a second credit sale that would have breached the limit was correctly rejected with `409 CREDIT_LIMIT_EXCEEDED`, then succeeded once retried with a smaller credit portion (a partial cash/partial credit split); setting `credit_hold=true` correctly blocked a credit sale with `403 CREDIT_HOLD` regardless of remaining limit; recording a payment against the first invoice correctly zeroed its outstanding and reduced the customer's total; a second, overpaying payment attempt was correctly rejected with `409 PAYMENT_EXCEEDS_BALANCE`; `GET /accounting/party-ledger` showed the exact same running balance as `GET .../credit`'s `outstanding_total`, confirming the fast columns and the ledger never drifted apart; the reminder sweeper correctly emailed/texted the customer (not staff) for every backdated-overdue invoice, worded "OVERDUE," with a second immediate sweep producing no duplicates. **One real bug found and fixed during this pass**: `POST /customers/{id}/payments` initially 500'd because `journal_entries.source_type`'s `CHECK` constraint (`migrations/007_accounting.sql`) had never been widened for a new source type — fixed by widening it to include `receivable_payment` alongside the existing `bill_payment`, and re-verified live.

### 3.14 GST Returns: GSTR-1 / GSTR-3B export (Phase 4, sub-area 2 — see `phased_roadmap.md`)

Sequenced ahead of this phase's still-open E-Invoicing/E-Way Bill and Bank Reconciliation sub-areas because it's the one piece of Phase 4 that needs no vendor decision and no stand-in: `pos_frd_complete.md` §4's own wording is "export JSON for GST portal upload" — a merchant (or their CA/GSP) uploads this file themselves, unlike e-invoicing (needs a live call to a real GSP/NIC portal to get back a real IRN).

**No new tables** — both endpoints are pure aggregation over data this codebase already posts correctly (`sales_order_lines`' stored `tax_amount`, re-split by each line's own `tax_slabs` rates; `journal_lines` for ITC and the reconciliation check), matching the "compute on read" choice used throughout this codebase.

| Method & Path | Purpose |
|---|---|
| `GET /gst/gstr3b?period=YYYY-MM` | The monthly summary return — outward taxable value/tax (Table 3.1's "other than zero/nil/exempt" row, the only one this system can populate honestly — see the handler's own doc comment for why zero-rated/nil-rated/reverse-charge/non-GST all report zero rather than an invented figure), and ITC available from purchase-side GST Input postings. |
| `GET /gst/gstr1?period=YYYY-MM` | The monthly outward-supplies return — B2B (invoice-wise, one entry per customer GSTIN, itemized by tax rate within each invoice), B2CS (B2C small, consolidated by rate — place of supply is the selling branch's own GSTIN-derived state, since a B2C customer has no state on file), and an HSN-wise summary across every sale. |

**Both responses carry three things beyond the raw export**: a plain-language `summary`, a `reconciliation` block (the FRD's "Reconciliation tool," in the one honestly-buildable form: this system's own computed outward tax checked against what was actually posted to the GST Payable ledger account for the same period — not a check against the GST portal itself, which this environment can't reach), and a `disclaimer` — the exact GSTN-published JSON schema (field names like `gstin`/`fp`/`b2b`/`ctin`/`itm_det`/`hsn_sc`) is reproduced from public documentation at a structural level, **not verified against a live GST portal schema validator or a real GSP in this environment**. Validate an actual filing through the GST portal's own offline utility before relying on `gstr1_json`/`gstr3b_json` for a real return — the surrounding `summary`/`reconciliation` figures carry no such caveat, since those are directly checked against this merchant's own ledger.

**Named, deliberate gaps** (returned in GSTR-1's own `notes` field, not silently dropped): B2CL (interstate B2C over ₹2.5 lakh) isn't split out from B2CS — both it and true interstate detection need a customer's own ship-to state, which only a B2B customer's GSTIN provides (a B2C customer has no address/state field in this schema at all); `doc_issue` (document-series summary) isn't built, since `sales_orders.order_number` isn't a GST-compliant sequential invoice series; HSN summary's unit is always "NOS" (pieces), since products don't carry a unit-of-measure field yet. GSTR-3B's ITC section reports everything under type `OTH` and splits it 50/50 CGST/SGST — `internal/purchase`'s own GST Input posting records one lump `tax_total` per bill, never split by tax head, so an even split under the same "every transaction is intrastate" assumption this codebase's tax model already makes everywhere else (IGST is never actually populated anywhere in this system today) is the honest choice, not a fabricated split.

Verified live against this repo's own test data (multiple credit-facility-testing sales from a B2B customer with a real GSTIN, plus the seed B2C catalog sales from earlier verification passes, all within the current period): GSTR-3B's outward tax total reconciled against the GST Payable ledger balance within rounding tolerance; GSTR-1 correctly grouped 8 invoices under the one B2B customer's GSTIN (itemized, rate-tagged), consolidated every other sale under B2CS, and produced one HSN entry (9506, the seed product) whose quantity and taxable value matched the B2B+B2C totals combined; an invalid `period` format correctly rejected with `400 INVALID_REQUEST`. **One real bug found and fixed during this pass**: `GET /gst/gstr1` 500'd because its B2B query scanned `finalized_at::date` (a `DATE`-typed value) directly into a Go `string` — this codebase's own established convention (`NUMERIC` needs an explicit `::text` cast before scanning into a string) applies to `DATE` too; fixed by adding `::text`, re-verified live. The seeded merchant's own `gstin` is empty in this environment's seed data (`migrations/002_seed.sql` never set one) — both endpoints correctly reflect that as an empty string rather than masking it, but a real deployment needs a real merchant GSTIN configured before this output means anything.

### 3.15 Bank Reconciliation (Phase 4, sub-area 3 — see `phased_roadmap.md`)

Closes `pos_frd_complete.md` §8's "Bank Reconciliation: Hybrid — auto-import statements (CSV/Excel/PDF), auto-match by amount/date/reference, manual matching for unmatched, reconciliation reports." Lives in `internal/accounting` (`bank_reconciliation.go`), not a new package — this is squarely an extension of Phase 2's Ledger & Accounting sub-area, matching how Day Book/Cash Book/Party Ledger already live there. See `migrations/015_bank_reconciliation.sql`'s header comment for scope: CSV only (Go's stdlib `encoding/csv`, no new dependency — Excel/PDF both need a real third-party library this environment can't vet the way it can a stdlib package), and one shared Bank ledger account per merchant, mirroring how Cash/Bank/clearing accounts have been single lump accounts since Phase 2.

| Method & Path | Purpose |
|---|---|
| `POST /accounting/bank-statement/import` | `{filename?, csv}` — gated by a new `bank_reconciliation.manage` permission. `csv`'s expected shape: a header row (ignored — column *order*, not header names, is what's trusted) then `date,description,reference,amount` per transaction, `amount` signed (positive = deposit, negative = withdrawal). Runs auto-match immediately against every unclaimed Bank-account journal line. |
| `GET /accounting/bank-statement/imports` | List of past imports with line/matched counts. |
| `GET /accounting/bank-statement/lines?import_id=&status=` | Statement lines, filterable. |
| `GET /accounting/bank-statement/lines/{id}/candidates` | Unclaimed Bank journal lines within a week of this statement line's date — deliberately *not* amount-filtered (unlike auto-match), so a human reviewing candidates sees near-misses (a bank fee shaved off the expected amount, say) worth matching manually. |
| `POST /accounting/bank-statement/lines/{id}/match` `{journal_line_id}` | Manual match — gated. `409 ALREADY_MATCHED` if that journal line is already claimed by a different statement line. |
| `POST /accounting/bank-statement/lines/{id}/unmatch` | Gated. |
| `GET /accounting/bank-reconciliation?start=&end=` | The FRD's "reconciliation reports": matched total, every unmatched statement line, and every unmatched Bank-account journal line in range. A merchant is fully reconciled for a period when both unmatched lists are empty. |

**Auto-match** (`autoMatchLines`) tries each newly-imported line against unclaimed Bank journal lines within a 3-day window of its date, matching on amount within a paisa (the same epsilon tolerance `RecordBillPayment`/`RecordReceivablePayment` already use for overpayment checks) — but only when there is **exactly one** candidate; an ambiguous multiple-candidate case (e.g. three identical-amount bill payments on the same day) is deliberately left unmatched for manual review rather than guessing, since a wrong auto-match would silently corrupt the reconciliation report. A journal line can never be claimed by two statement lines — enforced by a real unique index, not just application logic.

**One real, non-obvious bug found and fixed during this pass**: the amount-matching predicate — `ABS((CASE WHEN $3 > 0 THEN jl.debit ELSE jl.credit END) - ABS($3)) < 0.01`, `$3` bound as a Go `float64` — silently matched zero rows through `pgx`, despite being provably correct (each surrounding clause tested individually against the same live data matched fine; only the combined, ambiguously-typed query failed, with no error on either side). Root cause: Postgres's extended-protocol type inference for a placeholder used in two different expression contexts (`$3 > 0` and `ABS($3)`), combined with the query's other clauses, resolved `$3` to a type that didn't match the `float64` `pgx` actually sent. Fixed by casting explicitly — `$3::numeric` at both use sites — removing the ambiguity outright rather than chasing the specific inferred type. Worth remembering as a class of bug distinct from the two other live-verification catches this phase already made (a missing `::text` cast on a string-scan, and a missing `CHECK` constraint value): a parameter used in more than one expression shape within the same query is worth casting explicitly even when each individual usage looks unambiguous on its own.

Verified live end to end: a three-line CSV import (one uniquely-amounted deposit, one amount shared by three existing bill payments, one amount matching nothing) correctly auto-matched only the unique deposit and left the other two for manual review; the candidates endpoint correctly showed near-miss options for manual matching; a manual match succeeded, a second attempt to claim the same journal line from a different statement line was correctly rejected with `409 ALREADY_MATCHED`, and unmatching correctly reset it; the reconciliation report's `matched_total` and unmatched counts were exactly consistent with the state above; an invalid CSV was correctly rejected; `bank_reconciliation.manage` confirmed denying a POS User with `403 FORBIDDEN` on import.

### 3.16 Reconciliation & Audit: Cash Reconciliation (Phase 4, sub-area 4 — see `phased_roadmap.md`)

Closes `pos_frd_complete.md` §16's reconciliation type #1 of 4 ("Cash: EOD counting vs system cash sales — detect overages/shortages, denomination-wise"). Type #4, Inter-branch Transfer, was already closed in Phase 2 (`branch_transfers`' own dispatch/complete-with-discrepancy flow already posts a received≠sent variance to Inventory Shrinkage). Types #2 (Payment Gateway) and #3 (Inventory) are this same sub-area's next items, not yet built. Lives in `internal/accounting` (`cash_reconciliation.go`), alongside `bank_reconciliation.go` — same "expected vs actual, then a gated adjustment" shape.

`GET /reports/eod-cash` (Phase 1) only ever returned the *system* cash total — no counting, no variance, no adjustment. This closes that gap rather than replacing the report: `POST /cash-reconciliation`'s `system_expected` is computed from the exact same query.

| Method & Path | Purpose |
|---|---|
| `POST /cash-reconciliation` | `{branch_id, recon_date, opening_float?, denominations: [{denomination, count}], reason?, authorized_by?, authorized_pin?}` — one count per branch per day (`409 ALREADY_RECONCILED` on a second attempt). `system_expected = opening_float + that day's finalized cash sales`; `counted_total = Σ(denomination × count)`; `variance = counted_total - system_expected`. Open to any authenticated user when `variance == 0` (a cashier's own drawer count needing no one's approval); a non-zero variance requires `reason` (`400` otherwise) and a Branch Manager/Merchant Admin's PIN (`403 VARIANCE_NOT_AUTHORIZED` otherwise) — checked inline exactly the way `internal/sales/discounts.go`'s `ApplyDiscount` already authorizes a manual discount (role-name + bcrypt PIN check), not the router-level `RequirePermission` middleware, since the same endpoint has to stay open for the (far more common) zero-variance case. |
| `GET /cash-reconciliation?branch_id=&date=` | One day's record, denomination breakdown included. |
| `GET /cash-reconciliation/history?branch_id=&start=&end=` | The FRD's "Settlement Reports: Opening balance, All transactions, Closing balance" for cash, one row per reconciled day. |

**A non-zero variance posts a real ledger adjustment** to a new `Cash Over/Short` account (`5002`, expense, seeded alongside this migration) — an overage debits Cash and credits Cash Over/Short (physical cash exceeds the books, so the asset account goes up); a shortage debits Cash Over/Short and credits Cash (the reverse). Standard retail cash-drawer variance treatment, not an invented category.

**Two real bugs found and fixed during this pass, both in shared accounting infrastructure, not just this new file:**
1. `journal_entries.source_type`'s `CHECK` constraint needed widening again for `'cash_reconciliation'` — the same class of gap already hit (and by now, expected and checked for) in the Credit Facility and previous passes.
2. **`accounting.PostJournalEntry` always posted to `CURRENT_DATE`**, with no way to specify a different entry date — invisible until this sub-area, because every previous caller (a sale, a bill payment, a manual entry) represents something happening *now*. A cash reconciliation is the first case where the logical event date can legitimately differ from when the API call happens — a manager reconciling yesterday's drawer today still needs that entry dated yesterday, or it silently vanishes from that date's Day Book. Found live: a backdated reconciliation's variance entry posted correctly in every other respect but was invisible in `GET /accounting/day-book` for its own `recon_date`. Fixed with a new `PostJournalEntryOnDate` (an additive, backward-compatible variant — every existing caller of `PostJournalEntry` itself is untouched and still defaults to today) rather than changing the widely-used original function's signature; `cash_reconciliation.go` is its only caller so far.

Verified live end to end: a zero-variance same-day count closed immediately with no approver needed; a second reconciliation attempt for the same branch/date was correctly rejected with `409 ALREADY_RECONCILED`; a backdated shortage with no reason was rejected (`400`), the same shortage with a reason but no manager PIN was rejected (`403 VARIANCE_NOT_AUTHORIZED`), and with a valid Merchant Admin PIN it succeeded and posted a correctly-dated `Cash Over/Short` journal entry — confirmed visible in `GET /accounting/day-book` for that exact backdated date after the fix above (and confirmed absent before it, reproducing the bug live rather than reasoning about it in the abstract); the single-day and history endpoints both returned figures consistent with what was posted.

### 3.17 Reconciliation & Audit: Payment Gateway Reconciliation (Phase 4, sub-area 4 — see `phased_roadmap.md`)

Closes `pos_frd_complete.md` §16's reconciliation type #2 of 4 ("Payment Gateway: Match UPI/Card with bank settlements — identify missing/duplicate"). Types #1 (Cash) and #4 (Inter-branch Transfer) were already closed (§3.16 above, Phase 2 respectively); type #3 (Inventory) remains this sub-area's last item. Lives in `internal/accounting` (`payment_gateway_reconciliation.go`), alongside `bank_reconciliation.go`/`cash_reconciliation.go`.

**Unlike bank reconciliation, which only *links* an already-posted journal line to an imported statement line, a payment gateway settlement is itself a real, not-yet-posted accounting event.** A card/UPI sale posts its full collected amount to a clearing account (Card Clearing `1003` / UPI Clearing `1004`) at checkout — that money only actually reaches the bank, usually net of the gateway's own fee, when the gateway's settlement report says so. So matching a settlement line here posts `Dr Bank (settlement amount) + Dr Payment Gateway Fees (the shortfall, if any) / Cr the clearing account (the full original payment amount)`, zeroing that payment's slice of the clearing account exactly once. Unmatching posts the exact swapped-debit/credit mirror image and clears the link — the original entry is never deleted, the same immutable-audit-trail treatment `internal/sales/void.go` already gives a voided sale.

The matching key is `payments.reference_no` (already existed since Phase 0/1's schema as "gateway/transaction reference," but checkout never actually populated it until this pass — see the bug note below) against the settlement line's own reference (the gateway's UTR/transaction id) — an exact string match, not bank reconciliation's amount+date window, since a gateway reference is unique per transaction and is exactly what a real settlement report keys off of.

| Method & Path | Purpose |
|---|---|
| `POST /accounting/payment-gateway/settlement/import` | `{gateway, filename?, csv}` — gated by a new `payment_gateway_reconciliation.manage` permission. `csv`: header row (ignored) then `settlement_date,reference,amount` per settled transaction (amount always positive — a settlement is always money arriving). Runs auto-match immediately. |
| `GET /accounting/payment-gateway/settlement/imports` | List of past imports with line/matched counts. |
| `GET /accounting/payment-gateway/settlement/lines?import_id=&status=` | Settlement lines, filterable (`unmatched`/`matched`/`duplicate`). |
| `GET /accounting/payment-gateway/settlement/lines/{id}/candidates` | Unclaimed captured card/UPI payments within a week of the settlement line's date, for a manual-matching picker. |
| `POST /accounting/payment-gateway/settlement/lines/{id}/match` `{payment_id}` | Manual match — gated. `400 INVALID_REQUEST` if the payment isn't a captured card/UPI payment, `409 ALREADY_MATCHED` if it's already claimed by a different settlement line. |
| `POST /accounting/payment-gateway/settlement/lines/{id}/unmatch` | Gated. Posts the reversal journal entry described above, then clears the link. `409 NOT_MATCHED` if the line isn't currently matched. |
| `GET /accounting/payment-gateway/reconciliation?start=&end=` | The FRD's "identify missing/duplicate": matched total, every unmatched/duplicate settlement line in range, and — the operationally important half — every captured card/UPI payment in range with no matching settlement at all (money already collected that hasn't shown up in the bank yet). |

**Auto-match** (`autoMatchSettlementLines`) gives each imported line one of three outcomes: (1) exactly one unclaimed captured card/UPI payment shares its reference — match it and post the settlement journal entry; (2) the reference is already claimed (by another settlement line, or by an earlier line in the same import batch) — mark `duplicate` rather than silently double-posting; (3) no payment shares the reference at all — leave `unmatched` for manual review. A payment can never be claimed by two settlement lines — enforced by a real unique index, the same invariant bank reconciliation's own unique index already enforces for journal lines.

**One real, necessary gap found and fixed during this pass, not just a new file**: `POST /sales/orders/{id}/checkout`'s `payments` array had no `reference` field at all — every card/UPI payment's `reference_no` column was silently always `NULL` since Phase 1, since nothing ever wrote to it. Without this, the entire feature would have nothing to match against in practice — a settlement report keyed by transaction reference has no counterpart in this system's own data. Fixed additively: `checkoutRequest.Payments[].Reference` (optional — a cash payment or a card/UPI payment from a terminal that doesn't surface a reference yet both still work exactly as before), stored as `payments.reference_no` when present.

Verified live end to end against a real checkout: finalized a ₹12.39 card sale with `reference: "UTR-CARD-TEST-0001"`, confirmed `payments.reference_no` persisted correctly; imported a one-line settlement CSV for ₹12.09 against that same reference and confirmed it auto-matched, posting exactly `Dr Bank 12.09 / Dr Payment Gateway Fees 0.30 / Cr Card Clearing 12.39` (hand-verified: 12.09 + 0.30 = 12.39); the reconciliation report showed `matched_total: 12.09` with empty unmatched/duplicate/missing lists; unmatching posted the exact mirror image (`Cr Bank 12.09 / Cr Payment Gateway Fees 0.30 / Dr Card Clearing 12.39`, original entry left in place) and reset the line to `unmatched`; the candidates endpoint then correctly listed the now-unclaimed payment, and a manual match against it via `{payment_id}` succeeded; importing a second settlement line for the same already-matched reference was correctly marked `duplicate` rather than double-posted; a second finalized UPI sale with a reference that was never settled correctly surfaced under `missing_payments` in the report; `payment_gateway_reconciliation.manage` confirmed denying a POS User with `403 FORBIDDEN` on import, while the same user could still read the reconciliation report (`200`).

**One real UI bug found and fixed live via the e2e run, not caught by backend testing alone**: `erp-web-admin`'s screen renders an Import section and a Reconciliation Report section on the same page at once, each independently fetching its own data. Matching/unmatching a line from the Import section never told the already-rendered Report section to refetch — so right after unmatching a settlement line in one section, the other kept showing it in its previous (now wrong) state, with nothing on screen suggesting a refresh was needed. Reproduced live: an e2e run matched a settlement line, and the Report section's already-rendered "missing payments" list kept listing that same payment, unchanged. Fixed by lifting a shared `refreshToken` counter to the page component, bumped by either section on any match/unmatch, that both sections now depend on for their own re-fetch. **The exact same latent bug was already present in the earlier Bank Reconciliation screen** (`/bank-reconciliation`, §3.15) — same two-independent-sections-on-one-page shape, just never triggered by that screen's own e2e test because every step there happens to `page.goto()` a fresh reload between the import and report checks. Fixed there too, in the same pass, rather than left as known debt now that the shared root cause was found.

### 3.18 Reconciliation & Audit: Inventory Reconciliation (Phase 4, sub-area 4 — see `phased_roadmap.md`)

Closes `pos_frd_complete.md` §16's reconciliation type #3 of 4, the last one in this sub-area ("Inventory: Physical count vs system — cycle counting or full audit, variance analysis"). Types #1 (Cash, §3.16), #2 (Payment Gateway, §3.17), and #4 (Inter-branch Transfer, Phase 2) are already closed. Lives in a new file inside `internal/inventory` (`reconciliation.go`), not `internal/accounting` like the other three reconciliation types — this one is fundamentally about `stock_levels`, not the ledger; the ledger posting it triggers is a side effect, the same relationship `AdjustStock` already has with `accounting.PostJournalEntry`.

§16's "Variance Handling (All 3)" names a full "Investigation workflow (flag → investigate → resolve → approve → adjust)" — deliberately **not** built as a multi-step state machine here, the same "skip the formal step" simplification this codebase already applied to Purchase's PO approval and Accounting's immediately-posted manual entries. Instead this follows Cash Reconciliation's own already-shipped shape exactly: one submission carries the full count (one or more variant lines), and a non-zero variance anywhere in it needs a Branch Manager/Merchant Admin PIN, checked inline the same way `CreateCashReconciliation` already authorizes a variance — not the router-level permission middleware, so a clean count stays open to any authenticated stock clerk. An approved variance posts immediately as a real stock adjustment + ledger entry, never sitting in an intermediate "flagged" state.

| Method & Path | Purpose |
|---|---|
| `POST /inventory/reconciliation` | `{branch_id, recon_type: "cycle"\|"full", recon_date, counts: [{variant_id, counted_qty}], reason?, authorized_by?, authorized_pin?}` — snapshots each line's `system_qty` from `stock_levels.on_hand` at submission time, `variance = counted_qty - system_qty`. Open to any authenticated user when every line's variance is zero; a non-zero variance anywhere requires `reason` (`400` otherwise) and a valid PIN (`403 VARIANCE_NOT_AUTHORIZED` otherwise). Each non-zero line adjusts `stock_levels.on_hand` by its variance, writes a `stock_movements` row (`reference_type='inventory_reconciliation'`) and an `audit_logs` entry, and — when the variance has a non-zero rupee value at the variant's current cost price — posts a journal entry. |
| `GET /inventory/reconciliation/{id}` | One reconciliation's full record, every line included. |
| `GET /inventory/reconciliation/history?branch_id=&start=&end=` | The FRD's "Settlement Reports" analog for inventory, one row per session in range. |

**No new ledger account and no new permission**: a reconciliation's net variance books against the same `Inventory Shrinkage` account (`5001`) `AdjustStock` already uses — it's the identical kind of event (system stock corrected to match reality), just sourced from a physical count instead of a single typed-in delta, so a separate account would be a distinction without a difference. `payment_gateway_reconciliation.manage`-style permission gating wasn't added for the same reason `cash_reconciliation`'s own migration already gives: the endpoint has to stay open for the (far more common) clean-count case, and a dedicated permission row would sit unused.

Verified live end to end against the seeded merchant (60 units on hand, cost price ₹1,054.70): a clean count (60 counted against 60 system) submitted as a POS User with no approval required; a shortage count (55) was correctly rejected with `400 INVALID_REQUEST` when submitted with no reason, then `403 VARIANCE_NOT_AUTHORIZED` when submitted with a reason but no valid PIN; with a valid Merchant Admin PIN it succeeded, `stock_levels.on_hand` dropped to exactly 55, and it posted exactly `Dr Inventory Shrinkage 5,273.50 / Cr Inventory Asset 5,273.50` (5 units × ₹1,054.70, hand-verified); a subsequent overage count (back to 60) posted the exact mirror `Dr Inventory Asset 5,273.50 / Cr Inventory Shrinkage 5,273.50` and restored `on_hand` to 60; a wrong PIN was confirmed rejected separately from the missing-reason case; both `GET /inventory/reconciliation/{id}` and the history endpoint returned figures exactly matching what was posted.

**UI, built in this same pass:** `erp-web-admin`'s Inventory Reconciliation screen (`/inventory-reconciliation`) — a variant picker (sourced from `GET /products`, the same documented gap Promotions' own product picker already has: no dedicated category-list or stock-by-branch endpoint to build a richer picker from) that fetches each added line's live system quantity, client-side variance computed as counts are typed so the approval fields only appear once actually needed (same shape as Cash Reconciliation's screen), and a history table. Verified with a real Playwright test (`e2e/inventory-reconciliation.spec.ts`) that adds the seed variant, submits a zero-variance count with no approval box shown, submits a shortage that's rejected with a wrong PIN and accepted with the correct one, and — rather than trusting the inline result badge's text alone (which stays on screen unchanged if a later submission silently no-ops) — re-reads the variant's live system quantity through the UI's own "add a line" flow after each submission to confirm the actual stock change, then restores it to its original value so the test is repeatable.

**One real test-script bug found and fixed while building that e2e test, not a product bug**: the test's own "count the exact system quantity, expect no approval box" assertion checked *before* filling in the counted-quantity field, when a freshly-added line's input is still empty (reading as 0) — which itself computes as a large, spurious variance, correctly showing the approval box the test wasn't expecting yet. Reordered to fill the count first. Worth recording because the failure mode looked like a product bug at first (an unexpected approval prompt) and only further investigation of the actual rendered state — not the assertion's stack trace alone — revealed the test was asserting the wrong thing at the wrong time.

---

### 3.19 Cross-cutting audit (2026-09-22): the product-creation gap, two real checkout bugs, and Flutter parity

The user asked for an explicit re-review of every previously "complete" phase across all three clients (`erp-core-go`, `erp-web-admin`, `erp-pos-flutter`) before continuing forward. This section records what that pass found — the single largest gap in the project's history, two real backend bugs it surfaced, and the resulting Flutter POS overhaul — rather than folding it silently into the sections above.

**The product-creation gap.** After four phases of "fully complete" work across Purchase, Accounting, Multi-Branch, Pricing, Search, CRM, Promotions, Loyalty, Notifications, Credit, GST, and three reconciliation types, `POST /products` and `PATCH /products/{id}` — named in this document's own §3.2 contract table since Phase 0/1 — had never actually been built. Every verification pass in every one of those phases exercised the same single hard-seeded product from `migrations/002_seed.sql`; nothing ever needed a second one, so nothing ever noticed. Categories, brands, and tax slabs (`migrations/001_schema.sql`) had the identical problem: schema and seed data since Phase 0, zero API surface, ever. Closed in `migrations/019_catalog_management.sql` and `internal/catalog/{products_write,taxonomy}.go` — see §3.2 above for the endpoint reference — gated by a new `catalog.manage` permission (Branch Manager/Merchant Admin, same tier as `pricing.manage`).

**Two real bugs found live while verifying the fix, neither one this migration's own code:**

1. **`CreateProduct` originally didn't seed any `stock_levels` rows.** A brand-new variant's first `AddLine` call hit `reserveStock`'s plain `pgx.ErrNoRows` (no stock row exists yet) and surfaced as a confusing `NOT_FOUND "order or product not found"` — reproduced live by actually creating a product and adding it to a cart, not by reasoning about the code. Fixed by seeding a zero-`on_hand` `stock_levels` row for every existing branch inside `CreateProduct`'s own transaction, so a freshly-created variant behaves exactly like any other unstocked one: visible in stock reports at zero, and a real `STOCK_UNAVAILABLE` (not a `NOT_FOUND`) if sold before being received via GRN or a manual adjustment.
2. **`Checkout` never validated that a cart had any lines at all.** Reproduced by the same session: an order left empty (because `AddLine` had just failed with bug #1) still passed `Checkout`'s only guard (`paidTotal < grandTotalFloat`, trivially true against a ₹0 order for any non-negative payment) and finalized — recording whatever payment amount the client sent against a zero-value, zero-line "sale." Fixed with an explicit line-count check (`errEmptyCart`, surfaced as `400 INVALID_REQUEST`) before the payment math runs.

Verified live end to end: created a tax slab, category, and brand via the new endpoints; created a second real product with two variants; confirmed it appears in `GET /products` and `GET /products/search`, can be assigned a barcode and scanned back, and — after the two fixes above — genuinely sells: rejected with `STOCK_UNAVAILABLE` before receiving stock, rejected an empty-cart checkout with `INVALID_REQUEST`, then succeeded once stock was received via `POST /inventory/adjustments`, posting a correct ledger entry and finalized sale. `catalog.manage` confirmed denying a POS User with `403 FORBIDDEN` on `POST /products`.

**UI, built in this same pass:** `erp-web-admin`'s New Product screen (`/products/new`) — a form with inline "create a new category/brand" quick-actions (since neither had a management screen before this) and a tax-slab picker, landing on Pricing afterward where the new product is now genuinely visible. Verified with a real Playwright test (`e2e/products.spec.ts`) that creates a category, a brand, and a product with a real SKU/price, confirms it renders on Pricing, and confirms a POS User is denied with `403 FORBIDDEN`.

**Also found and closed in the same audit pass, `erp-web-admin`:**

- **No Reports screen existed anywhere** — `GET /reports/daily-sales`, `stock-summary`, `eod-cash`, `consolidated-sales`, `consolidated-stock` had all existed since Phase 1/2 with zero UI surfacing any of them (Cash Reconciliation's screen only ever called `eod-cash` internally for its own math, never displayed it as a report). Closed with `/reports`, verified live (`e2e/reports.spec.ts`).
- **No general Inventory screen existed** — `GET /inventory` and `POST /inventory/adjustments` had the identical problem; `PATCH /inventory/reorder-point` had been living on the Notifications screen since Phase 3 as a documented workaround. Closed with `/inventory` (stock lookup + manual adjustment, gated by `inventory.adjust`), verified live (`e2e/inventory.spec.ts`).
- **A widespread, real UI bug**: every dynamic `<Select>` in the app (branch pickers, variant pickers, supplier pickers, the account picker, and every static-option select whose value differed from its display label — payment methods, promotion types, customer segments, and more) displayed the raw `value` in its trigger instead of the matching option's label — e.g. a branch selector showing `22222222-2222-2222-2222-222222222222` instead of "MG Road." Root cause: this app's `Select` wraps `@base-ui/react/select`, whose `Select.Value` renders the raw value unless the `Root` is given an explicit `items` map (`Record<string, ReactNode>`) — unlike some other headless-UI libraries, it does not infer labels from the rendered `<Select.Item>` children automatically. Never caught by any of this project's own extensive e2e coverage because every existing test verified *functional* outcomes (the right value gets submitted) and none ever asserted what the trigger *displayed*. Fixed across all ~19 affected files (roughly 35 individual `<Select>` instances) by adding the `items` prop alongside each one's existing option list. Verified live (a direct check that a Branch selector showed "MG Road", not the raw UUID, before and after the fix) and via the full existing e2e suite passing unchanged afterward.
- **Party Ledger's customer-side lookup was a raw "paste a UUID" text field** with a comment claiming "no customer directory exists yet ... there is no credit-sale flow" — both false by the time Phase 3 (Customer Management) and Phase 4 (Credit Facility) shipped; the comment was simply never revisited. Replaced with a real customer picker sourced from `GET /customers`, matching the Supplier side's own picker exactly.

**Flutter POS parity — the largest single piece of this pass.** `erp-pos-flutter`'s own `CLAUDE.md` had been stale since early Phase 1, still describing "not yet built: discounts, offline persistence, receipt printing, PIN quick-login" long after `erp-core-go`'s roadmap had marked the *backend* for all of those "closed." The backend work was real; the POS terminal — the only place any of it is actually used — had simply never been updated to call it, across Phase 1 (discounts), Phase 3 (promotions, coupons, loyalty), and Phase 4 (credit payment). Closed in this pass: manual discounts, customer attach (existing search or new walk-in), promotion auto-apply, coupon codes, loyalty redemption, `credit` as a real checkout payment method (client-side gated on a customer being attached), void, line-quantity editing, and — closing Phase 1's own "receipt-printing" Definition of Done item, previously entirely unbuilt on the client side — a real itemized receipt screen plus network ESC/POS printing (`dart:io Socket`, raw TCP port 9100, no new dependency) with a printer-settings screen. See `erp-pos-flutter`'s own `CLAUDE.md` for the full account, including the three real bugs (`applyPromotions`/`applyCoupon`/`redeemLoyalty`'s wrapped, not-a-bare-order-object response shapes) its own new live-backend test (`test/api_client_live_test.dart`) caught — the same class of finding as this section's two checkout bugs, on the same day, from the same "actually run it against a real server" discipline.

---

### 3.20 A follow-up audit (2026-09-22, same day): forgot-password and audit trail hardening

Asked to re-confirm no gaps remained after §3.19's pass, closing the two items §3.19 itself didn't reach: Phase 1's forgot-password flow, and Phase 4's "immutable audit trail with 7-year retention."

**Forgot-password** (`internal/authn/password_reset.go`, `migrations/020_password_reset.sql`) — `POST /auth/forgot-password` (unauthenticated, always returns the same generic message regardless of whether `merchant_code`/`email` actually resolved to anything, so it can't be used to enumerate accounts) emails a one-hour, single-use reset code; `POST /auth/reset-password` validates it, refuses to let the new password match any of the last 5 (current plus 4 archived, `password_history`), and — on success — revokes every one of that user's active refresh tokens, forcing a real re-login everywhere. Verified live end to end: requested a code for a real seed user, read the actual emailed body from the `notifications` table, rejected reusing the same password, succeeded with a new one, confirmed the old password now fails login and the new one works, confirmed the same token can't be reused a second time, then restored the seed password via `/dev/set-password` (this repo's own dev tool, not the new flow) so the rest of the e2e suite's hardcoded seed credentials kept working.

**UI, built in this same pass:** `erp-web-admin`'s `/forgot-password` screen (request code → enter code + new password), linked from `/login`. Verified with a real Playwright test (`e2e/forgot-password.spec.ts`) that requests a real code, reads it back from the real notification log via a direct API call (there's no "read my email" UI), completes the reset, confirms old/new password behavior, and restores the seed password afterward.

**Audit trail hardening** (`internal/audit/`, `migrations/021_audit_trail_hardening.sql`) — found, on inspection, to be worse than "not built yet": `audit_logs` had **no RLS policy at all** (the one tenant-scoped table in this whole schema missing it), and `erp_app` — the app's own runtime role — held full `UPDATE`/`DELETE` on it via `migrations/004`'s blanket grant. An "immutable" audit trail the application itself could freely rewrite wasn't immutable at all. Three real controls, not one:

1. RLS — the same tenant-isolation policy every other tenant-scoped table already has.
2. `REVOKE UPDATE, DELETE ... FROM erp_app` — the database itself now refuses the rewrite, not just "the application code doesn't currently do that."
3. A tamper-evident SHA-256 hash chain (`checksum`/`prev_checksum`, via `pgcrypto`'s `digest()`) — each row's checksum covers its own fields plus the previous row's checksum, per merchant. `GET /audit-logs/verify` (gated by a new `audit.view` permission, Merchant Admin only) walks the chain and reports the first row where it doesn't hold.

**Three real bugs found and fixed live while building this, not by inspection alone:**

1. **JSONB does not round-trip byte-identical to what Go's `json.Marshal` produced before insert** — confirmed directly (`'{"b":1,"a":2}'::jsonb::text` comes back as `{"a": 2, "b": 1}`, keys reordered, whitespace added). Hashing Go's pre-insert bytes and later comparing against Postgres's post-insert canonical text would have made every single row "fail" verification even with zero tampering. Fixed by computing the checksum entirely server-side, from the same `::text` cast on both write (`internal/audit/log.go`) and read (`verify.go`) — never depending on Go's own JSON serialization for anything that has to compare equal later.
2. **A parameter reused in two different cast contexts within one statement** (`$2::uuid` for the stored column, `$2::text` inside the digest expression) silently produced a runtime error through pgx — the exact same class of bug `bank_reconciliation.go`'s own header comment already documents from an earlier phase, confirmed live again: identical SQL with literal values ran fine via `psql`, but failed through the parameterized call until rewritten so each `$`-parameter is cast to one explicit type exactly once (a `params` CTE) and every other reference reuses that already-typed value.
3. **The original design tried to have the running API create future monthly partitions itself at startup** (the same "ensure at boot" pattern `internal/search.EnsureIndex` already uses for OpenSearch) — and hit `permission denied for schema public` immediately, live: `erp_app` is deliberately DDL-incapable (the whole point of `migrations/004`'s least-privilege hardening), so partition creation has to run through a migration applied with a privileged role, not through the app's own runtime connection. Fixed by seeding two years of partitions directly in the migration instead, and documenting (matching `migrations/003_hardening.sql`'s own original wording) that extending coverage further is a real, occasional operational task, not something silently automated.

**Retention:** no purge mechanism exists, deliberately — "7-year retention" is a floor (don't lose it before then), not a mandate to delete at exactly 7 years, and an automated deletion job against compliance data is a bigger decision than this pass should make unilaterally. Indefinite retention trivially satisfies the floor.

Verified live end to end: a real stock adjustment posted a checksummed row; `GET /audit-logs/verify` reported it valid, correctly separating the 34 pre-hardening (`checksum IS NULL`) rows already in this dev database as "legacy, skipped" rather than reporting the whole chain broken from row 1 (the naive version of this check would make *every* pre-existing deployment report "invalid" forever, which would defeat the feature); directly tampering with a row **as the Postgres superuser** (bypassing RLS and the `erp_app` grants entirely — the one actor neither control #1 nor #2 above can stop) was correctly caught by `verify`, identifying the exact row; separately, `erp_app` itself was confirmed to get a flat `permission denied for table audit_logs` on both `UPDATE` and `DELETE`.

**UI, built in this same pass:** `erp-web-admin`'s `/audit-logs` screen (gated by `audit.view`) — a filterable list plus a "Verify tamper-evident chain" button surfacing the same valid/broken/legacy-skipped result. Verified with a real Playwright test (`e2e/audit-logs.spec.ts`) that seeds two real audit entries via direct API calls, confirms they render, confirms the verify button reports a valid chain with legacy rows skipped, and confirms a POS User is denied the whole screen.

### 3.21 E-Invoicing & E-Way Bill (Phase 4's last sub-area, closed 2026-09-23 behind a vendor-agnostic stub)

Real IRN/e-way-bill generation needs a licensed GSP (GST Suvidha Provider) — ClearTax, Cygnet, Vayana, MasterGST, and others each have their own REST API, auth scheme, and onboarding — and which one to integrate is a vendor decision only the merchant/operator can make (pricing, contract terms, and a handful of very large taxpayers get direct NIC access instead of going through a GSP at all). Asked explicitly which vendor to target, the answer was: build the vendor-agnostic side now, pick a vendor later. That's what this closes.

`internal/einvoice/gsp.go` defines `GSPClient`, the seam every handler in the package talks to — `GenerateIRN`/`CancelIRN`/`GenerateEWayBill`/`CancelEWayBill` — never a concrete vendor SDK. `StubGSPClient` is the only implementation today: it fabricates a real-shaped 64-hex-char IRN (SHA-256 digest length, matching the NIC spec), a base64 QR payload, and a 12-digit e-way-bill number, all deterministically from the order's own data, with zero network calls. Wiring in a real vendor later is a new `GSPClient` implementation constructed in `cmd/api/main.go` — no schema, handler, or router change.

| Method & Path | Purpose |
|---|---|
| `POST /sales/orders/{id}/e-invoice` | Generates an IRN for a finalized order. Preconditions, enforced as real business rules rather than left implicit: order must be `finalized`; a customer must be attached; that customer must have a GSTIN on file (e-invoicing applies to B2B only — a B2C sale has no invoice to register); the selling branch or the merchant must have a GSTIN configured (`EINVOICE_SUPPLIER_GSTIN_MISSING` if neither does — true of every seed branch/merchant until this pass set one for live testing). Idempotent: a second call against an order that already has a `generated` row returns it rather than calling the GSP again. Gated by `einvoice.manage`. |
| `GET /sales/orders/{id}/e-invoice` | Fetch the order's e-invoice (`404` if none generated yet). Open to any authenticated user — reading isn't the sensitive action, generating/cancelling is. |
| `POST /sales/orders/{id}/e-invoice/cancel` | `{reason}` — real NIC rule: an IRN can only be cancelled within 24 hours of generation (`EINVOICE_CANCEL_WINDOW_EXPIRED` after that). A cancelled IRN can never be reused (also a real rule) — `POST .../e-invoice` on that order afterward returns `409 EINVOICE_ALREADY_CANCELLED` rather than silently generating a second one. Gated by `einvoice.manage`. |
| `POST /sales/orders/{id}/e-way-bill` | `{vehicle_no?, transporter_id?, distance_km?}`. Computes `interstate` (branch/merchant GSTIN's state code vs. the customer's, when the customer has one — a B2C customer's state can't be resolved, the same honestly-documented limitation `internal/gst`'s GSTR-1 export already carries) and `required_by_rule` (`interstate && grand_total > ₹50,000`, the FRD's own stated trigger) and returns both, persisted, not just in the initial response. Deliberately **not** auto-triggered from `Checkout` — an e-way bill needs transporter/vehicle data the POS checkout flow never collects, so "auto-generate" would have to either guess that data or block checkout to ask for it; `required_by_rule` exists so a future checkout integration or a back-office report can act on it without this package inventing that UX. Idempotent, same as the e-invoice endpoint. Gated by `einvoice.manage`. |
| `GET /sales/orders/{id}/e-way-bill` | Fetch the order's e-way bill (`404` if none yet). |
| `POST /sales/orders/{id}/e-way-bill/cancel` | `{reason}` — same 24-hour window rule as e-invoice cancellation (Rule 138(9)). Gated by `einvoice.manage`. |

New error codes: `EINVOICE_CUSTOMER_REQUIRED` (400), `EINVOICE_GSTIN_REQUIRED` (400), `EINVOICE_SUPPLIER_GSTIN_MISSING` (409), `EINVOICE_ALREADY_CANCELLED` (409), `EINVOICE_CANCEL_WINDOW_EXPIRED` (409), `EWAY_BILL_ALREADY_CANCELLED` (409), `EWAY_BILL_CANCEL_WINDOW_EXPIRED` (409).

**UI, built in this same pass:** `erp-web-admin`'s `/e-invoicing` screen, gated by `einvoice.manage`. There is no sales-order browse/detail screen anywhere in this admin app — POS orders are transacted entirely through `erp-pos-flutter` — so this page takes a sales order ID directly rather than picking one from a list, a documented limitation rather than an oversight. Verified with a real Playwright test (`e2e/einvoice.spec.ts`) that seeds an interstate B2B order via direct API calls (bumping the seed variant's price/stock past the ₹50k threshold, restored afterward), then drives the actual page: generates both documents, confirms the interstate/required-by-rule badges render, cancels both, and confirms the "cannot regenerate a cancelled IRN" message shows.

Verified live end to end against the real backend: `EINVOICE_SUPPLIER_GSTIN_MISSING` fired correctly before any GSTIN was configured; setting the merchant's GSTIN and creating an interstate (Karnataka→Maharashtra) B2B customer, then a ₹88,500 order, produced a 64-hex-char IRN and a QR payload that decodes to the correct seller/buyer GSTINs and invoice value; a second generate call returned the identical stored row rather than a new one; cancelling, then attempting to regenerate, correctly returned `EINVOICE_ALREADY_CANCELLED`; the e-way bill correctly computed `interstate: true` and `required_by_rule: true` for the same order, with a 5-day validity window for 850km (1 day per 200km); a POS User (no `einvoice.manage`) was denied with `403 FORBIDDEN`. One real gap this caught before it shipped: `interstate`/`required_by_rule` were only correct in the initial generate response — a subsequent `GET` or an idempotent-replay `POST` silently returned `false` for both, because they weren't persisted. Fixed by adding them as real columns on `e_way_bills` rather than recomputing (or losing) them per request.

### 3.22 Phase 5: HR & Payroll (closed 2026-09-23)

Employee records are not a new table — `users` (§2.1) already was this system's staff record; `internal/hr`/`internal/payroll` extend it rather than duplicating name/phone/employee_code into a parallel table. See `phased_roadmap.md`'s Phase 5 section for the full narrative (statutory-rate reasoning, the PF/ESI calculation rules, the attendance-proration model, the commission tiering model, and the live-verification account); this section is the endpoint contract.

| Method & Path | Purpose |
|---|---|
| `POST /hr/employees` | The first user-creation endpoint this codebase has ever had. `{name, employee_code, email?, phone?, branch_id?, role_id?, designation?, department?, employment_type?, date_of_joining?, pan_number?, uan_number?, esi_number?, bank_account_no?, bank_ifsc?, pin?, password?}`. Login credentials are optional — an employee with neither is valid (e.g. warehouse staff with no system access). Gated by `hr.manage`. |
| `GET /hr/employees?status=&branch_id=`, `GET /hr/employees/{id}` | List/fetch, including assigned roles. Gated by `hr.manage`. |
| `PATCH /hr/employees/{id}` | Partial update (branch, designation, department, employment type, bank/statutory numbers, shift, role). Setting `date_of_exit` also flips `status` to `'inactive'` in the same statement. Gated by `hr.manage`. |
| `GET /hr/roles` | New — no `GET /roles` existed anywhere before this. Populates the employee-creation role picker. Gated by `hr.manage`. |
| `POST /hr/employees/{id}/salary-structure`, `GET .../salary-structure` | Versioned by `effective_from` — a raise never overwrites what an employee was actually paid before it. Gated by `payroll.manage`. |
| `POST/GET /hr/shifts` | Plain master list. Create gated by `hr.manage`; list open to any authenticated user. |
| `POST /hr/attendance/clock-in`/`clock-out` | Self-service — always the caller's own record (`claims.UserID`), never a body-supplied id. Idempotent clock-in; `409 ALREADY_CLOCKED_OUT` on a repeat clock-out; `409 CLOCK_IN_REQUIRED` clocking out without a clock-in. |
| `GET /hr/attendance?user_id=&month=` | Defaults to the caller's own record; another employee's requires `hr.manage`, checked in-handler. Every attendance read (including the clock-in/clock-out responses) includes `late_minutes`/`early_departure_minutes`, computed on read against the employee's *currently* assigned shift — never stored, so a later shift reassignment can't retroactively change what an old row reports (added 2026-09-24, cross-referencing `pos_frd_complete.md` §7's "Late/early tracking"). |
| `PATCH /hr/attendance/{id}` | HR correction (status) for a missed punch. Gated by `hr.manage`. |
| `GET/PATCH /hr/statutory-config` | One editable row per merchant (auto-created with disabled/zero defaults on first read). Gated by `payroll.manage`. |
| `POST/GET/PATCH /payroll/commission-rules` | Tiered, optionally category-scoped. Gated by `payroll.manage`. |
| `POST /payroll/commission/compute` | `{period_month, period_year}` — aggregates real finalized-order net sales per cashier per rule and applies the tier. Idempotent (overwrites, doesn't double-count). Gated by `payroll.manage`. |
| `POST /payroll/runs` | `{period_month, period_year}` — computes (or, while `draft`, recomputes) every eligible employee's payslip. `409 PAYROLL_RUN_FINALIZED` against an already-finalized period. Gated by `payroll.manage`. |
| `POST /payroll/runs/{id}/finalize` | Locks the run. Gated by `payroll.manage`. |
| `GET /payroll/runs`, `GET /payroll/runs/{id}` | List/fetch (the latter includes every payslip). Gated by `payroll.manage`. |
| `GET /payroll/runs/{id}/challan` | Sums PF/ESI/PT/TDS/LWF payable across a run's payslips — the number for a real challan, not a portal submission. Also splits the employer's PF total into `pf_employer_eps`/`pf_employer_epf` (8.33%/3.67% of the standard 12%, a real EPFO challan needs this filed separately — added 2026-09-24). Gated by `payroll.manage`. |
| `GET /payroll/employees/{id}/payslips` | Self-service unless the caller has `payroll.manage`, checked in-handler (same shape as `GET /hr/attendance`'s self-vs-other gate). |

New error codes: `EMPLOYEE_CODE_EXISTS` (409), `CLOCK_IN_REQUIRED` (409), `ALREADY_CLOCKED_OUT` (409), `PAYROLL_RUN_FINALIZED` (409).

**UI, built in this same pass:** `erp-web-admin`'s `/hr/employees`, `/hr/shifts`, `/hr/statutory-config`, and `/payroll` screens. Verified with a real Playwright test (`e2e/hr-payroll.spec.ts`) that creates a shift and an employee, adds a salary structure, runs and finalizes payroll for a period, views the challan summary, and confirms a POS User is denied both `/hr/employees` and `/payroll`.

### 3.23 Phase 6 v1: reorder suggestions, recommendations, demand forecast & anomaly detection (`internal/ai`, closed 2026-09-25)

Four of `phased_roadmap.md`'s Phase 6 items (not the full 7 — NLP-BI, an AI copilot, and OCR are each a materially bigger, separate build needing a real LLM-API-vendor decision this pass doesn't make unilaterally, the same class of decision the e-invoicing GSP choice was — left as named, deliberate follow-ups, not half-built here; see the note at the end of this section for the vendor decision the user has since made for that follow-up work).

**None of the four is a trained model.** All are real math/SQL over this merchant's own already-posted transaction data — matching the roadmap's own "doesn't need deep ML to start" framing for the recommendation engine, extended here to the other three. No new tables: everything reads `stock_levels`/`sales_orders`/`sales_order_lines`/`sales_order_discounts`, already there since Phase 1.

| Method & Path | Purpose |
|---|---|
| `GET /ai/reorder-suggestions?branch_id=&velocity_window_days=&lead_time_days=` | Sales velocity (units/day, averaged over `velocity_window_days` of *finalized* orders — default 30) vs. a **caller-supplied** `lead_time_days` (default 7). This codebase has no per-product/per-supplier lead-time field (`suppliers`, migrations/006_purchase.sql, was never linked to a product — a real, separate gap this pass doesn't invent an answer for), so rather than pretend to know a number it doesn't, the endpoint asks for it explicitly. Surfaces only variants genuinely at risk — below `reorder_point` (itself only counted when `> 0`, the same "0 means never configured" convention `internal/inventory/sweeper.go`'s `RunLowStockSweeper` already uses) or projected to run out before the lead time elapses — with a suggested quantity that covers lead-time demand and lands back at the reorder point, not just zero. Open to any authenticated user, not permission-gated (informational, same tier as the existing Reports endpoints). |
| `GET /ai/recommendations/{variant_id}?limit=` | Market-basket "customers who bought this also bought…": for every other finalized order the source variant appeared in, counts how often each other variant appeared in that same order, ranked by count. `confidence` is the classic `P(B\|A)` market-basket metric (not lift, which would also divide by B's own baseline popularity — a real v2 worth adding once this is proven useful, not built speculatively now). Also open to any authenticated user — exactly the read a POS terminal would want at checkout as much as a back-office merchandiser would, exposing nothing beyond what `GET /products` already shows everyone. |
| `GET /ai/demand-forecast/{variant_id}?branch_id=&history_days=&horizon_days=` | Ordinary-least-squares linear trend fit over this variant's own daily sold-quantity history (finalized orders only, zero-filled via a `generate_series` date scaffold so days with no sales don't distort the regression's x-spacing), projected forward `horizon_days` (default 14, capped at 90). `confidence` is a heuristic on how many of the historical days actually had a sale — `"low"` under 5, `"moderate"` under 15, else `"adequate"` — deliberately never `"high"`, since this is a trend line over real data, not a real prediction interval. Open to any authenticated user, same informational tier as the two rows above. |
| `GET /ai/anomalies?branch_id=&days=` | Two independent z-score outlier checks against this merchant's own population in the window (never a hardcoded universal threshold): (1) individual manual discounts (`sales_order_discounts` where `type='manual'`) whose `value_percent` is a statistical outlier vs. every other manual discount in the window; (2) cashiers whose void rate (voided ÷ their total finalized-or-voided orders) is a statistical outlier vs. every other cashier's void rate in the window. Both require a minimum sample size (5 discounts / 3 orders-per-cashier) and a nonzero population `stddev` before computing a z-score at all, and both use `z > 2` as the "unusual" threshold — a "look at this," never a fraud verdict. Unlike the three rows above, gated behind the existing `audit.view` permission, since it surfaces per-employee behavior data that reorder suggestions and recommendations don't. |

**UI, built in this same pass (reorder suggestions & recommendations only):** `erp-web-admin`'s new `/ai-insights` screen — a reorder-suggestions table with branch/lead-time/window controls, and a product picker showing frequently-bought-together results with count and confidence. Demand forecast and anomaly detection have no admin UI yet — backend-only, live-verified via direct API calls; the UI + e2e coverage for these two is a follow-up, not yet built.

**Two real bugs found and fixed live, not just in review (reorder suggestions & recommendations):**
1. **A brand-new product with no stock anywhere was flagged as a reorder suggestion at *every* branch.** `POST /products` seeds a zero-`on_hand` `stock_levels` row per branch (§3.2), and a freshly-created product's `reorder_point` also defaults to 0 — so `available(0) <= reorder_point(0)` was trivially true everywhere before anyone had configured a real threshold. Fixed by requiring `reorder_point > 0` before treating a variant as below it, matching the convention `RunLowStockSweeper` already established for exactly this reason.
2. **The e2e test's own seed data starved a checkout** — 2 units of stock for 3 planned finalized orders meant the third order's add-line call failed with `STOCK_UNAVAILABLE` and never finalized, silently changing the recommendation math's expected `2/3` confidence into `2/2`. A test bug, not a product bug, but a real one: fixed by seeding exactly enough stock for the scenario the test claims to set up, and left as a documented reminder in the spec itself.

Verified live end to end against the real backend: created two real products, sold them together in two finalized orders and separately (with only the first) in a third; `GET /ai/recommendations/{bat}` correctly returned the second product with `co_occurrence_count: 2` against `source_order_count: 3` (~67% confidence, matching hand-calculated `2/3`); `GET /ai/reorder-suggestions` correctly flagged the first product once its reorder point was set above its (now fully sold-through) available stock, with a suggested quantity matching the reorder-point-plus-lead-time-demand formula by hand; a real Playwright test (`e2e/ai-insights.spec.ts`) drives both features against the live backend end to end, including the two live bugs above, both caught and fixed before this shipped rather than found later.

**Demand forecast and anomaly detection, live-verified separately against real seeded data:**

- **Forecast**: queried the merchant's own real sales history for its top-selling variant (13 units, all sold on a single real day) with `history_days=3`, so the zero-filled scaffold was small enough to hand-verify exactly: `xs=[0,1,2]`, `ys=[0,13,0]` gives OLS `slope=0, intercept=4.3333` by hand — the API returned `trend_per_day: "0.0000"`, `historical_daily_avg: "4.333"`, and a flat `"4.33"`/day forecast, an exact match. Confirmed `branch_id` filtering correctly isolates a branch that made the sale (non-zero forecast) from one that didn't (all-zero forecast) for the same variant. Confirmed a nonexistent `variant_id` returns a flat all-zero, `"low"`-confidence forecast with `200`, not a `500` — the LEFT JOIN scaffold degrades gracefully with no matching rows.
- **Anomalies — discount check**: seeded 7 real `sales_order_discounts` rows against real finalized orders (6 at 10%, 1 at 60%, `type='manual'`) directly verified via `psql` before and after, not left in the seed data. Hand-derived the expected z-score for this exact "n−1 tied, 1 outlier" shape (`z = (n−1)/√n` for n=7 → `6/√7 = 2.2678`) and the API returned `"z_score": "2.27"` — an exact match — while all 6 non-outlier discounts were correctly excluded. Deleted the synthetic rows afterward and confirmed the endpoint returned to `[]`.
- **Anomalies — void-rate check**: the seed data only has two cashiers with ≥3 qualifying orders, and algebraically a 2-point population's z-score under this formula can never exceed `1/√2 ≈ 0.707` regardless of the values — mathematically incapable of crossing the `z > 2` threshold, not a bug. Verified the underlying SQL arithmetic directly instead, against a synthetic 6-cashier VALUES list matching the "5 tied at 0%, 1 at 66.7%" shape: Postgres returned `z ≈ 2.041`, matching the same `(n−1)/√n` formula (`5/√6 = 2.0412`) exactly, confirming the query's `AVG`/`STDDEV` logic is correct even though the current seed data can't exercise it end-to-end through the live API.
- **Permission gate**: confirmed live that the POS User role gets `403 FORBIDDEN` (`"you don't have the audit.view permission"`) calling `/ai/anomalies`, while the same user gets `200` from `/ai/reorder-suggestions` — proving the `audit.view` gate is real and scoped only to the anomalies endpoint, not accidentally applied to the other three.

**Vendor decision for the three remaining Phase 6 items** (asked via the same "don't unilaterally pick a vendor" pattern as e-invoicing's GSP choice): the user first chose the **Anthropic Claude API**, then asked for **Ollama** (self-hosted, no data leaves the stack) to be supported too rather than committing to one vendor — resolved by building `internal/ai/llm` as an interface with two real implementations, selected per-deployment (see §3.24). OCR for purchase-invoice data entry remains **held off** per the user's earlier choice — still not built, and not part of this pass.

---

### 3.24 Phase 6 v1 continued: NLP-BI & AI Copilot (`internal/ai/llm`, `internal/ai/nlpbi.go`, `internal/ai/copilot.go`, closed 2026-09-25)

The two Phase 6 items that genuinely needed an LLM. Both go through one interface (`internal/ai/llm.Client`, a single `Complete(ctx, systemPrompt, userPrompt) (string, error)` method) with two real backends — `AnthropicClient` (the real Messages API, key from `ANTHROPIC_API_KEY`) and `OllamaClient` (a self-hosted server, see `docker-compose.yml`'s `ollama` service) — selected at startup via `LLM_PROVIDER=anthropic|ollama`. Empty/unset `LLM_PROVIDER` is "not configured," the same graceful-disable posture `OPENSEARCH_URL` already established: the service still starts, and only these two endpoints answer `503 LLM_UNAVAILABLE` until a provider is set.

**The hard constraint that shaped both features' design: the LLM never generates SQL and never sees a raw transaction row.**

| Method & Path | Purpose |
|---|---|
| `POST /ai/ask` | `{question}` → NLP-BI. Classifies the question into one of a fixed whitelist of report intents (`daily_sales`, `stock_summary`, `eod_cash`, `consolidated_sales`, `consolidated_stock`, or `unsupported`) plus parameters, in one `Complete` call whose system prompt lists only the intent schema and this tenant's own branches numbered 1..N (never a database row, and never a UUID the model has to transcribe — see the live bug below for why). The Go backend then independently re-validates every parameter before using it: the branch is resolved primarily by a deterministic, Go-side case-insensitive match of a real branch name against the raw question text, falling back to the model's numbered `branch_index` only when no name is literally present in the question (an out-of-range index resolves to "no branch," never a guess); a `date` is discarded unless it parses as a real `YYYY-MM-DD` (falls back to today); a `product_query` only resolves to a specific variant on an exact, unambiguous match (falls back to "all products," never guesses). The matched intent then calls the *exact same* `reports.Build*` function `GET /reports/*` already uses, inside the same tenant-scoped transaction — one refactor this pass made (extracting `BuildDailySales`/`BuildStockSummary`/`BuildEODCash`/`BuildConsolidatedSales`/`BuildConsolidatedStock` out of the existing HTTP handlers) so this is genuinely shared logic, not a second implementation that could drift. A second, best-effort `Complete` call turns the resulting numbers into a 1-3 sentence plain-English `answer`; if that call fails, the request still succeeds with real `data` and a deterministic `chart` spec (bar/stat, built in Go, not by the model), just without prose on top. Unrecognized questions get `422 AI_INTENT_UNRECOGNIZED` rather than the model guessing an intent; a branch-scoped intent named with no resolvable branch gets `422 AI_BRANCH_REQUIRED`. |
| `POST /ai/copilot/chat` | `{messages: [{role, content}, ...]}` → the AI Copilot, scoped to advisory chat only for v1 as agreed: it has no tool-calling or mutation capability of any kind, cannot place an order/change a price/adjust stock/call any endpoint, and its system prompt says so explicitly (told to redirect the user to the right screen instead of pretending to act). Stateless, matching this codebase's no-server-session philosophy — the client resends the whole transcript every call. Grounded in a small, real, tenant-scoped snapshot built fresh per request (today's consolidated sales total and order count via the same `BuildConsolidatedSales`, plus a count of stock lines at/below `reorder_point`) so its advice can reference today's actual numbers without ever being handed a raw data export. |

**`erp-web-admin`'s new `/ai-assistant` screen** (built this same pass): an "Ask AI" panel with example-question chips, a dependency-free CSS bar chart (this codebase has no charting library, and a handful of points doesn't justify adding one), and a raw-data `<details>` disclosure; and an AI Copilot chat panel, stateless like the API itself (the client resends the full transcript every turn). No e2e test yet — a real Playwright spec driving this against a live Ollama instance is a follow-up, not yet built.

**One real bug found and fixed live, exactly the kind this "verify before moving on" pattern exists to catch:** the first live test against a real, running `llama3.2:3b` (Ollama) asked "What were today's sales at MG Road?" against a real 3-branch tenant. The model consistently (reproduced 3 times identically) returned the branch id for **Koramangala**, not MG Road, despite the system prompt listing exact `id: name` pairs. Switching from `branch_id` (the model copies a UUID out of the list) to `branch_index` (the model returns a plain integer 1..N, Go indexes into the exact same ordered slice used to build the prompt) did **not** fully fix it: direct testing against the raw Ollama API showed the model correctly resolved branch 1 and branch 2 by name, but consistently returned index 2 (not 3) for the 3rd/last branch in the list, across repeated identical requests — a genuine small-model list-position limitation, not a prompt-formatting artifact. Root cause understood, actual fix: resolve the branch in Go first, by a plain case-insensitive substring match of a real branch name against the raw question text (deterministic, and this merchant's own branch names are exactly the ground truth being matched against) — `branch_index` is now only a fallback for phrasing that doesn't literally contain the branch's name. Re-verified live against all three of this tenant's branches (MG Road, Koramangala, E2E Branch BR87206), each in its own request: all three now resolve to the correct `branch_id` every time.

**Further live verification**, all against the real running stack (Ollama backend, `llama3.2:3b`): `consolidated_sales` and `consolidated_stock` (no branch needed) both returned correct, real, zero-order/real-stock data with an accurate natural-language `answer` narrating it; a genuinely unsupported question ("What is the capital of France?") correctly returned `422 AI_INTENT_UNRECOGNIZED` rather than the model guessing an intent; the Copilot's snapshot-grounded reply ("5 stock lines at or below reorder point") was checked directly against the database (`SELECT COUNT(*) FROM stock_levels WHERE reorder_point > 0 AND (on_hand - reserved) <= reorder_point` → `5`) and matched exactly; the Copilot correctly refused a direct request to place a purchase order, redirecting to the relevant screen instead of pretending to act; a 3-turn conversation confirmed the Copilot correctly used an earlier turn's stated fact ("0 orders finalized") in reasoning about a follow-up question, proving the stateless full-transcript-per-request design actually carries context forward. Both `LLM_UNAVAILABLE` (before `LLM_PROVIDER` was set) and `LLM_ERROR` (calling Ollama before the model had finished pulling — the real error, `model 'llama3.2:3b' not found`, surfaced cleanly as `502`, not a crash) were also confirmed live, not just reasoned about.

**Known limitation, honestly disclosed, not fixed this pass:** the Copilot's advice about *which screen to use* is sometimes inaccurate — in live testing it invented plausible-sounding but nonexistent navigation ("the Procurement tab," "Purchase Orders feature") that doesn't match this app's real sidebar (`app/(dashboard)/layout.tsx`'s `NAV` array has `Suppliers`, `Goods Receipt (GRN)`, `Purchase Bills`, `Purchase Returns` — no single "Procurement" or "Purchase Orders" screen). The numeric/business advice grounded in the injected snapshot was accurate every time tested; free-form claims about the app's own UI were not verified against real navigation data and shouldn't be trusted without checking. Giving the Copilot the real `NAV` structure (or a small fixed screen-name whitelist) as additional context is a natural follow-up, not done here.

---

### 3.25 Phase 7: Wholesale/B2B & Omnichannel (`internal/quotations`, `internal/pricing`'s price lists, `migrations/026_wholesale_b2b.sql`, closed 2026-09-25)

Scope confirmed with the user before writing any code (the same "don't unilaterally decide a big scope question" posture as the e-invoicing GSP choice and Phase 6's LLM vendor choice): a real customer-facing storefront is a whole separate application — a 5th repo alongside `erp-core-go`/`erp-business-py`/`erp-web-admin`/`erp-pos-flutter` — and explicitly **not** built this pass. What *is* built is everything that would otherwise block it later: formal B2B quotations, wholesale price lists at scale, and a channel-agnostic backend an "online" channel can create real orders through without a parallel inventory system.

| Method & Path | Purpose |
|---|---|
| `POST /pricing/price-lists`, `GET /pricing/price-lists`, `GET /pricing/price-lists/{id}` | A price list is a named set of per-variant override prices. Reads open to any authenticated user (a sales rep building a quote needs to see wholesale prices); create gated behind `pricing.manage`. |
| `PUT /pricing/price-lists/{id}/items/{variant_id}`, `DELETE .../items/{variant_id}` | Upsert/remove one variant's price on a list. Both `pricing.manage`. |
| `DELETE /pricing/price-lists/{id}` | Refuses `409 PRICE_LIST_IN_USE` if any customer is currently assigned to it — same "don't silently strand a dependent record" reasoning as `rbac.DeleteRole`'s `ROLE_IN_USE`. |
| `PATCH /customers/{id}` (extended) | `price_list_id`: omitted leaves the assignment untouched, `""` clears it back to plain retail, any other value assigns that list. |
| `POST /quotations` | Builds a whole quote in one request (not incremental line-by-line like a POS cart — a quote is a document you draft and send, never a live checkout session, and never reserves stock). Each line's price resolves via `internal/pricing.ResolvePrice` unless explicitly overridden. |
| `GET /quotations`, `GET /quotations/{id}` | List (filterable by `customer_id`/`status`/`branch_id`) and detail. |
| `POST /quotations/{id}/send`, `.../accept`, `.../reject` | Plain conditional status transitions: `draft`→`sent`→`accepted`\|`rejected`. |
| `POST /quotations/{id}/convert` | The one place a quotation becomes a real, stock-reserving `sales_order` — refuses `409 QUOTATION_NOT_ACCEPTED` outside the `accepted` status. Opens a cart and adds every line through `internal/sales`' own exported `CreateCart`/`AddLineToCart` functions (extracted from `CreateOrder`/`AddLine` this pass specifically so this call reuses the *exact* pipeline a walk-in POS sale uses) — no separate "B2B order" table, no parallel stock-reservation path. Idempotent via the same `idempotency_key` mechanism every cart uses (`"quotation:"+quotationID`). |
| `DELETE /quotations/{id}` | Only while still `draft` — refuses `409 QUOTATION_NOT_DRAFT` otherwise. Found missing during a completeness audit: without it, a quote created by mistake had no way to be removed for up to 30 days (the default `valid_until`), since `reject` only applies from `sent` and the expiry sweeper ignores anything not yet past its validity date. Once sent, the customer may already know about it — `reject` is the correct next step, a real recorded outcome, not silent deletion. |

**`internal/pricing.ResolvePrice(ctx, tx, customerID, variantID)`** is the one and only place a wholesale price is computed — called from both `internal/sales`' `AddLineToCart` and `internal/quotations`' line creation, so a wholesale customer's price is never computed two different ways in two different code paths. Resolution: if the customer has a `price_list_id` assigned and that list has an explicit price for the variant, use it; otherwise plain `product_variants.selling_price` — never a third silent option.

**Channel-agnostic backend:** `pos_terminals`/`sales_orders` both gained a `channel` (`pos`|`online`) column, stamped server-side from the terminal used to create the order — never a client-supplied field. Every branch (existing, via a migration backfill; new, via `internal/branches.CreateBranch`) gets a virtual "Online Storefront" terminal so a future storefront has a real `pos_terminal_id` to satisfy `sales_orders`' existing `NOT NULL` FK without relaxing that constraint.

**Two real bugs found and fixed live, not just in review:**
1. **A converted quotation's line priced at retail, not wholesale.** The first live test converted a quote for a customer with a wholesale price list assigned — the resulting order's line showed `unit_price: "699.00"` (retail) instead of the quote's own `"500.00"` (wholesale). Root cause: `ConvertQuotation` opened the cart via `CreateCart` without passing the quotation's `customer_id`, so the new `sales_orders` row had `customer_id = NULL`; `AddLineToCart` then resolved price against that (non-existent) customer and fell back to retail. Fixed by adding a `customerID` parameter to `CreateCart` itself (empty string for an anonymous POS cart, the quotation's own customer for a conversion) — re-verified live: the same conversion now correctly produces `unit_price: "500.00"`, and the resulting order's `customer_id` is correctly set for downstream credit/receivables checks too (confirmed live: a `credit`-method checkout on the converted order correctly hit the existing `409 CREDIT_LIMIT_EXCEEDED` guard, proving the converted order goes through every check a normal order does).
2. **The browser couldn't call the new `PUT /pricing/price-lists/{id}/items/{variant_id}` endpoint at all** — a live UI test failed with a browser console error: `Access to fetch ... blocked by CORS policy: Method PUT is not allowed by Access-Control-Allow-Methods in preflight response`. `internal/httpserver/cors.go`'s `Access-Control-Allow-Methods` header was a hardcoded list (`GET, POST, PATCH, DELETE, OPTIONS`) that simply never included `PUT`, because no endpoint in this codebase had ever used it before this pass. Fixed by adding `PUT` to that list; re-verified live via the real browser UI (Playwright, not just curl) that the request now succeeds end to end.

**Live-verified end to end** against the real running backend: created a wholesale price list, set an override price for a variant (retail ₹699 → wholesale ₹500), assigned a B2B customer to it, confirmed a POS cart line for that customer resolved ₹500 automatically; created a quotation for the same customer (line price auto-resolved to ₹500 with no explicit override), walked it through `send`→`accept`→`convert`→`checkout` to a real `finalized` sale with the correct wholesale price and `customer_id` preserved throughout; confirmed `convert` correctly refuses a `draft`/`rejected` quote (`409 QUOTATION_NOT_ACCEPTED`) and correctly surfaces `409 STOCK_UNAVAILABLE` (not a silent failure) when a quote's quantity exceeds real available stock, with the quotation's own status confirmed unchanged and no phantom stock reservation left behind after that failure (real transaction-rollback atomicity, not just assumed); confirmed `channel` is stamped `pos` for a normal till and `online` for the per-branch virtual terminal; confirmed clearing a customer's `price_list_id` (`""`) reverts them to retail pricing; confirmed the quotation-expiry sweeper's exact SQL correctly expires only past-due `draft`/`sent`/`accepted` rows, leaving already-`rejected`/`converted` rows untouched; confirmed `DELETE /pricing/price-lists/{id}` refuses with `409 PRICE_LIST_IN_USE` while a customer is still assigned. `erp-web-admin`'s new `/pricing/price-lists` and `/quotations` screens (plus a price-list-assignment control added to the existing customer detail page) were driven end to end through a real browser (Playwright), including both live bugs above being caught and fixed before this shipped. The full existing regression suite (customers, pricing, reports, multi-branch, credit, products, promotions, search, ai-insights, rbac — 10 specs) was re-run afterward and passes clean.

**First completeness audit pass (same day):** two real gaps found and closed. (1) `channel` was written to `sales_orders` but never read back — `GET`/`POST` responses on every order endpoint (`CreateCart`, `loadOrder`, `recalcOrderTotals`, and therefore `AddLine`/`DeleteLine`/`Checkout`/`GetOrder`) now include it, verified live (`"channel":"pos"` on a till-created cart). (2) `POST /customers` couldn't set `price_list_id` at creation — only `PATCH` could, forcing a second call for every new wholesale customer; added the same `price_list_id` field there, verified live. `e2e/price-lists.spec.ts` and `e2e/quotations.spec.ts` were promoted from a throwaway smoke pass to real, permanent specs — full lifecycle through the actual browser UI, passing alongside the existing 10-spec regression suite (12/12).

**Second completeness audit pass (next day, prompted by an explicit "make sure every deliverable is done" request):** two more real gaps found, both the same shape — a backend capability existed but nothing (API or UI) could reach part of it. (1) **`DeleteQuotation` didn't exist at all.** A quote created by mistake had no way to be removed for up to 30 days (the default `valid_until`) — `reject` only applies from `sent`, and the expiry sweeper ignores anything not yet past its validity date. Added `DELETE /quotations/{id}`, restricted to `draft` (`409 QUOTATION_NOT_DRAFT` otherwise), wired into the UI with a Delete button next to Send on a draft quote. (2) **`DELETE /pricing/price-lists/{id}` existed in the backend since the first pass but the admin UI never exposed a way to call it** — only individual item removal had a button. Added a Delete button per list row, surfacing the existing `409 PRICE_LIST_IN_USE` refusal in the UI (verified live: refused while a customer is assigned, succeeds once unassigned). Both fixes got new e2e coverage in the same two spec files — `quotations.spec.ts` now covers delete-while-draft, and `price-lists.spec.ts` now covers both the in-use refusal and the successful delete, all through the real browser. Two real bugs in the test-writing itself were also caught and fixed in the same pass: a `page.goto` inside the new delete step was resetting the page's `selected` quotation state, breaking the later send/accept/convert steps (fixed by reordering the delete step to run before the main quote is ever opened); and a strict-mode locator collision between the transient toast and the persistent detail-card message on convert (fixed by scoping the assertion to `page.getByRole("main")`). Full suite re-passes 12/12 afterward.

**Deliberately deferred, named rather than silently dropped** (matching `migrations/009_pricing.sql`'s own header, which named this exact follow-up two phases ago): scheduled future-dated price changes and dynamic/time-based pricing, and editing a draft quotation's lines after creation (a quote is built whole in one request — revising one means creating a new one for now). None of the three is needed to satisfy this phase's actual Definition of Done ("the same catalog and stock serve both a walk-in retail customer and a B2B wholesale order without double-entry") — all are real, valuable, separate builds.

---

### 3.26 Phase 8: Vertical Expansion (`internal/catalog/attributes.go`, `migrations/027_vertical_expansion.sql`, closed 2026-09-26)

Phase 8 is framed differently from every phase before it: "ongoing, per new industry," with five candidate verticals (grocery, pharmacy, apparel, jewelry/steel/chemicals/electronics) each needing genuinely different work, no single Definition of Done. Rather than a shallow pass across all five, the user picked one group explicitly — Jewelry/Steel/Chemicals/Electronics' shared "attribute-set configuration" approach — plus configuring Sports, this merchant's own real vertical, instead of only a synthetic example.

**This closes an existing gap rather than inventing new schema.** `attributes`/`attribute_values` (a name + input_type + controlled value list) have existed since `migrations/001_schema.sql` — Phase 1 — with a comment showing the intent (`product_variants.attribute_combo`'s `{"Size":"M","Color":"Red"}` example) squarely aimed at this roadmap item. But no Go code had ever read or written either table: `CreateProduct` accepted `attribute_combo` as a completely free-form JSON map with zero validation since Phase 1, meaning two variants could disagree on representation for what's meant to be the same attribute ("M" vs "Medium") and nothing would catch it. The one piece genuinely missing — a real, buildable gap, not a restatement of what already existed — was a way to say *which* attributes apply to a given category, and whether each is required: the actual "attribute-set configuration" a new vertical needs.

| Method & Path | Purpose |
|---|---|
| `GET/POST /attributes` | The attribute master list (name + `input_type`: `select`/`text`/`number`). Read open to any authenticated user; create gated `catalog.manage`, same tier as categories/brands/tax-slabs. |
| `POST /attributes/{id}/values`, `DELETE .../values/{value_id}` | The controlled option list for a `select`-type attribute (e.g. Purity: 18K/22K/24K). `catalog.manage`. |
| `GET/POST /categories/{id}/attributes`, `DELETE .../attributes/{attribute_id}` | The actual attribute-set assignment: which attributes apply to this category, whether each is `required`, and an optional display `unit` (e.g. "grams", "GB") — display-only, not enforced. `POST` is an upsert (add, or edit required/unit/sort_order for one already in the set). |

**`validateAttributeCombo`** (`attributes.go`) is the enforcement point, called once per variant inside `CreateProduct`'s existing transaction: a product with no category, or a category with no declared attribute set, is a no-op — fully backward compatible, permissive by default exactly like Phase 1's original behavior. Once a category *does* declare a set: a missing `required` attribute is `400 ATTRIBUTE_REQUIRED`; a `select`-type value not in that attribute's controlled list, or a `number`-type value that doesn't parse as numeric, is `400 ATTRIBUTE_INVALID_VALUE`. `erp-web-admin`'s new `/attributes` screen is the actual vertical-onboarding tool (define an attribute, add its values, assign it to a category); the existing New Product screen now fetches the selected category's attribute set and renders real form fields (a `<Select>` for `select`-type, typed `<Input>`s otherwise) instead of nothing at all — Phase 1's New Product page never had any `attribute_combo` input.

**Live-verified end to end against the real backend, across three genuinely independent verticals** (proving this is actually generic, not one hardcoded case): **Jewelry** — Purity (`select`, required, 18K/22K/24K) and Weight (`number`, required, unit "grams") on a new Jewelry category; confirmed a variant missing Weight gets `400 ATTRIBUTE_REQUIRED`, an out-of-list Purity value ("99K") gets `400 ATTRIBUTE_INVALID_VALUE`, a non-numeric Weight ("heavy") gets `400 ATTRIBUTE_INVALID_VALUE`, and a fully valid combo (`Purity: "22K", Weight: 5.5`) succeeds with `201`. **Electronics** — RAM (`select`, required, 4GB/8GB/16GB) on a new Electronics category, confirmed independently working with no shared code path assumptions leaking from Jewelry. **Sports** — Material (`select`, *optional*, English/Kashmir Willow/Leather/Rubber) attached to the real, pre-existing `Cricket` category from this merchant's own seed data (not a synthetic one): confirmed a new product with a valid Material value succeeds, and — the optional-vs-required distinction, deliberately demonstrated here rather than only the required case — a new product with *no* Material at all also succeeds, since Cricket's set doesn't require it. `catalog.manage` permission gate confirmed live: a POS User gets `200` reading `/attributes`, `403` attempting to create one.

**A real bug found and fixed during this same pass, self-inflicted by live verification itself:** the throwaway Jewelry/Electronics/Sports test products created above (via `curl`, without a `cost_price`) defaulted to `cost_price: 0` and, being alphabetically early names ("Basic Cricket Ball," "Gold Ring"), started sorting before the real seed catalog in `GET /products` (`ORDER BY p.name`) — which broke `e2e/pricing.spec.ts`'s "edit the first row" assumption, since a variant with `cost_price: 0` can never trigger the negative-margin block the test depends on. Root-caused via direct DB inspection (not by guessing), fixed by deleting the throwaway products (in FK-dependency order: `price_history` → `stock_levels` → `products`, discovering along the way that `psql -c` with multiple semicolon-separated statements runs as one implicit all-or-nothing transaction — an earlier cleanup attempt's "successful" `DELETE 44` was silently rolled back by a later statement's failure in the same invocation, not actually persisted, a real gotcha worth remembering for any future live-data cleanup in this environment). Re-verified `pricing.spec.ts` passes again afterward, and the full regression suite (13 specs, including the new `attributes.spec.ts`) passes 13/13.

**erp-web-admin's new `/attributes` screen and the New Product screen's dynamic fields** were driven end to end through a real browser (Playwright, `e2e/attributes.spec.ts`): defined a select attribute with two controlled values, assigned it to a category as required, confirmed New Product renders it as a real dropdown (not free text) and genuinely refuses submission with the server's `ATTRIBUTE_REQUIRED` message surfaced in the UI until the field is filled.

**Not built in this same pass** (the user asked explicitly to proceed with them immediately afterward — see §3.27): Grocery/FMCG (batch/lot + expiry tracking, weighing-scale integration, FIFO valuation), Pharmacy (prescription linkage, regulatory reporting), and Apparel's seasonal/collection catalog features.

---

### 3.27 Phase 8 continued: Grocery/FMCG, Pharmacy, and Apparel (`migrations/028_apparel.sql`, `029_grocery.sql`, `030_pharmacy.sql`, closed 2026-09-26)

The remaining three of the roadmap's five listed verticals, done in dependency order — Apparel first (quickest, no dependency), then Grocery/FMCG (the batch/expiry infrastructure Pharmacy needs), then Pharmacy (builds on Grocery's batches).

**The one constraint that shaped Grocery/FMCG's whole design, stated up front:** CLAUDE.md flags `internal/sales/reservation.go`'s optimistic-locked `stock_levels.version` mechanism as sensitive and not to be replaced without a real reason. Every batch-tracking piece here is an *additive* layer that runs alongside it, never a replacement — `stock_levels.on_hand`/`reserved`/`version` stays the one unchanged authority for "is there enough stock"; the new `stock_batches` table only decides *which* batch a sale draws from (oldest-expiry-first — the actual FIFO valuation this phase asks for), active only for a variant that opts in via `product_variants.track_batch`.

#### Apparel

| Method & Path | Purpose |
|---|---|
| `GET/POST /collections` | A named product grouping (e.g. "Monsoon Drop 2026") with a freeform `season` field — the one genuinely missing piece once Phase 1's variant matrix and Phase 8's attribute-set mechanism already covered Size/Color. Read open, create `catalog.manage`. |
| `POST /products` (extended) | Accepts `collection_id`; `GET /products?collection_id=` filters by it. |

Live-verified: created a collection, tagged a product with it, confirmed the filter returns exactly that product and nothing else.

#### Grocery/FMCG

| Method & Path | Purpose |
|---|---|
| `POST /products` (extended) | A variant's `track_batch: true` opts it into batch/lot + expiry tracking; `plu_code` (optional) is its weighing-scale short code. |
| `POST /purchase/grn/{id}/lines` (extended) | Accepts `batch_no`/`expiry_date` — refuses `400 BATCH_REQUIRED` if the variant is batch-tracked and `batch_no` is omitted. This is the real point of origin for batch data: a supplier delivery note actually has it, unlike a manual stock adjustment. |
| `POST /purchase/grn/{id}/complete` (extended) | Creates/tops up a `stock_batches` row per line via `inventory.ReceiveBatch`, alongside its existing `stock_levels`/Weighted-Average-Cost update — unchanged for everything else. |
| `GET /inventory/expiring-batches?branch_id=&days=` | Every non-exhausted batch expiring within the window, soonest first — including already-expired ones (not hidden once the deadline passes, which is exactly what "stricter expiry compliance" needs surfaced). |
| `GET /products/barcode/{code}` (extended) | Also decodes a weighing-scale barcode (13 digits, prefix `21`, 5-digit PLU, 5-digit weight-in-grams, real EAN-13 check digit) — returns `computed_weight_kg` so the POS client adds that exact weight as the cart line's quantity, letting `pricing.ResolvePrice`'s existing per-unit price do the rest with no special-case pricing logic needed. |

`internal/inventory.AllocateBatchesFIFO` is the enforcement point, called from `AddLineToCart` right after `reserveStock` succeeds (which only confirms `stock_levels`' total is enough, not that any of it is real, unexpired, batch-attributed stock): it greedily allocates across non-expired batches oldest-expiry-first, and if it can't cover the full quantity, releases the reservation just taken and returns `409 STOCK_EXPIRED` rather than leaving a dangling reservation. `sales_order_line_batches` records which batch(es) fulfilled each line (audit trail for recalls); `DeleteLine` and the existing 15-minute reservation-expiry sweeper both restore batch quantity on top of their existing `stock_levels` restoration.

**Disclosed scope limit — closed 2026-10-04, see §3.27a:** once `track_batch=true`, all stock for that variant was expected to arrive via GRN with batch info — manual inventory adjustments, reconciliation, and purchase returns were not batch-aware (they moved `stock_levels.on_hand` correctly but never touched `stock_batches`), so mixing those paths with a batch-tracked variant could desync the two.

**Two real bugs found and fixed live:**
1. **The 15-minute reservation-expiry sweeper never restored batch quantity.** `DeleteLine` correctly reversed a batch allocation, but a reservation that instead expired away (cashier walked off, never explicitly removed the line) only released `stock_levels.reserved` — the batch's `quantity_remaining` stayed permanently decremented, a real stock leak. Found by deliberately forcing a reservation to expire and checking the batch afterward, not by code review alone. Fixed by giving the sweeper the same `(sales_order_id, variant_id, quantity)` reverse-lookup `DeleteLine` already uses to find the line a reservation belonged to, then calling the same `ReleaseLineBatchAllocations`. Re-verified live: forced expiry, watched the sweeper's next tick restore the batch exactly.
2. **The weighing-scale barcode prefix collided with this codebase's own auto-generated catalog barcodes.** `internalUsePrefix = "20"` (`ean13.go`, for products with no real supplier barcode) sits inside GS1's reserved 20-29 in-store-use range — the same range the weighing-scale format's original single-digit `"2"` prefix used. Since any code `buildEAN13` generates necessarily has a valid EAN-13 check digit by construction, *every* auto-generated barcode satisfied the weighing-scale check too, misreading an ordinary catalog barcode as a weight-embedded PLU code and failing lookup with a confusing "no product matches this barcode." Found live via a real Playwright test driving the actual GRN screen (an auto-generated barcode genuinely used in that flow), not by inspecting the format on paper. Fixed by narrowing the weighing-scale prefix to `"21"` — a distinct sub-block of the same reserved range, leaving `"20"` to auto-generated codes. Re-verified both paths live afterward: the same previously-colliding code now resolves as an ordinary catalog barcode, and a freshly-computed `"21..."` code correctly decodes its PLU and weight.

**Live-verified end to end:** created a batch-tracked milk variant; received two batches (5 units expiring 2026-09-30, 8 units expiring 2026-10-15) via GRN; sold 6 units and confirmed the FIFO split (5 from the sooner batch, 1 from the later) exactly, with the audit-trail join table recording it; confirmed `DeleteLine` fully restores both batches; force-expired the batch soonest to expire and confirmed a sale correctly skips it, drawing only from the valid one; confirmed requesting more than the remaining unexpired stock refuses cleanly with `409 STOCK_EXPIRED` and no partial batch decrement (verified by re-reading `quantity_remaining` afterward); confirmed the weighing-scale barcode decode end to end with a hand-computed EAN-13 check digit.

#### Pharmacy

"Stricter expiry compliance" is a genuinely generic policy knob, not a pharmacy-specific branch anywhere in `internal/sales`/`internal/inventory`: `categories.min_shelf_life_days` lets *any* category refuse a batch that isn't literally expired but is within some buffer of it — `AllocateBatchesFIFO` takes it as a plain parameter. Pharmacy is simply the vertical that sets it high (e.g. 30 days) for schedule-drug categories; drug scheduling itself (OTC/Schedule H/Schedule H1/Narcotic) is *not* new schema either — it reuses the attribute-set mechanism from earlier in Phase 8 (a "Drug Schedule" `select`-type attribute assigned to a Pharmacy category).

| Method & Path | Purpose |
|---|---|
| `POST/GET /prescriptions` | A real record (doctor name/registration number, notes) for a customer. Open to any authenticated user — evidence a cashier collects at the counter, not a privileged action. |
| `POST /sales/orders/{id}/prescription` | Attaches one to an order — same not-restricted-to-cart-status shape as `AttachCustomer`. |
| `POST /sales/orders/{id}/checkout` (extended) | Refuses `409 PRESCRIPTION_REQUIRED` if any line's variant declares a `attribute_combo->>'Drug Schedule'` value other than `"OTC"` and the order has no prescription attached. A disclosed convention (the enforcement keys off an attribute literally named "Drug Schedule"), not a general checkout-policy engine. |
| `GET /reports/schedule-drug-sales?branch_id=&date=` | Real report over already-posted transaction data (which finalized lines sold a scheduled drug, with the prescription reference if any) — **honestly scoped as internal audit visibility, not a government e-filing/API integration to a state drug-control authority**, which is a real, separate, much bigger compliance project this doesn't pretend to replace. Gated `audit.view`, same tier as the anomaly-detection endpoint, since it exposes per-sale compliance data. |

**Live-verified end to end:** configured a Pharmacy category with `min_shelf_life_days=30` and a required "Drug Schedule" attribute; received a Schedule H drug batch expiring in 20 days and confirmed a sale correctly refuses it (`409 STOCK_EXPIRED`) — the same batch a Grocery category would have happily sold, since it isn't literally expired; received a second batch expiring in 90 days and confirmed the sale succeeds; confirmed checkout refuses `409 PRESCRIPTION_REQUIRED` with no prescription attached, then succeeds once one is recorded (through the real Prescriptions screen) and attached; confirmed an OTC-classified item in the same category checks out with no prescription needed at all, proving the mechanism is genuinely selective; confirmed the schedule-drug sales report reflects the finalized sale with its prescription reference; confirmed the `audit.view` permission gate denies a POS User.

**A real bug found and fixed in the test-authoring itself, same shape as Phase 7's own audit:** accumulated `curl`/Playwright test-run debris (many real "E2E ..." products created across this session's Grocery/Apparel/Price-List verification) grew the catalog past `GET /products`' default `limit=50`, alphabetically pushing a brand-new test product off the Pricing screen's first page and failing `e2e/products.spec.ts` — a pre-existing structural fragility (unbounded reliance on default pagination) that simply hadn't surfaced before this session's test volume. Root-caused via direct DB inspection of exactly which products were crowding the top 50, not by guessing; fixed durably by having the Pricing screen request `limit=200` (the backend's own cap) instead of the default, alongside cleaning up the specific accumulated debris. Full 16-spec regression suite (10 pre-existing + Phase 6's `ai-insights` + Phase 7's `price-lists`/`quotations` + this pass's `apparel`/`grocery`/`pharmacy`/`attributes`) passes 16/16 afterward.

**Deliberately not built, matching each vertical's own roadmap scope, not an oversight:** a real government e-filing integration for scheduled-drug sales (Pharmacy); merchant-configurable weighing-scale barcode format (currently one fixed, disclosed convention); apparel-specific markdown/season-lifecycle automation beyond the plain collection tag itself. (Manual-adjustment/reconciliation/purchase-return batch-awareness was on this list too — closed in §3.27a.)

---

### 3.27a Phase 8 completion: every stock path is batch-aware (`migrations/034_batch_aware_stock_paths.sql`, closed 2026-10-04)

A "make sure Phase 8 is actually complete" audit found the disclosed Grocery/FMCG scope limit above was wider than disclosed, and that one part of it was a real compliance bug, not just drift. Every write to `stock_levels.on_hand` across `internal/` was enumerated; besides the three disclosed paths, **branch transfers** (dispatch and receive), **voiding a finalized sale**, and **offline-synced sales** also moved `on_hand` without touching `stock_batches`. And **`PATCH /sales/orders/{id}/lines/{line_id}`** reserved the extra quantity on an increase *without running batch allocation at all*: add 1 unit of a batch-tracked drug, raise the quantity to 10, and 9 units sold with no expiry or `min_shelf_life_days` check. That one is the bug; the rest is drift that fails closed (untracked stock is refused at sale time) but leaves the batch ledger unable to say what's really on the shelf.

**Mechanism** (`internal/inventory/batches.go`) — still purely additive; `stock_levels`' optimistic-locked `version` path (`internal/sales/reservation.go`) is untouched:

- `DrainBatches` removes stock from a named batch (or `409 BATCH_INSUFFICIENT`), or, unnamed, best-effort in one of two orders: **`DrainExpiredFirst`** for write-offs, count shortfalls and supplier returns (expired stock is what physically gets binned or sent back), **`DrainSellableFirst`** for transfers and offline sales (goods that moved were sellable ones, FEFO). Best-effort means clamped at what batches hold: `on_hand` stays the authority, and any shortfall comes out of the untracked remainder that `AllocateBatchesFIFO` already refuses to sell.
- Stock *added* to a batch-tracked variant must say which batch: `400 BATCH_REQUIRED` on a positive adjustment, or a count above system quantity, without `batch_no` (optional `expiry_date` creates the batch; cost = the variant's current `cost_price`) — the same rule GRN already enforced.
- New `stock_batch_movements` ledger: every non-sale batch change (adjustment, reconciliation, purchase return, transfer out/in, void, offline sale) with its reference id — recall traceability beyond sales, and the mechanism transfers use to carry batches across branches.

| Path | Now does |
|---|---|
| `POST /inventory/adjustments` | Accepts `batch_no`/`expiry_date`. Positive delta → into that batch (required); negative → that batch, or expired-first. Audit log `after` carries `batch_no`. |
| `POST /inventory/reconciliation` | Per count line `batch_no`/`expiry_date`, same rule by the sign of the variance. |
| `POST /purchase/returns` | Per line optional `batch_no` (stored on the new `purchase_return_lines.batch_no`); omitted → expired-first. |
| `POST /branch-transfers/{id}/dispatch` → `/complete` | Dispatch drains sellable-first and logs `transfer_out` per transfer line; complete rebuilds the *same* `batch_no`/`expiry_date`/`cost_price` at the destination. A transit shortfall comes off the latest-expiry batch; anything received above what was sent has no known batch and stays untracked (unsellable until attributed via an adjustment — fail closed, not guessed). |
| `POST /sales/orders/{id}/void` | Units go back to the batches they were sold from; the `sales_order_line_batches` rows are kept (the sale happened and was reversed), the reversal is a `void` movement. |
| `POST /sync/push` | Offline sale draws sellable-first, never refuses (§3.5's rule), and records `sales_order_line_batches` like an online sale so a later void restores the right batches. |
| `PATCH /sales/orders/{id}/lines/{line_id}` | Increase → `AllocateBatchesFIFO` with the category's `min_shelf_life_days`, `409 STOCK_EXPIRED` + reservation released on failure; decrease → `ReleaseLineBatchQuantity` gives back the latest-expiry allocation first, so the line keeps its oldest stock. |
| `GET /products` | Each variant now carries `track_batch`, so stock screens can show batch fields only where they apply. |

**erp-web-admin:** Inventory (manual adjustment), Inventory Reconciliation (per-line batch column) and New Purchase Return gained batch fields — shown only for batch-tracked variants on the first two, with submit disabled while a required batch number is missing.

**Live-verified** against the real API (running as `erp_app`, so RLS on the new table is exercised) and database — 37 checks, including the invariant `sum(stock_batches.quantity_remaining) == on_hand − reserved` re-checked at both branches after every step: GRN two batches → `PATCH` 1→9 refused `STOCK_EXPIRED` with batches/reservation untouched, 1→3 and 3→2 move exactly the delta, delete restores; adjustment −2 writes off the expired batch, +4 without `batch_no` refused with `on_hand` rolled back, +4 into a new batch C carries variant cost and expiry, −10 from C refused `BATCH_INSUFFICIENT`; purchase return of a named batch records it; reconciliation above system without a batch refused, 12→10 drains soonest-expiry; transfer of 7 drains sellable-first, receiving 6 rebuilds batch B at the destination with the same expiry/cost; sale + void restores the batch and keeps the allocation; offline sync draws and records, and an idempotent replay doesn't draw twice.

**Related e2e specs** (`inventory`, `inventory-reconciliation`, `grocery`, `pharmacy`, `multi-branch`, …) were re-run against the rebuilt API on the developer's local database; every failure traced to that environment, not this change: the seed users' test password/PIN (`9999`, `1234`) differ in that database (the resulting failed logins also tripped the account lockout), accumulated `E2E Grocery Item` debris makes `grocery.spec.ts`'s `E2E-A` row match twice, and `pharmacy.spec.ts` computes "today" in UTC (`toISOString()`), so between 00:00 and 05:30 IST it queries the schedule-drug report for yesterday — a pre-existing test bug. The pharmacy batch path itself (short-shelf-life batch refused, 90-day batch sold, checkout finalized) passed.

New error code: `BATCH_INSUFFICIENT` (409); `BATCH_REQUIRED` and `STOCK_EXPIRED` extended to more endpoints (see the error table above).

---

### 3.28 POS Hold & Recall, and barcode manual-entry/generate visibility on the product list (`internal/sales/hold.go`, `migrations/031_hold_recall.sql`, closed 2026-09-27)

**Hold & Recall.** A cashier can park an in-progress cart to serve someone else and come back to it — a new `sales_orders.status = 'held'`, distinct from `'cart'` so every existing cart-editing endpoint (`AddLine`/`DeleteLine`/`Checkout`, all gated on `status = 'cart'`) automatically refuses a held order without any change to their own logic.

- `POST /sales/orders/{id}/hold` (optional `{note}`) — refuses `400 INVALID_REQUEST` on an empty cart (nothing to come back to) and `409 ORDER_NOT_EDITABLE` if not currently a cart. Extends every active reservation this order holds out to `HOLD_DURATION_MINUTES` (env-configured, default 120) from now — **deliberately separate from, and longer than, the FRD's 15-minute abandoned-cart window**, since a hold is an explicit cashier action, not idle abandonment. The existing per-minute sweeper (`internal/sales/sweeper.go`) needed zero changes: it already just acts on whatever `expires_at` it finds.
- `POST /sales/orders/{id}/recall` — refuses `409 ORDER_NOT_HELD` if not currently held. Re-validates every line: if its reservation is still `active`, nothing to do; if not (the hold outlived its extension, or — Phase 8 — a batch-tracked line's allocation was reclaimed along with it), re-reserves and re-allocates it fresh via `reacquireLineStock`, a small function that mirrors `AddLineToCart`'s reserve-then-batch-allocate sequence exactly but against an already-existing line, so `AddLineToCart`'s own already-verified path was never touched. A line that genuinely can't get its stock back is **never silently dropped or forced through** — it comes back in the response's `unavailable_lines` (line/variant id + reason) so the cashier decides whether to remove or adjust it before checkout, the same "fail closed, tell the truth" convention `STOCK_EXPIRED` already uses elsewhere in this codebase.
- `GET /sales/orders/held?branch_id=` — the recall screen's list (order number, held-at, note, line count, grand total).

**A real correctness gap this closed, not introduced by Hold/Recall itself:** tracing `Checkout`, it only ever consumed reservations with `status = 'active'` — it never checked that *every* line still had one covering it. Before this pass that was a narrow, rare race (a reservation lapsing in the handful of seconds between add-line and checkout); Hold/Recall turns "a cart sits open far longer than 15 minutes" into routine, everyday behavior, which would have made this a routine way to finalize a sale without decrementing stock for the uncovered lines. Fixed with one aggregate, cheap check added right after checkout's existing empty-cart guard: refuse `409 RESERVATION_MISMATCH` if `SUM(active reservation quantity)` for the order is less than `SUM(line quantity)`. Compared in aggregate rather than line-by-line, consistent with the already-disclosed limitation that `stock_reservations` has no direct FK to the line it backs (see `DeleteLine`'s doc comment).

**Live-verified end to end** (script, not test framework, since this is backend-only in this pass — see below): opened a cart, added a line, held it, confirmed the reservation's `expires_at` jumped to ~2 hours out (not 15 minutes); confirmed a second `hold` on an already-held order refuses `409 ORDER_NOT_EDITABLE`, and `checkout` on a held order refuses `409 ORDER_NOT_EDITABLE` too (not treated as a plain open cart); confirmed `GET /sales/orders/held` lists it with its note; recalled it and confirmed status flips back to `cart` with the reservation untouched; confirmed a second `recall` refuses `409 ORDER_NOT_HELD`. Separately: forced a reservation to `released` mid-cart (simulating a lapsed hold already reclaimed by something else) and confirmed checkout now refuses `409 RESERVATION_MISMATCH` instead of silently finalizing. Separately again: held a cart, forced its reservation to `expired` and manually rolled back `stock_levels.reserved` to match (simulating exactly what the real sweeper does), then recalled it — confirmed `unavailable_lines` was empty (stock was still there) and a fresh 15-minute reservation existed, and confirmed checkout then finalized normally.

**Scope of this pass**: erp-core-go backend + the Flutter POS app (`erp-pos-flutter`) — real Hold/Recall buttons and a recall screen at the actual checkout counter, since that's where this feature is used, not the web-admin back office (which has no checkout UI at all). The user explicitly chose this scope over a backend-only pass.

**Barcode manual-entry/generate, visible on the product list.** `POST /products/variants/{id}/barcodes` already supported both manual entry (`code` supplied) and auto-generate (omitted) since an earlier phase — the actual gap was that nothing surfaced it: `GET /products` didn't return a variant's barcode at all, and the only real product-listing screen in the admin (the Pricing page's product table — there's no separate Products list screen) had nowhere to show or assign one. Closed by extending `ListProducts`' variant query with a `LEFT JOIN barcodes b ON b.variant_id = pv.id AND b.is_primary = true`, adding `barcode_code`/`barcode_symbology` (both nullable) to the response. Live-verified: a seeded variant with a real assigned barcode returns it (`"barcode_code":"8901234567890"`); a variant with none returns `null` for both fields, not an error or an empty string.

### 3.29 Session-expiry handling in both clients, and GST-inclusive vs GST-exclusive pricing (`internal/taxcalc`, `migrations/033_tax_inclusive_pricing.sql`, closed 2026-10-02)

Two cross-cutting items the user asked to be made sure of before further phase work.

**1. Session expiry → login page (erp-web-admin + erp-pos-flutter).** Neither client handled an expired token before this: the web admin surfaced a 401 as an ordinary error and left the user on a broken screen; the POS had no path back to its login screen at all (`isLoggedIn` could never become false again). `POST /auth/refresh` (rotating refresh tokens, 30-day TTL) existed but no client called it.

Design (user-chosen: *silent refresh, then login*), identical in both clients:

- The access token's lifetime **is** the FRD's role-based inactivity timeout (`internal/authn/session_tiers.go`: POS User 15 min, Branch Manager 30, Merchant Admin 60). So each client tracks real user input (web: pointer/key/wheel/touch/mousemove, throttled; POS: pointer-down plus hardware key events, since a barcode scanner is a keyboard) and:
  - **active, token about to lapse** → silent `POST /auth/refresh`, no interruption;
  - **no input for a full session window** → session ends, login page with *"Your session expired due to inactivity"*;
  - **refresh rejected** (revoked, expired, account locked/inactive → 401/403) → session ends, login page with *"Your session has ended"*.
- Refreshing blindly on every 401 was deliberately **not** done: with 30-day refresh tokens it would silently turn the FRD's 15-minute inactivity timeout into a 30-day session.
- Only the auth middleware's own codes (`INVALID_TOKEN`/`MISSING_TOKEN`) trigger any of this — never a business-level 401 (none exist today; verified by grep), so e.g. a wrong manager PIN can never log a cashier out.
- **Offline-first exception (POS only):** a refresh that fails because the server is unreachable (or 5xx) is never treated as expiry, and the idle check is suspended while `offlineMode` is on — re-login needs the server, so ending a session offline would block offline selling outright. The check resumes once connectivity returns.
- Refresh is single-flight (both clients) and, in the browser, serialized across tabs with the Web Locks API — the backend rotates refresh tokens, so two tabs refreshing with the same token would otherwise make the loser look "revoked." Signing out in one tab signs out the others (`storage` event).
- Web admin returns the user to the page they were on after re-login (same-origin paths only — never an open redirect). The POS pops any pushed route/dialog so the login screen is never left hidden underneath. The POS also gained a manual **Sign out** button (it had none).
- `SESSION_EXPIRED` is a **client-side** code (both clients synthesize it as an `ApiException`/`ApiError` so existing error handling just works); the server never sends it.

Verified: web — new `e2e/session-expiry.spec.ts` (idle → /login with notice → re-login returns to `/pricing`; tampered access token + recent activity → silent refresh, data loads, refresh token rotated; tampered access + refresh tokens → /login "session has ended"; logout in one tab → other tab to /login), 4/4. POS — new `test/session_refresh_test.dart` against a scripted backend (refresh-and-replay with the new token; rejected refresh → `SESSION_EXPIRED` + `revoked`; idle → no refresh, `idle`; unreachable refresh keeps the session; business-level 401 ignored; three concurrent 401s share one refresh), 6/6.

**Known, pre-existing, not changed here:** `RefreshHandler` issues the new refresh token with `pos_terminal_id`/`device_fingerprint` = NULL, so a PIN-login session loses its device binding on first refresh. There is also no server-side `POST /auth/logout` to revoke a refresh token on manual sign-out (clients just drop it).

**2. GST-inclusive vs GST-exclusive pricing.** Every `selling_price` was implicitly tax-exclusive (AddLine added GST on top). Indian retail commonly prices inclusive (MRP-style shelf prices), where a ₹1000 shelf price must bill ₹1000.00.

User-chosen design: **per product, with a merchant-wide default** for new products; **line-level rounding** so the bill always matches the shelf price.

- `products.price_includes_tax` (default `false` — nothing already priced changes meaning) + `pricing_settings.prices_include_tax_default` (RLS-scoped, `GET/PUT /pricing/settings`, PUT gated by `pricing.manage`). `POST /products` takes an optional `price_includes_tax` (omitted → the merchant default); `PATCH /products/{id}` can flip it (which *reinterprets* the stored price rather than converting it — the admin UI confirms before doing so).
- **One place does the math:** `internal/taxcalc.ComputeLine` — exclusive: `taxable = price·qty − discount; tax = taxable·r; total = taxable + tax`; inclusive: `total = price·qty − discount; taxable = round2(total·100/(100+r)); tax = total − taxable`. The split is done on the **whole line**, so 3 × ₹1000 (18% incl.) is exactly ₹3000.00 (taxable 2542.37 + tax 457.63), never the ₹3000.01 per-unit back-calculation produces. Called from `AddLineToCart`, `UpdateLine`, `ApplyDiscountLayer` (every discount layer), and quotation creation; the Flutter offline store mirrors it line-for-line. Unit-tested, including an exhaustive "inclusive total always equals price × qty" sweep across rates/prices/quantities.
- `sales_order_lines.price_includes_tax` snapshots the mode at time of sale (like `unit_price`), and a **generated** `sales_order_lines.taxable_value` column (`line_total − tax_amount` for inclusive, `unit_price·quantity − discount_amount` for exclusive) means no writer — online cart, offline sync push, discount layers — can forget or miscompute it. GSTR-1, GSTR-3B, e-invoice IRN line items and payroll commission now read `taxable_value` instead of re-deriving `unit_price·quantity − discount_amount` (which is tax-inclusive for an inclusive line). `recalcOrderTotals` now uses `subtotal = Σ(taxable_value + discount_amount)` and `grand_total = Σ(taxable_value + tax_amount)` — byte-identical to the old expressions for exclusive lines, and keeps `subtotal − discount + tax = grand_total` (and the journal's revenue = taxable value) for inclusive ones.
- **Margin/markup and the negative-margin block use the net (pre-tax) price**, because `cost_price` is always tax-exclusive (input GST is credit, not cost): ₹1000 incl. 18% is only ₹847.46 of revenue, so a ₹900 cost is now correctly refused with `NEGATIVE_MARGIN` (it was previously allowed). Applies to `PATCH /pricing/variants/{id}`, bulk update, and `GET /products` (which now also returns `price_includes_tax`, `tax_rate_pct`, and per-variant `net_selling_price`/`gross_selling_price`, so the admin UI never does money arithmetic in JS). `POST /pricing/calculate` takes optional `tax_rate_pct`/`price_includes_tax` and grosses the result up for an inclusive price.
- POS: `GET /products/barcode/{code}` and `GET /sync/pull` carry `price_includes_tax`; `POST /sync/push` accepts it per line (absent from older clients → `false`, which is what they always priced). The POS's local SQLite schema went to v2 and **forces one full catalog re-pull on upgrade** — the pull is incremental, so rows cached before the column existed would otherwise keep pricing an inclusive product as exclusive while offline.
- Wholesale price-list prices are interpreted in the product's own basis.

**A real bug found and fixed along the way:** `UpdateLine` (quantity change) re-priced a line from the variant's *current catalog* `selling_price` instead of the line's own snapshot — so changing the quantity of a wholesale price-list line silently re-priced it at retail. It now re-prices from `sales_order_lines.unit_price`/`price_includes_tax`.

Verified live against the real stack (migration applied, API rebuilt): a 23-check script covering settings, default inheritance, the net-price negative-margin block, list/calculator/barcode/sync-pull fields, an inclusive 3 × ₹1000 line (3000.00 / 2542.37 / 457.63), a mixed cart (4180.00, balanced), quantity change keeping the snapshot, a 5% manual discount on the inclusive line (balanced), checkout with a balanced journal, an inclusive quotation, and the stored `taxable_value`; plus a live `sync/push` of an offline inclusive line (subtotal 2542.37 / tax 457.63 / total 3000.00). Web: new `e2e/tax-inclusive-pricing.spec.ts` (default → New Product pre-fill → Pricing badge, `net ₹1000.00`, 50% margin on net → switch to exclusive shows `customer pays ₹1392.40`). POS: an added real-SQLite offline-store test (inclusive 3 × 1000 → 3000.00, mixed cart, pushed line carries the flag).

---

### 3.30 Phase 10: scheduled price changes, dynamic pricing, and draft-quotation editing (`internal/pricing/schedule.go`, `rules.go`, `internal/quotations/lines.go`, `migrations/035_scheduled_and_dynamic_pricing.sql`, closed 2026-10-04)

The three items `migrations/009_pricing.sql` and Phase 7 named as deferred, against `pos_frd_complete.md` §11 ("Dynamic Pricing: time-based (happy hours), day-specific (weekend specials), seasonal with auto-activation"; "Scheduled price changes (future effective date)").

**Scheduled price changes.** A pending change to any of cost/MRP/selling price with an `effective_at`, applied by `pricing.RunScheduledPriceSweeper` (every minute, started in `cmd/api/main.go`) through `applyVariantPricing` — extracted from `PATCH /pricing/variants/{id}` so a deferred change obeys the identical below-cost guard, writes the identical `price_history` (reason prefixed `scheduled:`), and reindexes search. The guard runs twice: at scheduling (catch the obvious mistake) and at apply (cost can move in between — a GRN's weighted-average update, say); a change refused at apply time ends `failed` with `failure_reason`, never skipped silently. One transaction per change with `FOR UPDATE SKIP LOCKED` + a status re-check, so two API instances can't apply one change twice. `POST /pricing/bulk-update/apply` accepts an optional `effective_at`: prices are computed now (so Preview is exactly what's queued) and stored as scheduled changes instead of applied.

| Method & Path | Purpose |
|---|---|
| `POST /pricing/scheduled-changes` | `{variant_id, cost_price?, mrp?, selling_price?, effective_at (RFC3339, future), reason?, override?}` — `pricing.manage` |
| `GET /pricing/scheduled-changes?status=&variant_id=` | Soonest first; open read |
| `POST /pricing/scheduled-changes/{id}/cancel` | Pending only (`409 SCHEDULED_CHANGE_NOT_PENDING`) |

**Dynamic pricing — price rules, not promotions.** Promotions (Phase 3) already had day/time windows, but they are *discounts*: a separate discount line, never an increase, never "₹X on weekends". A price rule sets the line's unit price itself — a fixed price (one variant) or a signed percentage of the base price (variant or category) — optionally per branch, with any mix of a season (`starts_at`/`ends_at`), days of week, and an hour window (which may cross midnight). Promotions still apply on top, as they do to a base-priced line. `pricing.ResolveLinePriceAt` is now the single place a POS line's price is decided:

1. The customer's price-list price — a negotiated contract price is never overridden by a happy hour.
2. Otherwise the best live rule: variant rule over category rule, then `priority`, then newest; the result never below 0 and **never above MRP** (selling above MRP is illegal in India, so a surge tops out there).
3. Otherwise the base `selling_price`.

Hours and days are evaluated in **the branch's own timezone** (`branches.timezone`), not the database server's. (Promotions evaluate theirs with the database's `now()`, which is UTC on the stock Postgres Docker image — a latent bug flagged, not fixed, in this phase.) `sales_order_lines.price_rule_id` records which rule priced a line, and a rule that has priced a sale can't be hard-deleted (`409 PRICE_RULE_IN_USE`; deactivate instead). Rule terms aren't editable for the same reason — a past sale was priced under them. **Quotations never use rules** (`ResolvePrice`, not `ResolveLinePriceAt`): a quote valid for weeks must not lock in a three-hour price. **Offline POS sales don't see rules** — the Flutter app prices from its pulled `selling_price`, the same pre-existing limitation price lists have; scheduled changes do reach it on the next sync.

| Method & Path | Purpose |
|---|---|
| `POST /pricing/rules` | `{name, variant_id \| category_id, branch_id?, rule_type: fixed_price\|percent, value, priority?, starts_at?, ends_at?, days_of_week?, time_start?, time_end?, override?}` — refuses `409 NEGATIVE_MARGIN` with `below_cost_skus` if it would put any covered variant below cost. `pricing.manage` |
| `GET /pricing/rules?active=&variant_id=&category_id=` | Open read |
| `PATCH /pricing/rules/{id}` | `{active}` only |
| `DELETE /pricing/rules/{id}` | Unused rules only |
| `GET /pricing/variants/{id}/effective-price?branch_id=&customer_id=&at=` | What the till would charge and why (`source`: `price_list`/`price_rule`/`base`); `at` previews any instant — "what does this cost Saturday at 3 PM?" |

**Draft-quotation editing**, draft-only (`409 QUOTATION_NOT_DRAFT` once sent) with the quotation row locked for the edit: `POST /quotations/{id}/lines`, `PATCH /quotations/{id}/lines/{line_id}` (`quantity` and/or a negotiated `unit_price`, or `reprice: true` to re-resolve; a quantity change keeps the line's price), `DELETE .../lines/{line_id}` (not the last line — `409 QUOTATION_EMPTY`), and `PATCH /quotations/{id}` for `valid_until`/`notes`. Totals are recomputed from the lines in the same transaction; create and edit share `insertQuotationLine`/`recalcQuotationTotals`.

**A real, pre-existing bug fixed along the way:** `ConvertQuotation` added each line through `sales.AddLineToCart`, which *re-resolved the price at conversion*. So a manual `unit_price` set on a quote (supported since Phase 7) was silently dropped when the order was created, and any price change between the customer accepting and the quote converting was billed instead of the accepted number. Conversion now uses the new `sales.AddLineToCartAtPrice` with each quote line's snapshotted price and tax basis — stock reservation and batch allocation still go through the same cart path.

**Verified:** unit tests for the rule arithmetic (percent/fixed, rounding, MRP cap, floor) and request validation; **50 live checks** against the real API and database — window start inclusive / end exclusive, wrong day, wrong branch, the same instant given in UTC still matching in branch time, overnight windows on both sides of midnight, not-yet-started and already-ended seasons plus auto-activation inside one, variant-over-category, priority, MRP cap, deactivation, price list beating rules, a real POS cart line priced and tagged by a live rule, `PRICE_RULE_IN_USE`; scheduling, past-date and below-cost refusals, cancel and double-cancel, bulk scheduling leaving today's prices untouched, the real sweeper applying a due change with its `price_history` reason, and a change that became below-cost after scheduling ending `failed` with the price untouched; quote line add/negotiate/quantity/remove/last-line/header edits, edits refused once sent, and a converted order billing the negotiated ₹950 while retail had moved to ₹1100. Browser: `e2e/phase10-pricing.spec.ts` drives the Price Rules, Scheduled Price Changes and Quotations screens end to end; it and the existing `quotations`, `price-lists` and `tax-inclusive-pricing` specs pass 4/4.

New error codes: `PRICE_RULE_IN_USE`, `SCHEDULED_CHANGE_NOT_PENDING`, `QUOTATION_EMPTY` (all 409); `NEGATIVE_MARGIN` and `QUOTATION_NOT_DRAFT` extended to more endpoints.

---

### 3.31 Product editing, and product status actually enforced (`internal/catalog/products_edit.go`, closed 2026-10-04)

A "is product edit actually implemented?" audit found it largely wasn't: `PATCH /products/{id}` existed for the product's own fields, but nothing could load one product for an edit screen, an optional link couldn't be cleared (`""` hit the `::uuid` cast — a 500), a category change skipped the attribute-set validation `CreateProduct` enforces, variants couldn't be edited or added after creation, edits never reached search or the audit trail, and **no screen existed** (only the Pricing page's tax-inclusive toggle called the endpoint). Worse, **product status wasn't enforced anywhere**: the API accepted `inactive`/`discontinued`, but the barcode scan, add-line, quotations and search all ignored it — a discontinued product still sold — while `GET /products` hid every non-active product, so once deactivated it could never be found again to reactivate.

| Method & Path | Purpose |
|---|---|
| `GET /products/{id}` | Full edit view: links with names, status, every variant's attributes, PLU, flags, barcodes, and total on-hand |
| `PATCH /products/{id}` (fixed) | Partial update; for category/brand/tax slab/collection, omitted = keep, `""` = clear, id = set (checked to exist for this tenant). A category change re-validates every variant's attributes against the new set, naming the variant that doesn't fit. Audited (before/after), search reindexed |
| `PATCH /products/variants/{id}` | SKU, `attribute_combo` (validated), PLU (`""` clears), variant status, `track_serial`, `track_batch` (only while the variant holds no stock — `409 VARIANT_HAS_STOCK`). **Price fields are refused** with a pointer to `PATCH /pricing/variants/{id}`, so the below-cost guard and price history can't be bypassed |
| `POST /products/{id}/variants` | Add a variant later, through the same `insertVariant` `CreateProduct` now uses (attribute validation, stock row at every branch, optional barcodes) |
| `GET /products?status=` | Defaults to `active` (every picker unchanged); `all` or a specific status for the product admin screen |

**One definition of sellable** — `catalog.SellablePredicate`: product `active` and variant not `inactive`/`discontinued`. The barcode scan answers `409 PRODUCT_INACTIVE` naming the product (the Flutter POS shows a non-`PRODUCT_NOT_FOUND` error's message as-is, so the cashier sees why); add-line, quotation create/add-line and quotation conversion refuse it too; the search index stores the effective status (a non-active product hides all its variants). A line already in a cart or a held order isn't pulled out. **Not covered:** the offline POS still sells from its synced catalog regardless of status (the same offline limitation price lists and price rules have), and an offline sale of a discontinued item is accepted on sync, per §3.5's never-reject-a-completed-sale rule.

Also closed in passing: `CreateProduct` now checks link ids against the tenant too (a foreign key bypasses RLS, so another merchant's category id used to be accepted), and maps a duplicate PLU to `409` instead of a 500.

**erp-web-admin:** a new **Products** screen (search, status filter incl. inactive/discontinued, Edit) and **Product edit** screen — details (with "None" for optional links, and warnings before a category or tax-inclusive change), one editor per variant (attributes rendered from the category's attribute set; prices saved through the pricing endpoint with the below-cost override flow), and Add variant.

**Verified:** 42 live API/DB checks (detail load, trim/blank name, clearing links, nonexistent and **other-tenant** category refused on update and create, category move refused then allowed once the variant fits, attribute/SKU/PLU validation and conflicts, price fields refused, add-variant validation and stock rows, batch-toggle lock, scan/cart/quote refusals for a discontinued product and for one discontinued variant while its sibling stays sellable, reactivation, an accepted quote whose product was deactivated refusing to convert, and audit rows with before/after); `e2e/product-edit.spec.ts` drives the whole flow in a browser.

New error codes: `INVALID_REFERENCE` (400), `PLU_CODE_EXISTS`, `VARIANT_HAS_STOCK`, `PRODUCT_INACTIVE` (409); `SKU_EXISTS` and `ATTRIBUTE_*` extended to the edit endpoints.

### 3.32 Phase 11: master-data lifecycle, list convention, dependencies, `/me/permissions` (`internal/httpx/list.go`, `internal/dependencies`, `internal/authn/me.go`, `migrations/036_master_data_lifecycle.sql`, 2026-10-10)

The backend half of Phase 11's design-system work (`phased_roadmap.md` Phase 11): what the new admin list/form kit needs from the API.

| Method & Path | Purpose |
|---|---|
| `GET /me/permissions` | The caller's permission codes (+ user, branch, roles), resolved by the same `FetchPermissions` the router gates use. A UI hint only — every gate still enforces itself |
| `GET /dependencies/{entity}/{id}` | What references a master record and how many (capped at 1,000 per table), with `blocking` per reference and an overall `deletable`. Entities: `category`, `brand`, `tax_slab`, `supplier`, `customer`, `branch`, `product` (a product counts everything that uses any of its variants). References are read from `pg_constraint`, so a table added by a later migration is covered without a code change |
| `PATCH /categories/{id}`, `/brands/{id}`, `/tax-slabs/{id}` | `name`, `status` (`active`/`inactive`), gated by `catalog.manage`. A category rename rewrites its path and every descendant's in one transaction. Tax-slab **rates are not editable**: create a new slab and deactivate the old one, so what "GST 12%" means never changes silently under existing products |
| `DELETE /categories/{id}`, `/brands/{id}`, `/tax-slabs/{id}` | `204`, or `409 IN_USE` with the same dependency list (the dialog and the refusal can't disagree). Foreign keys remain the backstop |
| `GET /categories`, `/brands`, `/tax-slabs`, `/suppliers`, `/products` (extended) | List convention: `q`, `status`, `sort`, `dir`, `page`, `limit`; the response keeps its collection key and adds `total`/`page`/`limit`. Unpaged (all rows) unless `page`/`limit` is passed, except `/products`, which was always paged. Categories/brands/tax slabs also return `status` and `product_count`; products add category/brand names and match `q` against SKU and barcode as well as name |
| `PATCH /suppliers/{id}` (extended) | Accepts `status` to deactivate/reactivate a supplier |

**Rules.** Names are unique per merchant, case-insensitively (categories: per parent), via unique indexes. Both the seed DB and the host development DB were checked for existing duplicates first (none). An inactive category/brand/tax slab is refused when *newly* linked to a product (`409 INACTIVE_REFERENCE`), but an existing link is left alone, so editing an old product never forces a re-categorization.

**Two fixes found while building this:** (1) `GET /products` applied its price filter *after* `LIMIT`, so a filtered page could come back short and no correct total was possible. The filter now lives in the product-level `WHERE` shared by the count and the page. (2) The first draft of the category rename matched descendants with `LIKE path || '/%'`, which treats `_` and `%` in a category name as wildcards. It now uses an exact prefix comparison, live-verified with a sibling named `Racket_…x` that the `LIKE` version would have renamed.

**Verified live** against a throwaway API container on the compose seed database (never the host development database), with 29 API checks:
- **Brands:** create; case-insensitive duplicate (409); POS User denied (403); blank name (400); paged and unpaged list shapes; deactivate; invalid status (400); status filter.
- **Product links:** product creation refused against an inactive brand, then allowed after reactivation; editing a product whose brand was since deactivated still succeeds.
- **Dependencies and delete:** dependency counts; delete refused while in use (409 with counts); an unused brand deleted (204, then 404); unknown entity (400); other id (404); product dependencies counted via its variants.
- **Categories:** rename cascades to descendants only; a same-name sibling is refused while the same name under another parent is allowed; deleting a parent with a child is refused.
- **Tax slabs:** rate validation; rates ignored on PATCH; sort by total rate.
- **Suppliers:** search by GSTIN fragment with paging; unpaged list for pickers; deactivation leaves other fields untouched.
- **Products list:** search by SKU and by barcode; the price filter's total is correct.

`internal/httpx/list_test.go` pins the parser: unpaged by default, clamped to 200, and unknown sort keys never reach SQL.

New error codes: `DUPLICATE_NAME`, `IN_USE`, `INACTIVE_REFERENCE` (409).

**Part 2 (same day):**

| Method & Path | Change |
|---|---|
| `GET /customers` | Adds `status` (active/inactive), `sort` (`name` default as before, `spend`, `last_purchase`, `orders`, `created`), `dir`, and `total`. `q` now also matches GSTIN and company name. Still paged by default (50), as before |
| `GET /branches` | List convention (`q` on name/code/GSTIN, `status`, `sort` = name/code/created, paging, `total`). Unpaged by default, so every branch picker is unchanged |
| `PATCH /suppliers/{id}` | Pointer semantics: omitted = keep, `""` clears an optional field, `credit_limit` may be 0 (previously `CASE WHEN $8 > 0`, so a limit could never be removed). Blank name or negative limit → 400 |
| `PATCH /branches/{id}` | Same semantics; name/code/timezone can't be blanked, GSTIN can be cleared, `status` accepted. Timezone checked against `pg_timezone_names` (unknown zone → 400) |

Verified live: customers sorted by spend with the correct total; invalid status 400; branches unpaged vs paged; branch GSTIN cleared; blank name and `Mars/Olympus` both 400, `Asia/Dubai` accepted; supplier credit limit set to 0 with GSTIN cleared and payment terms untouched; negative limit and blank name both 400. The same flows are driven through the browser by `e2e/phase11-masters.spec.ts`.

**Part 3:** `GET /hr/employees` follows the list convention: `q` matches name, employee code, email, phone, designation or department; `status` is `all|active|exited` (unknown → 400); `sort` is `name` (default, as before), `code`, `joined` or `created`; `total` is returned. It stays unpaged unless `page`/`limit` is passed, because payroll, RBAC and shifts read the whole list. Verified live: 6 rows unpaged, a newest-first page of 2 with total 6, a designation search, the 400, and a POS user still denied (403 `hr.manage`).

### 3.33 Phase 12: POS terminals and device pairing (`internal/terminals`, `migrations/037_terminal_management.sql`, 2026-10-10)

| Method & Path | Purpose |
|---|---|
| `GET /pos-terminals?branch_id=&status=&q=` | Physical terminals (the per-branch virtual "online" terminal is excluded) with branch, status, `paired`, `pairing_pending`, last sync. Any authenticated user |
| `POST /pos-terminals` `{branch_id, name}` | Create — `terminal.manage`; branch must be this merchant's and active (`409 BRANCH_INACTIVE`) |
| `PATCH /pos-terminals/{id}` `{name?, status?}` | Rename / activate / deactivate — `terminal.manage`; deactivating also drops any live pairing code |
| `POST /pos-terminals/{id}/pairing-code` | Issue a code — `terminal.manage`. Returns `{code, expires_at}` once; only `sha256(upper(code))` is stored. 8 characters from `23456789ABCDEFGHJKMNPQRSTUVWXYZ` (no 0/O/1/I/L), drawn by rejection sampling, live 15 minutes, single use; a new code replaces an unused one |
| `POST /pos-terminals/{id}/reset-device` | Unbind the device (lost/replaced tablet) — `terminal.manage` |
| `POST /pos-terminals/pair` `{merchant_code, pairing_code, device_fingerprint}` | **Unauthenticated** (a fresh device has no session). Claims the code atomically in one `UPDATE … RETURNING` that only matches a live code on an active terminal in an active branch, binds the fingerprint, clears the code. Every failure is `401 INVALID_PAIRING_CODE` |

**Tenancy:** `pos_terminals` has no RLS (`migrations/003`), so every query in `internal/terminals` names `merchant_id` explicitly; branch lookups run inside `WithTenant`.

**Branch deactivation:** `POST /auth/pin-login` now also refuses (`403 TERMINAL_UNAVAILABLE`) when the terminal's branch is inactive, and pairing codes can't be issued or used for it. That is the whole effect of an inactive branch: stock, sales, transfers and reports are untouched.

**Discount approver by code:** `POST /sales/orders/{id}/discounts` accepts `authorized_by_code` (employee code), resolved to `authorized_by` server-side. An unknown code gets the same `403 DISCOUNT_NOT_AUTHORIZED` as a wrong PIN. The user-id path is unchanged.

**Verified live** on a throwaway API container on the compose seed DB:
- **Terminals:** physical-only list; POS user denied (403); create.
- **Pairing codes:**
  - wrong code and wrong merchant give the same 401
  - lower-case input works
  - reuse is refused (401)
- **Device binding:** PIN login works from the paired device and gives `DEVICE_MISMATCH` from another.
- **Deactivation:** an inactive terminal refuses codes (409) and PIN login (403). After reactivating and resetting, a new device binds. An inactive branch refuses codes (409), PIN login (403) and terminal creation (409).
- **Discount by code:** a 10% discount approved by employee code with the correct PIN succeeds (200); an unknown code and a wrong PIN are both 403; the user-id path still works.

`internal/terminals/pairing_test.go` pins the code shape, alphabet, uniqueness and case-insensitive hashing.

New error codes: `INVALID_PAIRING_CODE` (401), `BRANCH_INACTIVE`, `TERMINAL_INACTIVE` (409); `TERMINAL_UNAVAILABLE` widened.

### 3.34 Phase 13: sales history, returns and refunds (`internal/sales/history.go`, `internal/sales/returns.go`, `migrations/038_sales_returns.sql`, 2026-10-10)

| Method & Path | Purpose |
|---|---|
| `GET /sales/orders?terminal_id=&branch_id=&cashier_id=&status=&payment_method=&q=&from=&to=&page=&limit=` | Sales history, newest first, always paged (default 25). `status` ∈ finalized, voided, refunded, partially_refunded (cart/held are never history). `q` matches order number, customer name or phone. `from`/`to` are the **branch-local** calendar date (`branches.timezone`). Rows carry branch/terminal/cashier/customer names, item count, totals and the distinct payment methods |
| `GET /sales/summary` (same filters) | `order_count`, `voided_count`, `refunded_count`, gross/discount/tax/net over finalized + partially refunded sales, `by_payment_method` (captured payments), `by_cashier` |
| `GET /sales/settings` / `PUT /sales/settings` `{returns_require_approval, return_window_days}` | Merchant return policy. Default when never set: approval required, no window. `PUT` needs `sales.settings` (Merchant Admin) |
| `GET /sales/orders/{id}/returnable` | Each line with sold, already returned, still returnable quantity and per-unit refund; `returnable`, `window_open`, `requires_approval`, `credit_outstanding` |
| `POST /sales/orders/{id}/returns` `{lines:[{line_id, quantity}], reason, refund_method, refund_reference?, restock?, approver_code?, approver_pin?, idempotency_key, pos_terminal_id?}` | Record a return. `201` new, `200` with `replayed: true` for a repeated `idempotency_key` |
| `GET /sales/orders/{id}/returns` | Returns already made against the sale, newest first |

**Amounts.** A returned quantity refunds its share of the line's `taxable_value` and `tax_amount` (both already net of every discount, and `grand_total` is exactly their sum — `recalcOrderTotals`), rounded to paise. The return that takes a line's last units gets whatever is left, so a line's returns always add up to exactly what was paid for it.

**Stock.** `restock` defaults to true; false refunds damaged goods without putting them back. Restocked units go back to `stock_levels.on_hand` with a `stock_movements` row of type `return`, and, for batch-tracked variants, to the same batches the sale consumed (`sales_order_line_batches`), never more per batch than the sale took minus earlier returns (`sales_return_line_batches`). Each batch gets a `stock_batch_movements` row with reference type `sales_return`.

**Ledger.** A `sales_return` journal entry mirrors the returned share of the sale: Dr Sales Revenue (taxable), Dr GST Payable (tax), Cr the refund account (`AccountCodeForPaymentMethod`). A `credit` refund instead credits Accounts Receivable for the customer and lowers the order's `credit_amount`. It is only allowed up to the unpaid credit.

**Status.** `partially_refunded` until every unit of every line is back, then `refunded`. Neither can be voided (void still requires `finalized`).

**Approval.** When `returns_require_approval` is set, the approver's employee code and PIN must belong to an active Branch Manager or Merchant Admin. The approver is stored on the return (`approved_by`), the cashier in `processed_by`.

**Concurrency.** The order row is locked (`FOR UPDATE`) for the whole return, so two tills can't both pass the "still returnable" check.

**Offline.** Returns are online-only. An offline sale has no server order until it syncs, so the POS refuses to start a return against it.

**Verified live** (throwaway API on the compose seed DB, 32 checks):
- settings default and permission
- history: list, search, status/date validation, branch-local summary
- approval: missing approver, wrong PIN and a POS-user approver all give 403
- an approved partial return, with the refund equal to the paid unit price
- idempotent replay restocks exactly once
- the journal balances and equals the refund
- over-return is refused (409)
- batch-tracked partial and no-restock returns: only restocked units go back to batches, and the line's returns sum to its `line_total`
- `refunded` after the last unit, then 409 on any further return
- a credit refund against a cash sale is refused (409)
- with approval turned off, a cashier return succeeds with no approver
- the return window is enforced (409)

New error codes: `ORDER_NOT_RETURNABLE`, `RETURN_WINDOW_CLOSED`, `RETURN_QUANTITY_EXCEEDED`, `CREDIT_REFUND_EXCEEDED` (409), `RETURN_NOT_APPROVED` (403).

### 3.35 Phase 13: open-price items (`internal/catalog/open_price.go`, `internal/sales/open_price.go`, `migrations/039_open_price.sql`, 2026-10-10)

An open-price variant is sold at a price the cashier types: alterations, loose goods, a one-off deal. It is an ordinary stocked variant, so reservation, FIFO batch allocation, stock decrement, returns and journal postings are unchanged. Only the price source differs. Its `selling_price` stays required and is shown as the suggested price.

| Where | What |
|---|---|
| `PATCH /products/variants/{id}` `{open_price: {enabled, min, max, approval_above?}}` | Set or clear the range. Needs `pricing.manage` in addition to the route's `catalog.manage` (403 `FORBIDDEN` otherwise). Requires 0 ≤ min ≤ max, max > 0, and `approval_above` (null = never) between them; the DB `CHECK` enforces the same rule. `enabled: false` clears all three. The change is audited with the variant |
| `GET /products/{id}`, `GET /products/barcode/{code}`, `GET /sync/pull` | Each variant/entry carries `open_price: {min, max, approval_above} \| null` |
| `POST /sales/orders/{id}/lines` `{variant_id, quantity, unit_price?, approver_code?, approver_pin?}` | See below |
| Order lines and receipts | `open_price: true`, and `price_approved_by` (the approver's name) when one was needed |
| `POST /sync/push` | Line field `open_price` is recorded on the line |

**Adding a line.** For an open-price variant, `unit_price` is required (`422 OPEN_PRICE_REQUIRED`) and must be within min/max (`422 OPEN_PRICE_OUT_OF_RANGE`). The comparison is in paise, and both bounds are inclusive. A price strictly above `approval_above` needs an active Branch Manager or Merchant Admin's employee code and PIN (`403 OPEN_PRICE_NOT_APPROVED`, the same check returns use). The approver is stored on the line (`price_approved_by`).

The price is in the product's own tax basis (`price_includes_tax`). Every open-price line writes an `audit_logs` entry with the entered price, the catalog's suggested price and the approver. A refused request reserves nothing.

For a fixed-price variant, sending `unit_price` is refused (`409 PRICE_NOT_EDITABLE`), so the field can't be used to reprice ordinary items. Quantity changes keep the entered price, and a return refunds the price actually charged.

**Offline.** The device enforces min/max from its cached catalog and refuses any price that would need approval, because approval needs the server. `POST /sync/push` records the line's `open_price` flag but never re-validates it: the sale was already paid for, the same rule as `NEGATIVE_STOCK`.

**Search.** OpenSearch hits don't carry the range, and the index was deliberately not changed. When a search hit is added without a price, the server's `OPEN_PRICE_REQUIRED` details give the POS the range instead.

**Verified live** (throwaway API on the compose seed DB, 28 checks):
- **Configuration:**
  - a POS user can't configure it (403)
  - an invalid range is refused (400)
  - the range appears in the detail, barcode lookup and pull, and is audited
- **Validation:** missing, below-min and above-max prices are refused (422).
- **Approval:**
  - above the threshold with no approver, a wrong PIN, or a POS-user approver gives 403
  - refused attempts reserve nothing
  - an approved line records the approver
  - a price exactly at the threshold needs no approval
- **Stock:** normal reservation and FIFO batch allocation.
- **Fixed-price items:** sending a price gives 409.
- **Audit:** an entry per line, with the approver and the catalog price.
- **After the sale:**
  - a quantity change keeps the entered price
  - checkout works, and the receipt shows the flag and the approver
  - a return refunds the entered price
- **Sync and disabling:** sync push records the flag, and disabling the range clears all of it.

`internal/catalog/open_price_test.go` pins the paise comparison, the threshold boundary and range validation.

New error codes: `OPEN_PRICE_REQUIRED`, `OPEN_PRICE_OUT_OF_RANGE` (422), `OPEN_PRICE_NOT_APPROVED` (403), `PRICE_NOT_EDITABLE` (409).

### 3.36 Phase 13: POS shifts and cash in/out (`internal/sales/shifts.go`, `internal/accounting/cash_flow.go`, `migrations/040_pos_shifts.sql`, 2026-10-10)

A shift is one till's drawer from open to close.

| Method & Path | Purpose |
|---|---|
| `GET /pos-shifts/current?terminal_id=` | `{shift}`: the open shift with its live X report, or `null` |
| `POST /pos-shifts` `{pos_terminal_id, opening_float, idempotency_key}` | Open. One open shift per till; a partial unique index also settles a race. `shift_number` counts per till. A replayed key gives `200` with `replayed` |
| `POST /pos-shifts/{id}/cash-movements` `{kind, amount, reason, approver_code?, approver_pin?, idempotency_key}` | `float_in`, `drop`, `paid_in` or `paid_out`. A reason is required for `paid_*`. A paid-out needs a manager's code and PIN. A drop or paid-out can't exceed the expected cash. Idempotent |
| `GET /pos-shifts/{id}` | The shift with its X report (open) or Z report (closed) |
| `POST /pos-shifts/{id}/close` `{denominations: [{denomination, count}], reason?, approver_code?, approver_pin?}` | Count and close. Writes the Z report; a retried close returns it |
| `GET /pos-shifts?branch_id=&terminal_id=&status=&from=&to=&page=&limit=` | Newest first, paged, with each closed shift's variance |
| `GET/PUT /sales/settings` | Adds `shifts_required` (optional on PUT, so an older client can't clear it by omission) |

**Closing a shift is a cash reconciliation.** It isn't a parallel mechanism. `accounting.RecordCashCount` is now the single writer of `cash_reconciliations`, for both the daily `POST /cash-reconciliation` and a shift close, which is stored as a row with `pos_shift_id`. Both get:
- the same denomination lines
- the same variance rule: a reason, plus a Branch Manager/Merchant Admin approval (by user id + PIN for daily counts, by employee code + PIN for shifts)
- the same Cash Over/Short posting
- the same history (`GET /cash-reconciliation/history` now labels each shift row with its till and shift number)

A branch that runs shifts counts per shift. So:
- a daily count on a date with shifts is refused (`SHIFTS_IN_USE`)
- a shift can't open on a date already counted daily (`DAY_ALREADY_RECONCILED`)
- the old one-row-per-branch-per-day constraint now applies only to daily counts

Without these rules, a variance could be posted twice.

**Expected cash, one definition** (`accounting.ComputeCashFlow`), used by both the daily count and the shift close:
- cash captured on sales that still stand (finalized, partially refunded or refunded; voided sales excluded)
- minus cash refunds from returns
- plus float in and paid in
- minus drops and paid out

A sale counts at the moment the money changed hands: `device_created_at` for an offline sale, otherwise `finalized_at`.

This changes the daily count's figure in two ways:
- A sale that has since been partly or fully returned used to drop out of the expected cash entirely, even though its cash was taken (a gap opened by §3.34's returns). It now counts, and the refund is subtracted.
- A synced offline sale now counts on the day it was made, not the day it synced.

**Ledger.** Account 1001 Cash is all of the business's physical cash, drawer and safe, so `float_in` and `drop` post nothing. `paid_in` posts Dr 1001 / Cr 4002 Other Income, and `paid_out` posts Dr 5004 Petty Cash Expenses / Cr 1001. Both use source type `cash_movement`. Migration 040 adds those two accounts for every merchant that has a chart of accounts.

**Reports.** The X report is computed live over `[opened_at, now)` and the Z report over `[opened_at, closed_at)`. Each has:
- order and void counts, net sales, and tenders by method
- returns and refunds by method
- the cash breakdown down to expected cash
- the cash movements

The Z report also has the count, the variance, the reason and the approver. It is frozen in `pos_shifts.z_report`, so a sale that syncs after the close doesn't rewrite it. The POS syncs before counting and warns about any offline sales still unsynced.

**Rounding fix found on the way.** Every `round2` in the codebase (accounting, sales, catalog, loyalty, payroll, pricing, promotions) was `int64(v*100+0.5)/100`. That truncates negatives toward zero, so a ₹10.00 cash shortage was recorded and posted as ₹9.99. All of them now use `math.Round` (inventory already rounded correctly). `internal/accounting/cash_flow_test.go` pins it.

**Verified live** (throwaway API, compose seed DB, a fresh till per run, 37 checks):
- **Opening:**
  - open, replay, a second open (409), and the online till refused (409)
  - cash and UPI sales and a cash refund feed the X report exactly
- **Cash movements:**
  - float in, drop, and an idempotent paid in
  - a paid-out needs approval (403, then 201)
  - a paid-in needs a reason (400)
  - an oversized drop is refused (409)
  - paid in posts Dr 1001 / Cr 4002, and float/drop post nothing
- **`shifts_required`:** checkout without an open shift is refused (409), works with one, and a PUT that omits the field keeps it.
- **Closing:**
  - a ₹10 short count: no reason gives 400, no approver gives 403, and an approved close records variance −10.00 exactly
  - the close is a cash reconciliation row posted Dr 5002 10.00 / Cr 1001 10.00
  - a retried close returns the same Z, and a movement after close is refused (409)
  - the Z stays frozen after a later sale
- **Cash reconciliation interplay:**
  - recon history labels the till
  - a daily count on a shift day is refused (409), and a no-shift day still works
- **Afterwards:** the shift list works, the next shift is number 2, and an empty drawer closes without approval.

The returns (32) and open-price (28) checks were re-run green.

New error codes: `SHIFT_ALREADY_OPEN`, `SHIFT_CLOSED`, `SHIFT_NOT_OPEN`, `DAY_ALREADY_RECONCILED`, `SHIFTS_IN_USE`, `INSUFFICIENT_CASH` (409), `CASH_MOVEMENT_NOT_APPROVED` (403); `TERMINAL_UNAVAILABLE` widened.

### 3.37 Phase 13: sync queue and Stock Review (`internal/inventory/stock_review.go`, `internal/sync/handlers.go`, `migrations/041_stock_review.sql`, 2026-10-10)

§3.5's rule stands: an offline sale already happened, so `POST /sync/push` never rejects it, and stock may go negative. Until now the only trace was an `audit_logs` line. Now each oversold line opens a `stock_review_items` row recording:
- the branch, variant, order and till
- the quantity sold
- `on_hand_after` (negative)

| Method & Path | Purpose |
|---|---|
| `GET /inventory/review?status=open\|resolved\|all&q=&branch_id=&terminal_id=&page=&limit=` | Newest first, paged. `q` matches product name, SKU or order number. Each item carries stock now beside stock after the sale. `open_count` gives the open total for the same branch/till, for a badge. Any signed-in user, so a till can list its own items |
| `POST /inventory/review/{id}/resolve` `{resolution}` | `inventory.adjust`. Records what was done (a count, an adjustment, a mis-scan) and is audited. It deliberately doesn't change stock: fixing the quantity is a normal adjustment or inventory count. `409 ALREADY_RESOLVED` |

**Sync push result fix.** A push that failed and rolled back used to still report the `order_id` of the rolled-back order, and `negative_stock: true` when its lines had gone negative before the failure. A failed result now carries neither.

**POS.** The Sync queue (menu → Sync queue) shows:
- sales waiting to sync, and failed ones with the server's reason (they retry on every sync)
- recently synced sales
- the server's open review items for this till

The local DB is now v4, adding `synced_at` and `needs_review` on `pending_orders`, set from the push result's `negative_stock`.

**Admin.** Inventory → Stock Review lists the items (open by default; search; status filter) and resolves them with a note.

**Verified live** (14 checks, using a throwaway product with no stock, so seed stock is untouched):
- **Opening an item:** a cashier can read the list; an oversold push is accepted and flagged; the item opens with product, order, till, and stock after and now.
- **Resolving:**
  - a cashier is refused (403), and a blank note is refused (400)
  - an adjustment fixes the stock, then the admin resolves, with `on_hand_now` back at 0
  - resolving twice gives 409, the item appears in the resolved list, and the open count drops back
- **Later pushes:** another oversell opens a new item; an in-stock push isn't flagged.
- **Validation:** a bad status gives 400.

`e2e/phase13-stock-review.spec.ts` covers the admin flow and a POS user's read-only view.

### 3.38 Phase 13: product lookup and labels at the POS (`internal/inventory/variant_stock.go`, `internal/catalog/label_handler.go`, `internal/printing`, 2026-10-10)

The POS lookup reuses the back office's own endpoints and guards: `GET /products/{id}`, `PATCH /pricing/variants/{id}` (`pricing.manage`; below-cost needs `override`; past sales are never re-priced) and `POST /inventory/adjustments` (`inventory.adjust`). It also reads `GET /me/permissions`, so an action the user lacks is disabled up front. It adds two server pieces:

| Method & Path | Purpose |
|---|---|
| `GET /inventory/variants/{id}/branches?branch_id=` | The variant's stock in every active branch (`branch_id` first), and that branch's batches with stock, soonest expiry first, flagged `expired`. Any signed-in user |
| `GET /products/variants/{id}/label?template=&copies=&branch_id=&batch_id=` | Extended. Templates are `standard`, `compact`, and Phase 13's FRD §12 additions: `detailed` (100×50: name, barcode, MRP and price, SKU, batch and expiry) and `qr` (50×50: a QR code of the barcode, name, price). `copies` is 1–100, in one job with a cut after each. For `detailed`, `batch_id` names a batch, otherwise `branch_id` picks the one that sells next. A non-batch variant prints no batch line. An unknown template is now a `400` (it used to silently print `standard`); an empty one still means `standard` |

`internal/printing` gains `Builder.QRCode`, the ESC/POS `GS ( k` sequence (model 2, module size, error correction M, store, print). `Decode` reads it back, so `label_test.go` asserts the QR data and module size, the detailed label's batch and expiry lines, and the number of copies. Label text truncation is now rune-safe (it cut bytes, which could split a `₹` or a Devanagari name).

**Verified live** (15 checks, using a throwaway batch-tracked product with two batches):
- **Stock:** stock by branch with this branch first, and batches soonest-first; an unknown variant gives 404.
- **Labels:**
  - the detailed label picks the batch that sells next, or a chosen batch; a foreign batch gives 404
  - the QR label carries the barcode in a QR command and no linear barcode
  - 3 copies print 3 cuts
  - an unknown template gives 400, more than 100 copies gives 400, and no template still prints `standard`
- **Permissions:**
  - a POS user is refused a price edit and a stock adjustment (403)
  - a below-cost price gives 409 `NEGATIVE_MARGIN`
  - a manager's price edit works

**Phase 13 Definition of Done, offline idempotency.** A retry storm pushed one offline sale 12 times concurrently plus 3 sequential retries. The result was 1 `ok` and 14 `duplicate`, with exactly one order, one payment, one journal entry and one stock decrement. This confirms §3.5's contract holds when a device retries.

### 3.39 Phase 14: back-office sales (`internal/sales/detail.go`, `migrations/042_backoffice_sales.sql`, 2026-10-10)

**A third channel, `backoffice`.** A sale rung up in the admin app gets its channel the same way `online` does: from a virtual terminal per branch, never from the client.
- `POST /sales/orders` accepts `{branch_id, channel: "backoffice", idempotency_key}`. The server picks or creates the branch's Back Office terminal, needs `sales.backoffice`, and refuses an inactive branch with `409 BRANCH_INACTIVE`. Any other `channel` value is a 400.
- New branches get the terminal at creation.
- Terminal management, pairing and PIN login only see `channel = 'pos'`, so the virtual terminal is invisible to them, and shifts don't apply to it.
- Everything after cart creation is the till's own code: add line (incl. open price), quantity, discounts, customer, promotions, credit, checkout.

`sales.backoffice` is granted to Merchant Admin and Branch Manager by role name.

| Method & Path | Purpose |
|---|---|
| `GET /sales/orders?channel=pos\|online\|backoffice` | History and `/sales/summary` gain a channel filter |
| `GET /sales/orders/{id}/detail` | The full sale: header (branch, channel, till, cashier, customer, times); lines with returned quantity, taxable value, effective tax rate and open-price approver; a GST summary by rate with a CGST/SGST split; payments with their corrections; discounts with who applied and approved them; returns; every ledger entry the sale caused (sale, void, returns, payment corrections); and the audit trail (order, lines, returns, corrections). Any signed-in user |
| `POST /sales/orders/{id}/payments/{payment_id}/correct` `{to_method, to_reference?, reason, approver_code, approver_pin}` | `sales.backoffice` plus a manager's code + PIN (FRD §3 "Bill Modification"). Moves a captured cash, card or UPI payment on a completed sale to another of those methods. The change is kept in `payment_corrections` and `audit_logs`, and a `payment_correction` journal entry reclasses the amount (Dr new method's account, Cr old). Returns the updated detail |

**Effective tax rate.** Each line's rate is computed as tax ÷ taxable value from its own stored figures, snapped to 0.25%, so a later change to a slab never rewrites an old sale. The CGST/SGST split halves each bucket: a counter sale is intra-state.

**Why only payment corrections.** Prices and quantities on a finalized sale are corrected with a return plus a new sale (§3.34), which keeps the GST record of what was invoiced. Voids keep their existing rule (`sales.void`, whole sale, no returns yet).

**Tax slab rule (a latent bug, found while building the fixture).** The cart, the offline POS, GSTR-1/3B and e-invoicing all charge or report every component on a slab, CGST + SGST + IGST + cess. The admin Tax Slabs page, however, displayed `max(CGST+SGST, IGST) + cess`. So a slab entered as a full GST master (9 + 9 with IGST 18) showed as 18% but was charged 36% at the till. The seed slab only worked because its IGST is 0.
- `POST /tax-slabs` now refuses a slab with both (`400 TAX_SLAB_MIXED`).
- The admin form validates the same rule and explains it.
- The list's total shows what is actually charged.

Choosing intra- vs inter-state components by place of supply is a broader GST change, recorded in the roadmap as a decision for later.

**Verified live** (23 checks):
- **Channel rules:** the mixed slab is refused; a POS user can't sell from the back office (403); a client can't choose another channel (400); the order lands on the Back Office terminal.
- **Fixture parity:** a fixture cart (2 × 18% items, 3 × 5% items, 5% discount) totals identically to the paisa on the till and in the back office.
- **Checkout and history:** back-office checkout works with `shifts_required` on; history filters by channel (a bad channel gives 400).
- **Detail:** two tax buckets that sum to the order's tax, CGST + SGST = tax per rate, discount and payment listed.
- **Corrections:**
  - a POS user is refused (403), and so is a correction with no approver (403); a move to credit gives 400 and to the same method gives 409
  - an approved cash → card correction records the history, posts Dr 1003 / Cr 1001, and shows in the detail's journal and audit trail
  - a second correction stacks
- **Branches:** a new branch gets its Back Office terminal.

`e2e/phase14-admin-sales.spec.ts` runs the browser flow:
- rings up the same cart as a till-side fixture and checks the total to the paisa
- completes the sale, corrects the payment with a manager's PIN, and partly returns it
- finds it under the Back office channel
- checks a POS user is refused

### 3.40 Phase 14: label studio (`internal/printing/labelspec.go`, `internal/catalog/label_studio.go`, 2026-10-10)

| Method & Path | Purpose |
|---|---|
| `POST /labels/preview` `{preset \| custom spec, branch_id?, items: [{variant_id, copies, batch_no?, expiry_date?}]}` | The resolved spec, each item's label data (name, SKU, MRP, price, primary barcode and symbology, and the batch: as given, e.g. from a GRN line, or the one that sells next at `branch_id`) and a per-label scannability verdict, plus `worst_scan`. Any signed-in user |
| `POST /labels/print` (same body plus `language: zpl\|tspl\|escpos`) | One print file for the whole job, as a download (`Content-Disposition`, now exposed by CORS). The server never connects to a printer. When the label shows a code, an item without a barcode refuses the job (`409 NO_BARCODE`, naming the SKUs) |

**Specs.**
- Presets are §12's four sizes: standard 50×30, compact 40×20, detailed 100×50, and QR 50×50.
- `custom` is 20–120 mm wide by 15–150 mm tall, at 203 or 300 dpi.
- Fields can be toggled: name, SKU, price, MRP, batch and expiry, and the code (barcode, QR or none).
- A job is at most 200 items, 500 copies each and 2,000 labels. (Raised in §3.88 to 1,000 items, 5,000 copies each and 20,000 labels.)

**One layout, three languages.** `printing.Layout` places the fields in printer dots inside a 2 mm margin: name on top, the code taking the room the text leaves, then price, SKU and batch. ZPL (`^PW/^LL`, `^FB` text, `^BE`/`^BC` linear, `^BQ` QR, `^PQ` copies) and TSPL (`SIZE`, `TEXT`, `BARCODE`, `QRCODE`, `PRINT`) draw from that layout. ESC/POS is line-based and honours the field choices. Field text is sanitised, so a product name can't inject ZPL (`^`, `~`) or end a TSPL string (`"`).

**Scannability.** For a linear code, the module count is computed for EAN-13 (113 including quiet zones) or Code 128 (set C packs two digits per symbol). The narrowest bar is then `usable width ÷ modules`, in whole printer dots.
- Under 2 dots (0.25 mm at 203 dpi) a thermal head can't print it reliably: **fail**.
- For QR, the smallest version at error correction M sets the module count: under 2 dots fails, and 2 dots is **small** (good scanners only).
- A missing barcode, or text that leaves no room for the code, also fails.

**Admin (Catalog → Label Studio):**
- **What to print:** products with copies, or a completed GRN's lines (received quantity, with batch and expiry).
- **Size:** preset or custom size and fields, and dpi.
- **Preview:** drawn at actual size from the preview data, with the code rendered by `bwip-js` in the same symbology, plus each label's scan verdict.
- **Three print paths:**
  1. a ZPL, TSPL or ESC/POS file for the printer's raw port or driver (disabled while any label fails the scan check);
  2. the system print dialog with `@page` set to the exact label size, one label per page;
  3. an A4 sticker sheet, fitted columns × rows, saved as PDF from the dialog.

The FRD's drag-and-drop designer remains a follow-up, as the roadmap scoped it.

**Verified:**
- Go unit tests cover ZPL size at 203/300 dpi (50 mm → 400 dots / 591 dots), fields, EAN-13 with ZPL's own check digit, TSPL size/batch/copies, QR layout, the scan verdicts (a dense Code 128 on 30 mm fails; EAN-13 on 50 mm passes; set C is denser), cramped labels, printer-command injection, spec validation and ESC/POS fields and copies.
- 15 live checks cover presets, the next-selling batch, a GRN batch passed through, a tiny custom label flagged, 400s for impossible sizes / zero copies / too many labels, 404 for an unknown variant, a missing barcode flagged in preview and refused (409) in print, ZPL/TSPL/ESC-POS output, and `code: none` at 300 dpi.
- `e2e/phase14-label-studio.spec.ts` covers the preview with a drawn barcode, the unscannable custom size, a downloaded TSPL file read back, and both browser print layouts (exact-size `@page`, A4 grid 3 across). It caught the CORS `Content-Disposition` exposure.
- **Not verified:** printing on a real 203-dpi printer at every preset is recorded as environment-blocked (no printer here), as Phase 14's Definition of Done allows.

### 3.41 Phase 14: journal vouchers, period lock, append-only ledger (`internal/accounting/vouchers.go`, `migrations/043_jv_workflow.sql`, 2026-10-10)

**Drafts live outside the ledger.** A `journal_vouchers` row is a manual entry being prepared: draft → submitted → approved. Only posting writes a `journal_entries` row (`source_type 'manual'`, `source_id` = the voucher). Every report, balance and GST figure reads `journal_entries`, so none can see a draft, and no existing query had to change.

| Method & Path | Purpose |
|---|---|
| `GET/PUT /accounting/settings` `{jv_approval_required, locked_through}` | `PUT` needs `accounting.manage`; audited. Default: no approval (today's behaviour), no lock |
| `POST /accounting/vouchers` `{branch_id, entry_date?, description, lines: [{account_code, debit \| credit, party_type?, party_id?, memo?}], action?}` | `action`: `draft`, `submit` or `post`. Default: `post` when approval is off, `submit` when it's on. Lines must be one-sided, positive, at least two, and balance to the paisa; accounts must exist and be active |
| `PUT` / `DELETE /accounting/vouchers/{id}` | A draft only (including one sent back) |
| `POST /accounting/vouchers/{id}/submit\|approve\|reject\|post\|reverse` | Submit needs approval to be on. `approve`/`reject` (with `note`) need `accounting.jv_approve`, and the approver can't be the maker (`SELF_APPROVAL`). With approval on, `post` needs an approved voucher; with it off, a draft or approved one. `reverse` `{reason, date?}` posts a mirror entry (`manual_reversal`) and marks the voucher `reversed`; with approval on it needs `accounting.jv_approve` |
| `GET /accounting/vouchers?status=&q=`, `GET /accounting/vouchers/{id}` | Paged list; detail with lines and who did each step |
| `GET /accounting/journal-entries?source_type=&q=&from=&to=&branch_id=&page=&limit=` | The posted ledger, manual and automatic, paged, newest first. `format=csv` exports every matching entry's lines (up to 50,000 rows) |
| `GET /accounting/journal-entries/{id or entry_number}` | One entry with its lines; `source_type`/`source_id` link to the document that made it |
| `POST /accounting/journal-entries` (Phase 2) | Now creates a voucher. With approval off it posts at once (201, unchanged); with it on it is submitted (202), so the old path can't skip approval |

**Who may create a voucher.** Creating stays as open as Phase 2's manual entry (any signed-in user); the merchant's control is approval. Approval (`accounting.jv_approve`) and settings (`accounting.manage`) go to Merchant Admin by role name.

**Period lock.** `postJournalEntry`, the one function every posting goes through, refuses an entry dated on or before `locked_through` (`ErrPeriodLocked`, surfaced as `409 PERIOD_LOCKED` by vouchers and the cash reconciliation). Live sales are dated today, so they're unaffected by a past lock.

**The ledger is append-only, enforced by the database.** Triggers on `journal_entries` and `journal_lines` refuse DELETE, and refuse UPDATE of anything but an entry's status, whoever asks: the app role, or the owner at a psql prompt. Nothing in the application updated or deleted journal rows before; now nothing can. Corrections are reversing entries. This meets Phase 14's Definition of Done ("posted JVs can only be reversed, never edited, enforced server-side and tested").

**Verified live** (42 checks):
- **Approval off:**
  - settings default; a cashier is refused on settings (403)
  - a voucher posts at once, and its ledger entry is manual, linked to the voucher, with 2 lines
  - the legacy endpoint is unchanged (201)
  - unbalanced, unknown-account and two-sided lines give 400
- **Drafts:** saved with nothing in the ledger, edited, then posted. A posted voucher can't be edited or deleted (409); a draft deletes (204).
- **Database triggers:** they refuse editing a posted line, back-dating an entry and deleting one.
- **Reversal:** needs a reason (400); mirrors the lines exactly; can't be done twice (409).
- **Approval on:**
  - create gives `submitted`, and creating straight to posted gives 409
  - posting before approval gives 409
  - a cashier can't approve (403), and an admin can't approve their own voucher (`SELF_APPROVAL`)
  - sending back needs a note, and goes back to draft with it; the voucher can be resubmitted
  - another user approves, then it posts
  - the legacy endpoint returns 202 submitted
  - a cashier can't reverse (403)
- **Period lock:** a back-dated voucher, a reversal and a back-dated cash count all give 409; today still posts.
- **Lists:** the voucher list filters, the journal list filters/searches/pages, and the CSV export works; a bad date gives 400.

The returns (27), shifts (37), back-office sales (23) and label (15) suites were re-run green with the trigger and lock in place.

`e2e/phase14-jv-workflow.spec.ts` covers, in the browser:
- post, open the entry and its voucher, then reverse
- approval on: the cashier can only submit, the admin approves and posts, and can't approve their own
- the journal search and CSV export
- the period lock in the voucher form

### 3.42 Phase 15: branch data scope (`internal/authn/scope.go`, `internal/db/db.go`, `migrations/044_branch_data_scope.sql`, 2026-10-10)

**What a user sees.** Each role has a `data_scope`: `all` (every branch) or `branch` (own branch only). Branch Manager defaults to `branch`; every other role, including custom ones, to `all`. A user sees every branch if any of their roles is `all`. Otherwise they see:
- their home branch (`users.branch_id`)
- any extra branches in `user_branches`
- on a PIN session, the terminal's branch

This closes Phase 2's "only PIN-login carries a branch" simplification for password sessions.

**The database does the filtering.** `BranchScopeMiddleware` runs after `RequireAuth` on every protected route. It resolves the caller's scope, caches it for 30 seconds, and puts it on the request context. `WithTenant` then sets `app.branch_scope` for the transaction: unset or `all` means unrestricted, `none` means a scoped user with no branch, and otherwise it's a comma list of ids. A RESTRICTIVE `branch_scope` policy (USING and WITH CHECK) calls `app_branch_visible(branch_id)` on every branch-owned table:
- attendance
- cash_reconciliations
- goods_receipt_notes
- inventory_reconciliations
- journal_entries and journal_vouchers
- pos_cash_movements and pos_shifts
- purchase_bills and purchase_returns
- quotations
- sales_orders and sales_returns
- serial_numbers
- stock_batches, stock_levels, stock_movements and stock_reservations
- stock_review_items

Child rows (lines, payments) follow their parent through the joins that already read them. Some tables have their own rule:
- `branch_transfers` is visible when either end is.
- `notifications` is visible when the row it refers to is visible.
- `pos_terminals` has no RLS, so its handler filters with `app_branch_visible`.

As a result, every list, report, export and dashboard is scoped without a per-query change, and a write into another branch fails the WITH CHECK.

**A clear refusal up front.** A request that names a branch outside the scope (`branch_id`, `from_branch_id` or `to_branch_id`, in the query or a JSON body) gets `403 BRANCH_FORBIDDEN` before any handler runs. A transfer is allowed if either end is in scope.

**Merchant-wide by design:**
- master data: products, customers, suppliers, branches, users and roles
- coupons and price rules
- HR shift definitions
- the audit log, which stays behind `audit.view`; a Branch Manager doesn't hold that permission

`GET /branches?scope=mine` lists only visible branches, and the admin's branch pickers use it. `db.Unrestricted` is the one way around the policy, for system bookkeeping only: a new variant gets a zero-stock row in every branch, even when a scoped user creates it.

| Method & Path | Purpose |
|---|---|
| `GET /me/permissions` | Now also `data_scope: {all, branches: [{branch_id, name}]}` |
| `PATCH /rbac/roles/{id}` `{name?, data_scope?}` | `rbac.manage`; `data_scope` is `all` or `branch` |
| `GET /rbac/data-access` | `rbac.manage`: each active user with roles, home branch, extra branches, `all_branches` |
| `PUT /rbac/users/{id}/branches` `{branch_ids}` | `rbac.manage`: replaces the user's extra branches; audited |

Role and branch changes clear the scope cache, so they apply on the next request.

**Verified live** (`p15_scope.py`, 27 checks; re-run on a freshly seeded database). The setup puts tagged data in Koramangala: a sale, a return, stock, a batch, a GRN, a bill, a quotation, a transfer, a cash count, a voucher and a notification. Meera, a Branch Manager at MG Road, then calls every GET route parsed from `router.go` (74 routes) four ways: plain, with Koramangala's `branch_id`, with a date range, and as CSV.
- No response contains a Koramangala tag.
- Every route given Koramangala's id returns 403.
- Writes into Koramangala are refused.
- Giving her Koramangala as an extra branch makes it visible at once, and removing it hides it again.
- A role switched to `all` sees everything.
- Routes outside her permissions (audit log, payroll, RBAC, anomalies, statutory configuration) stay 403.

**Found on the way:**
- `/notifications` leaked a Koramangala sale's receipt notification; it now has its own policy.
- A scoped Branch Manager couldn't create a product, because seeding zero stock in other branches failed the WITH CHECK; that seeding now uses `db.Unrestricted`.

### 3.43 Phase 15: approval policies (`internal/approvals`, `migrations/045_approval_policies.sql`, 2026-10-10)

**One policy per merchant**, stored as JSON in `approval_policies`. With no row, the defaults apply, and they are exactly the rules that were hardcoded before:

| Field | Default | Meaning |
|---|---|---|
| `discount_tiers` `[{up_to, approver}]` | 5 none, 15 branch_manager, 25 merchant_admin | 1–6 rising tiers, at most 100%; above the last is `400 DISCOUNT_ABOVE_POLICY` |
| `refund_approval_above`, `refund_approver` | null, branch_manager | With the Sales Policy's returns approval on: only refunds above the amount need an approver (null = every refund) |
| `below_cost_price` | any | Who may save a price below cost: `any` (whoever holds `pricing.manage`), `branch_manager` or `merchant_admin` |
| `stock_adjust_approval_above`, `stock_adjust_approver` | null, branch_manager | Adjustments worth more than this (quantity changed × cost, either direction) need an approver's code + PIN; null = never |
| `jv_approval_above` | null | With voucher approval on: vouchers totalling at most this post directly; null = every voucher needs approval |

Levels: `branch_manager` is met by a Branch Manager or a Merchant Admin; `merchant_admin` only by a Merchant Admin.

**One check for every inline approval.** `approvals.Approve(code or user id, PIN, level, branch)` is used by:
- discounts
- refunds
- open prices
- shift cash movements and closes
- payment corrections
- stock adjustments

It checks that the user is active, the PIN matches, a role meets the level, and the action's branch is inside the approver's own data scope (§3.42). So a Branch Manager of one store can't approve in another, while a merchant-wide admin can approve anywhere. Every failure gives the same answer, so a code can't be probed.

| Method & Path | Purpose |
|---|---|
| `GET /settings/approval-policies` | Any signed-in user (the POS reads the discount tiers) |
| `PUT /settings/approval-policies` | `approvals.manage` (Merchant Admin): the whole policy, validated (`400 INVALID_REQUEST`), audited with before and after |

`GET /sales/orders/{id}/returnable` now also returns `approval_above`. `POST /inventory/adjustments` accepts `approver_code` and `approver_pin`.

**Clients:**
- **Admin:**
  - The Approval Policies page (Access & Audit) edits the tiers, thresholds and levels, and validates them before saving.
  - The return dialog asks for a manager only above the threshold.
  - The Inventory adjust form shows approver fields once the server asks for them.
- **POS:**
  - The discount dialog loads the tiers with the permissions, so it names the right approver and the right maximum.
  - The return screen asks only above the threshold.
  - The product lookup's adjust dialog asks for an approver on `ADJUSTMENT_NOT_APPROVED`.
  - When the server wants an approver that a client's estimate didn't expect, the fields appear.

**Verified live** (`p15_approvals.py`, 35 checks):
- **Policy API:** defaults; POS User and Branch Manager can't save it (403); four invalid policies give 400; a save is audited.
- **Discounts:**
  - With tiers 10 none / 20 BM / 30 MA: 8% needs no approver, 18% needs one and the Branch Manager approves it.
  - 25% refuses the Branch Manager and accepts the Merchant Admin.
  - 35% gives `DISCOUNT_ABOVE_POLICY`.
  - On a Koramangala sale, the MG Road manager is refused and the admin is accepted.
- **Refunds:**
  - Below the threshold, no approver is needed; above it, `RETURN_NOT_APPROVED` until an approver signs.
  - The MG Road manager is refused in Koramangala.
  - With the approver raised to merchant admin, the manager is refused and the admin is accepted.
- **Stock adjustments:** worth ₹1,200 against a ₹1,000 threshold, the adjustment is refused without an approver and with a POS User's PIN, and accepted with an admin's; under the threshold it goes through without one.
- **Below-cost prices:** with the policy at merchant admin, the Branch Manager is refused (`BELOW_COST_NOT_ALLOWED`) and the admin is accepted.
- **Journal vouchers:** with approval on and a ₹500 threshold, a ₹100 voucher posts directly; a ₹1,000 one gives `JV_APPROVAL_REQUIRED` and defaults to submitted.

All earlier suites pass again: returns, shifts, back-office sales, JV, labels, open price, Stock Review and lookup. In the admin, `e2e/phase15-data-access.spec.ts` and `e2e/phase15-approval-policies.spec.ts` cover both pages and check each change against what the server then allows. `test/approval_policy_test.dart` covers the POS tier lookup and threshold parsing.

### 3.44 Phase 16: plans, entitlements and the subscription lifecycle (`internal/subscriptions`, `migrations/046_subscriptions.sql`, 2026-10-11)

**Decisions on record (2026-10-11):**
- The four FRD §19 tiers, as written, are the plans.
- A plan's retention limits only how far back reports reach. It never deletes anything.
- Existing merchants are grandfathered on Enterprise with no expiry.

**Plans are data** (`plans`, no tenant, edited from the SaaS console):

| Plan | Price per POS / month | Branches | Tills | Products | Sales / month | Report history | Features beyond basic reports |
|---|---|---|---|---|---|---|---|
| Freemium | ₹0 | 1 | 1 | 100 | 500 | 30 days | none |
| Starter | ₹999 | 3 | 5 | 5,000 | unlimited | 1 year | GST compliance |
| Professional | ₹1,999 | 10 | 25 | unlimited | unlimited | 3 years | + advanced reports (AI), custom report builder, loyalty/CRM, API access |
| Enterprise | ₹3,999 | unlimited | unlimited | unlimited | unlimited | lifetime | + payroll, multi-currency, white-label, custom integrations |

Paid plans have a 14-day trial and 7 days' grace. Multi-currency, white-label, API access and custom integrations are recorded on plans but have nothing to gate yet. A merchant with no `subscriptions` row is treated as Freemium, active.

**Lifecycle, computed on every read.** `Effective()` works out the status from the stored dates and the plan's grace period, so enforcement never waits for a sweeper:
- trial until `trial_ends_at`, then grace, then expired;
- active until `current_period_end` (none = forever), then grace, then expired;
- grace until `grace_ends_at`, then expired.

**Expired means read-only, never deletion.** Writes get `402 SUBSCRIPTION_EXPIRED`. Reads and exports work in full, and so do signing out, the `/subscription` endpoints and sync push. An offline sale made before the expiry is still accepted, because it happened; one made after is refused per sale. The hourly sweeper saves the transitions and raises one renewal invoice per period (unique per period start, so a retry can't bill twice). The entitlement is cached for 30 seconds and cleared on every change.

**What the middleware enforces** (`subscriptions.Middleware`, after RequireAuth and the branch scope):
- **Platform tokens:** a token with no tenant is refused (401).
- **Read-only:** writes on an expired or cancelled account are refused (402).
- **Features:** routes the plan doesn't include get 403 `FEATURE_NOT_IN_PLAN`. Only management and reporting surfaces are gated, never anything a cashier needs to finish a sale already under way.
- **Retention:** on analytical reports, a `date`, `from`, `from_date`, `start_date` or `start` before the plan's horizon (midnight IST, *n* days back) gets 403 `RETENTION_LIMIT`. Sales, purchases, ledgers, GST and the audit log are not on that list, so every plan reads and exports them in full.

**Limits** (`subscriptions.Limit` on the route) count across the whole merchant (`db.Unrestricted`, so a Branch Manager's scope can't hide usage):
- active branches, active products, and active tills (the per-branch back-office and online terminals don't count);
- finalized sales this calendar month (IST).

A create, or a PATCH setting `status: active` (not counting the row itself), that would exceed the limit gets 403 `PLAN_LIMIT_REACHED`. The sales limit is checked when a cart opens, never at payment, so a cashier is never stopped mid-sale. Offline sales sync over the limit. A downgrade deactivates nothing: it only stops new creation above the new limits. The check runs just before the handler's transaction, so two simultaneous creates can both take the last free place; one over is an accepted bound for a plan limit.

**Billing** goes through a `Provider` interface. Today it is `StubProvider`, which records a `stub_…` reference with no network call (a real gateway is a vendor decision, like the GSP). A plan is priced per POS: active tills, at least one. `POST /subscription/change`:
- to a free plan: switches at once;
- to a paid plan from a free one, when the merchant hasn't had a trial: starts that plan's trial;
- otherwise: raises a plan-change invoice, and the plan switches when it's paid.

Paying a renewal before the account went read-only continues the period exactly where it ended; anything else runs a month from now. Paying a paid invoice replays the result without charging again. `merchants.subscription_tier` is kept in step for older code.

| Method & Path | Purpose |
|---|---|
| `GET /me/entitlements` | Any user: plan, effective status, dates, read-only, features, limits, retention (for locks and banners) |
| `GET /plans` | The plans on offer |
| `GET /subscription` | `subscription.manage` (Merchant Admin): plan, status, usage against every limit, billable tills, invoices, plans |
| `POST /subscription/change` `{plan_code}` | `subscription.manage`: switched, trial started, or invoice due |
| `POST /subscription/invoices/{id}/pay` | `subscription.manage`: charge through the provider and apply |

**Verified live** (`p16_subs.py`, 68 checks):
- **Platform staff:** platform login and lockout; a platform token is refused on tenant routes and a tenant token on platform routes.
- **Onboarding:** provisioning in full, and a duplicate code refused.
- **Entitlements and features:** Freemium entitlements; acme-sports grandfathered on Enterprise. GST and payroll are locked on Freemium, with the plan that has them named, and open on Enterprise.
- **Plan editing:** a plan edit, an unknown feature refused, a missing reason refused.
- **Limits:**
  - Branch limit.
  - Till limit: deactivating frees a place, reactivating over the limit is refused, re-saving an active till isn't counted against itself.
  - Product limit.
  - Monthly sales: the third cart is refused; an offline sale over the limit is accepted.
- **Retention:** 40 days back refused on Freemium; today allowed; sales never cut; Enterprise unlimited.
- **Trial:** free to Starter starts the trial, which opens GST and a second branch; staying on the same plan gives 409.
- **Lapse:** the console ends the trial, so grace (writes work), then expired:
  - writes give 402;
  - products, sales, GST and the journal CSV still read;
  - an offline sale from before the expiry is accepted, a later one refused;
  - sign-out still works.
- **Renewal:** an invoice priced per active till, paid through the stub, replayed without a second charge; active for a month, and writes work again.
- **Sweeper:** after the period ended, a restart's sweep saved grace and raised exactly one renewal invoice, and a second sweep didn't bill again. Paying it continued the period from the old end exactly.
- **Upgrade and downgrade:** an upgrade invoice marked paid by the console; then a downgrade to Freemium deactivated nothing but refused a new branch. `subscription_tier` stayed in step.
- **Audit:** the merchant's audit log and the platform log both record the changes. A POS user can't see billing but sees entitlements.

The Phase 15 scope sweep and approvals, and every earlier suite, pass again with the middleware in place (acme-sports is on Enterprise).

**Found on the way:**
- The branch-scope middleware gave a 500 on a token without a tenant; it now refuses it (401).
- Platform date changes kept a stale grace end from an earlier lapse, expiring the merchant at once. New trial or period dates now restart the lapse clock.
- Two pgx parameter-type ambiguities (`$3 IS NOT NULL`, `$7 * $6`) were fixed with casts.

### 3.45 Phase 16: the SaaS console and merchant onboarding (`internal/subscriptions/platform.go`, `provision.go`; admin `/platform`)

**Platform staff are not merchant users.** They sign in at `POST /platform/auth/login` against `platform_staff` (bcrypt, five failures lock the account for 15 minutes, one-hour token). Their token carries no tenant, so every tenant route refuses it, and every `/platform` route refuses a tenant token. Reading a merchant still goes through that merchant's own `WithTenant` transaction, so RLS applies to every tenant table. Every console change needs a reason and goes to `platform_audit_log`; changes to a merchant also go to that merchant's audit log. The seeded operator `ops@adrsw.com` has a placeholder hash. In development, set it with `POST /dev/set-platform-password` (only when `DEV_AUTH_TOOLS_ENABLED`).

**Onboarding** (`POST /platform/merchants`) creates, in one transaction:
- the merchant;
- its 16 system accounts (the ones the automatic postings use; migrations 007, 016, 017, 040 and 048 had seeded them only for the merchants that existed then);
- three roles: Merchant Admin with every permission, and Branch Manager (own branch) and POS User from `role_templates` (captured from the oldest merchant's roles by migration 046);
- the first branch with its online and back-office terminals;
- the owner's Merchant Admin login;
- the subscription: the plan's trial, or active with no expiry for a sales-led deal.

A failure removes the merchant row, so the code can be used again. A later migration that grants Branch Manager or POS User a new permission must add it to `role_templates` too.

| Method & Path | Purpose |
|---|---|
| `GET /platform/merchants` | Every merchant: plan, effective status, dates, usage, invoices due and amount, last sale |
| `POST /platform/merchants` | Onboard (above) |
| `GET /platform/merchants/{id}` | Subscription summary, usage and invoices |
| `PATCH /platform/merchants/{id}/subscription` | `{plan_code?, status?, trial_ends_at?, current_period_end?, clear_period_end?, grace_ends_at?, notes?, reason}` |
| `POST /platform/merchants/{id}/invoices/{invoice_id}/mark-paid \| void` | An offline payment (with its reference) or a void, with a reason |
| `GET /platform/plans`, `PATCH /platform/plans/{code}` | Edit price, limits, features, retention, trial, grace and offered; applies within 30 seconds |
| `GET /platform/audit-log` | The latest 200 console actions |

**Admin:**
- **Subscription & Billing** (Access & Audit, `subscription.manage`): plan and status, usage bars, plan cards with trial, upgrade or switch, due invoices with Pay, and billing history.
- **Lock icons:** the permissions provider also loads `/me/entitlements`. Sidebar items whose feature isn't in the plan show a lock. Opening one shows a preview naming the plan that includes it, never a 404.
- **Banner:** for a trial ending within a week, an unpaid period, or a read-only account.
- **The console** (`/platform`) has its own sign-in and session: merchants, onboarding, merchant detail with lifecycle edits and invoice actions, the plans editor and the audit log.

`e2e/phase16-subscriptions.spec.ts` drives the console end to end:
- onboard a Freemium merchant;
- the merchant sees GST locked and its preview;
- starts the Starter trial, which unlocks GST;
- the console expires it, so the banner shows and a write gets 402 while reads work;
- the console restores it, and the change is in the audit log.

It also checks acme-sports shows Enterprise with no expiry and no locks, and runs axe on every console page.

### 3.46 Phase 16: the custom report builder (`internal/reportbuilder`, `migrations/047_report_builder.sql`)

**No user SQL.** A report is a JSON spec over a fixed semantic layer of seven datasets: sales, items sold, payments, stock on hand, stock movements, products and journal lines. Each field is a reviewed SQL expression, typed text, number, money, date or yes/no.

**What a spec can choose:**
- columns: a field, or its sum, average, lowest, highest, count or distinct count; the plain columns become the group-by;
- typed filters: equals, not, one of, none of, contains, comparisons, between, empty, yes or no;
- sort;
- a date range, on the datasets that have one.

The compiler accepts fields only by key and sends every value as a parameter. Money comes back as exact text.

**Cost limits:**
- a range of at most 366 days;
- previews: 1,000 rows and a 15-second statement timeout (`REPORT_TOO_HEAVY` beyond it);
- exports: 100,000 rows and two minutes;
- 20 columns and 20 filters;
- dates before the plan's retention horizon are refused.

**Branch scope is RLS.** The query runs in the caller's `WithTenant` transaction with their branch scope, so a shared template shows each person only their branches. Filtering on another branch's name returns nothing. This meets the Definition of Done item that "a report template can't return data outside the caller's branch scope".

**Templates and runs.** Templates are private or shared:
- **Building:** creating, editing (owner only), deleting and duplicating need `reports.build` (Merchant Admin, Branch Manager).
- **Using a shared one:** anyone who can see it can run it, with their own dates, and export it.

**Exports run in the background** (`report_runs`, two at a time per API process). A run re-resolves the requester's branch scope and plan when it executes, fails if they've been deactivated, is picked up again after a restart, and downloads only to the requester.
- **CSV:** UTF-8 with BOM; cells that would start a formula are prefixed with a quote.
- **XLSX:** a minimal workbook written with the standard library (inline strings; money and numbers as numeric cells).
- **PDF:** the admin prints the preview.

| Method & Path | Purpose |
|---|---|
| `GET /report-builder/datasets` | Fields with their aggregations and filter operators, and the limits |
| `POST /report-builder/query` `{spec}` | `reports.build`: preview |
| `GET/POST /report-builder/templates`, `GET/PUT/DELETE .../{id}`, `POST .../{id}/duplicate` | Templates |
| `POST /report-builder/templates/{id}/run` `{date_from?, date_to?}` | Preview a visible template |
| `POST /report-builder/runs` `{template_id \| spec, format: csv \| xlsx, name?, date_from?, date_to?}` | 202: queue an export |
| `GET /report-builder/runs`, `GET .../{id}`, `GET .../{id}/download` | The caller's exports |

**Verified:**
- **Unit tests:** parameterisation (an SQL-looking value never reaches the SQL text), every refusal case, every field in every dataset compiles, CSV formula guarding and the XLSX package.
- **Live** (`p16_reports.py`, 32 checks):
  - totals per branch match SQL to the paisa;
  - unknown fields, injection-looking field names, over-long ranges and missing dates are refused;
  - a POS user can't build ad hoc, but can run and export shared templates;
  - the Branch Manager running the admin's shared template sees only MG Road, and the admin sees both branches;
  - non-owners can't edit but can duplicate;
  - XLSX and CSV exports finish in the background; the XLSX holds only the requester's branch, and someone else's download gives 404;
  - widening the Branch Manager's scope applies to the next run;
  - Starter is gated (`available_in: professional`), and Professional refuses a range 1,200 days back.
- **Browser:** `e2e/phase16-report-builder.spec.ts` builds, saves shared, runs as the Branch Manager, and exports and downloads Excel.

### 3.47 Phase 16: the load-test gate (`loadtest/k6/pos_load.js`)

FRD Part A's targets are k6 thresholds:
- a whole POS transaction (open cart, scan two items, add both lines, pay) at p95 under 6 s;
- the till's barcode lookup at p95 under 100 ms;
- the dashboard report at p95 under 3 s;
- under 1% HTTP errors, and over 99% of sales completed.

**Setup.** `setup()` onboards fresh Enterprise tenants through the console, so each run is isolated and plan limits never interfere. Each has four tills, two products and stock.

**Load:**
- checkout at 10,000 transactions an hour (2.78/s) for five minutes;
- a one-minute ramp to twice that, then two minutes held;
- alongside: 2 lookups/s (barcode plus OpenSearch product search) and 12 dashboard loads a minute.

**Results** (one laptop: the API container, Postgres 16, Redis and OpenSearch in Docker Desktop, three tenants with twelve tills):

| Run | Load | Sales | Transaction p50 / p95 / max | Lookup p95 | Search p95 | Dashboard p95 | HTTP errors |
|---|---|---|---|---|---|---|---|
| Gate (2026-10-11) | 10,000/h for 5 min, then a ramp to 20,000/h held 2 min | 1,751, none failed | 48 / 90 / 1,577 ms | 4 ms | 15 ms | 8 ms | 0% of 11,803 |
| Headroom | 100,000/h for 2 min | 3,892, none failed | 39 / 63 / 1,572 ms | 3 ms | 8 ms | 10 ms | 0% of 23,890 (160 req/s) |

Every threshold passed in both runs. The roughly 1.6 s maximum is a single first-request warm-up per run, not a trend.

To re-run (from `erp-core-go`, with the platform operator's password):

```
docker run --rm -i --network erp-core-go_default -e BASE=http://<api>:8080 -e OPS_PASSWORD=... grafana/k6 run - < loadtest/k6/pos_load.js
```

**Not measured here:** a production-like database size, multiple API replicas, and the POS on a real network. The gate shows the API and schema hold FRD Part A's rate with wide margins on one machine, not production capacity.

### 3.48 Dated purchases and supplier round-off (`internal/purchase/dates.go`, `migrations/048_purchase_round_off.sql`, 2026-10-11)

**Why.** Supplier invoices are often keyed in days or weeks after they were issued. Before this change a goods receipt, a bill and its payments were all dated to the day of entry. That put the stock history, the payable and the GST input credit in the wrong month. The ledger is append-only (§3.41), so they could never be corrected afterwards.

**What each call can now carry:**

| Method & Path | New optional field | Effect |
|---|---|---|
| `POST /purchase/grn/{id}/complete` | `{received_on: YYYY-MM-DD}` | The receipt's completion time and its stock movements (noon IST that day) |
| `POST /purchase/bills` | `bill_date: YYYY-MM-DD` | `purchase_bills.bill_date` and the bill's ledger entry; the description names the supplier invoice |
| `POST /purchase/bills` | `round_off` (under ₹1 either way) | Bill total = cost + tax + round-off, so the bill equals the printed total to the paisa; the difference is posted to Round Off (5005) |
| `POST /purchase/bills/{id}/payments` | `paid_on: YYYY-MM-DD` | `paid_at` and the payment's ledger entry; it can't be dated before the bill |

All dates are refused in the future (400). The period lock applies: a date in a locked period gets `409 PERIOD_LOCKED`. Without these fields, every call behaves exactly as before (today, no round-off).

Migration 048 adds account 5005 Round Off (expense; a credit balance is a gain) to every merchant, and onboarding (§3.45) now creates it too.

**Verified live** (`purchase_dates_live.py`, 9 checks, on the dev database):
- A receipt with a future date is refused; a past one dates its stock movements and completion.
- A round-off of ₹1 or more is refused.
- A bill with +₹0.01 round-off equals the printed ₹1,440.00, and its entry (dated to the invoice) is: Inventory 1,371.42, GST input 68.57, Round Off 0.01, Payable 1,440.00.
- A payment dated before the bill is refused; a dated one credits Bank on its date and marks the bill paid.
- No dates and a −₹0.50 round-off: today, with Round Off credited.
- A bill dated into a locked period gets 409.

**First use (2026-10-11).** Seven SPORTS COM invoices were imported into `adr_sports_world` through the API, on their own dates (14 Sep to 1 Oct):
- 389 lines received;
- 248 new products with 375 variants;
- bills of ₹3,64,341, of which ₹90,000 is paid by bank transfer and ₹2,74,341 is due;
- GST input of ₹8,666.56 and inventory of ₹3,55,674.21, matching the printed invoices.

### 3.49 Pricing & promotions CRUD, typeahead pickers, cart discounts on line edits (2026-10-11)

**Why.** The admin could create promotions, coupons, price rules and scheduled changes, but not edit or delete most of them, and its product/category dropdowns loaded only the first 200 products (`adr_sports_world` already has 254). A sale history check also found a real billing bug (below).

**Endpoints** (all writes gated as before: `promotions.manage` / `pricing.manage`):

| Method & Path | What changed |
|---|---|
| `PATCH /promotions/{id}` | Every field editable (type, scope, product/category, segment, config, stacking, dates, days, hours, active); the merged result goes through create's `validatePromotion`. The response adds `days_of_week`, `time_start`, `time_end`, `product_name`, `category_name`, `times_used` |
| `DELETE /promotions/{id}` | 204, or `409 IN_USE` once a sale carries its discount (`sales_order_discounts.promotion_id`): deactivate instead |
| `PATCH /coupons/{id}` | Every field editable (code, type, value, min purchase, limits, window, channels, branch, active); `clear_usage_limit_total` / `clear_usage_limit_per_customer` remove a limit; validated by create's `validateCoupon` |
| `DELETE /coupons/{id}` | 204, or `409 IN_USE` once redeemed on a sale |
| `PATCH /pricing/price-lists/{id}` | Rename. The list response adds `customer_count` (a list with customers still can't be deleted) |
| `PUT /pricing/rules/{id}` | Full edit with create's validation and margin guard, **only while unused**: a rule that priced a sale line keeps its terms (`409 PRICE_RULE_IN_USE`). The response adds `times_used` |
| `PUT /pricing/scheduled-changes/{id}` | Edit a pending change (variant, prices, time, reason, override) |
| `DELETE /pricing/scheduled-changes/{id}` | 204 for pending, cancelled or failed; `409 SCHEDULED_CHANGE_APPLIED` for an applied one |

`GET /dependencies/promotion/{id}` and `/coupon/{id}` now answer, so the admin's delete dialog explains a refusal the same way it does for masters. Past sales keep the discount they were given (each sale records its own amounts), so editing a promotion or coupon changes future sales only.

**Bug fixed: discounts and cart edits.** Changing a cart line's quantity zeroed that line's discount but left the discount's record on the order, and removing a line dropped its share the same way. The sale was then charged without the discount while its history still listed it (found on a live 2% manual discount). Now `PATCH .../lines/{id}` and `DELETE .../lines/{id}` undo **every** discount layer on the cart first (`clearDiscountLayers`):
- each line goes back to its undiscounted tax and total;
- the coupon redemption is removed and its use count given back;
- loyalty points redeemed against the cart are returned;
- the discount records are deleted.

The response carries `discounts_cleared: true`, and the POS tells the cashier to apply them again (each layer was sized against the old cart). Adding a line leaves existing discounts as they are.

**Admin UI.**
- Promotions, coupons, price rules and scheduled changes are list + dialog CRUD with activate/deactivate, search and status filters.
- Delete uses the dependency dialog (promotions, coupons) or a confirmation, and is disabled with the reason where the API would refuse.
- Every product, variant, category and brand choice is a typeahead: `ProductPicker` (server search, now with a whole-product mode) or `SearchSelect` (in-memory list, every typed word must match).
- GRN, purchase return and branch transfer lines can be found by name/SKU as well as by barcode.
- The Pricing list is searched and paged on the server, with category/brand filters, and bulk update gains category/brand filters.
- The Sales page refreshes itself every 15 s while visible (with a pause switch), and its summary now honours the status filter. The POS sales history refreshes every 30 s and ignores a stale response.

**Verified live** (`promo_crud_live.py`, 37 checks, on the dev database), including:
- a 2% discount undone by a quantity change;
- a coupon's use given back when a line is removed;
- a finished sale whose discount list matches what was charged;
- every field of a promotion and a coupon edited;
- a used promotion/coupon refused deletion with its dependencies;
- a used rule refused editing but deactivatable;
- the margin guard on rule and schedule edits.

The admin's browser specs for these screens were updated and pass.

### 3.50 Fixed-amount discounts, category filters that include subcategories, desktop POS local store (2026-10-16)

**Fixed-amount manual discount.** `POST /sales/orders/{id}/discounts` takes `mode`:
- `"percent"` (the default when `mode` is omitted, so existing clients are unchanged): `value` is a percent of the subtotal.
- `"amount"`: `amount` is rupees off the whole sale (e.g. `{"type":"manual","mode":"amount","amount":200}`), above 0 with at most 2 decimals.

How an amount is judged and applied:
- The approval tier is the percent of the cart the amount comes to (`amount / Σ unit_price × quantity`), so a fixed amount can't sidestep the merchant's policy. Above the last tier is `DISCOUNT_ABOVE_POLICY` with the rupee cap, rounded down (rounding up would itself be over).
- More than the cart has left after its other discounts is `DISCOUNT_EXCEEDS_TOTAL`.
- The amount comes off the lines' pre-tax value like any layer (`ApplyDiscountLayer`). With GST-inclusive prices the bill drops by exactly the amount; with exclusive prices it drops by the amount plus the tax on it, which is the GST treatment of an invoice discount.
- `ApplyDiscountLayer` now gives the last line whatever rounding the others left, so the line shares add up to the layer's amount exactly (₹99.99 across three lines was ₹99.98 or ₹100.00 before). This applies to every layer.
- The audit row records `value_percent` NULL, as migrations/012 asks of every rupee-amount layer.

`GET /sales/orders/{id}/detail` returns `value_percent: null` for such rows. It used to scan the column into a non-null string, so a sale with any promotion or loyalty discount (NULL percent) would have failed to load. Discount anomaly detection (`internal/ai`) counts only rows with a percent.

POS (F7) and the admin's New sale screen have a Percent / Amount ₹ switch. Each shows the percent of the sale an amount comes to and asks for the approver at the same threshold as the server. The sale detail page lists a fixed discount as `Manual · ₹200.00`.

**Category filters include subcategories.** `GET /products?category_id=`, `GET /products/search?category_id=` and the bulk price update's category filter now match the category **and everything below it** (`db.CategorySubtreeSQL`, a recursive walk of `parent_id`, not the materialized path, which a rename leaves stale). Before, they matched the exact category only. In `adr_sports_world`, "Cricket" has no products of its own, only six subcategories holding 100, so choosing it on the POS showed nothing. Search resolves the subtree in Postgres and sends OpenSearch a `terms` filter. An unknown or malformed id matches nothing, not an error. Promotion, price-rule and commission category matching are unchanged: those are rule scopes, not browse filters, and widening them would change prices.

The POS product grid shows a second chip row with the chosen category's subcategories.

**Desktop POS local store.** `sqflite` has no Windows or Linux implementation. On a Windows till every local-store call threw, so:
- the sales history screen spun forever (it reads the offline queue before asking the server);
- the offline catalogue was never cached.

`main()` now installs the FFI SQLite factory on Windows/Linux (`lib/local/db_platform*.dart`; `sqflite_common_ffi` moved from a dev to a runtime dependency). The history screen also no longer lets a local-store failure block the server's list.

**Verified live** on a throwaway API (compose database, `acme-sports`), 21 checks:
- a parent category two levels deep;
- unknown and malformed ids;
- bulk preview by parent;
- ₹99.99 on a three-line inclusive cart: the total drops by exactly that and the shares add up;
- the approval tier, the policy cap and the remaining-value cap;
- 3-decimal and unknown-mode refusals;
- the percent path unchanged;
- the detail endpoint with NULL-percent rows;
- an exclusive-price cart.

The OpenSearch `terms` query was checked read-only on the live index (Cricket: 0 hits before, 124 after). The browser specs `fixed-discount.spec.ts` (new) and `phase14-admin-sales.spec.ts` pass. The POS dialog widget test now covers the amount mode.

---

### 3.51 Downloadable documents and branch letterheads (`internal/documents`, `migrations/049_branch_print_settings.sql`, 2026-10-17)

**What.** Sale receipts, GRNs, purchase bills and purchase returns download as PDF, each under its branch's letterhead: logo, display name, address, phone/email, GSTIN, header lines, and a footer. There are two footers: `receipt_footer` for customer-facing sale receipts (NULL = "Thank you, visit again!", '' = none) and `purchase_footer` for supplier-facing purchase documents.

**Endpoints.**
- `GET /sales/orders/{id}/receipt/pdf?format=a4|thermal`: without `format`, the branch's `receipt_format`. `thermal` is an 80 mm page exactly as long as its content.
- `GET /purchase/grn/{id}/pdf`, `GET /purchase/bills/{id}/pdf` (the GRN's lines, payments, a round-off derived as grand total minus its parts), `GET /purchase/returns/{id}/pdf`: A4.
- `GET|PUT /branches/{id}/print-settings`. PUT replaces the whole letterhead except the logo.
- `GET|PUT|DELETE /branches/{id}/print-settings/logo`. PUT takes the raw image as the body.
- `GET /branches/{id}/print-settings/preview?kind=receipt|purchase&format=`: a sample document under the saved letterhead.
- Writes need `branch.print_settings` (Merchant Admin, Branch Manager). Reads are open.

**Design.**
- **Rendered server-side** with `go-pdf/fpdf` and an embedded Geist font (it has the ₹ glyph). The web admin and the POS get the same bytes, as with `GET .../receipt/print`.
- **Domain packages build documents from their own loaders.** Sales reuses `loadReceiptDataTx`; `internal/documents` lays the page out and never queries a sale or a GRN itself.
- **Branch scope.** `branch_print_settings` carries the restrictive branch-scope policy, so a Branch Manager configures only their own branch and gets 404 for another. Document PDFs inherit the scope of the row they render.
- **Logo storage.** The logo is stored in the row (BYTEA, ≤ 512 KB). It is decoded and re-encoded on upload, which strips metadata and anything the PDF writer can't embed. A logo that later fails to decode is dropped from the page, so the document itself never fails.
- **Thermal slip.** The ESC/POS print (`printing.BuildReceipt`) now carries the letterhead name, header and receipt footer as text. The raster logo stays PDF-only because logo printing differs per printer model.
- **Audit.** Settings and logo changes are written to `audit_logs`.

**Not done.**
- Sales returns (credit notes) have no PDF yet.
- No email/WhatsApp attachment of the PDF (`receipt/notify` still sends text).
- A sale still queued offline on the POS has no PDF until it syncs.
- The A4 receipt shows tax per line, not an HSN-wise GST breakup.

### 3.52 Soft delete, the activity log, attendance with location (`migrations/050`–`052`, 2026-10-17)

**Root cause of the "could not build document" PDF error.** Migration 049 had never been applied to the host database the compose `api` connects to (only to the compose database), so `LoadLetterhead`'s join on `branch_print_settings` failed for every sale receipt, GRN, bill and return PDF. Migrations 036–048 had been applied there by hand without being recorded in `ops.schema_migrations`; they are now recorded, and 049–052 applied through `scripts/local-db.ps1`. The two PDF handlers now log the underlying error, so a repeat shows up in `docker logs`.

**Customers.** Email is optional on `POST /customers`, the walk-in path of `POST /sales/orders/{id}/customer`, and `PATCH /customers/{id}` (`""` clears it). When an email is given it must look like an address (`customers.ValidEmail`). An empty email is stored as NULL, and notifications already skip a blank recipient.

**Soft delete (`internal/softdelete`, migration 050).** Every user-facing DELETE now stamps `deleted_at`/`deleted_by` and writes an `audit_logs` delete entry with the row as it was. This covers categories, brands, tax slabs, attribute values, price lists and their items, price rules, scheduled price changes, promotions, coupons, roles, report templates, draft quotations and their lines, draft journal vouchers, and cart lines. A RESTRICTIVE RLS policy hides deleted rows, so the existing queries needed no changes. Only `db.IncludeDeleted` (`app.include_deleted = 'on'`) sees or writes them. Name and code uniques became partial (live rows only); document numbers stay fully unique. `GET /recycle-bin` and `POST /recycle-bin/{entity}/{id}/restore` (`recycle_bin.manage`) list and restore masters and drafts; restoring a price list restores the items deleted with it. Assignments are still removed physically, but are now audited: user↔role, category↔attribute, plus the internal rewrites listed in the migration header.

**Activity log (`internal/activity`, migration 051).** One `activity_logs` row per POS or web-admin request, written off the request path; when the queue is full the request writes its own row, so nothing is dropped. Each row records the user, client (`X-Client`), terminal (`X-Terminal-Id`), IP, route, status (403s included), duration, and the request body with credentials masked. Logins are covered through `internal/reqmeta`. Settings are per merchant in `audit_settings`: on/off, reads, bodies, and excluded modules (`audit` can't be excluded). `GET/PUT /audit/settings`, `GET /audit/activity`, `GET /audit/modules`. Changing the settings is written to `audit_logs`. The record-change trail (`audit_logs`) stays always on, as the Companies (Accounts) Rules require. CORS now allows `X-Client` and `X-Terminal-Id`; any new client header must be added there too, or every browser request fails at preflight.

**Attendance (migration 052).** Check-in and check-out take an optional `{latitude, longitude, accuracy_m}`. The server records the IP, user agent, client and the merchant's own terminal, and classifies the punch against the branch's geofence (`branch_geofences`), allowing for the fix's accuracy. `attendance_settings` controls punch sources, whether a location is required, and the geofence mode (`off`/`flag`/`block`). A paired POS terminal counts as a location. Work dates and late/early minutes use the branch timezone. Check-out closes the open punch from the last 20 hours, so a shift past midnight can still clock out. New endpoints: `GET /hr/attendance/me`, plus (all `hr.manage`) `GET /hr/attendance/register`, `POST /hr/attendance/mark`, `GET/PUT /hr/attendance/settings`, `GET /hr/attendance/geofences` and `PUT /hr/attendance/geofences/{branch_id}`. `PATCH /hr/attendance/{id}` now also corrects times, and requires a valid status. Corrections and marks stamp who, when and why, and go to `audit_logs`.

**Not done.**
- No retention or purge for `activity_logs` (same reasoning as `audit_logs`). It is unpartitioned; partition it once volume warrants.
- Offline POS sales are logged when they sync (`/sync/push`), not when they were rung up.
- Geolocation on Linux tills isn't available through geolocator; those punches rely on the terminal.

### 3.53 Purchase invoice import from a CSV template (`internal/purchase/import.go`, 2026-10-17)

**Why.** Supplier invoices arrive as PDFs, and the first seven were booked by a one-off script that wasn't kept (§3.48). This is the repeatable path: the invoice's lines go into a CSV template, the screen previews what will happen, and one commit books it.

**Endpoints:** `GET /purchase/imports/template[?sample=1]`, `POST /purchase/imports/preview`, `POST /purchase/imports/commit`. The body is `{supplier_id, branch_id, invoice_number, invoice_date, due_date?, freight_amount?, other_charges?, invoice_total?, csv, matches?}`. Web admin: Purchasing › Import Invoice.

**Template columns:**
- Always required: `item_name`, `quantity`, `unit_cost` (the rate before GST).
- `gst_rate` is the supplier's GST on the line.
- `line_total` is the printed line total, cross-checked against quantity × rate + GST.
- Matching keys: `sku`, `barcode`.
- For a new product: `mrp` and `sale_gst_rate` (required); `selling_price` (defaults to the MRP); `hsn_code`, `category`, `brand`.
- `batch_no` and `expiry_date`: required only for batch-tracked products.
- Common supplier headings are accepted as aliases (Items, Qty., Rate, GST %), as are values like "36 PCS" and "₹ 1,100".

**Matching.** In order: the user's choice (`matches[row]`: a variant id, or `"new"`), then barcode, then SKU, then the exact name (case and spacing ignored). A similar name is only offered as a suggestion, never applied: MERCURY + GREEN WOT (MRP ₹125) is not MERCURY + GREEN (MRP ₹85). A matched line adds to that product's stock and reports an MRP that differs from the system's.

**New products** go through catalog's own create path (`catalog.CreateSimpleProduct`): SKU = the normalised item name, as the existing catalogue does, and a generated barcode when the line has none. They are indexed in product search after commit. The category must already exist (a leaf name, or `Parent > Child`); a missing brand is created. A sale GST rate is required, because a product with no tax slab would be billed tax-free. Creating products needs `catalog.manage`.

**Commit** re-resolves everything server-side and books it in one transaction:
- brands and products;
- a GRN completed on the invoice date (stock in, Weighted Average Cost);
- the bill, with the invoice's GST, date and round-off.

`CompleteGRN` and `CreateBill` now share their cores (`completeGRNTx`, `createBillTx`) with it, so their behaviour is unchanged. The lines must reconcile with `invoice_total` to within ₹1; the difference becomes round-off. A supplier invoice number can be imported once.

**Verified** on a copy of the live database with SPORTS COM invoice SC/SL/26-27/4900 (`PurchaseInvoices/8.csv`):
- 28 lines: 3 restocked, 25 new products, 11 new brands.
- Taxable ₹26,804.41 + GST ₹98.59 = ₹26,903.00, matching the print to the paisa.
- Ledger: Dr Inventory / Dr GST Input / Cr Payable, dated 13 Oct.
- A second import of the same invoice is refused.
- The screen was driven in Chrome against the same copy.

### 3.54 Several check-ins a day; one lifecycle for every master (`migrations/053`, `054`, 2026-10-17)

**Attendance sessions (053).** Every check-in opens an `attendance_sessions` row carrying its own evidence (location, accuracy, IP, device, terminal, geofence), and the next check-out closes it. An employee can check in again after checking out, any number of times a day.

The day's `attendance` row stays one per employee per day, as the summary:
- first check-in;
- last check-out (none while a session is open);
- `hours_worked` = the sum of the closed sessions, so breaks between sessions don't count.

`recalcDay` rebuilds the summary whenever a session changes, so payroll and every existing read are unchanged. A repeat check-in while checked in does nothing; punches are serialised per employee with a transaction advisory lock, not a unique index, so a check-out forgotten days ago never blocks later check-ins. Responses carry `sessions`, and `GET /hr/attendance/me` adds `open_since`.

HR edits sessions with `PATCH /hr/attendance/sessions/{id}` and adds a missed one with `POST /hr/attendance/{id}/sessions` (both `hr.manage`, a reason required, overlaps refused, audited). The day-level `PATCH` still edits the times of a day with a single session. Existing punches were backfilled as one session each.

**Master lifecycle (054).** Every master answers create / edit / activate-deactivate / delete the same way.

| Master | What was added |
|---|---|
| Customers | `DELETE /customers/{id}` (`master_data.delete`) |
| Suppliers | `DELETE /suppliers/{id}` (`master_data.delete`) |
| Branches | `DELETE /branches/{id}` (`master_data.delete`). Refused for the last branch or one still holding stock; deactivates its terminals |
| Employees | `PATCH` takes name, phone, email and status; `DELETE /hr/employees/{id}` (`hr.manage`). Never yourself, never the last role administrator |
| Chart of accounts | `PATCH /accounting/accounts/{id}` and `DELETE` (`accounting.manage`). System accounts: rename only. Code and type are fixed once posted to. `GET ?status=` |
| Shifts | `status` column; `PATCH /hr/shifts/{id}` and `DELETE` (`hr.manage`); `GET ?status=` |
| Attributes | `status` column; `PATCH /attributes/{id}` and `DELETE` (`catalog.manage`). Name and type are fixed once variants use the attribute |

Categories, brands and tax slabs (GST) already had all four.

Every delete goes through `softdelete.MasterDelete`:
1. the row is locked;
2. the master's own rules are checked;
3. the foreign keys pointing at it are counted (`internal/dependencies`, minus the tables in `dependencies.SkipFor`, which belong to the record rather than use it);
4. the answer is 409 `IN_USE` with the list, or a soft delete into the Recycle Bin (migrations/050 mechanics; restorable).

`GET /dependencies/{entity}/{id}` uses the same skip lists, so the web admin's dialog and the delete always agree.

Uniqueness covers live rows only for branch code and employee email, phone and employee code. Account codes stay fully unique.

POS terminals keep activate/deactivate only: `pos_terminals` has no RLS (PIN login reads it before a tenant is known), so it can't take the soft-delete policy.

**Web admin.** One shared `MasterRowActions` (Edit, Activate/Deactivate with confirmation, Delete with the dependency preflight) is used on customers, suppliers, branches, employees, chart of accounts, shifts and attributes. The attendance register lists each day's sessions with their evidence, Edit per session and "+ Add session". Check-in in the header and on the POS offers "Check in again" after a check-out.

**Verified:**
- 38 API checks against a copy of the live database.
- `master-lifecycle.spec.ts` (5 tests) in Chrome on both the live copy and the seed data.
- Regression: the customers, HR & payroll, promotions, Phase 11 masters, purchase-and-accounting and audit/attendance specs (24 tests) pass. Three pre-existing assertions were made exact, because the new row-action buttons share text with cell names.
- POS: 52 tests pass, including a check-in-again test.

### 3.55 Live stock in product search and pricing; both screens on the shared list kit (2026-10-17)

**API.** `db.StockByVariant` reads live quantities for a page of variants, summed over the branches the caller may see (`stock_levels` is branch-scoped), or for one branch with `?branch_id=`.
- `GET /products/search` adds `on_hand`, `reserved` and `available` to each hit.
- `GET /products` adds `on_hand` and `available` to each variant.

Quantities come from Postgres on every request, never from the search index, which would be stale after the next sale. Category (with subcategories) and brand filters on search already existed server-side.

**Web admin.**

| Screen | Change |
|---|---|
| Product Search | Moved onto `DataTable`. Category and brand pickers, debounced price bounds, an Available column (on hand shown underneath when carts hold some), filters kept in the URL, paging. "Edit price" opens Pricing searched to that SKU |
| Pricing | `PageHeader`, `DataTable`, URL-kept category and brand filters, 50 rows by default, Available column. The price edit is a dialog (pencil row action) with the same reason and below-cost override rule. Row-click doesn't edit, because the GST basis and barcode cells are controls. Calculator and GST default sit side by side below; bulk update is unchanged |

**Verified:**
- On a copy of the live database: search and pricing quantities match `stock_levels`.
- Chrome: the brand and category filters narrow the search, the Available column shows, and the price dialog opens.
- Seed regression: the pricing (override, bulk), tax-inclusive, barcode, products and session-expiry specs pass.

### 3.56 Voiding a held order (`internal/sales/void_held.go`, `migrations/055`, 2026-10-17)

`POST /sales/orders/{id}/void-held {reason}` drops a parked cart for good.

**What it does.** Nothing was sold, so nothing is reversed:
- active stock reservations are released, so the items are sellable at once rather than when the hold expires;
- batch allocations are released;
- any coupon use and redeemed loyalty points are given back (the statements `clearDiscountLayers` uses);
- the order becomes `held_voided`, with `void_reason`, `voided_at` and `voided_by`;
- its lines and totals stay as the record;
- an `audit_logs` entry carries the reason.

**Who may.** The cashier who held it, or anyone with `sales.void`, checked in the handler. A reason is required. A second void, or a recall afterwards, is refused.

**Why its own status.** `voided` means a reversed sale, and is counted by sales history, the shift X/Z void count and the AI per-cashier void-rate anomaly. A dropped hold would distort all three. So `held_voided` is listed in sales history only with `?status=held_voided`, and the report builder's Sales dataset leaves it out. Finalized-sale voids now also stamp `voided_at`/`voided_by`.

**Clients.**
- POS: Held Orders → a delete button per row, with a required-reason dialog. Tapping a row still recalls it.
- Web admin: on a held order's sale page, "Void held order" (the server decides permission); a "Hold voided" filter on Sales.

**Verified** on the seed data: 14 API checks (reservations released, 403 for another cashier without `sales.void`, own-cashier void, double void, recall refused, history and summary untouched, audit entry); the POS widget test; and the `void-held-order.spec.ts` and Phase 14 admin-sales browser specs.

**Ops script.** `scripts/release-order.ps1 -OrderId <id> -Reason "…" [-By <email>] [-Commit]` (with `release-order.sql`) does the same release for a stuck open cart or held order that the POS can no longer reach. It runs as a dry run unless `-Commit` is given. It refuses an order that isn't `cart`/`held`, or one with a captured payment. It writes the audit entry with the `internal/audit/log.go` checksum formula, so `GET /audit-logs/verify` stays valid.

### 3.57 Category promotions include sub-categories (`internal/promotions/apply.go`, 2026-10-17)

The bug: a category-level promotion matched only products filed directly under its category. Products usually sit under a leaf category (Cricket > Cricket Pad), so a promotion on "Cricket" missed 101 of its 103 products, even though the web form says "Includes its sub-categories".

The fix: `loadEligiblePromotionDefs` now loads each category promotion's subtree with `db.CategorySubtree`, the same helper product search and pricing filters use. `matchLines` matches a line whose category is anywhere in that subtree. Product-level and order-level promotions are unchanged.

**Verified:** `apply_test.go`. Also checked on a copy of the live data: a cart with a Cricket Pad item, a Cricket item and a Footwear item got 30% off the first two and nothing off the third.

### 3.58 Best price per line; promotions apply when the payment sheet opens (2026-10-17)

**Best price per line** (`planPromotions`). The old rule: when any exclusive promotion was eligible, only the single largest one applied to the whole order. So "Cricket 30%" beat "Cricket Pad 40%" and the pad was charged at 30%. Now:
1. Each promotion is evaluated on all the lines it matches, and each line's share of its discount is worked out pro rata.
2. Each line goes to the exclusive promotion with the largest share for it. When the stackable promotions' combined share for a line is larger, the line goes to them instead.
3. On a tie, the more specific promotion wins: a product promotion beats a category one, a narrower category beats a wider one, and any of them beats an order-wide promotion.
4. Each promotion is re-evaluated on the lines it won. One that no longer qualifies there (a volume tier or BOGO set now short) is dropped and the plan is remade without it, so its lines fall back to their next-best offer.

Each promotion's discount is still one `sales_order_discounts` layer, applied only to the lines it won.

**Idempotent.** `POST /sales/orders/{id}/promotions/apply` is now a re-evaluation; before, each call added another layer, so calling it twice took 30% and then 30% of the rest.
- When promotions are the cart's only discounts, they are re-planned from the undiscounted cart. Nothing is written when the plan is unchanged (the response carries `unchanged: true`). Otherwise the promotion layers are cleared and the new plan applied, which picks up a customer attached since, or a promotion that started or ended.
- When a coupon, manual or loyalty discount sits on top of applied promotions, the cart is left exactly as it is. A line edit already clears every layer (`clearDiscountLayers`), so the next call starts over.

**POS.** The payment sheet calls apply when it opens, for a server-backed cart while online. "Complete sale" waits for it to finish. The cashier sees "Promotions applied: ₹X off" only when the total dropped; a failure stays quiet, and the **Apply promotions** button is still there to retry. In the web admin, the promotion form's Stacking field explains the best-price rule.

**Verified:**
- `apply_test.go`: best price per line; a weaker sub-category offer losing; a tie going to the more specific offer; stackable against exclusive; fallback when a winner no longer qualifies; `samePlan`.
- 13 API checks on a copy of the live data:
  - a second sheet-open leaves the cart unchanged, with one layer;
  - adding a "Cricket Pad 40%" offer re-plans the same cart (pad 40%, kit 30%);
  - a weaker 20% pad offer never wins;
  - with the 40% offer off, the pad gets 30%, not 20%;
  - a manual discount on top is left alone;
  - after a line removal the promotions re-apply.

### 3.59 Promotions as items go in; releasing an open cart (2026-10-17)

**Promotions on every cart change.** `sales.Handler.OnCartChange` (wired to `promotions.Reapply` in the router) runs after:
- adding a line, changing a quantity or removing a line (their responses already carry the discount);
- attaching a customer, whose segment can bring a promotion in.

It runs in a savepoint (`cart_change.go`): a promotion that fails to evaluate is logged and rolled back, and never costs the cashier the scan. Same idempotent rules as §3.58, so the payment sheet's call is now normally `unchanged`.

`discounts_cleared` on a line edit is now true only when a discount applied **by hand** (manual, coupon, loyalty) was undone; promotions alone come straight back. Adding a line doesn't clear layers (unchanged): with a manual discount already on the cart, a new line gets no promotion until a line edit clears and re-plans everything.

**Releasing an unpaid order.** `POST /sales/orders/{id}/release {reason}` is VoidHeld (§3.56) for an open cart as well as a held order: same steps, same `held_voided` status, shown as **"Released"**. `/void-held` keeps its held-only behaviour.
- Someone else's cart that is still being worked on (an active stock reservation, i.e. a line added within the 15-minute reservation window, or an empty cart opened within it) → 409 `CART_IN_USE`. The cart's own cashier may release it at any time.
- Anything other than `cart`/`held` → 409 `ORDER_NOT_RELEASABLE`.
- `GET /sales/orders?status=open` lists open carts and held orders together (never in the default list); the summary still counts finished sales only.

**Web admin.**
- The sale page shows **Release cart** for an open cart.
- The Sales list has an **Open carts & held** filter; `held_voided` is labelled "Released (unsold)".
- **New sale** shows each line's offer as it's added ("Offer −₹200.00"), has **Discard sale** (releases the cart and starts a fresh one) and warns before the browser leaves a sale with items in it. Abandoned back-office sales were the source of the stuck carts found on 2026-10-17.

**Verified.**
- Go tests pass; POS 53 tests pass.
- The new `release-cart-promotions.spec.ts` passes, along with `void-held-order`, `phase14-admin-sales` and `promotions`. It covers: offer on add, Discard sale releasing the stock, a till cart found under Open carts & held, `CART_IN_USE` for another user, and release by its own cashier.
- Nine other cart-touching specs were run as well:
  - `price-lists`, `phase16-report-builder`, `credit`, `documents`, `notifications`, `pharmacy` and others passed.
  - `einvoice`, `fixed-discount` (the seed bat's price has drifted), `grocery`, `payment-gateway-reconciliation` and `phase10-pricing` fail identically against an API built from the previous commit, so they predate this change.
  - `phase15-approval-policies` is stale: the Inventory screen's product field became a typeahead. When it times out it leaves `stock_adjust_approval_above` at 100, which blocks later specs' stock top-ups; reset it after such a run.

### 3.60 X and Z reports (2026-10-18)

**X = one till's shift, Z = one branch's business day** (the user's definition). The shift report that `pos_shifts` already kept (live while open, frozen in `pos_shifts.z_report` at the close) is the **X report**; the POS and web now call a closed shift's report "X report (final)". The stored JSON keeps `kind: "Z"` for a closed shift, so nothing already saved changes.

**The day's Z report** (`internal/sales/day_report.go`, `GET /reports/z-report?branch_id=&date=`):
- The business day is the calendar day in IST, whatever the database's time zone (a fixed +05:30 zone, so the distroless image needs no tzdata). A sale counts at `COALESCE(device_created_at, finalized_at)`, the same moment as the X report and the cash count.
- Contents:
  - sales (bills, subtotal, discounts, tax, net, credit, average bill, first and last bill number);
  - tenders, plus `credit` for the on-account part;
  - channels; GST by the product slab's rate; cashiers;
  - returns by refund method;
  - voided sales; released carts (`held_voided`, by `voided_at`);
  - the branch's cash flow over the day (`accounting.ComputeCashFlow` with the day's window);
  - every shift open at any point of the day, with its own X figures, count and variance.
- **Closing a day** (`POST /reports/z-report/close {branch_id, date}`, `reports.day_close`):
  - who can: Merchant Admin and Branch Manager by default (migration 056);
  - what it does: freezes the report in `z_reports` with the branch's next Z number (one close at a time per branch: `SELECT … FOR UPDATE` on the branch);
  - refusals: today or later → `DAY_NOT_OVER`; a shift of the day still open → `SHIFT_STILL_OPEN`;
  - idempotent on (branch, date): closing a closed day returns it with `replayed: true`;
  - a closed day is always shown frozen, and if the live figures have moved since (a sale synced late, a later void), the response carries `changed_since_close` instead of rewriting the printed report.
- `GET /reports/z-reports?branch_id=&from=&to=` lists closed days. `z_reports` has the tenant and branch-scope policies.

**Printing.** `printing.BuildReport` lays out a heading and label/value sections on a 32-column receipt, the same way `BuildReceipt` lays out a sale. Two endpoints return the ESC/POS bytes:
- `GET /pos-shifts/{id}/report/print` — the X report;
- `GET /reports/z-report/print?branch_id=&date=` — the Z report.

The web prints either through the browser (paper or PDF); the shell's sidebar and header are `print:hidden` now.

`GET /pos-shifts` rows gained `branch_name`, `closed_by`, and (closed shifts) `order_count`/`net_sales`; `GET /pos-shifts/{id}` gained `branch_name`.

**Screens.**
- Web: **Reports → X & Z Reports**:
  - X tab: shifts filtered by branch, till, status and dates; open one for its X report.
  - Z tab: the branch's day, Close day, and the closed-days history.
- POS: **menu → X / Z reports** (`till_reports_screen.dart`):
  - X tab: this till's or the branch's shifts by dates.
  - Z tab: the day by date, printed to the receipt printer; Close day for a day that has ended.
- The shift screen prints the X report too.

### 3.61 The party on journal vouchers (2026-10-18)

Found:
- The voucher form had no party fields at all.
- The older `POST /accounting/journal-entries` dropped `party_type`/`party_id` before saving. On live, every manual line on 1100/2002 had no party.
- The journal entry page showed only the type.

Now:
- **Validation** (`vouchers.go validate` and `writeVoucherLines`):
  - a party is all or nothing;
  - its id must be a real customer or supplier;
  - a line on a control account must name the matching kind: **1100 Accounts Receivable → a customer, 2002 Accounts Payable → a supplier**. That way the party ledger keeps agreeing with the control account.
- **Responses:** voucher lines and journal entry lines return `party_name`.
- **Journal list:** `GET /accounting/journal-entries` takes `party_id`, and its CSV export gains a `party_name` column.
- **Party ledger:** `GET /accounting/party-ledger` gains:
  - `from`/`to`, with an `opening_balance`;
  - entry id, number, account and a running balance per line;
  - `party_name` and the totals.
  - The cash book's lines carry the same fields.
- **Web:**
  - The voucher form has a Party column: type, then a server-searched picker (`PartyPicker`). Choosing 1100 or 2002 sets the type, and Post stays disabled until the party is chosen.
  - Voucher and journal entry pages show the party, linked to its ledger.
  - The party ledger page searches parties, takes dates, shows a running balance and prints as a statement.

### 3.62 The sales dashboard (2026-10-18)

`internal/dashboard`; `GET /dashboard?from=&to=&branch_id=&channel=` returns the caller's widgets and their data in one call.

**Widgets:**
- headline figures: today, the week and the month so far, and the average bill, each against the same days of the period before;
- sales tracking: month-to-date against the target and against last month, day by day; the projection; ₹ needed per day; the Indian financial year to date against the year before;
- daily sales (the chosen dates); weekly sales (12 weeks to the end date); monthly sales (12 months, beside the same month a year before);
- payment mix; top 10 products; top 10 categories; sales by branch; sales by hour.

**What counts as a sale.** Completed sales (finalized, or partly or fully refunded since; never voids or open carts) at their grand total, counted on their IST day. The dates are capped at 366 days.

**Access by role** (migration 056):
- `dashboard.view` is needed to see the dashboard at all. Merchant Admin has it by default, and Roles & Permissions grants it to any other role. Without it, `DASHBOARD_NOT_ALLOWED` is returned and the page shows its shortcuts.
- `dashboard.configure` (Merchant Admin) chooses each role's widgets and their order in `dashboard_role_widgets`, through `PUT /dashboard/roles/{id} {widgets | null}`.
  - A role with no row sees every widget.
  - Someone with several roles sees the union of their roles' widgets.
- Branch scope applies as everywhere, so a Branch Manager's dashboard covers their own branches.

**Targets.** `PUT /dashboard/targets` sets one monthly target per branch plus one for the whole business (`sales_targets`). When no branch is picked, tracking uses the whole-business target, or else the sum of the branch targets.

**Web.**
- The dashboard is drawn with recharts 3.9 (a new dependency of `erp-web-admin`).
- Filters: date presets or custom dates, branch, and channel. The page refreshes every two minutes.
- **Customize** (`/dashboard/settings`) sets the widgets per role and the targets.
- Recharts makes each chart focusable for keyboard users. After a client-side navigation from the dashboard that left nothing focused, Tab used to resume past the end of the next page. The app shell now puts focus back at the top on navigation, so the skip link is again the first Tab stop on every page.

### 3.63 The standard report library and saved reports (2026-10-18)

`internal/reportbuilder/library.go` holds 37 ready-made reports, in eight groups, over the builder's allow-listed datasets. They therefore share its compiler, limits, branch scope and background exports.

| Group | Reports |
|---|---|
| Sales | register; daily and monthly summaries; by branch, cashier and customer; by hour |
| Items | item-wise, category-wise and brand-wise sales; items sold register; GST rate summary |
| Payments | by method, daily by method, register |
| Stock | on hand, valuation by category, low stock, movement register and summary |
| Products | price list, lowest margins |
| Purchases | register, by supplier, outstanding payables, items purchased, by product |
| Accounts | profit and loss (and monthly), journal report, trial balance, general ledger, ledger by party |
| Audit | audit report, changes by user, sales audit report and summary |

**New datasets:**
- `purchases` (supplier bills);
- `purchase_items` (completed GRN lines);
- `audit_log`;
- `sales_audit`: voids, released carts, returns, manual discounts and open-price lines, with who did and who approved each;
- `profit_loss`: ledger income and expenses plus the cost of goods sold at the current cost price, less items restocked by returns. Amounts are signed, so their total is the profit.
- `journal_lines` gained `party_type` and `party`.

Datasets marked **statutory** are not limited by the plan's report history, matching `subscriptions.retentionRoutes`' rule: sales, payments, the ledger, purchases and the audit trail.

**Periods.** `Spec.period` (`today`, `this_week` … `this_fy`, `last_fy`; IST; weeks start Monday, the financial year in April) is used when no dates are given. A saved "this month" therefore always means the current month.

**Endpoints** (every plan, any signed-in user, inside their branch scope):
- `GET /reports/library`.
- `POST /reports/library/{key}/run` (preview of the first 1,000 rows, with the dates covered) and `/export` (CSV or XLSX in the background, recorded with `report_runs.library_key`, so the runner skips the builder's plan check).
- Saved reports: `POST /reports/saved` keeps a library report with its filters and period (`report_templates.library_key`). `GET /reports/saved` lists those along with the builder's own templates. `POST /reports/saved/{id}/run`, `/export` and `DELETE` work on one; a built template still needs the builder's plan feature.
- Generated reports: `GET /reports/runs` and `/reports/runs/{id}/download`. `POST /reports/runs/{id}/regenerate {format?, refresh? | date_from+date_to}` produces it again with the same dates, with its period re-read as of today, or with other dates.

**Web:**
- **Report Library**: groups, search, period or custom dates, quick filters, run with a totals row (shown as "Profit" on the P&L), Print/PDF, CSV and Excel, and Save to my reports.
- **Saved Reports**: saved reports to run, export or delete, and generated reports to download or regenerate.

### Verified (2026-10-18)

- **Go:** build, vet and test all pass, including new tests for the library (every report compiles; periods), report printing, and padRow.
- **Dry run against a fresh copy of live** (`erp_dryrun` with 056 applied, test API on :8082): every check in `verify_round10.py` passed, about 100 in all. They cover:
  - party validation, legacy-path party, party names, ledger running and opening balance, CSV column, party filter;
  - X print; Z today/yesterday; `DAY_NOT_OVER`; close, replay, list and print of a past day;
  - dashboard defaults and filters, targets, role widgets and reset;
  - all 37 library reports run, the trial balance balances, P&L, saved/run/export/download/regenerate.
- **POS:** `flutter analyze` is clean. All 54 tests pass, including the new `till_reports_test.dart`; `shift_test` now expects "X report (final)".
- **Web:**
  - `tsc` and `lint` are clean.
  - The new `reports-round10.spec.ts` passes, twice in a row. It covers: a voucher's party through to the party ledger; X by shift and the Z close of a past day; widgets per role, the target, and no dashboard for a cashier; the library through to regenerating an export.
  - `phase14-jv-workflow` passes with its CSV header now ending in `party_name`, along with `phase13-shifts`, `reports`, `phase16-report-builder`, `purchase-and-accounting`, `rbac`, `release-cart-promotions` and `phase11-a11y` (after the focus fix).

### 3.64 Book totals from the server; e-invoices on the sale (2026-10-19)

**Day Book and Cash Book totals.** The web app doesn't add money up itself, so the server now returns the totals, summed in SQL as `NUMERIC(14,2)` text:
- `GET /accounting/day-book` adds `total_debit`/`total_credit` for the day, and the same two fields on each entry.
- `GET /accounting/cash-book` adds `total_debit` (money in) and `total_credit` (money out). `net_movement` is now `SUM(debit − credit)` in SQL, not a float sum; each line's running balance is unchanged.

All fields are additive, so existing callers are unaffected. A day with nothing posted returns `"0.00"`.

**E-invoice and e-way bill on the sale.** `/sales/{id}` shows both documents for a completed sale, when the plan includes `gst_compliance`, with generate and cancel. The web component is `EInvoiceDocuments`; writes still need `einvoice.manage`. `/e-invoicing` stays as the lookup by order ID and opens straight onto one with `?order_id=`. The component fixes two things in the old page: the e-invoice and e-way bill no longer share one cancel-reason field, and a document can't be generated twice by a double-click.

### 3.65 Purchase orders: PO → GRN → purchase invoice; quotation PDF (2026-10-19)

`migrations/057_purchase_orders.sql` adds the formal purchase flow that migration 006 deferred. It is additive: a GRN without a PO (direct receipt, the invoice importer) behaves exactly as before.

- **PO** (`purchase_orders`, `purchase_order_lines`): supplier, delivery branch, expected date, lines with ordered quantity and agreed unit cost. It never moves stock or posts to the books. Branch-scoped by RLS like GRNs (migration 044).
- **Status:** `draft` (lines editable) → `open` (issued) → `partially_received` → `completed`. `draft`/`open` with no GRN → `cancelled`. `partially_received` → `closed` (short-closed, reason required, refused while a draft GRN is open).
- **Receiving:** `POST /purchase/orders/{id}/grn {lines:[{po_line_id, quantity, unit_cost?, batch_no?, expiry_date?}], freight_amount?, other_charges?, notes?}` creates a draft GRN linked to the PO (`goods_receipt_notes.purchase_order_id`, `goods_receipt_lines.po_line_id`). A line may receive any quantity up to what is pending; `unit_cost` defaults to the PO's. `POST /purchase/grn/{id}/lines` on a PO-linked GRN accepts only that PO's items and maps them to the PO line. Many GRNs per PO.
- **Completion is the authoritative point.** `completeGRNTx` locks the PO row, refuses an over-receipt (`PO_OVER_RECEIPT`) before any stock moves, adds the quantities to `received_qty`, and sets the PO to `partially_received` or, once nothing is pending, `completed`. A `CHECK (received_qty <= quantity)` backs this up. Draft GRNs never count as received.
- **Purchase invoice** is the existing purchase bill, one per GRN, so the ledger posting is unchanged. New guard: a GRN can be billed only once (`GRN_ALREADY_BILLED`, with a row lock on the GRN). Previously nothing stopped a second bill doubling the payable.
- **Read side:** `GET /purchase/orders` follows the Phase 11 list convention (`q`, `status` incl. `pending`, `supplier_id`, `branch_id`, `sort`, `page`, `limit`, `total`), with ordered/received totals. `GET /purchase/orders/{id}` returns lines with `received_qty`/`pending_qty` and the GRNs with their bills. GRN responses add `purchase_order_id`, `po_number`, `bill_id`, `bill_number`, and each line's `po_line_id`; the GRN list adds `purchase_order_id`, `po_number`, `billed` and a `purchase_order_id` filter. All additive.
- **PDFs:** `GET /purchase/orders/{id}/pdf` (supplier-facing letterhead footer; draft/cancelled/closed stamped). GRN and bill PDFs now show the PO number.
- **Access:** same as GRNs and bills today (any authenticated user, branch-scoped). There are no purchase permissions yet; adding `purchase.manage`/`purchase.approve` is the natural next step if issuing a PO should need approval.

**B2B quotation PDF.** `GET /quotations/{id}/pdf`: an A4 "QUOTATION" under the branch letterhead (customer-facing footer), with the customer's company, contact, address and GSTIN, valid-until date, lines with rate/GST/amount, and totals. Draft, rejected and expired quotes print with a stamp. The web Quotations page has Download PDF and Print.

Verified on a fresh database built from all 57 migrations: an API script covering every transition and refusal above (32 checks), stock and WAC per GRN, balanced purchase journals, and the web flows in `e2e/purchase-orders.spec.ts` and `e2e/quotations.spec.ts`.

### 3.66 Deleting a draft or open PO and a draft GRN (2026-10-19)

`migrations/058_purchase_draft_delete.sql` puts `purchase_orders`, `purchase_order_lines`, `goods_receipt_notes` and `goods_receipt_lines` under the migration 050 soft delete: a deleted row is stamped, audited (with the optional `?reason=`), hidden from every query by RLS, and restorable from the recycle bin (`purchase_order`, `grn`) together with its lines.

- `DELETE /purchase/orders/{id}?reason=`: a `draft` or `open` PO with no GRN against it. A PO with a draft GRN answers `PO_HAS_RECEIPTS` (delete the GRN first); anything else `PO_NOT_DELETABLE` (cancel, or close short).
- `DELETE /purchase/grn/{id}?reason=`: a `draft` GRN only, with or without a PO, and not referenced by a purchase return. A draft has moved no stock, cost or PO quantity, so nothing is reversed; the PO's pending quantity is free again at once. Locks the GRN and its PO, like completion.
- Restoring a GRN whose PO is deleted is refused (`RESTORE_CONFLICT`); restore the PO first. A restored draft GRN is checked against pending again when it completes.

Web: a Delete button with a reason on the PO page (draft/open, no GRN) and the GRN page (draft), via `components/purchase/delete-document-dialog.tsx`. An open PO keeps its Cancel button for orders the supplier already has. Verified on a fresh database: 27 API checks, and the web flow in `e2e/purchase-orders.spec.ts`.

### 3.67 Sale round-off waiver (2026-10-19)

A bill of ₹105.75 settled for ₹105.00: the ₹0.75 is waived. `migrations/059_sale_round_off.sql`; the rules live in `internal/sales/round_off.go`.

- **Setting** (Sales Policy, `sales.settings`): `sales_settings.round_off_max` (₹0–5; 0 = off, the default) and `round_off_auto` (the till starts with the paise waived). `GET/PUT /sales/settings` carry both; a PUT that omits them keeps them, so the older return-policy form doesn't switch them off.
- **The invoice is not changed.** subtotal, discount, tax and `grand_total` stay as billed (GST untouched). `sales_orders.round_off` is the signed adjustment (−0.75; never positive, at least −5); payable = `grand_total + round_off`.
- **Checkout** takes an optional `round_off` (signed). It is checked against the setting, the ₹5 ceiling and the bill; the tenders must cover the payable amount. Omitted = 0, so the request and its result are exactly as before. Order, receipt, detail and history responses add `round_off` and `payable_total`.
- **Ledger:** the sale entry debits the waiver to Round Off (5005, the account supplier round-off already uses): Dr tenders + Dr Round Off = Cr Sales Revenue + Cr GST Payable.
- **Void** credits the waiver back to Round Off. **Returns** give it back so the refunds never add up to more than was paid. After each return, the waiver given back so far is max(0, waiver − value still unreturned), stored in `sales_returns.round_off`. The refund is the goods' value less that, and Round Off is credited with it. In practice the last items returned absorb it: on a ₹5,425.64 sale paid ₹5,425.00, refunds are ₹2,712.82 then ₹2,712.18.
- **Offline sync** (`POST /sync/push`) takes `round_off` per order and checks only the ₹5 ceiling (the sale already happened). The POS stores it in its local queue (SQLite v5).
- **Receipts:** JSON, ESC/POS and PDF print Total, Round off and Net payable when there is a waiver, and are unchanged otherwise.
- **Reports** count sales at what was paid (`grand_total + round_off`), so sales totals equal the tenders:
  - X and Z reports: `net_sales` plus `round_off_total` (Z: subtotal − discounts + tax + round-off = net sales). The printed reports have a Round off line.
  - Daily sales: `round_off_total`, `net_total`. Consolidated sales: `net_total`, `total_net_total`.
  - Sales summary: `net_sales` plus `round_off_total`. Dashboard figures and customer spend use the net amount.
  - Report builder: `round_off` and `net_total` columns, used by the sales library reports.
  - GST: GSTR-1 invoice value and the e-invoice/e-way-bill document value use the rounded invoice value; taxable value and tax are unchanged.
  - Every existing sale has `round_off = 0`, so all historical figures are identical. A day frozen before this has no `round_off_total` and doesn't show a false "changed since close".

Verified on a fresh database built from all migrations: an API script of 47 checks (settings, refusals, ledger balance, receipt, split tender, returns, void, sync, every report reconciling to the tenders), Go unit tests, the POS widget test (offline sale with a waiver queued for sync), and `e2e/round-off.spec.ts` (Sales Policy → back-office sale → return).

### 3.68 GST split on bills and invoices — CGST + SGST / IGST, merchant and branch level (2026-10-19)

Every sale invoice, receipt, quotation and purchase bill shows CGST and SGST separately for an intra-state supply and IGST for an inter-state one, and every report and GST return carries the same split. A merchant outside India uses a single tax under its own label. `migrations/060_tax_split.sql`; Go rules in `internal/taxes`.

- **Settings** (`tax.settings`, Merchant Admin; Web Admin → Finance → Tax Settings): `tax_settings` holds the merchant default (`branch_id` NULL) and per-branch overrides. A branch's NULL regime or label inherits the merchant's.
  - `regime`: `gst_split` (the default; also used when there is no row) or `single`.
  - `tax_label`: e.g. VAT, Sales Tax, or GST.
  - `state_code`: the GST state the branch supplies from. When unset it comes from the branch GSTIN, then the merchant's setting, then the merchant GSTIN (`app_branch_state()`).
  - Endpoints: `GET /tax/settings` (with the state list), `PUT /tax/settings`, `PUT /tax/settings/branches/{id}` (all null = inherit, row removed) and `GET /tax/regime?branch_id=` (the POS). Every change is audited.
- **Place of supply is fixed on the sale.** A trigger sets `sales_orders.place_of_supply` and `inter_state` while the order is a cart or held, and freezes them at checkout and sync, so a later GSTIN change never rewrites an invoice. The rule is the customer's GSTIN state, else the branch's state; it is inter-state when both are known and differ. A walk-in or B2C sale is always intra-state.
- **Line snapshots:** `sales_order_lines` and `quotation_lines` gain `tax_rate` (the GST rate, cess excluded) and `cess_amount`. A trigger sets them from the product's slab whenever a line's tax is written (cart, quantity edit, discount layers, sync push). Existing lines get the rate their own figures imply.
- **The split is derived, never stored per line.** Intra-state: CGST = round((tax − cess)/2), SGST = the rest. Inter-state: IGST = tax − cess. The SQL functions `gst_cgst` / `gst_sgst` / `gst_igst` and the Go `taxes.SplitLine` apply the same rule, so the invoice, the receipt, the Z report and GSTR-1 agree to the paisa. Tax amounts, totals, the journal (one GST Payable / GST Input posting) and stock are unchanged.
- **Responses** (additive):
  - Cart, order, receipt and detail carry `tax_breakup`: regime, label, `inter_state`, `place_of_supply`, the CGST/SGST/IGST/cess totals, the printed `rows` (e.g. "CGST @ 9%") and a rate-wise `summary`.
  - Order and detail lines also carry `tax_rate`, `hsn_code` and their `cgst_amount` / `sgst_amount` / `igst_amount` / `cess_amount`. The receipt adds `customer_gstin`.
  - Quotations carry the same breakup, with the place of supply computed live from the customer.
- **Documents** (`internal/documents/tax.go`):
  - A GST invoice prints a Taxable column, a GST % column and either CGST + SGST or IGST columns, with HSN under the item. The totals list each tax, followed by a rate-wise tax summary table. The place of supply and the buyer's GSTIN appear in the header.
  - Single tax: one column and one total under the label.
  - The thermal slip (ESC/POS and 80 mm PDF) prints the tax lines, adds per-rate lines when a bill mixes rates, and shows the place of supply.
- **Purchase bills:**
  - New columns: `purchase_bills.cgst_amount`, `sgst_amount`, `igst_amount`, `cess_amount` and `inter_state`. A CHECK constraint makes them add up to `tax_total`.
  - `POST /purchase/bills` takes the amounts (they must add up, `TAX_SPLIT_MISMATCH`, or they set `tax_total` when it's 0), or `inter_state`, or neither. With neither, the supplier's GSTIN state is compared with the branch's.
  - Responses add the amounts and `tax_rows`; the bill PDF prints them.
  - Existing bills were split the same way: intra-state 50/50, which is what GSTR-3B already assumed.
- **Reports:**
  - GSTR-1 uses each line's stored split and the sale's own place of supply (B2B POS = the invoice's; B2CS gets INTRA/INTER).
  - GSTR-3B: outward tax by head from the same split; ITC by head from the period's bills, scaled to the GST Input ledger total.
  - E-invoice items carry the split, and the e-way bill uses the sale's own `inter_state`.
  - Z report: `cgst_total` / `sgst_total` / `igst_total` / `cess_total`, the split per rate and the printed heads (all omitted on a day frozen before this).
  - Daily sales and the sales summary: `cgst_total` etc.
  - Report builder: `cgst` / `sgst` / `igst` / `cess` / `place_of_supply` / `inter_state` on sales, items sold and purchases, used by the daily and monthly sales, GST-by-rate and purchase register library reports.
- **Clients:** the Web Admin shows the split on New sale, the sale page (CGST/SGST or IGST columns, place of supply, summary), quotations, purchase bills (the form chooses auto / CGST + SGST / IGST), Daily sales, X/Z and the sales list summary. The POS cart, receipt screen and Z screen show the rows. An offline cart splits locally under the cached regime (`TaxBreakup.local`, the same odd-paisa rule).

Verified on a fresh database built from all migrations:
- An API script of 61 checks: settings and refusals, walk-in CGST + SGST, a Tamil Nadu B2B customer billed IGST, the frozen place of supply, a cart switched between customers, a VAT branch override, a branch state override, three purchase-bill paths and the mismatch refusal, offline sync, GSTR-1 B2B/B2CS/HSN, GSTR-3B outward and ITC, Z/daily/summary heads adding up to the tax, library reports, quotations, and every line's split adding up to its tax.
- Go and POS unit tests (updated billing goldens: CGST/SGST replace the single Tax line).
- `e2e/tax-split.spec.ts`, with `round-off`, `phase14-admin-sales`, `purchase-orders` and `quotations` re-run.

### 3.69 Currency, credit notes, ship-to state and B2CL (2026-10-19)

Follow-ups to §3.68. `migrations/061_currency_ship_to.sql`.

- **Currency per merchant, with a branch override.**
  - `tax_settings.currency_code` (ISO 4217) and `currency_symbol` are set as a pair at one level; no row means INR / ₹. `GET/PUT /tax/settings` and the branch PUT carry them (code without symbol: 400), and `GET /tax/regime` returns the branch's.
  - Amounts are never converted; this only names them.
  - Documents: builders still format INR. `documents.Render` renames and regroups every amount for a non-INR branch (`currency.go`: "₹1,23,456.50" becomes "$123,456.50" or "AED 123,456.50"). An INR document is untouched.
  - The POS formats in its branch's currency (`PosCurrency`). The Web Admin uses the merchant's (`lib/currency.tsx`; `rupees()` reads it), because the back office adds branches together.
  - Indian-statute payroll screens (PF/ESI/LWF) and the SaaS console's own price list stay in ₹.
- **Credit notes.**
  - A sales return is a credit note against its invoice. Its tax is split as the invoice charged it (the invoice's `inter_state`), and each line's cess is its share of the invoice line's.
  - Every return response (`loadReturn`: create, list, sale detail) carries `tax_breakup`.
  - `GET /sales/returns/{id}/pdf[?format=thermal]` renders a CREDIT NOTE: the invoice it reverses, place of supply, lines with taxable value and CGST/SGST or IGST, any round-off returned, and the refund.
  - The web sale page lists each credit note's tax with a PDF button, and the POS return confirmation shows the tax given back.
- **GSTR-1 / GSTR-3B with returns.**
  - Invoices are every sale issued in the period: finalized, partially refunded or refunded. Before this, a sale with any return dropped out entirely and the returns reconciled against nothing.
  - Returns are credit notes dated when made: CDNR (by customer GSTIN) for a B2B invoice, CDNUR (`typ` B2CL) for a B2CL invoice. B2CS is net of returns against other B2C invoices, and the HSN summary is net of returns.
  - GSTR-3B outward tax is invoices less credit notes, so both returns reconcile with the GST Payable ledger once returns exist.
- **B2CL:** an inter-state B2C invoice above ₹1,00,000 (CGST Notification 12/2024, from 1 August 2024; `b2clThreshold`) is reported invoice-wise by place of supply and left out of B2CS.
- **Ship-to state.**
  - `sales_orders.ship_to_state` is set with `PUT /sales/orders/{id}/place-of-supply {"state_code": "27" | null}`, on a cart or held order only (`ORDER_NOT_EDITABLE` after checkout). The change is audited.
  - When set, it is the place of supply, ahead of the customer's GSTIN state: a walk-in delivery to another state is IGST, and a B2B customer's goods follow the delivery.
  - The supply trigger also fires on it and freezes it at checkout. Order responses carry `ship_to_state`, and the back-office New sale page has a Place of supply choice.

Verified on a fresh database built from all migrations:
- §3.68's 61-check script, then a 38-check script: currency validation, branch/merchant inheritance and the POS regime; a USD receipt; a delivery to Maharashtra billed IGST (refused after checkout); a B2B customer shipped to Kerala; credit notes (CGST + SGST, IGST, B2B) and their PDFs; GSTR-1 B2CL / CDNR / CDNUR / B2CS netting / HSN net quantity; and GSTR-1 = GSTR-3B = the ledger.
- Go and POS unit tests.
- `e2e/tax-split.spec.ts` (now also covers place of supply, credit notes and a branch currency), plus the round-off, phase14-admin-sales, purchase-orders and quotations specs.

### 3.70 Open-price discounts per branch, open-price descriptions, SKU on receipts, User Management (2026-10-19)

`migrations/062_open_price_users.sql`.

- **Open-price items and discounts, configurable per branch.**
  - `sales_settings.open_price_discounts` is the merchant default (true, which is the behaviour before this). `branch_sales_settings.open_price_discounts` holds a branch override (NULL = the default), resolved by `app_open_price_discountable(branch)`.
  - When false, an open-price line is outside every discount path (`sales.DiscountableLineSQL`): the discount layer (manual, coupon, promotion, loyalty), the manual percent's base, a coupon's minimum spend, and the promotion engine's cart lines. A percent discount is therefore sized on the other items only.
  - A cart of nothing but excluded open-price items answers `OPEN_PRICE_NOT_DISCOUNTABLE`. Automatic promotions skip it silently.
  - The setting is on Sales Policy: `open_price_discounts` on `GET/PUT /sales/settings` (with a `branches` list), and `PUT /sales/settings/branches/{id}` (sales.settings, audited).
- **Open-price description.**
  - `sales_order_lines.description` holds up to 120 characters, with spaces collapsed. It is accepted only on an open-price line: in `POST /sales/orders/{id}/lines` (`description`), through `PUT /sales/orders/{id}/lines/{line_id}/description` (cart or held only, audited), and in `/sync/push` (ignored on a normal line).
  - Order, receipt, detail, returnable and credit-note lines print it as `product_name`. Order lines also carry `description` and `catalog_name`.
  - GSTR HSN summaries keep the catalog name.
  - POS: the open-price keypad has a Description field, and local DB v6 stores it for sync. Web Admin: the New sale page has the field and a pencil to edit a line.
- **SKU on receipts.**
  - `branch_print_settings.show_sku` defaults to true (as before); an older print-settings form that omits it keeps the saved value.
  - Off: sale receipts (A4, 80 mm, ESC/POS), credit notes and quotations print the product name only. The receipt JSON's `show_sku` tells the POS receipt screen.
  - A SKU that only repeats the name is never printed.
- **User Management** (`internal/users`, permission `users.manage`, Merchant Admin; Web Admin → Access & Audit → Users).
  - `GET /users[?q=&status=]` and `GET /users/{id}`.
  - `PATCH /users/{id}`:
    - `status` active|inactive: deactivating signs the user out everywhere. You can't deactivate yourself, or the last user who can manage users.
    - `unlock`: clears a lockout after failed sign-ins.
    - `home_branch_id`: a branch, or null.
  - `PUT /users/{id}/password`: 8–72 characters, recent passwords refused, other sessions revoked. This shares `authn.SetPasswordTx` with the emailed reset.
  - `PUT /users/{id}/pin` / `DELETE /users/{id}/pin`: 4–6 digits, not all the same digit, and an employee code is required.
  - Self-service on the My Account page: `PUT /me/password` and `PUT /me/pin`, both behind the current password.
  - Roles and extra branches use the existing `/rbac/users/{id}/roles` and `/rbac/users/{id}/branches`.
  - Every change is audited without the secret. Logins are still created with an employee under HR; nothing is deleted.

Verified on a fresh database built from all migrations:
- A 63-check API script, plus §3.68's 61 and §3.69's 38 re-run, all passing. Its checks: description rules, edit, print and sync; the SKU switch on the slip and the receipt JSON; open-price discount defaults, the branch override both ways, mixed carts and refusals; and passwords, PINs (with PIN sign-in), deactivate and reactivate, unlock, home and extra branches, self-service, and no secrets in the audit log.
- Go and POS unit tests, including the offline description.
- `e2e/users-open-price.spec.ts`, plus the tax-split, round-off, phase14-admin-sales and quotations specs.

### 3.71 POS grid: open-price items first per branch, product tile colours (2026-10-19)

`migrations/063_pos_grid.sql`.

- **Open-price items first.**
  - `sales_settings.open_price_first` is the merchant default (false = today's order). `branch_sales_settings.open_price_first` holds a branch override (NULL = the default), resolved by `app_open_price_first(branch)`.
  - The setting is on Sales Policy: `open_price_first` on `GET/PUT /sales/settings` and its `branches` list, and in `PUT /sales/settings/branches/{id}`. That PUT now leaves a field that is omitted unchanged and drops the row when both rules are null.
  - `GET /products/search?branch_id=` (the POS grid, its category filter and its search) sorts open-price items first for such a branch: the index's new `open_price` field, sorted descending ahead of relevance. Without a branch (the back office's search), the order is unchanged.
  - The offline grid orders its cached catalog the same way, using the session's `openPriceFirst`, which comes from the sales settings' branch list.
- **Tile colour.**
  - `products.pos_color` (`#RRGGBB`) is set with `PATCH /products/{id} {"pos_color"}` ("" clears it, audited) and appears on product detail.
  - Search hits carry `open_price` and `pos_color` (read live from Postgres, whatever the index last saw), and so does the sync-pull catalog.
  - The POS tints the tile and draws a coloured edge in the product's colour. An open-price item without a colour of its own uses the standard open-price colour (theme plum). An open-price tile is also labelled "Open price", so colour is never the only signal.
- **Search index:**
  - `EnsureIndex` adds the two fields to an existing index's mapping.
  - At startup, the API reindexes when any document lacks `open_price` (`CountStale`), so a deployment needs no manual reindex. On the live index this backfilled 411 documents.
- **POS:**
  - Local DB v7 adds `catalog.pos_color` and forces one full pull so every product gets its colour.
  - `ApiClient.searchProducts` sends `branch_id`.
  - `GridProduct.openPrice` marks open-price items, and `tileAccent()` picks the colour.

Verified with a throwaway Postgres and a throwaway OpenSearch:
- A 23-check API script: default order, the branch override both ways and alongside the discount rule, a category filter, a text search, the back office unchanged, the merchant default with an opt-out, colour validation, the colour in hits and in sync pull, clearing it, and audit.
- The startup self-reindex, after stripping the field from a document.
- §3.68–3.70's 162 checks re-run.
- POS widget tests in `test/product_grid_test.dart`; the existing billing goldens are unchanged.
- `e2e/pos-grid.spec.ts`, plus the users, round-off and phase14 specs.

### 3.72 Localization: language, time zone, text direction and cart side, currency denominations (2026-10-20)

`migrations/064_localization.sql`, `internal/locale`. Merchant level, with two settings a POS terminal can override. A merchant with no row behaves exactly as before: English, Asia/Kolkata, left to right, cart on the right, the INR notes.

- **Settings.** `localization_settings` holds one row per merchant (RLS):
  - `language`: one of en, ta, hi, ar, ml, te, kn, fr, es.
  - `timezone`: an IANA name.
  - `text_direction`: auto | ltr | rtl. auto follows the language, so Arabic is rtl.
  - `cart_side`: left | right.
  - `denominations`: `NUMERIC(14,2)[]`, 1–20 positive values. NULL means the currency's standard set (`locale.DefaultDenominations`: INR 2000…1 as the POS always used, plus USD, EUR, GBP, the Gulf currencies, SGD, MYR, LKR, NPR, BDT, AUD, NZD, CAD, ZAR and KES).
  - `pos_terminals.text_direction` and `cart_side` are NULL to follow the merchant.
- **API.**
  - `GET /settings/localization` (any signed-in user) returns:
    - the settings
    - `effective`: resolved direction, the zone's current `utc_offset_minutes`, the merchant currency (Tax Settings, §3.69), and denominations
    - `languages`, with native names and direction
    - `timezones`
  - `PUT /settings/localization` needs `localization.manage` (Merchant Admin). It is partial: an omitted field keeps its value. `denominations: null` restores the standard set; a list is deduplicated and sorted largest first. `apply_timezone_to_branches: true` also moves every `branches.timezone`. Validation errors are `400 INVALID_REQUEST`; the change is audited.
  - `GET /settings/localization/terminal?pos_terminal_id=` returns what one till uses: the terminal's overrides and its branch currency (`404 NOT_FOUND` for an unknown terminal).
  - `PATCH /pos-terminals/{id}` takes `text_direction` / `cart_side`; `""` means follow the merchant.
- **Business clock.**
  - `app_merchant_tz()` (SQL, STABLE, tenant-scoped through RLS) replaces the literal `'Asia/Kolkata'` in:
    - the dashboard's sale day and hour
    - the report builder's date, month, weekday, hour and time fields
    - purchase bill/GRN noon dates and the PO "today"
    - the pricing fallback when a branch has no zone
    - a new branch's default zone
  - In Go, `locale.Location(ctx, tx)` and `locale.MerchantLocation` (with an IST fallback) drive the Z/X day window, "today", the close-day rule and printed times (`internal/sales/day_report.go`), purchase date validation (`internal/purchase/dates.go`), report-builder periods (`Spec.clock`), and dashboard filters.
  - A Z report requested with no date is today on the merchant clock (it was IST).
  - `time/tzdata` is embedded, so the zone names work on a minimal image.
  - Platform billing months (`subscriptions/limits.go`) stay IST on purpose.
- **POS (erp-pos-flutter).**
  - Every on-screen string goes through `tr()` (`lib/l10n`): English-keyed, with 536 strings in each of 8 languages. A missing string falls back to English, so English reads exactly as before.
  - `flutter_localizations` translates Material's own texts.
  - The builder's `Directionality` applies the terminal's direction.
  - The wide layout puts the cart on the terminal's side. The side is physical: the same in either direction.
  - Times read on the merchant clock (`PosClock`).
  - The shift-close count uses the merchant's denominations, including coins below 1.
  - Settings load in `refreshShift()` and are cached in shared preferences for the login screen and offline use.
- **Web Admin core (erp-web-admin).**
  - `lib/i18n.tsx` `t()` translates the shell, sidebar, breadcrumbs, command palette, login, the new Organization → Localization page, the terminal layout dialog, and the status/method/source labels. There are 174 strings in each of 8 languages.
  - `<html lang dir>` follows the merchant; the shell uses logical (start/end) classes.
  - `dateTime()` and `localDate()` use the merchant zone.
  - Cash Reconciliation counts the merchant's denominations.
  - Screens beyond that core are still English.

Verified:
- A 43-check API script on a throwaway database: defaults, permission, nine validation cases, partial updates, audit, Arabic auto-rtl, terminal overrides and their reset, Z report "today" in IST and then Dubai, the dashboard and report builder on the new clock, a timestamp's business day per zone, new-branch zones, and apply-to-branches.
- §3.68–3.70's 162 checks re-run unchanged.
- Go unit tests (`internal/locale`, `TestResolvePeriodFollowsTheClock`).
- 73 Flutter tests, including dictionary completeness and placeholders, Arabic RTL with the cart on the left, and merchant denominations at shift close. The English goldens are unchanged.
- `e2e/localization.spec.ts`.

### 3.73 Merchant Management, user localization, promotions on MRP, bank accounts and cheques, employee loans, employee and bank-account parties (2026-10-20)

Migrations 065–067; `internal/merchants`, `internal/banking`, `internal/loans`.

**Not changed by default:**
- A promotion applies on its selling price.
- A payment that names no bank account posts to Bank (1002).
- A payslip with no loan has no deduction.
- A user with no language of their own sees the merchant's.

The four existing regression scripts (§3.68–3.70, §3.72; 205 checks) pass unchanged, and so do the existing promotions, users, subscriptions and localization browser specs.

- **Merchant Management.**
  - `merchants` gains `pan`, `email`, `phone`, `website`, `address` (JSONB: line1, line2, city, state, state_code, pincode, country), `status_reason` and `status_changed_at`.
  - Self-service: `GET /merchant/profile` (any user) and `PUT /merchant/profile` (`merchant.profile`, Merchant Admin). Partial, validated (GSTIN and PAN formats; the GSTIN must carry the PAN; GST state code), audited.
  - The registered address is the letterhead's fallback when a branch's print settings give none.
  - Console (platform staff):
    - `GET /platform/merchants/{id}/profile` returns the profile, active branch/user/till counts and the Merchant Admins.
    - `PATCH` the same path edits the profile.
    - `POST .../status {status, reason}` sets active, suspended or cancelled.
    - `POST .../admins/{user_id}/password {new_password, reason}` sets the password, clears a lockout and revokes sessions; only for a Merchant Admin.
    - Every action goes to `platform_audit_log`.
  - A merchant that isn't active can't sign in: password (as before), PIN and refresh (`MERCHANT_INACTIVE`). Those last two did not check before.
- **User localization.**
  - `users.language` and `users.text_direction` (NULL = the merchant's). `PUT /me/localization` for oneself; `PATCH /users/{id}` with `language` / `text_direction` for an admin (`""` = the merchant's).
  - `GET /settings/localization` adds `user`, and `effective` is that user's.
  - The terminal endpoint uses the signed-in cashier's language; the terminal's own direction still wins.
  - The business clock and the denominations stay the merchant's.
- **Promotions.**
  - `promotions.apply_on` is `selling_price` (default) or `mrp`. On MRP the promotional price is that much off the MRP, and it applies only where it is below the selling price; the discount is MRP discount − (MRP − selling price) × qty. Example: MRP ₹1,000, selling price ₹900, 20% off MRP gives ₹800 (₹100 off). 5% off MRP (₹950) gives nothing.
  - `POST /promotions/{id}/duplicate` makes a switched-off "Copy of …".
  - Each promotion has a computed `state` (running, scheduled, expired, inactive), and `GET /promotions?state=` filters by it (also `current` = not expired).
  - Fixed while testing (pre-existing): a cart whose promotions all lapsed kept the old `discount_total`. `ClearDiscountLayers` now recomputes the cart's totals.
- **Bank accounts.**
  - `bank_accounts` sit at merchant level or are a branch's own. Each has a ledger account: the first uses Bank 1002; later ones get a sub-account `1002-NN` under it.
  - `GET /bank-accounts` (any user); `POST` and `PATCH /bank-accounts/{id}` (`bank.manage`). There is one default per scope, a CTS print calibration (`cheque_layout`), and a balance.
  - Bill payments, receivable payments, loan disbursements and repayments take `bank_account_id` (bank transfer or cheque), and that line names the account as a `bank_account` party.
  - A statement import names its account and reconciles against that ledger; the report takes `bank_account_id`.
  - The Cash Book includes the `1002-NN` sub-accounts.
- **Cheques.**
  - Cheque books: `/bank-accounts/{id}/cheque-books`, at most 1,000 leaves, series may not overlap, `next_leaf` is shown. `/cheque-books/{id}/close`.
  - Issued (`cheques.manage`):
    - A bill paid `method: cheque` with a bank account is written on the register (payee = the supplier; leaf = the book's next, or the number given).
    - `POST /cheques/issued` for any payee; `.../cancel-leaf` for a spoilt leaf.
    - `POST /cheques/issued/{id}/clear|bounce|cancel`. Bounce or cancel reverses the bill payment it made (Dr bank, Cr payables, `cheque_bounce`) and the bill is owed again.
    - `GET .../print` is a 202 × 92 mm PDF: date boxes, payee, amount in Indian words and figures, "A/C PAYEE" crossing, signatory line.
  - Received:
    - `POST /cheques/received`; nothing is posted.
    - `.../deposit {bank_account_id}`, not before the cheque's date: against the invoice via the shared `customers.ApplyReceivablePayment`, or on account (Dr bank, Cr receivable).
    - `.../clear`, `.../bounce` (reverses the receipt; the invoice is owed again), `.../return`.
- **Employee loans.**
  - `employee_loans` and their instalments and repayments. Flat interest: principal × rate × months / 12, spread evenly, with rounding taken by the last instalment.
  - `POST /employee-loans` (`loans.manage`) disburses by cash, transfer or cheque (the cheque goes on the register) and posts Dr 1150 (employee) / Cr cash or bank. `POST /employee-loans/preview` returns the schedule.
  - `.../repayments`: oldest instalments first; a part payment reduces the next one, interest first. `.../foreclose` waives the remaining interest by default. Both post Dr cash/bank, Cr 1150 (principal), Cr 4050 (interest).
  - `GET /me/loans` for the employee.
  - Payroll: `payslips.loan_deduction` holds the instalments due by the period that fit in net pay, and is part of `total_deductions`. A recompute takes the same instalments, not twice. Finalizing recovers them and posts Dr 2150 Salaries Payable, Cr 1150, Cr 4050. If one was repaid by hand meanwhile, finalizing answers `PAYROLL_RECOMPUTE_NEEDED`.
  - New accounts 1150, 2150 and 4050 are seeded for every merchant and for new ones (`systemAccounts`). An existing account already on one of those codes is left alone.
- **Journal parties.**
  - `party_type` adds `employee` (users.id) and `bank_account` on journal and voucher lines.
  - Vouchers validate that the party exists; the party ledger accepts both types.
  - `GET /accounting/parties?type=employee|bank_account&q=` feeds the picker.
- **Web Admin:**
  - Organization → Company Profile; the console merchant page's Access, Admins and Company profile.
  - The Users dialog and My Account get Language.
  - Promotions: Apply on, Copy, and state filter and chip ("active"/"inactive" filters kept).
  - Finance → Bank Accounts (with cheque books) and Cheques (Issued / Received).
  - The bill payment form takes the account and cheque fields; customer credit payments take the account.
  - HR → Employee Loans; payroll's Loan column.
  - Voucher and party-ledger party types; bank reconciliation's account.

Verified:
- `round9_flow.py`, 127 checks on a throwaway database, run with the four regression scripts on one fresh database (332 in all).
- Go unit tests: `TestEvaluatePromotionOnMRP`, `TestSchedule`, `TestForUser`, `TestAmountInWords`, `TestChequeFigures`, `TestRenderCheque*`.
- `e2e/merchant-banking-loans.spec.ts`, plus `promotions`, `users-open-price`, `phase16-subscriptions` and `bank-reconciliation`.
- An axe sweep of the new screens in both themes.

### 3.74 Purchase invoice import against a purchase order, with variances (2026-10-20)

Migration 068; `internal/purchase/import.go`, `orders.go`.

**Not changed by default:**
- An import without `purchase_order_id` works as before.
- "Receive goods" on a PO (`POST /purchase/orders/{id}/grn`, `POST /purchase/grn/{id}/lines`) still refuses other items (`PO_LINE_MISMATCH`) and more than is pending (`PO_OVER_RECEIPT`).
- An import against a PO that matches the order makes an ordinary PO GRN.

**What it does:**
- `POST /purchase/imports/preview|commit` take:
  - `purchase_order_id`: the PO's id or number. Supplier and branch default to the PO's; a different supplier or branch is refused, and so is a PO that isn't open or partially received.
  - `accept_variances`: needed when the invoice differs from the PO.
  - `close_short` with `close_reason`: closes the PO short in the same step.
- Each line goes to the PO line for its product: the first with something still pending, otherwise the last one, which makes it an over-receipt.
- `po_status` per line is one of:
  - `on_po`
  - `over`, with a warning giving how much is over and what was ordered and pending
  - `unplanned`: not on the PO. An existing product is restocked and a new one is created, as in any import.
  - A rate that differs from a PO cost above 0 is a warning.
- **Names that only nearly match.** A name that nearly matches an ordered item is never taken automatically. While testing, "TOWEL GRIP" would otherwise have gone onto a PO's "GRIP". The ordered items it resembles (50%+ of the words) are suggested first, marked `on_po`; the user picks one (`matches`), or keeps it as a new item.
- **The `purchase_order` summary.** For each PO line it gives ordered, received, pending (net of other open draft GRNs), invoiced, excess and pending after, with a status: `full`, `short`, `over`, `not_delivered` or `done`. It also counts `unplanned`, `over` and `short`.
- **When it can be booked.** If anything is unplanned or over, the preview isn't `ready` until `accept_variances` is set. Closing short needs a reason and no other draft GRN open against the PO.
- **Commit.**
  - Locks the PO, creates a GRN with `purchase_order_id` and `po_line_id` on each line, completes it, and books the bill.
  - `po_variance_accepted` is set only when there were differences. Completing such a GRN (`receivePOWithVarianceTx`) adds up to the ordered quantity to `received_qty` and the rest to `purchase_order_lines.excess_qty`. Lines with no PO line are stock only. A line pointing at another PO's line is still refused.
  - The PO becomes `partially_received` or `completed`, or `closed` with `close_short`.
  - The result adds `po_number` and `po_status`. The audit entry records the PO, the accepted differences and any short-close reason.
- `GET /purchase/orders/{id}` adds `excess_qty` per line and `unplanned`: items received against it that weren't ordered, totalled over its completed GRNs.
- Fixed while testing (pre-existing): the import read `categories.path` without `COALESCE`, so a category with no path (the seed data's) made every import fail with a 500.
- **Web:**
  - The import page has "Against purchase order" (`?po=` from the PO page's "Import invoice"), an ordered-vs-invoiced table, "Accept the differences", "Close the PO short" with a reason, and a Purchase order column on the lines.
  - The PO page shows "+N extra" and "Received but not ordered".

Verified:
- `poimport_flow.py`: 49 checks, modelled on invoice SC/SL/26-27/5027 against a 5-line PO. Insole full, GP 18 picked from the suggestions, two new items, AC102EX 2 over, GP 20 and ETEC not delivered, then a second invoice that closes the PO short. The PO's own Receive goods rules are unchanged.
- Run on one fresh database with the earlier regression scripts: tax, follow-ups, users, localization, PO, PO/GRN delete and round 9, 440 checks in all.
- A rehearsal of 9.csv against a copy of the live PO: ₹3,750.00 with −₹0.08 round-off, 3 restocked, 2 created, the PO partially received.
- `e2e/po-invoice-import.spec.ts` and `purchase-orders.spec.ts`.

### 3.75 Whole-order promotions limited by category, brand and product (2026-10-20)

Migration 069; `internal/promotions/crud.go`, `apply.go`.

**Not changed by default.** Every existing promotion has empty lists and still applies to the whole order. Product and category promotions ignore the new fields.

- **Storage.** `promotions.scope_category_ids`, `scope_brand_ids` and `scope_product_ids` are UUID arrays, default empty.
- **API fields.**
  - `POST /promotions` and `PATCH /promotions/{id}` take `scope_category_ids`, `scope_brand_ids` and `scope_product_ids`. They are used only for `application_level: order` and cleared for any other level.
  - Ids are trimmed and de-duplicated, at most 500 per list. Every new id must be one of the merchant's own (400 otherwise).
  - In a PATCH, an absent list is kept, and `[]` clears it.
  - The response carries `scope_categories`, `scope_brands` and `scope_products` as `[{id, name}]`. Copy keeps them.
- **Matching.** A line qualifies when it matches every list that isn't empty:
  - categories, each with its sub-categories (`db.CategorySubtree`);
  - and brands (`products.brand_id`);
  - and products.

  So Badminton + YONEX is YONEX's badminton items, and a product outside the chosen brand matches nothing.
- **Minimum purchase.** For a filtered whole-order promotion, the minimum purchase (and a `min_value` percentage) is measured on the items it covers, not the whole cart. "₹1,000 on YONEX" means YONEX items.
- **Tie-break.** On the same discount, a filtered whole-order promotion beats a plain one and loses to a category or product promotion.
- **Deleted references.** A category, brand or product deleted later stays in the list and no longer matches anything. The promotion never widens to "all" by itself.
- **Web.** The promotion dialog's "Whole order" has "Limit to (optional)", with chip multi-selects for categories, brands and products (`components/data/multi-pick.tsx`). Empty shows as "All categories", "All brands" or "All products". The list's scope column names the filters.

Verified:
- `promoscope_flow.py`, 25 checks. Brand only; category (parent reaches the sub-category) AND brand; several brands; products only; all cleared = whole order; minimum purchase on the filtered items; the tie-break; validation; PATCH keeps or clears; Copy.
- All the earlier API scripts on one fresh database (465 checks, plus the PO/GRN delete script).
- `TestMatchLinesOrderScope`.
- `e2e/promotion-order-scope.spec.ts` and `promotions.spec.ts`.

### 3.76 Volume tiers with a fixed discount; Buy X Get Y across products (2026-10-21)

Migration 070 widens `promotions_promo_type_check` with `buy_x_get_y`; `internal/promotions/handlers.go`, `crud.go`, `apply.go`.

**Not changed by default:**
- An existing volume tier has no `discount_type` and is still a percentage.
- The same-product `bogo` works as before.
- No existing promotion is a `buy_x_get_y`.

- **Volume tiers.**
  - Each tier takes `discount_type`:
    - `percent`, the default, with `discount_pct`;
    - `amount_per_unit`: `discount_amount` off each piece, so 6 pieces at ₹10 each is ₹60;
    - `amount`: `discount_amount` off the lot, so 6 pieces is a flat ₹10.
  - Tiers can mix types. Of the tiers the quantity falls in, the one that saves the customer most applies. With percentages only, that is the highest percentage, as before.
  - The discount is never more than the lines' value.
- **Buy X Get Y** (`promo_type: buy_x_get_y`).
  - `config` holds:
    - `buy_product_ids` with `buy_qty`: buy that many of any of these;
    - `get_product_ids` with `get_qty`;
    - `get_discount_pct`, where 100 means free;
    - optional `max_sets`, the most times per bill.
  - Every full set of bought items earns `get_qty` rewarded items, cheapest first. The rewarded items must be in the bill.
  - The discount sits on the rewarded lines only. The bought lines stay free for their own promotions; a 10% bat promotion and "buy 2 bats get a ball free" both apply.
  - It is stored order-level with no category/brand/product filters, since it names its own products.
  - Refused (400 with the reason):
    - the same product on both sides (that is `bogo`);
    - either list empty or holding an unknown product;
    - quantities under 1;
    - a discount outside 1–100%;
    - `apply_on: mrp`.
  - It ranks with product promotions when breaking ties.
  - The response adds `buy_products` and `get_products` (`[{id, name}]`). Copy keeps them, and changing the type drops them.
- **Web.**
  - Promotion type "Buy X get Y — different products": "Customer buys" (quantity, products) and "Customer gets" (quantity, discount %, products), with chip product pickers and "At most (times per bill)". "Applies to" and "Apply on" step aside for this type.
  - Each volume tier has "Discount as": percent off, ₹ off each piece, or ₹ off the lot.
  - The list describes them: "6+: ₹10.00 off each"; "Buy 2 get 1 free" with "Buy ABC → get LKG".

Verified:
- `bxgy_flow.py`, 33 checks.
  - Volume: an old-shape percent tier; flat ₹10 and ₹10-each; mixed tiers, where the bigger saving wins; validation.
  - Buy X Get Y: 2 ABC + 1 LKG free; short of a set; no LKG in the bill; 2 sets with the cheapest free; `max_sets`; 50% off; alongside a bat promotion; validation; Copy; changing the type.
  - The same-product BOGO is unchanged.
- All earlier API scripts on one fresh database: 471 checks, plus the PO/GRN delete script.
- `TestVolumeTierTypes`, `TestBuyXGetY`.
- `e2e/promotion-tiers-bxgy.spec.ts`, `promotion-order-scope.spec.ts`, `promotions.spec.ts`.

### 3.77 Markup rules and customer price; credit outstanding; on-screen keyboard; approvals list; POs from reorder suggestions; expenses; partners (2026-10-25)

Migrations 071–074. `internal/pricing/markup.go` and `resolve.go`, `internal/reportbuilder`, `internal/terminals`, `internal/approvals/requests.go`, `internal/ai/reorder.go`, `internal/expenses`, `internal/partners`, `internal/accounting/profit.go`.

**Not changed by default:**
- Every branch's price benefit is `standard`, and with no markup rule a line is priced exactly as before.
- Every till's on-screen keyboard is off.
- A bill payment, a PO and a voucher without a partner are as before.
- Quotations are priced as before.

- **Markup rules (071).**
  - `markup_rules`: a variant, a category (with its sub-categories, unlike price rules) or every product; optionally one branch.
  - `markup_type` is `percent` (cost + %) or `fixed` (cost + ₹), with priority and the same dates/days/hours as a price rule.
  - The most specific live rule wins (variant > category > all), then priority, then the newest.
  - Markup price = cost × (1 + %) or cost + ₹; GST is added for a tax-inclusive product; never above MRP; none without a cost.
  - API: `GET/POST /pricing/markup-rules`, `PUT/PATCH/DELETE /pricing/markup-rules/{id}` (`pricing.manage`). Soft delete, Recycle Bin. A rule that priced a line can't be edited or deleted (`MARKUP_RULE_IN_USE`).
- **Customer price (071).**
  - `sales_settings.price_benefit` (merchant default) and `branch_sales_settings.price_benefit` (override); `app_price_benefit(branch)` resolves them.
  - `standard`: price rule, else the markup price standing in for the selling price, else the selling price. A price rule works on the markup price.
  - `customer` / `shop`: the lowest / highest of MRP, selling price, markup price and price-rule price (worked on the selling price). A tie keeps the earlier of selling price, price rule, markup, MRP.
  - A customer's price list still wins.
  - `sales_order_lines.markup_rule_id` and `price_basis` record what priced the line. `GET /pricing/variants/{id}/effective-price` adds `markup_rule_*`, `price_basis` and `price_benefit`.
- **Credit outstanding, party-wise.** Report builder datasets `receivables` (open credit sales: customer, phone, limit, terms, sale, due date, days overdue, outstanding) and `payables` (open supplier bills), both "as of now", with ageing buckets matching the customer credit card (not yet due, 0–30, 31–60, 61–90, over 90). Library reports under **Outstanding**:
  - `credit_outstanding_by_customer`
  - `credit_outstanding_invoices`
  - `payables_outstanding_by_supplier`
- **On-screen keyboard (072).**
  - `pos_terminals.virtual_keyboard`: `PATCH /pos-terminals/{id} {virtual_keyboard}`. `GET /settings/localization/terminal` returns it to the till.
  - In the POS app (`lib/ui/virtual_keyboard.dart`), `VirtualKeyboardHost` in `MaterialApp.builder` shows a QWERTY or number pad for whichever field is focused, typing through the field's own formatters and actions. Keys never take focus; "hide" tucks it away until the next field.
- **Approvals (073).**
  - `GET /approvals/waiting`: branch transfers pending approval, submitted journal vouchers and open stock-review items. Each has `can_act`, from the permission the item's own endpoint needs; a voucher's author can't approve it.
  - `GET /approvals/given?from=&to=&kind=&branch_id=`: manual discounts, returns, open prices, cash and stock-count variances, stock adjustments, cash in/out, payment corrections, approved transfers and vouchers, and loans, each with who asked and who approved.
  - Both need `approvals.view` (Branch Manager, Merchant Admin, and the Branch Manager role template).
  - `stock_movements.approved_by` now keeps a stock adjustment's approver; it was checked before but not stored.
- **Reorder → PO.** `GET /ai/reorder-suggestions` adds `last_supplier_id` and `last_supplier_name`, `last_unit_cost` (latest completed GRN line) and `cost_price`. The web turns ticked suggestions into one draft PO per supplier and branch through `POST /purchase/orders`.
- **Expenses (074).**
  - New accounts 1300 Deposits & Advances, 1400 Furniture & Fixtures, 2200 Expenses Payable, 3000 Partners' Capital (equity), and 5100–5190 expense accounts (also in `systemAccounts`).
  - `expense_heads` map a head to an asset or expense account. Seeded: Shop Advance → 1300, Interior → 1400, Shop Rent → 5100, Flex & Banner → 5110, Transport → 5120, Electricity, Repairs, Phone & Internet, Other.
  - `POST /expenses` books one expense: Dr the head's account; Cr cash, bank (an account), a partner's capital, or 2200 for unpaid.
  - `/expenses/{id}/pay` books Dr 2200, Cr what paid it. `/expenses/{id}/cancel` posts mirror entries; nothing is deleted.
  - Import: `/expenses/import/preview` and `/commit` take a CSV. Columns: date (several formats), head, amount (₹ and commas allowed), paid_by (cash, bank or `bank: <name/digits>`, a partner's name or `partner: <name>`, unpaid), plus optional description, vendor, reference and branch. Booking is all or nothing; the same file is refused twice (hash); a likely duplicate row is flagged.
  - `expenses.manage`.
- **Partners (074).**
  - `partners` each have a `3000-NN` capital account, a share ratio (%) and a status.
  - Pay-in (Dr cash/bank, Cr capital) and pay-out (Dr capital, Cr cash/bank): `POST /partners/{id}/pay-in|pay-out`.
  - A partner paying from their own money: expenses (`paid_by: partner`) and supplier bills (`method: partner` + `partner_id`; Dr Payables, Cr capital).
  - `partner_transactions` is each partner's register.
  - A PO may name `funded_by_partner_id` (`PUT /purchase/orders/{id}/funding`); its bills default to "paid by" that partner.
  - `GET /partners/{id}/statement` gives opening, entries, closing capital, the period's net profit (`accounting.NetProfit`, the same figure as the P&L dataset) and their share. `GET /partners/summary` lists every partner and flags shares that don't add to 100%.
  - Shares are worked out, not posted.
  - `party_type` adds `partner` (vouchers, party ledger, party search). `partners.manage`.
- **Web:**
  - Pricing › Markup Rules.
  - Sales Policy › Customer price, with a merchant default and per branch.
  - Report Library › Outstanding. The library page now also shows any group it doesn't list.
  - POS Terminals › Screen layout › On-screen keyboard.
  - Overview › Approvals (Waiting / Given).
  - AI Insights reorder table with tick, quantity, supplier and "Create purchase orders"; Purchase Orders › "From reorder suggestions".
  - Finance › Expenses (list / import / heads) and Partners (summary, pay-in/out, statement).
  - Bill payment adds "Paid by a partner". PO new/detail add "Funded by".

Verified:
- `markup_flow.py` 39, `outstanding_flow.py` 21, `approvals_flow.py` 37, `partners_flow.py` 61.
- All earlier API scripts on one fresh database: 629 checks with round 9, plus PO/GRN delete.
- Go: `TestMarkupPrice`, `TestPickPrice`.
- POS: `test/virtual_keyboard_test.dart`; the full suite of 79 passes, goldens unchanged.
- `e2e/round12.spec.ts` (6), and `purchase-orders`, `users-open-price`, `pos-grid`, `localization`, `ai-insights`, `reports-round10`, `multi-branch`.

### 3.78 Expense reports; leave, permission and attendance regularization; payslips (2026-10-28)

Migration 075. `internal/reportbuilder` (expenses dataset), `internal/hr/requests.go`, `leave.go`, `permission.go`, `regularization.go`, `internal/payroll/payroll.go` and `payslips.go`, `internal/documents/payslip.go`, `internal/approvals/requests.go`.

**Not changed by default:** with no request made, attendance, payroll and the approvals list are as before. A day marked "leave" by hand (`POST /hr/attendance/mark`, no request) stays paid. The attendance settings keep their values; the new rules have defaults.

- **Expense reports.** Report builder dataset `expenses` (date, month, number, head, account and whether it is booked as an asset or expense, branch, description, vendor, reference, amount, paid by, bank account, partner, payment status — Paid / Paid later / Unpaid — paid on, unpaid amount, amount paid by partners, imported, status, entered by). Library group **Expenses**, cancelled expenses left out:
  - `expense_register` — every expense.
  - `expense_head_monthly` — per head per month.
  - `expense_by_branch` — total, unpaid and paid by partners per branch.
  - `expense_unpaid_partner` — unpaid ones and ones a partner paid.
- **Leave (075).**
  - `leave_types`: code, name, paid, `annual_quota` (days a leave year; null = no limit), half day allowed, status. Seeded for every merchant (and `systemLeaveTypes` for a new one): CL Casual 12, SL Sick 6, LOP Loss of pay (unpaid).
  - The leave year starts in `attendance_settings.leave_year_start_month` (January by default) and is named by the year it starts in. `leave_allocations` gives an employee their own allowance for a year (a late joiner, a carried-forward balance); otherwise the type's quota applies.
  - `leave_requests`: one type, from–to (at most 62 days, within one leave year) or a half day, reason. Anyone asks for themselves (`source` pos/web); with hr.manage for an employee. Overlapping waiting or approved leave is refused.
  - **Approve** (hr.manage, never your own): the paid budget is what is left of the type's allowance this leave year (all of it for a type with no limit, none for an unpaid type); the earliest days are paid first. Each day goes on the employee's attendance row — a new row with status `leave`, or the day's existing row, keeping its status in `leave_prev_status` — with `leave_request_id`, `leave_days` (1 or 0.5) and `leave_unpaid_days`. A full day the employee checked in on is refused (`LEAVE_DAY_WORKED`); a half day may share a worked day.
  - **Cancel**: the employee their own waiting request; hr.manage anyone's, an approved one too, unless that month's payroll is finalized. The days come off the attendance: a row the leave created (with no check-in) goes, any other gets its status back. Reject needs a note.
  - `GET /hr/leave-balances?user_id=&year=&month=`: per type the allowance, taken, unpaid beyond the balance, waiting and left; and the month's permission use.
- **Permission (075).** `permission_requests`: a date, from–to (HH:MM), at most `permission_max_minutes` (240). On approval it is free while the month's approved permissions are fewer than `permission_free_count` (2) and within `permission_free_minutes` (240); the minutes beyond are unpaid (`paid_minutes` / `unpaid_minutes`, fixed at approval; cancelling one doesn't re-price later ones).
- **Attendance regularization (075).** `attendance_regularizations`: a correction of a check-in session (`session_id` with the new check-in and/or check-out — e.g. a missed check-out), or a missed day (both times). Only the last `regularize_within_days` (30) days, up to today; not on a full leave day. An earlier check-in that was never checked out overlaps everything after it, so a later correction asks for that one first (`MISSED_CHECK_OUT`). Approval applies it through the same code as HR's session correction (`addSession` / `correctSession`, refactored out of `AddSession` / `CorrectSession`): the session is stamped corrected with "Regularization RG-…: reason", the day rebuilt, a missing day created as present, an absent day made present. An applied correction can't be cancelled; HR corrects the session again.
- Request numbers LV-, PR-, RG-00001 from `hr_request_counters` (per merchant and kind; a branch-scoped reader can't count every row). The three tables are branch-scoped (RLS) by the employee's branch. Endpoints: `/hr/leave-types`, `/hr/leave-balances` (GET; PUT sets an allowance), `/hr/leave-requests`, `/hr/permission-requests`, `/hr/regularizations` (POST to ask, GET `?mine=1&user_id=&status=&from=&to=` — your own without hr.manage — and `/{id}/approve|reject|cancel`). `PUT /hr/attendance/settings` takes the new rules.
- **Payroll.** A day of an approved leave docks only `leave_unpaid_days` (HR marking it absent still docks it all). Approved permission minutes beyond the free allowance dock that fraction of a day: the employee's shift length, else `standard_day_hours` (8). `days_present` is rounded to 2 places. Payslips add `leave_paid_days`, `leave_unpaid_days`, `absent_days` (absent + half of half days) and `permission_unpaid_minutes`; a payslip with no leave and no permission is computed exactly as before.
- **Payslips.** `GET /payroll/payslips/{id}` (JSON with the employee's details, the company letterhead, the period, net pay in words) and `/pdf` (A4 under the employee's branch letterhead, `documents.KindInternal`: no footer; bank account masked; a draft run's payslip stamped DRAFT). `GET /payroll/runs/{id}/payslips` (payroll.manage) gives every payslip of a run to print together. An employee sees their own once the run is finalized; `GET /payroll/employees/{id}/payslips` now shows them finalized runs only (payroll.manage sees drafts too) and adds `payslip_id`, the period and the run status.
- **Approvals.** `GET /approvals/waiting` adds kinds `leave`, `permission`, `regularization` (`can_act` needs hr.manage and not your own; `amount` is null); `GET /approvals/given` adds the same kinds, decided ones with who asked and who approved.
- **Web:** HR › Leave & Requests (`/hr/leave`: requests with approve / reject / cancel and asking on an employee's behalf, balances with an allowance, leave types, rules), Access › My Leave & Payslips (`/my-hr`, everyone: balance, ask, my requests, my payslips as PDF), Approvals handles the three kinds, the payroll page has a Leave column, a PDF per payslip and "Print all payslips" (`/payroll/runs/{id}/print`), Report Library › Expenses.
- **POS:** Attendance › "Leave, permission & payslips" (`lib/screens/my_requests_screen.dart`): balance and permission use, ask for leave / permission / an attendance correction, my requests (cancel a waiting one), my payslips saved as PDF.

Verified:
- `hr_flow.py` 130 (expense reports, settings, leave types and balances, leave approve / overlap / worked day / half day / cancel, permission free and unpaid minutes, regularization of a missed check-out and a missed day with every refusal, HR session endpoints after the refactor, approvals waiting and given, payroll docking, the hand-marked leave staying paid, payslip JSON / PDF / self-view, payroll finalized refusals).
- All earlier API scripts on one fresh database with it: 759 checks.
- Go: `TestLeaveYearOf`, `TestFreeMinutes`, `TestHoursText`, `TestPayslip`.
- Web: `e2e/round13.spec.ts` (4), and `round12`, `hr-payroll`, `audit-softdelete-attendance`, `master-lifecycle`, `merchant-banking-loans`, `phase11-masters`, `users-open-price`, `localization`.
- POS: `test/my_requests_test.dart` (3); the full suite of 81 passes, goldens unchanged.

### 3.79 Units of measure and pack barcodes (2026-10-29)

Migration 076. `internal/catalog/units.go`; the quantity check in `internal/sales`, `quotations`, `purchase` (PO and GRN lines), `branches` (transfers), `inventory` (adjustments).

**Not changed by default:** every existing product is in Pieces — or Kilograms when it has a weighing-scale code or was ever sold or received in a fraction, so nothing it did is refused — and every barcode is a pack of 1. Stock, cost and price stay per base unit everywhere.

- `units`: code, name, symbol, kind (count, weight, volume, length, area, pack), `factor` in the kind's reference unit (pcs, kg, L, m, sq m; null for a pack unit), `decimals` (0 = whole numbers), standard or the merchant's own, status. Seeded (and `systemUnits`): Pieces, Dozen, Pair, Kilogram, Gram, Quintal, Litre, Millilitre, Metre, Centimetre, Square foot; packs Box, Bag, Tray, Packet, Bottle, Crate, Carton. `GET /units` (everyone), `POST/PATCH /units` (`units.manage`); a unit's kind and size never change.
- `products.unit_id`: the base unit. A product made by any path without one (an import, a sync) is in Pieces (trigger `app_default_product_unit`). Changing it once the product has stock movements or sales needs `unit_change_confirmed` (`UNIT_IN_USE`). Product list and detail return `unit`.
- A barcode is a pack: `barcodes.pack_qty` (base units one scan adds), `pack_unit_id`, `pack_size` (as entered). A pack unit holds `pack_size` base units (a Tray of 30 pcs); a unit of the product's own kind converts (500 g of a kg item = 0.5). `POST /products/variants/{id}/barcodes` takes `pack_unit_id` / `pack_size`; `PUT /products/variants/{id}/barcodes/{code}/pack` changes one (and touches the variant, so a till's next pull sees it). Product detail lists `barcodes` with `pack_label`.
- `GET /products/barcode/{code}` adds `unit`, `pack_qty` (a scale code's weight for a scale code) and `pack_label`. `/sync/pull` adds `pack_qty`, `unit_symbol`, `unit_decimals`.
- **Whole numbers:** a quantity finer than the unit (a fraction of a Pcs item) is refused (`QTY_UNIT`) when a sale line is added or changed, and on quotation, PO and GRN lines, transfers and adjustments. An offline sale and an invoice import are never refused for it.
- Sale lines (`GET /sales/orders/{id}`, the sale detail) carry `unit_symbol` / `unit_decimals`; the PDF and thermal receipts print the unit after a quantity that isn't in pieces. Report builder datasets with products have a Unit field.
- **Web:** Catalog › Units; the product forms' "Counted in"; each barcode's pack ("Add a pack barcode", "Pack…"); the GRN line form starts at a pack's contents; units on the sale pages.
- **POS:** a scan adds the barcode's pack (a tray adds 30; a scale barcode now adds its weight — it used to add 1); the offline catalog keeps the pack (local DB v8, one full re-pull); cart lines show a non-piece unit; a quantity typed for a whole-number unit must be whole.

### 3.80 What each branch does: business types (2026-10-29)

Migration 077. `internal/branches/business_types.go`.

**Not changed by default:** every existing branch is a Retail shop, and no existing screen or endpoint depends on a type; only the farm (§3.81) needs one.

- `business_types` (the platform's catalogue): Retail shop, Wholesale, Grocery / FMCG, Pharmacy, Warehouse, and farms — Poultry, Goat, Rabbit, Dairy, Pig, Fish (aquaculture) — each with features (`farm`, `farm_poultry` …) and, for a farm, its species. `branch_business_types`: a branch's types (one or more). `app_branch_features(branch)`.
- `GET /business-types`; `GET /branches` adds `business_types`; `POST /branches` takes them (none = Retail); `PUT /branches/{id}/business-types` (`branches.configure`; at least one; a farm type stays while an active batch of its species is on the branch); `GET /me/features` — the features across the caller's branches, and each branch's types, features and species.
- **Web:** Branches shows what each branch does, and the shop icon on a row changes it; the Farm group in the sidebar (and the command palette) shows only when a branch farms.

### 3.81 Farm management (2026-10-29)

Migration 078. `internal/farm`.

One model for chicken, goat, rabbit, cattle, pig and fish, built and proven on chicken. Only a branch with a farm business type holds a farm, and a batch only of a species it farms (`BRANCH_NOT_FARM`, `SPECIES_NOT_ON_BRANCH`).

- **Sheds and ponds** (`farm_houses`): shed, pen, cage house, paddock, pond, tank; species; capacity; area. `GET/POST /farm/houses`, `PATCH /farm/houses/{id}`.
- **Batches** (`farm_batches`, FB-00001): a flock, herd or pond stocking — species, purpose (chicken: broiler, layer, breeder, country; goat: meat, breeding, dairy; rabbit: meat, breeding; cattle: dairy, breeding, calf rearing; pig: fattening, breeding; fish: grow-out, nursery), breed, shed, placed on, age when placed, how many, average weight, source, schedule (the standard one for the purpose unless chosen or "none"). The animals can come out of the branch's stock (`stock_variant_id`: chicks bought on a GRN). Capacity is enforced. `GET/POST /farm/batches`, `GET/PATCH /farm/batches/{id}`, `POST /farm/batches/{id}/close`.
- **The log** (`farm_events`, `POST /farm/batches/{id}/events`): mortality and culls (heads, cause), feed and medicine (an item and quantity from stock), vaccination (a vaccine or a schedule item, optionally from stock), weight (average, sample), production (an item into stock — eggs, milk, a harvest's live weight — with the heads that left), expense (cost only; pay it in Expenses) and notes. Dates between the placement and today; never more heads than are alive. `POST /farm/events/{id}/cancel` puts the stock and the entry back; the placement can't be cancelled. `GET /farm/events?branch_id=&from=&to=&type=&batch_id=`.
- **Stock and books:** use leaves stock at its current cost (Dr 1500 Livestock & Farm Work-in-Progress, Cr 1200 Inventory; movement `farm_use`); produce enters stock at the cost given (else the item's cost price), blended into its average cost (Dr 1200, Cr 1500; `farm_output`); a batch-tracked item drains / receives batches. Closing a batch posts what is left in 1500 for it to 5200 Farm Losses & Mortality (or, produce valued above cost, 1500 to 4100 Farm Gains), so 1500 is clear for a closed batch. Mortality moves no money: its cost stays on the survivors. New accounts 1500, 4100, 5200 (also in `systemAccounts`).
- **Figures** (worked out from the log): age, alive, died, culled, harvested, mortality %, feed (kg of weight-unit items) and per head placed, costs (animals, feed, health, other), produce value, net cost and cost per head alive, latest average weight and live weight, FCR (feed kg / kg gained: live + harvested − placed weight), eggs today and in all and laying % over the last 7 days (count-unit produce of a layer or breeder flock), milk (volume-unit produce), and vaccines due.
- **Schedules** (`farm_schedules`, items by day of age; `GET/POST /farm/schedules`, `PUT /farm/schedules/{id}`): seeded broiler and layer chicken plans (Marek's, Newcastle, Gumboro … — common practice, to confirm with a vet; `systemFarmSchedules` for a new merchant). A batch's items are due on placed + (day − age when placed): done, overdue, today, coming, or before placement.
- `GET /farm/dashboard?branch_id=`: the farm branches, active batches with their figures, what is due now and in the next 7 days, today's deaths, feed, eggs and milk. `GET /farm/species`.
- Permissions `farm.manage` (set up, close, cancel) and `farm.record` (the log and reads): Branch Manager and Merchant Admin, and the Branch Manager role template.
- Report builder datasets `farm_events` and `farm_batches`; Report Library › Farm: Daily farm log, Flock and herd performance, Feed used by batch, Mortality by cause, Production by day.
- **Web:** Farm › Farm Dashboard (record a due vaccination from it), Flocks & Herds (and a batch's page: figures, cost, the record buttons, its schedule, its log with cancel, close), Sheds & Ponds, Vaccination Schedules.

Verified:
- `units_flow.py` 57, `farm_flow.py` 77 (business types; sheds; a broiler flock from stock with feed, vaccination from the schedule, weight, FCR, a harvest into stock, cancel, close clearing 1500; a layer flock's eggs and laying %; the dashboard; schedules; reports).
- Every API script on one fresh database: about 1,000 checks.
- Go: `TestFitsDecimals`, `TestQuantityErrorMessage`, `TestPurposes`, `TestTrimNum`.
- Web: `e2e/round14.spec.ts` (2) and `round13`.
- POS: `test/units_test.dart` and the offline pack in `offline_store_test.dart`; the full suite of 84 passes, goldens unchanged.

### 3.82 Farm, round 2: animals, breeding, milk, feed and medicine (2026-10-30)

Migration 079. `internal/farm` (`animals.go`, `feed.go`, `health.go`; `events.go` and `batches.go` extended).

**Not changed by default:** an existing batch's figures are as before (a head count still comes from its log; the new event types only add to it), no withdrawal applies until a treatment has withdrawal days, and every existing endpoint answers as before with more fields.

- **The register** (`farm_animals`, cattle, goats, pigs and rabbits): tag (once per business), name, sex, breed (the herd's unless given), born on, mother, father (an animal, or a note: a bull, an AI straw), the herd (a batch) and status (active, dead, culled, harvested). Each animal is one of its batch's heads: "existing" (counted already: at most the alive count; joined on the placement date) or "purchased" (an `addition` event adds a head, out of stock if `stock_variant_id`). `GET/POST /farm/animals`, `GET/PATCH /farm/animals/{id}` (age, last weight, breeding state, milk a day over 7 days, withdrawal; its log, breeding, milk, young), `POST /farm/animals/{id}/move` (to another active batch of the species on the branch: `transfer_out` and `transfer_in` events, no money moves) and `/exit` (died, culled, harvested into stock as one head). A herd's death, cull or harvest without an animal is refused once every remaining head is on the register (`ANIMAL_REQUIRED`); a batch with animals on the register doesn't close.
- **Breeding** (`farm_breeding`, `POST /farm/animals/{id}/breeding`, `POST /farm/breeding/{id}/cancel`): heat, service (natural or AI, with the father), pregnancy check, birth (born alive and dead; the live young are a `birth` event of the herd, and those given tags join the register with their mother and the last service's father), abortion, dry off. State: open, served or pregnant with the expected birth (service + 283 days cattle, 150 goats, 114 pigs, 31 rabbits), in milk from a birth until dried off, days in milk.
- **Milk** (`farm_milk_records`): `GET /farm/batches/{id}/milk?date=` lists the herd's females with each milking; `POST` records one milking (am, pm or the day) per animal, the total into stock as one production event (`produce_kind` milk, item in a volume unit).
- **Treatments and withdrawal:** a medicine or vaccination takes an animal (or the whole batch), dose, course days, vet, diagnosis and withdrawal days for meat, milk and eggs (default: its farm item's). It keeps the dates produce may be taken again. Produce of that kind from the batch or animal before then is refused (`WITHDRAWAL_PERIOD`); farm.manage may override with a reason, kept on the event. A production event's `produce_kind` (meat, milk, eggs, other) is given or worked out (volume = milk, count from a chicken flock = eggs, heads or weight = meat).
- **Farm items** (`farm_items`, `GET/POST /farm/items`, `PUT/DELETE /farm/items/{id}`): which products are feed, medicine or vaccine, for which species, with withdrawal days and a dose note. `GET /farm/health/stock` (each farm's medicines: free stock, next expiry from stock batches, expired and expiring within `expiry_warn_days`, used in 30 days), `GET /farm/health/withdrawals` (open withdrawals).
- **Feed plans** (`farm_feed_plans` + items, `GET/POST /farm/feed-plans`, `PUT /farm/feed-plans/{id}`): by age (day from–to), one or more feeds, grams a head a day or (fish) % of body weight, each optionally the product in stock. Seeded (and `systemFarmFeedPlans`): broiler, layer, goat, dairy cattle, pig fattening, rabbit, fish grow-out — typical practice, to confirm with a nutritionist. A batch takes the standard plan for its species and purpose (or one chosen, or none). The batch's figures add today's ration, the plan to date against what was fed (`feed_vs_plan_pct`), biomass.
- **Feed stock** (`GET /farm/feed/stock`): each farm's feeds (feed items, the products the active batches' plans name, what was fed in 30 days): free stock, today's planned use, the last 7 days' use, days left at the larger, low under `feed_low_days`.
- **Our own feed** (`farm_feed_recipes`, `farm_feed_mixes`; `GET/POST /farm/feed/recipes`, `PUT …/{id}`, `GET/POST /farm/feed/mixes`, `POST …/{id}/cancel`): a recipe's ingredients for a batch size; a mix (FM-00001) scales them (or takes the lines used), takes them out of stock at cost (`farm_use`, reference `farm_feed_mix`) and puts the feed in at their total ÷ its quantity (`farm_output`), with no ledger entry (stock to stock). Cancelling reverses both.
- **Water** (`farm_water_logs`, `GET/POST /farm/water`, `DELETE /farm/water/{id}`): a pond's DO, pH, temperature, ammonia, nitrite, transparency, with readings outside the warm-water range flagged.
- **Schedules** repeat: `repeat_every_days` on an item; the next one is due that long after it was last given (else the first on or after placement). Seeded goat, cattle, pig and rabbit health plans (PPR, ET, FMD, HS, BQ, LSD, brucellosis, CSF, iron, deworming…; typical practice, to confirm with a vet). A batch takes a schedule for its purpose, else one for any purpose of its species.
- `GET/PUT /farm/settings` (`feed_low_days` 7, `expiry_warn_days` 30). The dashboard adds feed running low, open withdrawals, births due within 14 days and medicine expired or expiring.
- **Fixed:** 078's farm moves of a batch-tracked item (a medicine with an expiry) failed the `stock_batch_movements` reference check; 079 allows `farm_event` and `farm_feed_mix`.
- Report builder: `farm_events` adds animal, produce, dose, vet, withdrawal dates and override; dataset `farm_milk`; Report Library › Farm: Milk by animal, Treatments and withdrawals.
- **Web:** Farm › Animals (and an animal's page), Milk Recording, Feed (stock, plans, our own feed), Health & Medicine (in withdrawal, medicine stock, treatments, farm items), Water Quality; the batch page's feed, withdrawal and animals; the event dialog's animal, treatment and override; the batch dialog's feed plan; schedules' repeat.

Verified: `farm2_flow.py` 87 (the register, breeding and a calf joining it, milk per animal with a withdrawal refused, overridden only by farm.manage with a reason, a repeating FMD, a death cancelled, a move, goats' kidding due, fish fed by body weight, water flags, feed plan against feed, stock cover, eggs withdrawal, a mix and its cancel without a ledger entry, medicine expiry, the dashboard, the reports).

### 3.83 Selling price suggestions (2026-10-30)

Migration 080. `internal/pricing/suggest.go`; `internal/catalog/barcode_original.go`.

**Not changed by default:** the feature is off for every merchant until the Merchant Admin switches it on, and it never prices anything by itself: a suggestion only fills in a price a person then saves, or applies after a preview. The POS never sees it.

- **Plan feature** `price_suggestion` (Professional and Enterprise; existing merchants are on Enterprise): `/pricing/suggest…` and `/pricing/suggestion-…` answer `FEATURE_NOT_IN_PLAN` without it.
- **Settings** (`GET/PUT /pricing/suggestion-settings`; PUT `pricing.suggestion.manage`, Merchant Admin only): `enabled`, `cost_includes_tax` (the cost prices already include GST — no input credit; off: GST is added to the cost of a GST-inclusive item, so the margin is on the price before GST). Switching on with no rule adds "All products": a 15% margin, charm rounding.
- **Rules** (`price_suggestion_rules`; `GET`, `POST`, `PUT/PATCH/DELETE …/{id}`, writes `pricing.suggestion.manage`; a deleted rule goes to the Recycle Bin): for every product, a category (and below it), a brand, or both. Method `cost` (margin: cost ÷ (1 − %), or markup: cost × (1 + %)), `mrp` (MRP − %), `lower` / `higher` of the two; a minimum margin; rounding up to ₹1 / ₹5 / ₹10, to a price ending in 9, to ₹X.99, or `charm` (₹5 up to ₹100, then ending in 9 — ADR Sports' playbook, `docs/ADR_SPORTS_Pricing_Strategy_and_Selling_Price_List.xlsx`: it gives every one of its 330 prices). Most specific wins: category + brand, the nearest category, brand, all; then priority, newest.
- **A suggestion** (`POST /pricing/suggest {items: [{variant_id | figures, cost_price?, mrp?, category_id?, brand_id?, tax_slab_id?, price_includes_tax?}]}`, up to 200): in the product's selling-price terms; never above MRP (a price that rounds over it is MRP, `at_mrp`); `hold` with no price when cost (plus the minimum margin) is at or above MRP; `check` with no MRP; `no_cost`, `no_rule`. With the margin it gives and the rule's name.
- **Bulk** (`POST /pricing/suggest/preview`, `/apply` — pricing.manage): every active item of a category / brand, a search (`q`: name, SKU or barcode) or chosen `variant_ids`, to its suggestion — or to a price typed over it (`prices: {variant_id: price}`, applied whatever the suggestion's status, its history reason marked "(edited)"). An unedited suggestion is applied only when `ok` or `at_mrp`; nothing above MRP (`skipped_above_mrp`) or below cost on the net price (`skipped_negative_margin`). Each row returns `price` (what applies) and `edited`.
- **Original barcode** (`PUT /products/variants/{id}/original-barcode {code}`, pricing.manage): replaces the variant's original barcode (keeping its pack) or adds one; the generated code is untouched; EAN-13 checked; `BARCODE_EXISTS`; the variant is touched for the POS's next pull (a till's cache keeps the old code too, still for the same item, until its next full refresh).
- **Web:** Pricing › Price Suggestions (settings, rules, try it, apply in bulk); the Pricing list's Suggested column and the Edit pricing dialog (original barcode, cost, MRP, and the selling price filled in from the suggestion as cost and MRP change, still editable, with "Keep" the current price); New product fills its selling price the same way until one is typed.

Verified: `price_flow.py` 52 (edited prices, the search and chosen variants too; the plan gate, Merchant Admin only, the playbook's prices, at MRP / hold / check, rule specificity, figures for a new product, GST basis, bulk preview and apply, the original barcode); Go `TestSuggestMatchesThePlaybook`, `TestSuggestRules`, `TestRoundUp`. Every API script on one fresh database: about 1,050 checks.

### 3.84 MRP on the sales grid, discount on MRP, customer mobile on receipts (2026-11-01)

Migration 081. `internal/sales` (`mrpDiscountSQL`, `savingsFor`, `showMRPDiscount`), `internal/documents/builders.go` (`SaleReceipt`), `internal/printing/receipt.go`.

**No amount changes:** subtotal, discount, tax and total are worked out exactly as before. The MRP and the savings are information, shown beside them.

- **MRP snapshot:** `sales_order_lines.mrp` is the item's MRP (with GST, per unit) when the line was written. A `BEFORE INSERT` trigger copies it from `product_variants` for every writer (till, web sale, `/sync/push`), so no insert changed. NULL on existing lines and for an item without an MRP; a later MRP change doesn't alter a sale.
- **Lines** (order, receipt and sale-detail JSON, additive): `mrp` (null without one) and `mrp_discount` = (MRP − the price with GST) × quantity, before any discount, never below 0. A GST-exclusive price takes the line's own tax ratio (cess included).
- **Order / receipt / detail** (additive): `mrp_discount_total`, `total_savings` (= `mrp_discount_total` + `discount_total`), `show_mrp_discount`. The receipt JSON also gains `customer_phone`.
- **Branch switch:** `branch_print_settings.show_mrp_discount` (`GET/PUT /branches/{id}/print-settings`; omitted in a PUT keeps what is saved). Default false: receipts and screens are as before. On: each item prints "MRP 999.00 · save 200.00", and under the total "Discount on MRP" (when any) and "You saved", on the A4 and 80 mm PDFs, the ESC/POS slip, the POS cart and receipt, and the web New sale and sale pages.
- **MRP in the sales grid:** always shown (small, struck through when the item sells below it) on the web New sale and sale pages and the POS cart line ("₹899 each · MRP ₹999").
- **Customer mobile:** the A4 receipt's "Bill to" says "Mobile:"; the 80 mm PDF now prints the customer's lines (GSTIN, mobile) under "Bill to"; the ESC/POS slip prints "Customer:" and "Mobile:" under the cashier; the POS receipt screen shows it.
- **Offline carts** have no MRP until synced (the local line has none); a synced line gets it from the trigger.

Verified: `mrp_flow.py` 29 (inclusive, at MRP, GST-exclusive and no-MRP lines; the snapshot; the switch, kept by an older save; a manual discount in the savings; receipt JSON, sale detail, both PDFs, the ESC/POS text with the switch on and off; a synced line); Go `TestReceiptMRPDiscountAndMobile`, `TestSaleReceiptMRPDiscount`; Flutter `test/mrp_savings_test.dart`.

### 3.85 Credit sale collection, payment status on the sales list, negative sales (2026-11-08)

Migration 082. `internal/sales/credit_collection.go`, `history.go` (`pendingSQL`, `paymentStatusSQL`), `reservation.go` (`reserveStockAt`), `branch_sales.go`; `internal/accounting/cash_flow.go` (`CreditCollected`); `internal/customers/credit.go` (`ReceivablePayment.POSTerminalID` / `IdempotencyKey`).

- **Collect from the sale:** `GET /sales/orders/{id}/credit-payments` → `{order_id, order_number, customer_id, customer_name, due_date, credit_amount, credit_paid, pending_amount, payment_status, payments: [{payment_id, amount, method, reference_no, received_at, recorded_by, terminal_name, reversed}]}`. `POST` the same path `{amount, method: cash|card|upi|bank_transfer|cheque, reference_no?, bank_account_id?, pos_terminal_id?, idempotency_key?}` → the same shape plus `payment_id`. It goes through `customers.ApplyReceivablePayment`, so the ledger posting is the customer page's (Dr cash/bank/clearing, Cr 1100 the customer; `receivable_payment`). Only a finalized or partly refunded sale with a customer and something owed: else `409 ORDER_NOT_FINALIZED` / `NOTHING_DUE`; more than owed `409 PAYMENT_EXCEEDS_BALANCE`. A repeated `idempotency_key` answers with the sale as it stands (unique per merchant). Not permission-gated, as `POST /customers/{id}/payments` isn't.
- **The drawer:** a payment naming `pos_terminal_id` is that till's. Its cash counts in `ComputeCashFlow` (`CreditCollected`, in `Net()`), so the shift's expected cash, the daily count and the day report include it, shown as "Credit collected" (the printed X/Z prints the line only when it is not zero). Back-office payments name no till and stay out of the drawer, as before; every existing payment has no till, so no past figure changes.
- **Sales list** (`GET /sales/orders`, additive): `credit_amount`, `credit_paid`, `pending_amount` (owed on a completed sale, else 0) and `payment_status` (`paid` | `partially_paid` | `unpaid`; `""` for a cart, a void, a held order). Filter `payment_status=paid|partially_paid|unpaid|pending` (pending = the two owing ones). `GET /sales/summary` adds `pending_total` and `pending_count` for the same filter.
- **Negative sales:** `branch_sales_settings.allow_negative_stock` (`PUT /sales/settings/branches/{id}` `{"allow_negative_stock": true | false | null}`; a field left out keeps what is saved; `GET /sales/settings` lists it and `effective_allow_negative_stock` per branch). Branch only, default no: the till refuses as before. Allowed: `reserveStock` reserves whatever is asked (adding a zero stock row for an item never stocked there), checkout takes `on_hand` below zero, and each line left below zero opens a `stock_review_items` row, the queue an offline oversell uses (§3.5). Applies to add-line, quantity changes, a recalled held order and quotation conversion. A manual reservation (`reserveStockAt(..., false)`) and a batch-tracked item (FIFO allocation needs real unexpired batches) still need real stock.

Verified: `credit_neg_flow.py` 34 (list status / pending / filters / summary; partial cash at the till with a replayed key; over-payment, credit-as-method, back-office UPI, nothing-due refusals; the journal; the customer's open invoices; the shift's drawer; the switch off / on / back; -2 and a never-stocked item; the review item; manual reservation still refused; the audit row); regressions `mrp_flow.py`, `outstanding_flow.py`, `round9_flow.py`, `approvals_flow.py`. Flutter `test/credit_collection_test.dart`.

### 3.86 One original barcode, several things on the shelf: shared codes and MRP lots (2026-11-09)

Migration 083. `internal/catalog/scan_options.go` (`scanOptions`, `ComboLabel`), `mrp_lots.go` (`EnsureMRPLot`, `CreateMRPLot`), `handlers.go`; `internal/purchase/grn.go` (`setGRNLineMRP`, completion, `indexGRNLots`), `import.go`; `internal/sync/pull.go`.

- **Shared printed codes:** an `original` barcode may be on several variants of the **same product** (every colour of a shirt). `UNIQUE (merchant_id, code)` became `UNIQUE (merchant_id, code, variant_id)` plus the trigger `app_barcode_one_product`, which refuses a code on another product, and any sharing of a `generated` code, raising `unique_violation` under the old constraint name (so `BARCODE_EXISTS` mapping is unchanged). Two writers queue on an advisory lock per code.
- **MRP lots:** `product_variants.mrp_parent_id`. A lot is an ordinary variant (own stock, MRP, selling price, cost; copies the parent's attributes, batch/serial flags and open-price range; SKU `PARENT-M1099`) that has no barcode rows: it answers to its parent's codes. `EnsureMRPLot(variant, mrp, price, cost)` returns the parent when the MRP is the parent's, an existing lot with that MRP, or a new one (zero stock at every branch, audited "MRP lot"). `POST /products/variants/{id}/mrp-lots {mrp, selling_price, cost_price?}` (pricing.manage; 201 new, 200 existing).
- **GRN:** `goods_receipt_lines.mrp` / `selling_price` (`POST .../lines` takes `mrp`, `selling_price`; the line JSON returns them and `variant_mrp`). Completing the GRN, after the PO check, moves a line whose MRP differs into that MRP's lot (made then, costed at the line's cost, priced `selling_price` or the parent's price capped at the MRP). An existing lot keeps its price. The invoice importer records the invoice's MRP the same way (it used to warn), and a shared barcode matches by the line's name or SKU, else asks for a choice.
- **Scan** (`GET /products/barcode/{code}`, additive): `options` (each `variant_id, sku, label, mrp, selling_price, mrp_lot_of, available`) and `choice_required`. Several variants on the code → always asks. One variant with lots → with `?branch_id=`, the only lot in stock is chosen (the top-level fields become it), two or more in stock ask (options = those), none takes the oldest; without a branch, asks. `?purpose=receive` offers variants, never lots. An ordinary code answers as before (no `options`).
- **Offline:** `/sync/pull` sends one entry per code and variant (lots under their parent's codes) with `label`, `mrp_lot_of`, `sellable`; the code's own variant comes last, so an older till keyed by barcode keeps it. The till (local DB v9, keyed by barcode and variant) applies the same rule (`resolveScanOptions`).
- Labels print a lot with its parent's code; product list/detail show `mrp_lot_of`; lots made by a GRN are indexed for search.

Verified: `mrp_lots_flow.py` 27; Flutter `test/scan_choice_test.dart` 8.

### 3.87 Phase 8 completion: scale formats, markdown plans, the Schedule H1 register (2026-11-09)

Migration 084. `internal/catalog/weighing_scale.go` (`ScaleFormat`, `decodeScale`), `scale_settings.go`; `internal/pricing/markdown.go`, `resolve.go`, `rules.go`; `internal/reports/schedule_register.go`; `internal/pharmacy/prescriptions.go`.

- **Scale barcode formats:** `scale_barcode_formats` (prefix 02 or 21–29, PLU 4–6 digits, value weight|price 4–6 digits, PLU + value = 10, decimals, active). `GET /settings/scale-barcodes` → `{formats, configured}`; `PUT` (catalog.manage) replaces the list, `[]` = the old default (21 + 5-digit PLU + grams), which is what is read while nothing is saved. A price label sets `embedded_price` and `computed_weight_kg` = price / unit price to 3 decimals (`409 PRICE_REQUIRED` with no unit price).
- **Markdown plans:** `markdown_plans`; `price_rules.collection_id` (one scope of variant / category / collection, `price_rules_one_scope`) and `markdown_plan_id`. `POST /collections/{id}/markdown-plans {name, branch_id?, steps: [{starts_on, percent_off ≤ 90}], ends_on?, override?}` (pricing.manage) makes one percent rule per step, from its date (branch or merchant zone) to the next step / `ends_on`. Below cost → `409 NEGATIVE_MARGIN` with SKUs unless override; a second live plan for the same collection and branch scope → `409 MARKDOWN_EXISTS`. `GET` lists plans with step states (upcoming/live/ended) and lines sold; `POST /markdown-plans/{id}/cancel` stops every step. `ResolveLinePriceAt` matches collection rules: variant rule, then collection, then category. Steps can be switched off from Price Rules but not edited or deleted there (`409 MARKDOWN_RULE`).
- **Schedule H1 register:** `GET /reports/schedule-register?branch_id=&from=&to=&schedule=&format=json|csv|pdf` (audit.view): each scheduled-drug line of finalized / refunded sales by the merchant's day — date, bill, drug, schedule, quantity, batches, patient (name, phone, address) and prescriber (name, registration, address) — with `missing` naming what the register lacks. The PDF needs a branch. `prescriptions.doctor_address` (POST/GET `/prescriptions`). A government e-filing link stays out: no authority publishes an API for it.

Verified: `phase8_flow.py` 39 (formats: default, validation, price label, switched off, back to default; markdowns: below cost, order, permissions, prices on three dates, duplicate, steps guarded, the till's price, a variant rule winning, cancel; register: permission, patient and prescriber, schedule filter, gaps, CSV, PDF); Go `TestDecodeScaleFormats`, `TestComboLabel`.

### 3.88 Bulk label jobs at the available quantity (2026-11-09)

`internal/catalog/label_candidates.go`. No migration.

- `GET /labels/candidates?branch_id=&scope=all|no_original&variant_ids=&in_stock=&category_id=&q=` → `{variants: [{variant_id, product_name, sku, label, mrp, available, default_copies, barcode, has_original, mrp_lot_of}], total, no_barcode, limit}`. `all` = every sellable variant; `no_original` = those whose label carries no printed (original) code (an MRP lot judged by its parent's codes); `variant_ids` = the picked ones (scope ignored). `in_stock` defaults to true for a scope, false for picked ones. `default_copies` = the branch's available stock (on hand less reserved), whole, 1 to 5,000. At most 1,000 rows, by product name.
- `POST /labels/generate-barcodes {variant_ids}` → `{generated, codes}`: a system barcode for each listed variant with none (a lot's goes on its parent), touching the variants so tills pull it. Not gated, as the single-variant endpoint isn't.
- Label Studio jobs: up to 1,000 items, 5,000 copies each, 20,000 labels.
- Label Studio: "Or in bulk" (all variants / without an original barcode, in stock only, a name or SKU filter) loads the list at each item's stock; a picked product starts at its stock too; "Copies = stock", "1 each", "Clear"; "Make system barcodes" for those with none; the preview draws the first 60 items, every one prints.

Verified: `labels_bulk_flow.py` 13.

### 3.89 Selling price on barcode labels, per branch (2026-11-09)

Migration 085: `branch_print_settings.label_show_price` (default true, every existing branch) and `app_label_show_price(branch)`. `GET/PUT /branches/{id}/print-settings` carry it (omitted in a PUT keeps it). Off: labels print the MRP but no selling price.
- `GET /products/variants/{id}/label` (the till's label): `price=1|0`, else the branch's setting when `branch_id` is given, else on. `printing.LabelData.HidePrice` drops it from every ESC/POS template (the QR template prints the MRP instead).
- `POST /labels/preview` / `print`: `show_price` (true/false) decides for the job; omitted = the preset's or custom fields, turned off when the branch's setting is off.
- Web: Print settings › "Print the selling price on barcode labels"; Label Studio's "Print the selling price" tick starts at the branch's setting (the custom size no longer has its own Price box).

Verified: `inv11_label_flow.py` (label part, 9 checks); Go `TestLabelHidePrice`.

Also: SPORTS COM invoice SC/SL/26-27/5391 (`PurchaseInvoices/11.pdf`) as the import template, `PurchaseInvoices/11.csv`: 25 lines, 49 pieces, each size its own item ("FORVO HALF TIGHTS BLACK WT - XSMALL"; the PDF's "BATCH NO." column is the size), taxable ₹8,721.43, total ₹8,875. Imported on a test database: 25 products, bill ₹8,875; GST is booked as the sum of the printed line taxes, ₹153.59, while the PDF's footer rounds it to ₹153.57 (the 2 paise go to round-off).

### 3.90 Walk-in customer: clearing a sale's customer (2026-11-17)

No migration. `DELETE /sales/orders/{id}/customer` (no body, no permission, like attaching) puts a cart or held sale back to a walk-in; a finalized one answers 409 `ORDER_NOT_EDITABLE`, and a sale with no customer answers as it is (a retry is harmless). It answers with the order, like the other cart endpoints.
- When a discount belongs to the customer (a `loyalty` layer, or a coupon redemption counted against them), `dropCustomerDiscounts` undoes the cart's discount layers as a line edit does (`clearDiscountLayers`: the redeemed points go back, the coupon use is given back) and the answer has `discounts_cleared` when a hand-applied discount must be applied again. Promotions and a manual discount alone are kept.
- The supply trigger puts the place of supply back to the branch's state; promotions are re-planned (a segment promotion drops out). Audited (`reason` "walk-in customer").
- `POST /sales/orders/{id}/customer` with a *different* customer on an open cart does the same `dropCustomerDiscounts` first (the first customer's points no longer stay on another customer's sale) and returns `discounts_cleared`. The same customer again, or attaching after checkout, is unchanged.
- POS: "Clear customer (walk-in)" in the customer picker (F4, only when one is attached) and on the payment step; `AppSession.clearCustomer`, `customerChangeClearedDiscounts`. Web: New sale's Customer box has a "Walk-in" button.

Verified: `walkin_reader_flow.py` (walk-in part, 19 checks); POS `walk_in_customer_test.dart`.

### 3.91 Reading a supplier's invoice PDF or photo into the import (2026-11-17)

Migration 086: `supplier_invoice_templates` (one per supplier: `column_map`, `options`, use count; RLS). No row = the built-in defaults. Supplier deletion skips it (`dependencies.SkipFor["supplier"]`).

`POST /purchase/imports/read` (open, like the import) turns the supplier's document into lines; nothing is booked: the answer's `csv` goes to the existing `preview` / `commit` unchanged.
- **Typed PDF:** the browser extracts each run of text with its position (pdf.js) and sends `pages: [{width, height, items: [{s, x, y, w}]}]`. `parseDocPages` (`internal/purchase/invoice_reader.go`, pure) groups rows by baseline, finds the heading row (the item column and two of quantity / rate / MRP / total, by the template's headings), puts text that starts under a heading in that column and anything else under the nearest heading centre, starts a line at a serial number (or a quantity), joins wrapped rows within 22pt, stops at the totals row (its quantity and total are kept for the check), and repeats per page. The invoice number, date (day first) and total are read after their labels; GSTINs anywhere.
- **Photos / scanned PDF:** `files: [{name, media_type, data}]` (JPEG/PNG/WebP/PDF, up to 6, 8 MB each) go to the AI reader (`invoice_ai.go`: `llm.DocumentReader`, Anthropic with `INVOICE_READER_MODEL`, default `claude-sonnet-5-5`) whenever `ANTHROPIC_API_KEY` is set, independent of `LLM_PROVIDER`. The model only transcribes the printed cells into the same rows; no key = 503 `AI_READER_UNAVAILABLE`.
- **Template (`buildLines`):** `variant_use` size (default: the "BATCH NO." column is a size, added to the name with `name_format` "{item} - {size}") / batch / ignore; `extractSize` drops the MRP ("MRP 180", the MRP's digits), drop words (NEW, OLD, RATE...), the supplier's alphanumeric codes and "-", reads "SIZE 4" / "MITIGSIZE-XL" / "S-SIZE", spells sizes `words` (SMALL...2XLARGE) / `letters` / `as_printed`, applies `size_aliases`, and skips words already in the name. `cost_basis` from_total (default: line total / (1+GST) / qty, to 6 places, so the lines add up to the printed total) / rate; `line_amount` auto (default: the printed amount includes GST unless the line's tax amount, or rate × qty when no tax is printed, shows it is the taxable value) / with_gst / before_gst — a before-GST amount gives cost = amount / qty, `printed_amount` keeps it and `line_total` adds the GST, so the CSV's line total is always with GST as the import checks it; `noteSaleGST` notes a line with no sale GST (bought at 0%) or a sale GST with no active slab (12% after the September 2025 slabs), since the import refuses those as new items. The import preview counts a line's amounts in its totals whenever quantity, cost and GST are readable, even if the line is refused for something else, and lists the rows to fix in `errors`, so a refused new item never shows as "the invoice total doesn't match"; GST from "(5%)", a GST column, or worked out from the tax amount; "MRP 220" leaves the name and fills an empty MRP; `brand_rule` known (default) / first_word / none; `sale_gst_rate` and `category` for new items; `ai_hints`.
- **Supplier:** none chosen -> the supplier with the invoice's GSTIN (not the shop's own) is used, and the document is read again with their template if saved; a chosen supplier whose GSTIN differs gets a `supplier_note`. Checks: lines vs the totals row (pieces and amount) and vs the invoice total (`adds_up` within Rs 1, the rest is round-off).
- `GET/PUT/DELETE /purchase/import-templates/{supplier_id}`: the effective template (`saved` false = defaults; empty heading lists keep the defaults), save (audited on the supplier), back to defaults. A read may pass `columns` / `options` to try rules without saving.
- Web (Import Invoice): "Read the supplier's invoice": file in, an editable lines table (name, qty, cost before GST, GST, MRP, sale price, category, brand, sale GST; notes per line), "Reading rules" (save per supplier), "Read it with AI" after NO_TABLE_FOUND when available; the table is the page's CSV.

Verified: Go `invoice_reader_test.go` against invoices 1, 3, 11, 12 (and by hand on 2, 4-9: every one adds up to its printed totals row); `walkin_reader_flow.py` (reader part, 30 checks: invoice 12 read, found by GSTIN, imported at Rs 17,790 / 25 pieces, read again restocks); a browser check of the page (16 checks).

### 3.92 Previous outstanding collected with the current sale (2026-11-18)

When a sale has a customer who still owes on earlier credit sales, the till and New sale show it and the cashier keeps it on this bill (default) or leaves it off (`internal/sales/previous_due.go`, migrations/087).

- **Read:** `GET /sales/orders/{id}/previous-due` → `{customer_id, outstanding, invoices[]}` — the customer's sales that are `finalized`/`partially_refunded` with `credit_amount − credit_paid > 0`, excluding this one, oldest first (`openDueInvoices`). Any signed-in user, like `.../credit-payments`.
- **Checkout:** `previous_due: {collect}` (absent = left off, exactly as before; `collect` 0 = shown on the receipt, nothing collected; at most the outstanding, re-read `FOR UPDATE`). The payments cover the bill plus `collect`. `splitTenders` takes `collect` out of the non-credit tenders, last first; the rest are the sale's own, so `payments`, the sale journal, loyalty earn and the drawer's sale cash are as without it. After the sale is finalized, `previousDuePlan.apply` pays the open sales oldest first through `customers.ApplyReceivablePayment` (Dr cash/bank, Cr Accounts Receivable; `pos_terminal_id` = the sale's till so the cash counts as "Credit collected"; `collected_with_order_id` = this sale) and stores `previous_due` / `previous_due_collected` on the sale. A retried checkout answers from the finalized sale and pays nothing twice.
- **Shown:** `previous_due {outstanding, collected, balance_after, total_received, payments[]}` on the order (`loadOrder`, once not a cart), the receipt JSON, the thermal slip ("Previous due / Collected now / against … / Total received / Balance due"), the PDF's payments block, and `GET .../detail`. `balance_after` = outstanding − collected + this sale's own credit; `payments` is one line per earlier sale, oldest first, methods joined ("cash + upi").
- **Before the migration:** `previousDueColumns` checks once for the columns; until they exist, orders, receipts and receivable payments read and write as before and only `previous_due` is refused (`PREVIOUS_DUE_UNAVAILABLE`). `ApplyReceivablePayment` sets `collected_with_order_id` in a separate statement only when given.
- **Clients:** offline carts never offer it (customer attach is live-only). Verified end to end against the compose database: FIFO across two invoices, partial collection, the three refusals, retry, AR ledger = the balance, journals balanced, thermal and PDF.

### 3.93 Customer enquiries; salary paid (2026-12-06)

Additive (migrations/088): two registers, two permissions, account 5300, journal source types `salary_payment` / `salary_payment_cancel`. Nothing existing reads or changes differently.

**Customer enquiries** (`internal/enquiries`). What a customer asked about (product, price, availability, order, service, complaint, feedback, other), taken at the till (`source: pos`, branch from `pos_terminal_id`) or in the back office (`web_admin`, branch from the user). A customer on file (`customer_id`, which fills a blank name, phone and email) or a name with a phone or an email; a subject; item, quantity, details, preferred reply channel, priority, follow-up date.
- **Workflow:** `new → reviewed → acknowledged → addressed`, forward only. A skipped step is stamped with the later one (addressing means it was reviewed). Acknowledging can say how the customer was told (`acknowledged_via`). Addressing needs a `resolution` (a CHECK as well). Reopening (`acknowledged`/`addressed` → `reviewed`, reason required) clears the acknowledgement and resolution; the old ones stay in the history.
- **History:** every change is a `customer_enquiry_events` row (`created`, `reviewed`, `acknowledged`, `addressed`, `reopened`, `note`, `updated`) and an audit entry.
- **Permissions (in-handler, since a list depends on them):** `enquiries.create` (every role) takes one and sees the ones you took; `enquiries.manage` (Merchant Admin, Branch Manager) sees everyone's, moves them, reopens, assigns. Notes: the taker or a manager. RLS: tenant, and branch scope when a branch is set.
- **Endpoints:** `POST /customer-enquiries` (idempotency_key; a retry returns the first, 200), `GET /customer-enquiries?status=new|reviewed|acknowledged|addressed|open&type=&priority=&branch_id=&q=&assigned=me&mine=1&overdue=1&limit=&offset=` → `{enquiries, counts (per status, over the other filters), total, can_manage}`, `GET /customer-enquiries/{id}` (with `events`), `POST .../{id}/status {status, note, acknowledged_via, resolution}`, `POST .../{id}/reopen {reason}`, `POST .../{id}/notes {note}`, `PATCH .../{id} {assigned_to, priority, follow_up_on}`. Numbers `ENQ-YYYY-NNNNN`, drawn under an advisory lock. Not plan-gated.

**Salary paid** (`internal/payroll/salary_payments.go`, under the `payroll` plan feature and `payroll.manage` like the rest of `/payroll/`). A payroll run says what is owed; a salary payment records what was paid.
- **Against a payslip:** its run must be finalized; the amount is at most net pay less posted payments (the payslip row is locked while checking). Without `payslip_id`, a payslip for that employee and month is linked automatically, and a draft one refuses (`PAYROLL_RUN_NOT_FINALIZED`), so a month with payroll can't be paid twice by mistake. With no payroll for the month (fixed wages paid by hand) it is the employee, month and amount, uncapped: several payments in a month are normal, and the screen shows what was already paid.
- **Posting:** `Dr 5300 Salaries & Wages (party: employee)`, `Cr` cash, or the bank account's ledger for a bank transfer / cheque (Bank 1002 when none is named), dated `paid_on`, on the employee's home branch. A cheque is written on the issued-cheque register (`banking.Issue`, party employee).
- **Cancel:** reason required; posts the reverse dated today; cancels a cheque still `issued`, refuses one `cleared` (`CHEQUE_CLEARED`). A cheque bounced or cancelled on the Cheques page posts nothing for a salary, so cancelling the salary payment reverses it in full.
- **Endpoints:** `POST /payroll/salary-payments {user_id | payslip_id, period_month, period_year, amount, paid_on, method cash|bank_transfer|cheque, bank_account_id, cheque_number, cheque_date, reference_no, notes, idempotency_key}`, `GET /payroll/salary-payments?user_id=&month=&year=&status=&q=` → `{salary_payments, total_paid}`, `POST /payroll/salary-payments/{id}/cancel {reason}`, `GET /payroll/runs/{id}/salary-status` → per payslip `net_pay, paid, due, payment_status (paid|partly_paid|unpaid)` and the run's totals; `GET /payroll/employees/{id}/salary-payments` → `{salary_payments, total_paid}` for one employee: your own (posted only) for anyone signed in, anyone's (cancelled too) with payroll.manage, checked in-handler like `GetMyPayslips`. Numbers `SAL-YYYY-NNNNN`.
- **Not done (deliberately):** finalizing a run still posts nothing but its loan recoveries (Dr 2150 / Cr 1150), so 2150 keeps that debit; statutory deductions (PF/ESI/PT/TDS) and employer contributions are not booked as liabilities. Salary paid books the cash that left as the expense.
- **Clients:** the web admin's Customers › Customer Enquiries and Organization › Salary Payments, the Payroll page's "Salary paid" column; the POS's menu → Customer enquiries (online only). Verified end to end against a throwaway Postgres 16 with every migration applied: the workflow, permissions, idempotency, the payslip cap and auto-link, cancel, balanced journals, audit rows.

### 3.94 Batch expiry: edit, write off, expiry alert at the till and on New sale (2026-12-18)

Batch/lot + expiry tracking already existed (§Phase 8: `product_variants.track_batch`, `stock_batches`, FEFO `AllocateBatchesFIFO` refusing expired stock with `STOCK_EXPIRED`, `categories.min_shelf_life_days`, `GET /inventory/expiring-batches`). This adds what was missing around it. The sale path (AddLine, UpdateLine, hold/recall, the reservation and its optimistic locking) is not changed.

- **Report filter:** `GET /inventory/expiring-batches?status=expiring|expired|no_expiry|all` (default `expiring`, exactly as before; `days` only applies to it). Rows add `branch_name`, `cost_price`, `track_batch`; the response adds `status`. "Expired" is `expiry_date < current_date`, the same test the sale uses.
- **Edit a batch's expiry:** `PATCH /inventory/batches/{id} {expiry_date: "YYYY-MM-DD" | null, reason}` (inventory.adjust). Corrects a wrong date, fills in a missing one, marks a batch expired (a past date: the till stops selling it at once) or clears it (null). An omitted `expiry_date` is refused, so a client can't clear it by accident. Quantity is untouched; audit entry on `stock_batches` with before/after. Branch scope is the RLS policy, so another branch's batch is a 404.
- **Write off a batch:** no new endpoint. The web screen posts the existing `POST /inventory/adjustments` with a negative delta and the `batch_no`, so on_hand, the batch, `stock_batch_movements`, the shrinkage journal, the audit log and the approval policy (`ADJUSTMENT_NOT_APPROVED`) all behave as a manual adjustment.
- **Expiry rule (migrations/089, additive):** `expiry_alert_settings (enabled, alert_days)` per merchant (no row = on, 30 days) and `categories.expiry_alert_days` (NULL = the merchant's). `GET /inventory/expiry-rules` → `{enabled, alert_days, categories (those with a rule of their own), available}`; `PUT /inventory/expiry-rules {enabled, alert_days}` and `PUT /inventory/expiry-rules/categories/{id} {expiry_alert_days | null, min_shelf_life_days}` need sales.settings and write an audit entry. The category endpoint is also the first way to set `min_shelf_life_days`. On a database without migrations/089 the reads answer with the defaults (`available: false`) and the writes answer `NOT_AVAILABLE`.
- **Expiry alert:** `GET /inventory/expiry-alert?branch_id=&variant_id=&order_id=` (read-only, any signed-in user) → `{status, show_popup, alert_days, min_shelf_life_days, next_batch, cart_batches, expiring_batches, expired_batches, ...}`. Status, most urgent first: `expired` (no sellable stock left: every batch is past its date or inside the minimum shelf life), `expiring_soon` (what this cart drew, or with no `order_id` the next FEFO batch, expires within the alert window), `expired_on_shelf` (sellable stock is fine but expired units are still on hand), `ok`, `not_tracked`, `off`. `show_popup` for the first three. The classification is the pure `classifyExpiry` (unit-tested).
- **Clients:** both call the alert after a successful add (with the order) and after a `STOCK_EXPIRED` refusal (without it), and show a popup with the batch numbers and dates. A failure of the check is ignored: it can never stop a sale. The POS (`addProductToCart`, so scan, grid and search alike) checks online only, remembers non-tracked items for the session (no further calls for them) and shows an "expiring soon" popup once per item per cart; an expired refusal always shows. Web admin: New sale; Inventory › Expiring Batches has the Show filter, Edit / Fill expiry, Write off and the Expiry alert rule panel.
- **Verified:** Go unit tests (request parsing; 13 classification cases), every new query run against Postgres 16 in a rolled-back transaction (migration 089, the report filters, the edit, the alert's FEFO and shelf-life split, the CHECK), `flutter test` (new `test/expiry_alert_test.dart` plus the existing suite), web lint and type-check. End to end (2026-12-18) against the compose Postgres with migration 089 applied and an API built from this code: the fallback before 089 (rules readable with defaults, saving `NOT_AVAILABLE`, the alert working), then 46 API checks (report filters, edit/clear/fill expiry with its refusals and audit, POS User 403s, rules and category rules, the cart popup on the batch drawn, the category window winning, write-off through the adjustment with its movement and journal, marking batches expired stopping the sale at once, min_shelf_life_days refusing a batch and the alert explaining it), 18 browser checks on Expiring Batches and New sale, and the POS session's add, alert, STOCK_EXPIRED and expired alert against the live API.

### 3.95 Expiry dates for a manually created product (2026-12-19)

An expiry date belongs to a batch of stock (`stock_batches.expiry_date`), not to the product, so a product created by hand gets its expiry where its stock comes in. The product page (web, `components/inventory/variant-batches.tsx`) now shows that in one place, per variant:

- **Tracked variant:** "Batches & expiry" lists its batches at every branch (`GET /inventory/expiring-batches?status=all&variant_id=` — `variant_id` is a new optional filter), each with Edit / Fill expiry (`PATCH /inventory/batches/{id}`, §3.94) and Write off, and "Add stock with expiry" (`POST /inventory/adjustments` with `batch_no` + `expiry_date`, unchanged, approval policy included).
- **No stock, not tracked:** tick "Batch / expiry tracking", save, then add stock as above (or on a GRN). The create form says so.
- **Stock but not tracked** (created and stocked before anyone thought of expiry): the switch stays refused (`VARIANT_HAS_STOCK`, unchanged). New `POST /inventory/variants/{id}/start-batch-tracking {batches: [{branch_id, batch_no, expiry_date|null}], reason}` (catalog.manage + inventory.adjust) switches tracking on and, in one transaction, puts each branch's `on_hand` into an opening batch (cost = the variant's `cost_price`, a `stock_batch_movements` 'adjustment' row each). `stock_levels`, `stock_movements` and the journal don't move: quantity and value are unchanged. One audit entry on `product_variants`. Refused: already tracked (`ALREADY_BATCH_TRACKED`), stock reserved in a cart (`STOCK_RESERVED` — those lines drew no batch), negative stock (`NEGATIVE_STOCK`), a branch-limited caller (`BRANCH_SCOPE_REQUIRED`), a stocked branch without a batch number or a batch for an unstocked branch (400). `planOpeningBatches` is pure and unit-tested.
- **No migration.** Sales, GRN, adjustments, the expiry alert and FEFO already handle a tracked variant.
- **Verified (2026-12-19):** unit tests; 28 API checks against the compose Postgres (the switch still refusing, permissions and scope, every refusal changing nothing, opening batches = on_hand with no movement or journal, audit, retry, report filter, filling the expiry later, the till selling from the opening batch, new stock then needing a batch); 7 browser checks on the product page (start tracking, edit expiry, add stock with expiry).

### 3.96 OCR of photos and scanned invoices with a local Ollama model (2026-12-20)

The invoice reader's AI path (§3.91) can run on a local vision model instead of Anthropic, so a photo or scan is read on this machine and no invoice leaves it. Nothing else about the read changes: the model only transcribes the printed cells into `rawRow`s, and the supplier's template turns them into lines exactly as for a typed PDF.

- **Choosing the reader:** `INVOICE_READER_PROVIDER` = empty/`auto` (Anthropic when `ANTHROPIC_API_KEY` is set, else off — exactly the behaviour before), `anthropic`, `ollama` or `off`. With `ollama`: `OLLAMA_BASE_URL` (shared with NLP-BI), `INVOICE_READER_OLLAMA_MODEL` (default `qwen2.5vl:3b`; `qwen2.5vl:7b`, `llama3.2-vision`, `minicpm-v`, `gemma3` also work), `INVOICE_READER_OLLAMA_TIMEOUT_SECONDS` (default 600, per page), `INVOICE_READER_OLLAMA_MAX_SIDE` (default 1600). Startup logs the reader chosen. `llm.NewDocumentReaderFromConfig`.
- **`llm.OllamaDocumentReader`** (`internal/ai/llm/ollama_document.go`): `POST /api/chat`, the images base64 in the user message, temperature 0, `num_ctx` 16384. It reads JPEG/PNG/WebP only (`Reads`), and a page per call (`PagesPerRequest` = 1): small local models read one page far better, and some accept one image only.
  - **Schema:** the answer is held to `aiInvoiceSchema` (Ollama structured outputs, `ReadDocumentWithSchema`), every field required. Asked with plain `format: "json"`, qwen2.5vl:3b left out `line_total` on some reads.
  - **Page size:** JPEG/PNG pages are scaled to `MaxImageSide` (area average, stdlib only; `fitImage`) before sending. At 2,200 px the model's runner was killed for memory in a 7.6 GB Docker VM; 1,600 px reads the same invoice correctly.
- **Page at a time** (`readWithAI`): a page reader always goes page by page, even for one page. Each page is asked with `pagePrompt` ("page n of N: this page only", line totals by name), and `mergeAIPages` joins the answers — header fields from the first page that has them, totals from the last, every page's lines in order. A reader without `PagesPerRequest` (Anthropic) still gets every file in one call, with the same prompt as before. A page whose lines carry neither a rate nor an amount is left out, header and totals too (`invented`): on a blank page the 3B model made up a line and a total.
- **Scanned PDF:** Ollama can't read a PDF, so the read answers 422 `AI_READER_NEEDS_IMAGES` before any database work; the web admin renders the PDF's pages with pdf.js (`pdfPageImages`, up to 6 pages, 2,200 px JPEG, blank pages skipped) and reads again. With Anthropic the PDF still goes as it is.
- **Setup:** `docker compose exec ollama ollama pull qwen2.5vl:3b`; `INVOICE_READER_PROVIDER=ollama` in `.env`. The compose file's ollama service has a commented NVIDIA GPU block; on a CPU a page takes minutes.
- **No migration, no new endpoint.** Typed PDFs, CSV, the preview and the commit are untouched.
- **Verified (2026-12-20):** unit tests (the reader's request, PDF refusal, config, schema, image fitting, page merging, invented pages); a live read (`invoice_ai_ollama_test.go`, build tag `ollama`) of invoice 12 by qwen2.5vl:3b on CPU (header, GSTIN, totals and all 8 lines, line totals to ₹17,790); and in the browser, a scanned PDF on Import Invoice through a throwaway API on the compose database: 422 `AI_READER_NEEDS_IMAGES` → the page sent as a JPEG → 8 lines, lines total = invoice total, the same costs as the typed-PDF reader. About a minute a page on this laptop's CPU (the compose ollama service has no GPU).

## 4. What Phase 0 concretely delivers against this design

1. Run `migrations/001_schema.sql` against your local Postgres (already verified to execute cleanly, RLS included).
2. Go core: a thin `db` package implementing the `WithTenant(ctx, tenantID, fn)` wrapper described in §2.1, a real `/auth/login` handler, and one real business endpoint — `GET /products/barcode/{code}` — since it's simple, exercises the full tenant/RLS path, and is genuinely useful in Phase 1.
3. Flutter app: login screen → barcode scan screen hitting those two real endpoints.
4. This gives you an honest walking skeleton: real auth, real tenant isolation, real data — just one thin vertical slice, before building out the rest of §3.

**Status: built — including the full cart → checkout flow.** The Go service described above (`erp-core-go`) exists, with its own README covering exactly what was and wasn't possible to verify in the network-restricted sandbox it was originally built in (short version: every SQL statement it runs — auth, barcode lookup, and the entire `sales` package's create-order/add-line/checkout/get-order flow — was verified against a live, seeded, RLS-enabled Postgres instance, including the optimistic-locking stock-reservation retry logic and the idempotent-checkout replay path; the Go code itself was type-checked with `go build`/`go vet` against faithful local stubs of its four dependencies, since the real module proxy was blocked by that sandbox's network policy). **Now that this repo has moved to a machine with normal network access, `go mod tidy && go build ./... && go vet ./... && go test ./...` should be run for real as the first thing — that's the one verification step the original sandbox genuinely could not do.** Several real bugs were caught and fixed during the original build: a missing `context` import, `NUMERIC`-to-`string` scans that needed explicit `::text` casts, and a potential panic slicing a malformed `branch_id`.

Not yet built: `DELETE` on a cart line, manual/authorized discounts, the reservation-expiry sweeper, and the `/sync/push`/`/sync/pull` endpoints — the API contracts for these are already specified in §3 above, ready to implement against the same `WithTenant`/optimistic-locking patterns. See `phased_roadmap.md`'s Phase 1 status for the full open list, in dependency order.

## 5. Two real bugs found during the user's own first login attempt (post-Phase-0 hardening)

Both were caught from the user's own testing against the running service, not from sandbox verification — which is exactly why "verify before proceeding" is the right instinct to keep going forward in Claude Code too. Both are fixed and verified.

**5.1 CORS blocked every browser-based login (Flutter web) before it reached the server.** The router had no CORS middleware, so a browser's preflight `OPTIONS /api/v1/auth/login` fell through to chi's default `405 Method Not Allowed`. It is a browser-only mechanism (same-origin policy), so it never would have affected a native Android/iOS/desktop build, only `flutter run -d chrome`. Fixed with `internal/httpserver/cors.go`, wired first in the router. Verified with a real, dependency-free test (`internal/httpserver/cors_test.go`) that first reproduces the exact 405 against a bare `net/http` mux, then confirms the fix turns the preflight into `204` with correct headers while a real `POST` still reaches the handler. `Access-Control-Allow-Origin: *` is intentionally permissive for local dev only — safe here because this API is Bearer-token, not cookie, authenticated — and should be tightened to real origins before any non-local deployment.

**5.2 There is no working "default password."** `migrations/002_seed.sql`'s `password_hash` for `ravi@acme-sports.test` was always a placeholder string, not a real bcrypt hash of any password. Generating a real hash originally required a working bcrypt implementation the sandbox couldn't obtain through any legitimate channel — superseded by §5.3 below, which is the actual fix to use now.

**5.3 Follow-up: a public, no-auth password-generation/-setting API, added on request, gated behind a flag.** Built as two endpoints (`internal/authn/dev_handlers.go`, contract in §3.6): `POST /dev/hash-password` (stateless — hashes a string you already know, touches no account) and `POST /dev/set-password` (resolves `merchant_code` → tenant, then updates that user's `password_hash` inside the same `WithTenant`/RLS-scoped transaction every other write in this codebase uses).

`set-password` with no auth is a real account-takeover primitive once this has real tenants online — anyone who can reach it and guess a `merchant_code`+`email` can silently take over that account. Both endpoints are compiled in but only *registered* when the service starts with `DEV_AUTH_TOOLS_ENABLED=true`; if that flag is unset or `false`, the routes don't exist at all (a plain `404`, not "exists but refuses"). The shipped `docker-compose.yml` sets it `true`, since that file is your local environment by definition — **it must stay `false`/unset in any config that isn't your own machine.** The real fix for "users forgot their password" once this has real merchants — an emailed, single-use, time-limited reset token — is a Phase 1+ item, not replaced by this.

Verified against a live, seeded Postgres instance (`erp_dev`) by hand-replaying the exact statement sequence `SetPasswordHandler` runs in `psql`: confirmed the update persists and is readable back inside the right tenant context; confirmed an unknown email returns zero rows (maps to the handler's `404 NOT_FOUND`, not an error); and — the important negative case — confirmed that setting the *wrong* tenant context before the same `UPDATE ... WHERE email = ...` against a real, existing email still returns zero rows, i.e. RLS scopes this endpoint's write even if merchant-resolution were ever bypassed by a future bug. The whole module (including the two new handlers) built, `go vet`-ed, and passed `go test ./...` clean against the local dependency stubs — the real build is the first thing to confirm now that this has moved to a machine with normal network access.

---

## 6. Phase 1 hardening pass — what closed, and one finding more serious than anything it was looking for

Triggered by a gap analysis comparing this repo, `erp-pos-flutter`, and the docs against each other. `go build`/`go vet`/`go test` and `flutter analyze`/`flutter test` all ran clean against real dependencies for the first time (previous verification, described above, was necessarily stub-based or manual-SQL-replay). Every item below was also exercised live against this repo's own `docker-compose.yml` stack, not just compiled.

### 6.1 The critical finding: the API was connecting to Postgres as a superuser, which silently disabled every RLS policy in the system

`docker-compose.yml`'s `postgres` service sets `POSTGRES_USER=app_user`; the official `postgres` Docker image grants that env-var-created role `SUPERUSER`. The `api` service then connected to Postgres **as that same `app_user`**. Postgres superusers (and any role with `BYPASSRLS`) unconditionally bypass row-level security — no `CREATE POLICY`, no `FORCE ROW LEVEL SECURITY` changes that. Confirmed directly against the running stack:

```sql
SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'app_user';  -- t, t

-- with app.tenant_id set to a tenant that owns no rows at all:
SELECT count(*) FROM sales_orders;  -- returned every tenant's rows, not 0
```

This means the RLS "fail-closed" property §2.1 above documents as verified — and that `CLAUDE.md` calls a non-negotiable, verified guarantee — had never actually been enforced by the database for any request served through this docker-compose stack, for any table, since Phase 0. Nothing about `db.WithTenant`, `set_config`, or any policy definition was wrong; the role the entire story assumed was subject to RLS never was. This was not caught earlier because the original §2.1/§5.3 verification narrative ran its negative tests through the same superuser role — a negative test that can't fail regardless of whether RLS works is not really testing RLS.

**Fixed** in `migrations/004_least_privilege_app_role.sql`: a dedicated `erp_app` role (`NOSUPERUSER NOBYPASSRLS`, and — just as important — not the owner of any table, since non-owners are unconditionally subject to RLS the moment it's enabled, table owners are not) with `SELECT/INSERT/UPDATE/DELETE` granted explicitly, plus `ALTER DEFAULT PRIVILEGES` so future migrations' tables/sequences stay usable by it automatically. `docker-compose.yml`'s `api` service and `internal/config/config.go`'s default `DATABASE_DSN` now both point at `erp_app`, not `app_user` — `app_user` remains only the schema-owning role migrations run as. Re-verified the exact same negative test as `erp_app` post-fix: `sales_orders`, `sales_order_lines`, `payments`, `sales_order_discounts`, and `users` all correctly returned 0 rows for a tenant that owns none, while the correct tenant's data still resolved normally end-to-end through the running API.

**If this repo is ever deployed against a managed Postgres (RDS, Cloud SQL, etc.), the same check needs to be re-run there**: confirm whatever role the service authenticates as is not the provider's default master/admin role, which often carries superuser-equivalent privileges for the same reason `app_user` did here.

### 6.2 A second, smaller latent bug found while building on top of this: `audit_logs` could never actually be written to

`audit_logs` (§ SECTION 5 of `001_schema.sql`) is `PARTITION BY RANGE (created_at)` but the original migration only left a *commented-out example* of creating a partition — no partition, including a default, was ever actually created. Every `INSERT INTO audit_logs` was therefore guaranteed to fail with `no partition of relation "audit_logs" found for row`, from the moment the table was created. This went unnoticed through Phase 0/1 because nothing ever wrote to `audit_logs` until this hardening pass's `POST /inventory/adjustments` handler tried to. Fixed in the same migration: a `DEFAULT` partition (so writes never fail even if a monthly-partition job falls behind) plus an explicit current-month partition. Future months still need the scheduled-job/`pg_partman` automation the original comment already called for — this fix makes writes correct now, it doesn't add that automation.

### 6.2b A third bug, found immediately after shipping 6.1/6.2: a migration-ordering mistake that broke fresh installs

Migration 003 originally added `users.employee_code` via `ALTER TABLE`. The seed data in `002_seed.sql` was updated in the same pass to insert rows using that column. On the volume this was developed and tested against, 003 had already been applied by hand before the seed data was touched, so the mistake was invisible there. On a genuinely fresh volume, `docker-entrypoint-initdb.d` runs every file in this directory strictly in filename order — `001`, then `002_seed.sql`, then `003_hardening.sql` — so `002`'s `INSERT INTO users` referencing `employee_code` ran *before* `003` had a chance to add that column, failed immediately, and silently aborted the rest of that seed script (everything after `users` in that file — products, variants, stock — never ran either). Surfaced as `docker compose down -v && up` leaving `users` (and everything seeded after it) empty, discovered while diagnosing an unrelated `erp_app` role-missing report from the same fresh-install path.

**Fixed:** `employee_code` now lives directly in `001_schema.sql`'s `CREATE TABLE users`, not a later migration — see `003_hardening.sql`'s header note for the standing rule this sets: a column a seed row needs belongs in `001_schema.sql`, never a later-numbered migration, however related it seems. Re-verified with the same `down -v && up -d --build` flow: `erp_app` created correctly, `employee_code` populated for all three seed users, and a full login → barcode-scan round trip succeeded against the freshly-initialized stack.

### 6.3 Closed this pass

- **RLS extended** to `sales_order_lines` and `payments` (previously enforced only by application-level joins through `sales_orders` — see the note that used to be at the bottom of `001_schema.sql`), plus the new `sales_order_discounts` table. `pos_terminals` lost its RLS policy on purpose, for the same bootstrap reason `merchants` never had one — see `migrations/003_hardening.sql`'s header comment.
- **Failed-login lockout** now actually triggers (`internal/authn/lockout.go`) — the gap flagged by the `NOTE:` comment that used to be in `handlers.go`.
- **Session timeout tiers** (§3.1) replace the flat 24h token.
- **`/auth/refresh`, `/auth/logout`, `/auth/pin-login`** (§3.1) — refresh-token issuance/rotation/revocation, and PIN quick-login with device binding.
- **`DELETE /sales/orders/{id}/lines/{line_id}`, `POST /sales/orders/{id}/discounts`** (§3.4).
- **`GET /sales/orders/{id}` full line detail** (§3.4) — the gap this doc used to describe under "not yet true to this doc" is closed; the Flutter client's `CartLineDisplay` local-tracking workaround was removed accordingly.
- **The 15-minute reservation-expiry sweeper** (`internal/sales/sweeper.go`) — verified live: forced a reservation's `expires_at` into the past, confirmed the sweeper (ticking every 1 minute from `main.go`) released it and marked it `expired` within one tick.
- **`GET /inventory`, `POST /inventory/adjustments`** (§3.3) — the latter gated on `Branch Manager`/`Merchant Admin` as an interim role-name check at the time; see §6.5 for the follow-up that replaced it.
- **Basic reports** (§3.9).
- **`internal/authn/roles.go`'s `HasRole`** — the one shared, case-insensitive role check other packages (discount authorization) use, instead of each re-implementing its own.

### 6.4 Still open

- **Barcode & label generation, real printer integration** — closed later in this same phase (`internal/catalog/barcode_assign.go`, `internal/printing`); this bullet is left here only as a historical marker that it was still open *at this point* in the narrative — see `phased_roadmap.md`'s Phase 1 status for where it actually closed, and §3.19 for the audit that later confirmed it's genuinely wired.
- **Standalone `POST/DELETE /inventory/reservations`** — `POST .../lines` and `DELETE .../lines/{line_id}` cover the only reservation path Phase 1 actually needed (see §3.3); a standalone endpoint remains unbuilt, and nothing has needed it since.
- **Password-reuse history, a real forgot-password flow** — closed; see §3.20.

### 6.5 A second hardening pass: the rest of Phase 1's smaller open items

Closed, and verified the same way as §6.1-6.3 (live against this repo's own `docker-compose.yml`, not just `go build`):

- **General permission-code enforcement** (`migrations/005_permissions.sql`, `internal/authn/permissions.go`) — `authn.RequirePermission(db, code)` is now the general router-level gate (same shape as `RequireAuth`), replacing the role-name checks `AdjustStock` used as an interim measure. `POST /inventory/adjustments` requires `inventory.adjust`; the new `POST /sales/orders/{id}/void` requires `sales.void`. Both permissions are granted to `Branch Manager`/`Merchant Admin`, not `POS User`. Verified live: a POS User gets `403 FORBIDDEN` on both, a Branch Manager succeeds on both.
- **`PATCH /sales/orders/{id}/lines/{line_id}`** (§3.4) — quantity edit, reservation adjusted by the delta.
- **`POST /sales/orders/{id}/customer`** (§3.4).
- **`GET /sales/orders/{id}/receipt`** (§3.4).
- **`POST /sales/orders/{id}/void`** (§3.4) — verified live: voiding a finalized 5-unit sale put `on_hand` back up by 5 and flipped status to `voided`.
- **Discount pre-tax GST treatment** (§3.4) — `POST .../discounts` now recomputes each line's tax on its post-discount taxable value instead of reusing the pre-discount `tax_amount`. Verified live against a hand-computed example: ₹11,495 subtotal, 10% discount → ₹1,149.50 discount, taxable ₹10,345.50, tax @18% = ₹1,862.19, grand total ₹12,207.69 — server response matched exactly.
- **PIN-login UI in the Flutter app** (`login_screen.dart`, `state/device_id.dart`) — a password/PIN mode toggle; the device fingerprint is generated once and persisted via `shared_preferences` (a new dependency) so it survives app restarts, since a fingerprint that changed every launch would fail the server's device-binding check on the very next login.

### 6.6 Offline sync — the last Phase 1 item, closed after a decision on local storage

The Flutter local store uses **sqflite** (raw SQL), not `drift`/Hive/Isar — the same "hand-written SQL over ORM/codegen" preference this project already applied to the Go side (`docs/tech_stack_decision.md`'s as-built note deferring `sqlc`). `lib/local/local_db.dart` (schema: `catalog`, `stock_cache`, `pending_orders`/`pending_order_lines`/`pending_payments`, `sync_meta`) and `lib/local/offline_store.dart` (the read/write API `AppSession` calls) implement it.

**Design point worth restating:** `AppSession` never switches modes mid-sale. A network failure at any point (barcode lookup, add-line, checkout) flips `offlineMode = true` and — for add-line — discards whatever order was being built online and restarts the sale entirely in the local store, rather than trying to reconcile a sale that's partly confirmed server-side and partly not. A network failure *during checkout specifically* is treated as ambiguous (the server may have processed it right before the connection dropped) and surfaced to the cashier instead of silently retried as a new local sale, to avoid a double-sale risk. `currentOrder` (an `OrderSummary`) is the same type regardless of which store backs it, so `pos_screen.dart` needed no changes beyond a sync-status indicator — it doesn't know or care whether the order it's rendering is server- or locally-backed.

**Verification:** no Android/iOS device or emulator was available in this environment to click through the UI live (`flutter devices` shows only Windows desktop and browsers; `flutter emulators` finds no Android AVD; sqflite has no web implementation and Windows Developer Mode isn't enabled here to build the desktop target with plugins) — that gap is real and worth closing before shipping, not papered over. What *was* verified: `flutter analyze`/`test` clean, and a real runtime test (`test/offline_store_test.dart`, using `sqflite_common_ffi` to run actual SQLite via FFI on desktop rather than a device) exercising the full local flow — cache a catalog entry, add two lines, remove one, checkout, confirm the resulting `listUnsynced()` payload shape matches what `POST /sync/push` expects, confirm `markSynced` clears it from the pending queue. The server side of the same flow (`/sync/push`/`/sync/pull`) was verified live end-to-end (§3.5 above).
