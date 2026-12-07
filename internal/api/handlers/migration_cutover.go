package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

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
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}
