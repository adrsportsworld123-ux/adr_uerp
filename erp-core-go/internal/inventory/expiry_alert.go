// Expiry alerts (§3.94, migrations/089): what the till and New sale show
// after an item is scanned or added — "expired" or "expiring soon", with
// the batch and date — and the rule that decides it.
//
// Read-only beside the sale: nothing here runs inside AddLine, so the
// cart path, its optimistic locking and its STOCK_EXPIRED refusal are
// exactly as before. A client calls GET /inventory/expiry-alert after an
// add (or after a STOCK_EXPIRED refusal, to say which batch and date) and
// shows a popup when show_popup is true. A failure here must never stop
// a sale; the clients ignore it.
//
// "Expired" uses the same test as AllocateBatchesFIFO: a batch whose
// expiry_date is before current_date + the category's min_shelf_life_days
// can't be sold. "Expiring soon" is a sellable batch expiring within the
// alert window: the category's expiry_alert_days, else the merchant's
// alert_days (default 30).
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"erp-core-go/internal/audit"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/httpx"
)

// DefaultExpiryAlertDays is the alert window before anyone sets one.
const DefaultExpiryAlertDays = 30

// Alert statuses, most urgent first.
const (
	ExpiryStatusExpired        = "expired"          // nothing sellable left: every batch with stock is expired
	ExpiryStatusExpiringSoon   = "expiring_soon"    // what is being sold expires within the alert window
	ExpiryStatusExpiredOnShelf = "expired_on_shelf" // sellable stock is fine, but expired units are still on hand
	ExpiryStatusOK             = "ok"
	ExpiryStatusNotTracked     = "not_tracked" // no batch / expiry tracking for this item
	ExpiryStatusOff            = "off"         // the merchant switched the alert off
)

// AlertBatch is one batch in an alert.
type AlertBatch struct {
	BatchNo         string  `json:"batch_no"`
	ExpiryDate      *string `json:"expiry_date"`
	DaysUntilExpiry *int    `json:"days_until_expiry"` // negative = past its date
	Quantity        string  `json:"quantity"`
	// For a batch that can't be sold: "expired" (past its date) or
	// "short_shelf_life" (inside the category's minimum shelf life).
	Reason string `json:"reason,omitempty"`
	// In this cart: the quantity the order's lines drew from the batch.
	InCart   bool `json:"in_cart,omitempty"`
	sellable bool
	qty      float64
}

type ExpiryAlert struct {
	VariantID        string       `json:"variant_id"`
	BranchID         string       `json:"branch_id"`
	ProductName      string       `json:"product_name"`
	SKU              string       `json:"sku"`
	TrackBatch       bool         `json:"track_batch"`
	Enabled          bool         `json:"enabled"`
	AlertDays        int          `json:"alert_days"`
	MinShelfLifeDays int          `json:"min_shelf_life_days"`
	Status           string       `json:"status"`
	ShowPopup        bool         `json:"show_popup"`
	NextBatch        *AlertBatch  `json:"next_batch"`       // the batch a sale draws from next (FEFO), if any
	CartBatches      []AlertBatch `json:"cart_batches"`     // what this order's lines drew (order_id given)
	ExpiringBatches  []AlertBatch `json:"expiring_batches"` // sellable, within the alert window
	ExpiredBatches   []AlertBatch `json:"expired_batches"`  // can't be sold
}

// classifyExpiry decides an alert's status from the variant's batches with
// stock (FEFO order), the batches this cart drew (may be empty) and the
// rule. Pure, so it is unit-tested on its own.
func classifyExpiry(enabled bool, alertDays int, stock, cart []AlertBatch) (status string, next *AlertBatch, expiring, expired []AlertBatch) {
	expiring, expired = []AlertBatch{}, []AlertBatch{}
	within := func(b AlertBatch) bool { return b.DaysUntilExpiry != nil && *b.DaysUntilExpiry <= alertDays }
	for _, b := range stock {
		switch {
		case !b.sellable:
			expired = append(expired, b)
		case within(b):
			expiring = append(expiring, b)
		}
		if b.sellable && next == nil {
			nb := b
			next = &nb
		}
	}
	if !enabled {
		return ExpiryStatusOff, next, expiring, expired
	}
	cartSoon := false
	for _, b := range cart {
		if within(b) {
			cartSoon = true
		}
	}
	switch {
	case next == nil && len(expired) > 0:
		return ExpiryStatusExpired, next, expiring, expired
	case cartSoon || (len(cart) == 0 && next != nil && within(*next)):
		return ExpiryStatusExpiringSoon, next, expiring, expired
	case len(expired) > 0:
		return ExpiryStatusExpiredOnShelf, next, expiring, expired
	}
	return ExpiryStatusOK, next, expiring, expired
}

