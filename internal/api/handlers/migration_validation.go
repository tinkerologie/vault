package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/migration"
)

// ValidateSchedule handles POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/validate.
func (h *MigrationHandler) ValidateSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	scheduleKey := chi.URLParam(r, "scheduleKey")
	var req migration.ValidateScheduleRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.ValidateSchedule(r.Context(), id, scheduleKey, req)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}

// UnlockSchedule handles POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/unlock.
func (h *MigrationHandler) UnlockSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	scheduleKey := chi.URLParam(r, "scheduleKey")
	var req migration.UnlockScheduleRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	res, err := h.svc.UnlockSchedule(r.Context(), id, scheduleKey, req)
	if err != nil {
		var blocked *migration.UnlockBlockedError
		if errors.As(err, &blocked) {
			respondJSON(w, http.StatusConflict, map[string]any{
				"error":        blocked.Error(),
				"schedule_key": blocked.ScheduleKey,
				"unmet_gates":  blocked.UnmetGates,
				"validation":   blocked.Validation,
			})
			return
		}
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, res)
}
