// Start batch / expiry tracking for a variant that already holds stock
// (§3.95): POST /inventory/variants/{id}/start-batch-tracking.
//
// The product form's "Batch / expiry tracking" switch (PATCH
// /products/variants/{id}) stays refused while the variant holds stock
// (VARIANT_HAS_STOCK), because switching it alone would leave that stock
// in no batch — and AllocateBatchesFIFO refuses to sell stock that isn't
// in a batch. This endpoint is the way through for a product that was
// created and stocked without tracking: in one transaction it switches
// tracking on and puts each branch's current on_hand into an opening
// batch with the batch number and expiry the user gives. stock_levels
// does not move (no stock_movements row, no journal: the quantity and
// its value are unchanged); each opening batch gets a
// stock_batch_movements row ('adjustment', no reference) and the whole
// change one audit entry on product_variants.
//
// Refused, so the batches always equal on_hand afterwards:
//   - already tracked (ALREADY_BATCH_TRACKED, also what a retry gets);
//   - stock reserved in an open cart at any branch (STOCK_RESERVED): those
//     lines drew no batch, so finish or clear them first;
//   - negative stock at any branch (NEGATIVE_STOCK);
//   - a caller limited to some branches (BRANCH_SCOPE_REQUIRED): tracking
//     is per variant, so every branch's stock has to be converted at once,
//     including branches that caller can't see;
//   - a branch holding stock without a batch number, or a batch for a
//     branch holding none (INVALID_REQUEST).
//
// Needs catalog.manage (a product setting) and inventory.adjust (stock
// batches). Nothing else changes: sales, GRN and adjustments already
// handle a tracked variant.
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"erp-core-go/internal/audit"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/db"
	"erp-core-go/internal/httpx"
)

type openingBatchInput struct {
	BranchID   string  `json:"branch_id"`
	BatchNo    string  `json:"batch_no"`
	ExpiryDate *string `json:"expiry_date"` // YYYY-MM-DD, or null/omitted for no expiry
}

type startTrackingRequest struct {
	Batches []openingBatchInput `json:"batches"`
	Reason  string              `json:"reason"`
}

type openingBatch struct {
	BranchID   string  `json:"branch_id"`
	BatchNo    string  `json:"batch_no"`
	ExpiryDate *string `json:"expiry_date"`
	Quantity   string  `json:"quantity"`
}

type stockErr struct {
	code, msg string
	status    int
	details   map[string]any
}

func (e *stockErr) Error() string { return e.msg }

// branchStockRow is one stock_levels row of the variant.
type branchStockRow struct {
	branchID string
	onHand   float64
	reserved float64
}

// planOpeningBatches checks the request against the variant's stock and
// returns the batches to create, in branch order. Pure, so it is
// unit-tested on its own.
func planOpeningBatches(stock []branchStockRow, in []openingBatchInput) ([]openingBatch, error) {
	given := map[string]openingBatchInput{}
	for _, b := range in {
		b.BranchID = strings.TrimSpace(b.BranchID)
		b.BatchNo = strings.TrimSpace(b.BatchNo)
		if b.BranchID == "" {
			return nil, &stockErr{"INVALID_REQUEST", "every batch needs a branch_id", http.StatusBadRequest, nil}
		}
		if _, dup := given[b.BranchID]; dup {
			return nil, &stockErr{"INVALID_REQUEST", "one opening batch per branch", http.StatusBadRequest, map[string]any{"branch_id": b.BranchID}}
		}
		if b.ExpiryDate != nil {
			d := strings.TrimSpace(*b.ExpiryDate)
			if d == "" {
				b.ExpiryDate = nil
			} else if _, err := time.Parse("2006-01-02", d); err != nil {
				return nil, &stockErr{"INVALID_REQUEST", "expiry_date must be YYYY-MM-DD", http.StatusBadRequest, map[string]any{"branch_id": b.BranchID}}
			} else {
				b.ExpiryDate = &d
			}
		}
		given[b.BranchID] = b
	}

	var out []openingBatch
	stocked := map[string]bool{}
	for _, s := range stock {
		if s.reserved > 1e-9 {
			return nil, &stockErr{"STOCK_RESERVED", "some of this item's stock is in an open cart: finish or clear those sales first", http.StatusConflict,
				map[string]any{"branch_id": s.branchID}}
		}
		if s.onHand < -1e-9 {
			return nil, &stockErr{"NEGATIVE_STOCK", "this item's stock is below zero at a branch: correct it first", http.StatusConflict,
				map[string]any{"branch_id": s.branchID}}
		}
		if s.onHand <= 1e-9 {
			continue
		}
		stocked[s.branchID] = true
		b, ok := given[s.branchID]
		if !ok || b.BatchNo == "" {
			return nil, &stockErr{"INVALID_REQUEST", "every branch holding stock needs a batch number", http.StatusBadRequest,
				map[string]any{"branch_id": s.branchID}}
		}
		out = append(out, openingBatch{BranchID: s.branchID, BatchNo: b.BatchNo, ExpiryDate: b.ExpiryDate,
			Quantity: strconv.FormatFloat(s.onHand, 'f', 3, 64)})
	}
	for id := range given {
		if !stocked[id] {
			return nil, &stockErr{"INVALID_REQUEST", "a batch was given for a branch that holds none of this item", http.StatusBadRequest,
				map[string]any{"branch_id": id}}
		}
	}
	return out, nil
}