// isUndefinedTable: the database predates migrations/089.
func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703")
}

// loadExpiryRule returns the merchant's rule, or the defaults when it was
// never set (or migrations/089 isn't applied yet).
func loadExpiryRule(ctx context.Context, tx pgx.Tx) (enabled bool, alertDays int, hasTable bool, err error) {
	enabled, alertDays = true, DefaultExpiryAlertDays
	// A savepoint, so a missing table doesn't abort the caller's transaction.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return enabled, alertDays, false, err
	}
	err = sp.QueryRow(ctx, `SELECT enabled, alert_days FROM expiry_alert_settings`).Scan(&enabled, &alertDays)
	switch {
	case err == nil, errors.Is(err, pgx.ErrNoRows):
		return enabled, alertDays, true, sp.Commit(ctx)
	case isUndefinedTable(err):
		_ = sp.Rollback(ctx)
		return true, DefaultExpiryAlertDays, false, nil
	default:
		_ = sp.Rollback(ctx)
		return enabled, alertDays, false, err
	}
}

// GetExpiryAlert: GET /inventory/expiry-alert?branch_id=&variant_id=&order_id=
// order_id is optional: with it, cart_batches says which batches this
// cart's lines drew from, and "expiring soon" is judged on those.
func (h *Handler) GetExpiryAlert(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	q := r.URL.Query()
	branchID, variantID, orderID := q.Get("branch_id"), q.Get("variant_id"), q.Get("order_id")
	if branchID == "" || variantID == "" {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "branch_id and variant_id are required")
		return
	}

	alert := ExpiryAlert{VariantID: variantID, BranchID: branchID, CartBatches: []AlertBatch{}, ExpiringBatches: []AlertBatch{}, ExpiredBatches: []AlertBatch{}}
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		enabled, merchantDays, hasTable, err := loadExpiryRule(ctx, tx)
		if err != nil {
			return err
		}
		alert.Enabled = enabled
		catAlert := `NULL::int`
		if hasTable {
			catAlert = `c.expiry_alert_days`
		}
		var catDays *int
		if err := tx.QueryRow(ctx, `
			SELECT p.name, pv.sku, pv.track_batch, COALESCE(c.min_shelf_life_days, 0), `+catAlert+`
			FROM product_variants pv
			JOIN products p ON p.id = pv.product_id
			LEFT JOIN categories c ON c.id = p.category_id
			WHERE pv.id = $1`, variantID,
		).Scan(&alert.ProductName, &alert.SKU, &alert.TrackBatch, &alert.MinShelfLifeDays, &catDays); err != nil {
			return err
		}
		alert.AlertDays = merchantDays
		if catDays != nil {
			alert.AlertDays = *catDays
		}
		if !alert.TrackBatch {
			alert.Status = ExpiryStatusNotTracked
			return nil
		}

		// Stock in FEFO order — the order AllocateBatchesFIFO sells in.
		rows, err := tx.Query(ctx, `
			SELECT batch_no, expiry_date::text, (expiry_date - current_date), quantity_remaining::text, quantity_remaining::float8,
			       (expiry_date IS NULL OR expiry_date >= current_date + make_interval(days => $3::int))
			FROM stock_batches
			WHERE branch_id = $1 AND variant_id = $2 AND quantity_remaining > 0
			ORDER BY expiry_date ASC NULLS LAST, received_at ASC`, branchID, variantID, alert.MinShelfLifeDays)
		if err != nil {
			return err
		}
		var stock []AlertBatch
		for rows.Next() {
			var b AlertBatch
			if err := rows.Scan(&b.BatchNo, &b.ExpiryDate, &b.DaysUntilExpiry, &b.Quantity, &b.qty, &b.sellable); err != nil {
				rows.Close()
				return err
			}
			if !b.sellable {
				b.Reason = "short_shelf_life"
				if b.DaysUntilExpiry != nil && *b.DaysUntilExpiry < 0 {
					b.Reason = "expired"
				}
			}
			stock = append(stock, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		var cart []AlertBatch
		if orderID != "" {
			rows, err := tx.Query(ctx, `
				SELECT sb.batch_no, sb.expiry_date::text, (sb.expiry_date - current_date), sum(slb.quantity)::text
				FROM sales_order_line_batches slb
				JOIN sales_order_lines l ON l.id = slb.sales_order_line_id
				JOIN stock_batches sb ON sb.id = slb.batch_id
				WHERE l.sales_order_id = $1 AND l.variant_id = $2
				GROUP BY sb.id, sb.batch_no, sb.expiry_date
				ORDER BY sb.expiry_date ASC NULLS LAST`, orderID, variantID)
			if err != nil {
				return err
			}
			for rows.Next() {
				b := AlertBatch{InCart: true, sellable: true}
				if err := rows.Scan(&b.BatchNo, &b.ExpiryDate, &b.DaysUntilExpiry, &b.Quantity); err != nil {
					rows.Close()
					return err
				}
				cart = append(cart, b)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}

		alert.Status, alert.NextBatch, alert.ExpiringBatches, alert.ExpiredBatches = classifyExpiry(enabled, alert.AlertDays, stock, cart)
		if cart != nil {
			alert.CartBatches = cart
		}
		return nil
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "variant not found")
		return
	case err != nil:
		if strings.Contains(err.Error(), "invalid input syntax for type uuid") {
			httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "branch_id, variant_id and order_id must be ids")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not check expiry")
		return
	}
	alert.ShowPopup = alert.Status == ExpiryStatusExpired || alert.Status == ExpiryStatusExpiringSoon || alert.Status == ExpiryStatusExpiredOnShelf
	httpx.JSON(w, http.StatusOK, alert)
}

