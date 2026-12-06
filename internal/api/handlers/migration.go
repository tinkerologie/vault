package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/migration"
)

// MigrationHandler serves guided AppData Backup migration endpoints.
type MigrationHandler struct {
	svc              *migration.Service
	configChangeHook ConfigChangeHook
}

// NewMigrationHandler creates a MigrationHandler backed by svc.
func NewMigrationHandler(svc *migration.Service) *MigrationHandler {
	return &MigrationHandler{svc: svc}
}

// SetConfigChangeHook registers the hook called after persistent session mutations.
func (h *MigrationHandler) SetConfigChangeHook(fn ConfigChangeHook) {
	h.configChangeHook = fn
}

func (h *MigrationHandler) notifyConfigChange() {
	if h.configChangeHook != nil {
		h.configChangeHook()
	}
}

func (h *MigrationHandler) respondServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, migration.ErrInvalidInput):
		respondError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, migration.ErrNotFound), errors.Is(err, migration.ErrSourceNotFound):
		respondError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, migration.ErrOperationCancelled),
		errors.Is(err, migration.ErrConflict),
		errors.Is(err, migration.ErrDestinationCollision),
		errors.Is(err, migration.ErrSourceUnavailable),
		errors.Is(err, migration.ErrApprovalPlanMismatch),
		errors.Is(err, migration.ErrApprovalExpired),
		errors.Is(err, migration.ErrApprovalConsumed):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, migration.ErrHostileArchive),
		errors.Is(err, migration.ErrIntegrityFailed),
		errors.Is(err, migration.ErrInPlaceUnsupported),
		errors.Is(err, migration.ErrUnsafeInPlaceTarget),
		errors.Is(err, migration.ErrUnsupportedArtifact):
		respondError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		respondInternalError(w, err)
	}
}

// Detect handles GET /api/v1/migrations/appdata/detect.
func (h *MigrationHandler) Detect(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Detect(r.Context())
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, res)
}

// ListSessions handles GET /api/v1/migrations/appdata/sessions.
func (h *MigrationHandler) ListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := h.svc.ListSessions(r.Context())
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

// Discover handles POST /api/v1/migrations/appdata/sessions/discover.
func (h *MigrationHandler) Discover(w http.ResponseWriter, r *http.Request) {
	var req migration.DiscoverRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	sess, err := h.svc.Discover(r.Context(), req)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, sess)
}

// GetSession handles GET /api/v1/migrations/appdata/sessions/{id}.
func (h *MigrationHandler) GetSession(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	sess, err := h.svc.GetSession(r.Context(), id)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, sess)
}

// RefreshSession handles POST /api/v1/migrations/appdata/sessions/{id}/refresh.
func (h *MigrationHandler) RefreshSession(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	sess, err := h.svc.RefreshSession(r.Context(), id)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, sess)
}

// CancelOperation handles POST /api/v1/migrations/appdata/sessions/{id}/cancel.
func (h *MigrationHandler) CancelOperation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	cancelled, err := h.svc.CancelOperation(r.Context(), id)
	if err != nil {
		h.respondServiceError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"cancelled":  cancelled,
	})
}