// StartBatchTracking: POST /inventory/variants/{id}/start-batch-tracking.
func (h *Handler) StartBatchTracking(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	variantID := chi.URLParam(r, "id")
	if !uuidRE.MatchString(variantID) {
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "variant not found")
		return
	}
	if scope, ok := db.ScopeFrom(r.Context()); ok && !scope.All {
		httpx.Error(w, http.StatusForbidden, "BRANCH_SCOPE_REQUIRED",
			"starting expiry tracking converts this item's stock at every branch, so it needs a user who can see all branches")
		return
	}
	var req startTrackingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "reason is required")
		return
	}

	var created []openingBatch
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var tracked bool
		var cost float64
		if err := tx.QueryRow(ctx, `SELECT track_batch, cost_price FROM product_variants WHERE id = $1 FOR UPDATE`, variantID).
			Scan(&tracked, &cost); err != nil {
			return err
		}
		if tracked {
			return &stockErr{"ALREADY_BATCH_TRACKED", "this item already tracks batches and expiry", http.StatusConflict, nil}
		}
		rows, err := tx.Query(ctx, `
			SELECT branch_id::text, on_hand::float8, reserved::float8 FROM stock_levels
			WHERE variant_id = $1 AND (on_hand <> 0 OR reserved <> 0)
			ORDER BY branch_id
			FOR UPDATE`, variantID)
		if err != nil {
			return err
		}
		var stock []branchStockRow
		for rows.Next() {
			var s branchStockRow
			if err := rows.Scan(&s.branchID, &s.onHand, &s.reserved); err != nil {
				rows.Close()
				return err
			}
			stock = append(stock, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		plan, err := planOpeningBatches(stock, req.Batches)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `UPDATE product_variants SET track_batch = true WHERE id = $1`, variantID); err != nil {
			return err
		}
		for _, b := range plan {
			qty, _ := strconv.ParseFloat(b.Quantity, 64)
			if err := ReceiveBatchWithMovement(ctx, tx, b.BranchID, variantID, b.BatchNo, b.ExpiryDate, cost, qty,
				"adjustment", "", claims.UserID); err != nil {
				return err
			}
		}
		created = plan
		return audit.Log(ctx, tx, audit.Entry{
			EntityType:  "product_variants",
			EntityID:    variantID,
			Action:      "update",
			PerformedBy: claims.UserID,
			Before:      map[string]any{"track_batch": false},
			After:       map[string]any{"track_batch": true, "opening_batches": plan},
			Reason:      fmt.Sprintf("batch / expiry tracking started with stock: %s", req.Reason),
		})
	})

	var se *stockErr
	switch {
	case errors.As(err, &se):
		if se.details != nil {
			httpx.ErrorWithDetails(w, se.status, se.code, se.msg, se.details)
		} else {
			httpx.Error(w, se.status, se.code, se.msg)
		}
		return
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "variant not found")
		return
	case err != nil:
		if strings.Contains(err.Error(), "invalid input syntax for type uuid") {
			httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "branch_id must be an id")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not start batch tracking")
		return
	}
	if created == nil {
		created = []openingBatch{}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"variant_id": variantID, "track_batch": true, "batches": created})
}