// ---------------------------------------------------------------------
// Expiry rules: GET /inventory/expiry-rules, PUT /inventory/expiry-rules,
// PUT /inventory/expiry-rules/categories/{id}. Writes need sales.settings.
// ---------------------------------------------------------------------

type categoryExpiryRule struct {
	CategoryID         string `json:"category_id"`
	Name               string `json:"name"`
	Path               string `json:"path"`
	ExpiryAlertDays    *int   `json:"expiry_alert_days"` // null = the merchant's alert_days
	MinShelfLifeDays   int    `json:"min_shelf_life_days"`
	EffectiveAlertDays int    `json:"effective_alert_days"`
}

type expiryRulesResponse struct {
	Enabled   bool `json:"enabled"`
	AlertDays int  `json:"alert_days"`
	// Categories with a rule of their own (an alert window, or a minimum
	// shelf life above 0). Every other category uses alert_days.
	Categories []categoryExpiryRule `json:"categories"`
	// False until migrations/089 is applied: the rules can't be saved.
	Available bool `json:"available"`
}

var errRulesUnavailable = errors.New("expiry rules need migrations/089")

func loadExpiryRules(ctx context.Context, tx pgx.Tx) (expiryRulesResponse, error) {
	var out expiryRulesResponse
	var err error
	out.Enabled, out.AlertDays, out.Available, err = loadExpiryRule(ctx, tx)
	if err != nil {
		return out, err
	}
	out.Categories = []categoryExpiryRule{}
	catAlert := `NULL::int`
	where := `c.min_shelf_life_days > 0`
	if out.Available {
		catAlert = `c.expiry_alert_days`
		where = `(c.min_shelf_life_days > 0 OR c.expiry_alert_days IS NOT NULL)`
	}
	rows, err := tx.Query(ctx, `
		SELECT c.id, c.name, COALESCE(c.path, ''), `+catAlert+`, c.min_shelf_life_days
		FROM categories c
		WHERE `+where+`
		ORDER BY c.name`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c categoryExpiryRule
		if err := rows.Scan(&c.CategoryID, &c.Name, &c.Path, &c.ExpiryAlertDays, &c.MinShelfLifeDays); err != nil {
			return out, err
		}
		c.EffectiveAlertDays = out.AlertDays
		if c.ExpiryAlertDays != nil {
			c.EffectiveAlertDays = *c.ExpiryAlertDays
		}
		out.Categories = append(out.Categories, c)
	}
	return out, rows.Err()
}

