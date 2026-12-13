package handlers

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/runner"
)

// DrillHandler serves manual Restore Drills and their history (#793,
// ADR 0016).
type DrillHandler struct {
	db     *db.DB
	drills *drill.Service
}

// NewDrillHandler returns a handler over the shared drill service.
func NewDrillHandler(database *db.DB, drills *drill.Service) *DrillHandler {
	return &DrillHandler{db: database, drills: drills}
}

// maxDrillList bounds a history listing.
const maxDrillList = 200

// StartJobDrill drills the Job's latest Restore Point.
//
//	POST /api/v1/jobs/{id}/drills
func (h *DrillHandler) StartJobDrill(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if _, err := h.db.GetJob(jobID); err != nil {
		respondLookupError(w, err, "job not found")
		return
	}
	rp, err := h.db.GetLastRestorePoint(jobID)
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "this Job has no Restore Points yet")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	h.start(w, r, jobID, rp)
}

// StartRestorePointDrill drills one Restore Point of the Job.
//
//	POST /api/v1/jobs/{id}/restore-points/{rpid}/drills
func (h *DrillHandler) StartRestorePointDrill(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return
	}
	rp, err := h.db.GetRestorePointContext(r.Context(), rpID)
	if err != nil {
		respondLookupError(w, err, "restore point not found")
		return
	}
	if rp.JobID != jobID {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}
	h.start(w, r, jobID, rp)
}

func (h *DrillHandler) start(w http.ResponseWriter, r *http.Request, jobID int64, rp db.RestorePoint) {
	run, err := h.drills.Start(r.Context(), drill.Request{JobID: jobID, RestorePoint: rp, Trigger: db.DrillTriggerManual})
	switch {
	case err == nil:
		respondJSON(w, http.StatusAccepted, run)
	case errors.Is(err, drill.ErrBusy):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, drill.ErrNoDatabaseDumps), errors.Is(err, drill.ErrLegacyRestorePoint):
		respondError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, drill.ErrWrongJob):
		respondError(w, http.StatusNotFound, "restore point not found")
	case errors.Is(err, runner.ErrRunnerDraining):
		respondError(w, http.StatusServiceUnavailable, err.Error())
	default:
		respondInternalError(w, err)
	}
}

// ListJobDrills returns a Job's Restore Drills, newest first.
//
//	GET /api/v1/jobs/{id}/drills?limit=50
func (h *DrillHandler) ListJobDrills(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxDrillList {
			respondError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	if _, err := h.db.GetJob(jobID); err != nil {
		respondLookupError(w, err, "job not found")
		return
	}
	runs, err := h.db.ListRestoreDrillRunsForJob(r.Context(), jobID, limit)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"drills": runs})
}

// GetJobDrill returns one Restore Drill with its items.
//
//	GET /api/v1/jobs/{id}/drills/{drid}
func (h *DrillHandler) GetJobDrill(w http.ResponseWriter, r *http.Request) {
	run, ok := h.jobDrill(w, r)
	if ok {
		respondJSON(w, http.StatusOK, run)
	}
}

// CancelJobDrill stops a running Restore Drill. Its staging is removed and
// it is recorded as cancelled.
//
//	POST /api/v1/jobs/{id}/drills/{drid}/cancel
func (h *DrillHandler) CancelJobDrill(w http.ResponseWriter, r *http.Request) {
	run, ok := h.jobDrill(w, r)
	if !ok {
		return
	}
	if !h.drills.Cancel(run.ID) {
		respondError(w, http.StatusConflict, "this Restore Drill is not running")
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]any{"drill_run_id": run.ID, "cancelling": true})
}

func (h *DrillHandler) jobDrill(w http.ResponseWriter, r *http.Request) (db.RestoreDrillRun, bool) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return db.RestoreDrillRun{}, false
	}
	drillID, ok := parseID(w, r, "drid")
	if !ok {
		return db.RestoreDrillRun{}, false
	}
	run, err := h.db.GetRestoreDrillRun(r.Context(), drillID)
	if err == nil && run.JobID != jobID {
		err = db.ErrNotFound
	}
	if err != nil {
		respondLookupError(w, err, "restore drill not found")
		return db.RestoreDrillRun{}, false
	}
	return run, true
}

// RecoveryDrills is the Disaster Recovery page's Restore Drills card: every
// DB-backed Backup Item with its latest outcome and the latest passed drill
// that proves it restorable, plus the drill running now.
//
//	GET /api/v1/recovery/drills
func (h *DrillHandler) RecoveryDrills(w http.ResponseWriter, r *http.Request) {
	items, err := h.db.ListDrillItemStatuses(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	items = drill.DrillableItems(items)
	var active *db.RestoreDrillRun
	if run, ok := h.drills.Active(); ok {
		active = &run
	}
	respondJSON(w, http.StatusOK, map[string]any{"active": active, "items": items})
}

// respondLookupError answers a failed lookup: 404 for a missing row.
func respondLookupError(w http.ResponseWriter, err error, notFound string) {
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, notFound)
		return
	}
	respondInternalError(w, err)
}
