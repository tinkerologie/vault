package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// ImportSets handles POST /api/v1/migrations/appdata/sessions/{id}/import.
// It imports the selected ab_* backup sets into durable Legacy History Jobs
// backed by read-only local Storage Destinations. Name collisions with existing
// Vault Jobs or Destinations return 409 Conflict with the conflict details so
// the user can rename or confirm without mutating existing resources.
func (h *MigrationHandler) ImportSets(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var req migration.ImportRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.ImportSets(r.Context(), id, req)
	if err != nil {
		if errors.Is(err, migration.ErrImportConflict) {
			respondJSON(w, http.StatusConflict, res)
			return
		}
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

// RemoveImportedHistory handles DELETE /api/v1/migrations/appdata/imported-history/{jobId}.
// It atomically deletes only Vault's read-only database records for an Imported
// History Job (legacy_history), its imported Restore Points, its migration
// schedule/set links, and its unreferenced read-only legacy Destination without
// modifying or deleting any files on disk.
func (h *MigrationHandler) RemoveImportedHistory(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "jobId")
	if !ok {
		return
	}
	res, err := h.svc.RemoveImportedHistory(r.Context(), jobID)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}
