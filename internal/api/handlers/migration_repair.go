package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// ScanPreviousImports handles POST /api/v1/migrations/appdata/repair/scan.
// It performs a read-only scan of existing Restore Points to classify previous
// AppData Backup imports into eligible, already_repaired, and ambiguous records.
func (h *MigrationHandler) ScanPreviousImports(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.ScanPreviousImports(r.Context())
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, res)
}

// ApplyPreviousImportRepair handles POST /api/v1/migrations/appdata/repair/apply.
// It idempotently upgrades eligible previous AppData Backup imports into the
// Migration Session / Legacy History Job model. Name collisions return 409
// Conflict with details unless confirm_conflicts is true.
func (h *MigrationHandler) ApplyPreviousImportRepair(w http.ResponseWriter, r *http.Request) {
	var req migration.RepairApplyRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.ApplyPreviousImportRepair(r.Context(), req)
	if err != nil {
		if errors.Is(err, migration.ErrImportConflict) {
			respondJSON(w, http.StatusConflict, res)
			return
		}
		h.respondServiceError(w, err)
		return
	}
	if res.RepairedSets > 0 {
		h.notifyConfigChange()
	}
	respondJSON(w, http.StatusOK, res)
}
