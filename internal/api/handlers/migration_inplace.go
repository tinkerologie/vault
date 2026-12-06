package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// BuildInPlacePlan handles POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-plan.
func (h *MigrationHandler) BuildInPlacePlan(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	artifactID, ok := parseID(w, r, "artifactId")
	if !ok {
		return
	}

	plan, err := h.svc.BuildInPlacePlan(r.Context(), sessionID, artifactID)
	if err != nil {
		h.respondInPlaceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, plan)
}

// ApproveInPlacePlan handles POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-approve.
func (h *MigrationHandler) ApproveInPlacePlan(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	artifactID, ok := parseID(w, r, "artifactId")
	if !ok {
		return
	}

	var req migration.ApproveInPlaceRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}

	res, err := h.svc.ApproveInPlacePlan(r.Context(), sessionID, artifactID, req)
	if err != nil {
		h.respondInPlaceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

// ExecuteInPlaceRestore handles POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-restore.
func (h *MigrationHandler) ExecuteInPlaceRestore(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	artifactID, ok := parseID(w, r, "artifactId")
	if !ok {
		return
	}

	var req migration.ExecuteInPlaceRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}

	res, err := h.svc.ExecuteInPlaceRestore(r.Context(), sessionID, artifactID, req)
	if err != nil {
		h.respondInPlaceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

func (h *MigrationHandler) respondInPlaceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, migration.ErrInvalidInput):
		respondError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, migration.ErrNotFound), errors.Is(err, migration.ErrSourceNotFound):
		respondError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, migration.ErrApprovalPlanMismatch),
		errors.Is(err, migration.ErrApprovalExpired),
		errors.Is(err, migration.ErrApprovalConsumed),
		errors.Is(err, migration.ErrOperationCancelled),
		errors.Is(err, migration.ErrConflict),
		errors.Is(err, migration.ErrSourceUnavailable):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, migration.ErrInPlaceUnsupported),
		errors.Is(err, migration.ErrUnsafeInPlaceTarget),
		errors.Is(err, migration.ErrHostileArchive),
		errors.Is(err, migration.ErrIntegrityFailed),
		errors.Is(err, migration.ErrUnsupportedArtifact):
		respondError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		respondInternalError(w, err)
	}
}
