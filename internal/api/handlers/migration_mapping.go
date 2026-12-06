package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// Reconstruct handles POST /api/v1/migrations/appdata/sessions/{id}/reconstruct.
func (h *MigrationHandler) Reconstruct(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var req migration.ReconstructRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.ReconstructProductionJobs(r.Context(), id, req)
	if err != nil {
		var conflictErr *migration.ConflictError
		if errors.As(err, &conflictErr) {
			respondJSON(w, http.StatusConflict, map[string]any{
				"error":     conflictErr.Error(),
				"conflicts": conflictErr.Conflicts,
			})
			return
		}
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

// ResolveReview handles POST /api/v1/migrations/appdata/sessions/{id}/reviews/{reviewId}.
func (h *MigrationHandler) ResolveReview(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	reviewID, ok := parseID(w, r, "reviewId")
	if !ok {
		return
	}
	var req migration.ResolveReviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	sess, err := h.svc.ResolveReview(r.Context(), id, reviewID, req)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, sess)
}
