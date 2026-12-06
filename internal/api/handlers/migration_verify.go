package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/tinkerologie/vault/internal/migration"
)

// VerifySession handles POST /api/v1/migrations/appdata/sessions/{id}/verify.
func (h *MigrationHandler) VerifySession(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}

	var req migration.VerifyRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}

	res, err := h.svc.VerifySession(r.Context(), id, req)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}

	if req.Background {
		respondJSON(w, http.StatusAccepted, res)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

// BrowseArtifactContents handles GET /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/contents.
func (h *MigrationHandler) BrowseArtifactContents(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	artifactID, ok := parseID(w, r, "artifactId")
	if !ok {
		return
	}

	var opts migration.BrowseOptions
	q := r.URL.Query()
	if rawLimit := q.Get("limit"); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v < 0 {
			respondError(w, http.StatusBadRequest, "invalid limit query parameter")
			return
		}
		opts.Limit = v
	}
	if rawOffset := q.Get("offset"); rawOffset != "" {
		v, err := strconv.Atoi(rawOffset)
		if err != nil || v < 0 {
			respondError(w, http.StatusBadRequest, "invalid offset query parameter")
			return
		}
		opts.Offset = v
	}
	opts.Prefix = q.Get("prefix")

	res, err := h.svc.BrowseArtifactContents(r.Context(), sessionID, artifactID, opts)
	if err != nil {
		if errors.Is(err, migration.ErrUnsupportedArtifact) {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, res)
}
