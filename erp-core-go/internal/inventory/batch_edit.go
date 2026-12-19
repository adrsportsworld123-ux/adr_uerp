// Batch expiry correction (§3.94): PATCH /inventory/batches/{id} sets or
// clears one stock_batches row's expiry_date. Before this, a batch's
// expiry could only be given once, when it was received (GRN, adjustment,
// reconciliation, transfer), and a typo or a missing date there stayed
// forever. Nothing else about the batch changes here — quantity still
// moves only through the stock paths in batches.go — so on_hand and the
// batch split can't drift because of an edit.
//
// The new date applies from the next allocation on: AllocateBatchesFIFO
// reads expiry_date at sale time, so a batch moved into the past stops
// selling at once (that's how a manager marks stock as expired), and one
// moved forward sells again. Units already allocated to an open cart keep
// their allocation. Gated by inventory.adjust, like every other batch
// write; branch scope is the restrictive RLS policy on stock_batches
// (migrations/044), so a batch outside the caller's branches is a 404.
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"erp-core-go/internal/audit"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/httpx"
)

type batchExpiryRequest struct {
	// Required, and must be present: a "YYYY-MM-DD" string sets the date,
	// JSON null clears it (the batch then never expires). Kept as raw JSON
	// so an omitted field is refused instead of silently clearing the date.
	ExpiryDate json.RawMessage `json:"expiry_date"`
	Reason     string          `json:"reason"`
}

// BatchDetail is one batch after an edit.
type BatchDetail struct {
	BatchID           string  `json:"batch_id"`
	BranchID          string  `json:"branch_id"`
	VariantID         string  `json:"variant_id"`
	BatchNo           string  `json:"batch_no"`
	ExpiryDate        *string `json:"expiry_date"`
	QuantityRemaining string  `json:"quantity_remaining"`
	DaysUntilExpiry   *int    `json:"days_until_expiry"`
}

// parseExpiryField reads batchExpiryRequest.ExpiryDate: (date, true, nil)
// to set, (nil, true, nil) to clear, (_, false, _) when absent.
func parseExpiryField(raw json.RawMessage) (*string, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, true, errors.New("expiry_date must be a YYYY-MM-DD string or null")
	}
	s = strings.TrimSpace(s)
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return nil, true, errors.New("expiry_date must be YYYY-MM-DD")
	}
	return &s, true, nil
}

// UpdateBatchExpiry: PATCH /inventory/batches/{id}.
func (h *Handler) UpdateBatchExpiry(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	batchID := chi.URLParam(r, "id")

	var req batchExpiryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	expiry, present, err := parseExpiryField(req.ExpiryDate)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !present || req.Reason == "" {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "expiry_date (a date, or null to clear it) and reason are required")
		return
	}

	var out BatchDetail
	err = h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var before *string
		if err := tx.QueryRow(ctx, `SELECT expiry_date::text FROM stock_batches WHERE id = $1 FOR UPDATE`, batchID).Scan(&before); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			UPDATE stock_batches SET expiry_date = $2::date WHERE id = $1
			RETURNING id, branch_id, variant_id, batch_no, expiry_date::text, quantity_remaining::text,
			          (expiry_date - current_date)`, batchID, expiry,
		).Scan(&out.BatchID, &out.BranchID, &out.VariantID, &out.BatchNo, &out.ExpiryDate, &out.QuantityRemaining, &out.DaysUntilExpiry); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{
			EntityType:  "stock_batches",
			EntityID:    batchID,
			Action:      "update",
			PerformedBy: claims.UserID,
			Before:      map[string]any{"expiry_date": before, "batch_no": out.BatchNo},
			After:       map[string]any{"expiry_date": out.ExpiryDate, "batch_no": out.BatchNo},
			Reason:      "batch expiry changed: " + req.Reason,
		})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "batch not found")
		return
	case err != nil:
		// A malformed id is an invalid uuid cast in Postgres: answer it as
		// not found rather than a 500.
		if strings.Contains(err.Error(), "invalid input syntax for type uuid") {
			httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "batch not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not update batch expiry")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
