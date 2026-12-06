package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// GetCutover handles GET /api/v1/migrations/appdata/sessions/{id}/cutover.
func (h *MigrationHandler) GetCutover(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	summary, err := h.svc.GetCutoverSummary(r.Context(), id)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, summary)
}

// CompleteSession handles POST /api/v1/migrations/appdata/sessions/{id}/complete.
func (h *MigrationHandler) CompleteSession(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var req migration.CompleteSessionRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.CompleteSession(r.Context(), id, req)
	if err != nil {
		var blocked *migration.CutoverBlockedError
		if errors.As(err, &blocked) {
			respondJSON(w, http.StatusConflict, map[string]any{
				"error":       blocked.Error(),
				"session_id":  blocked.SessionID,
				"unmet_gates": blocked.UnmetGates,
				"cutover":     blocked.Cutover,
			})
			return
		}
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}
