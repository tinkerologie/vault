package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// RestoreArtifact handles POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/restore.
func (h *MigrationHandler) RestoreArtifact(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	artifactID, ok := parseID(w, r, "artifactId")
	if !ok {
		return
	}

	var req migration.RestoreArtifactRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}

	res, err := h.svc.RestoreArtifact(r.Context(), sessionID, artifactID, req)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}