func (h *Handler) GetExpiryRules(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var out expiryRulesResponse
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadExpiryRules(ctx, tx)
		return err
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not load expiry rules")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func validDays(d int) bool { return d >= 0 && d <= 3650 }

// UpdateExpiryRules: PUT /inventory/expiry-rules {enabled, alert_days}.
func (h *Handler) UpdateExpiryRules(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req struct {
		Enabled   *bool `json:"enabled"`
		AlertDays *int  `json:"alert_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	if req.Enabled == nil || req.AlertDays == nil || !validDays(*req.AlertDays) {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "enabled and alert_days (0 to 3650) are required")
		return
	}
	var out expiryRulesResponse
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		beforeEnabled, beforeDays, available, err := loadExpiryRule(ctx, tx)
		if err != nil {
			return err
		}
		if !available {
			return errRulesUnavailable
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO expiry_alert_settings (merchant_id, enabled, alert_days, updated_by, updated_at)
			VALUES (current_setting('app.tenant_id')::uuid, $1, $2, NULLIF($3,'')::uuid, now())
			ON CONFLICT (merchant_id) DO UPDATE SET enabled = $1, alert_days = $2, updated_by = NULLIF($3,'')::uuid, updated_at = now()`,
			*req.Enabled, *req.AlertDays, claims.UserID); err != nil {
			return err
		}
		if err := audit.Log(ctx, tx, audit.Entry{
			EntityType: "expiry_alert_settings", EntityID: claims.TenantID, Action: "update", PerformedBy: claims.UserID,
			Before: map[string]any{"enabled": beforeEnabled, "alert_days": beforeDays},
			After:  map[string]any{"enabled": *req.Enabled, "alert_days": *req.AlertDays},
			Reason: "expiry alert rule changed",
		}); err != nil {
			return err
		}
		out, err = loadExpiryRules(ctx, tx)
		return err
	})
	writeRulesResult(w, out, err)
}

// UpdateCategoryExpiryRule: PUT /inventory/expiry-rules/categories/{id}
// {expiry_alert_days: int|null, min_shelf_life_days: int}.
func (h *Handler) UpdateCategoryExpiryRule(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	categoryID := chi.URLParam(r, "id")
	var req struct {
		ExpiryAlertDays  *int `json:"expiry_alert_days"`
		MinShelfLifeDays *int `json:"min_shelf_life_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	if req.MinShelfLifeDays == nil || !validDays(*req.MinShelfLifeDays) || (req.ExpiryAlertDays != nil && !validDays(*req.ExpiryAlertDays)) {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "min_shelf_life_days (0 to 3650) is required; expiry_alert_days is 0 to 3650 or null")
		return
	}
	var out expiryRulesResponse
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if _, _, available, err := loadExpiryRule(ctx, tx); err != nil {
			return err
		} else if !available {
			return errRulesUnavailable
		}
		var beforeAlert *int
		var beforeMin int
		if err := tx.QueryRow(ctx, `SELECT expiry_alert_days, min_shelf_life_days FROM categories WHERE id = $1 FOR UPDATE`, categoryID).
			Scan(&beforeAlert, &beforeMin); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE categories SET expiry_alert_days = $2, min_shelf_life_days = $3 WHERE id = $1`,
			categoryID, req.ExpiryAlertDays, *req.MinShelfLifeDays); err != nil {
			return err
		}
		if err := audit.Log(ctx, tx, audit.Entry{
			EntityType: "categories", EntityID: categoryID, Action: "update", PerformedBy: claims.UserID,
			Before: map[string]any{"expiry_alert_days": beforeAlert, "min_shelf_life_days": beforeMin},
			After:  map[string]any{"expiry_alert_days": req.ExpiryAlertDays, "min_shelf_life_days": *req.MinShelfLifeDays},
			Reason: "category expiry rule changed",
		}); err != nil {
			return err
		}
		var err error
		out, err = loadExpiryRules(ctx, tx)
		return err
	})
	writeRulesResult(w, out, err)
}

func writeRulesResult(w http.ResponseWriter, out expiryRulesResponse, err error) {
	switch {
	case errors.Is(err, errRulesUnavailable):
		httpx.Error(w, http.StatusConflict, "NOT_AVAILABLE", "expiry rules can't be saved until the database is upgraded (migrations/089)")
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "category not found")
	case err != nil && strings.Contains(err.Error(), "invalid input syntax for type uuid"):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "category not found")
	case err != nil:
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not save expiry rules")
	default:
		httpx.JSON(w, http.StatusOK, out)
	}
}
