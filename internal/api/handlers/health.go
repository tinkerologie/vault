package handlers

import (
	"net/http"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
)

// HealthHandler serves aggregated health metrics for the dashboard.
type HealthHandler struct {
	db       *db.DB
	readOnly bool
}

// NewHealthHandler creates a HealthHandler.
func NewHealthHandler(database *db.DB) *HealthHandler {
	return &HealthHandler{db: database}
}

// SetReadOnly marks this instance as a read-only replica, which never raises
// the installation-wide no_offsite_copy warning (#785).
func (h *HealthHandler) SetReadOnly(readOnly bool) {
	h.readOnly = readOnly
}

// Summary returns an aggregated health score and backup statistics.
func (h *HealthHandler) Summary(w http.ResponseWriter, r *http.Request) {
	result, err := health.BuildSummary(r.Context(), h.db, time.Now(), health.WithReadOnly(h.readOnly))
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, result)
}
