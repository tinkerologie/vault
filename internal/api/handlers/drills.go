package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// DrillHandler serves manual Restore Drills and their history (#793,
// ADR 0016).
type DrillHandler struct {
	db     *db.DB
	drills *drill.Service
	// reloadSchedule re-reads Job schedules after a drill schedule changes;
	// configChanged marks persistent configuration changed (#855).
	reloadSchedule func() error
	configChanged  ConfigChangeHook
	// checkTarget checks a container before it becomes a Drill Target
	// (#856); nil where Docker is not used.
	checkTarget DrillTargetChecker
	// listTargets lists the Drill targets picker's candidates (#856).
	listTargets DrillTargetLister
}

// SetScheduleReload sets what reloads the scheduler after a drill schedule
// changes.
func (h *DrillHandler) SetScheduleReload(fn func() error) { h.reloadSchedule = fn }

// SetConfigChangeHook sets what is told that persistent configuration
// changed.
func (h *DrillHandler) SetConfigChangeHook(fn ConfigChangeHook) { h.configChanged = fn }

// NewDrillHandler returns a handler over the shared drill service.
func NewDrillHandler(database *db.DB, drills *drill.Service) *DrillHandler {
	return &DrillHandler{db: database, drills: drills}
}

// The two 409s of a drill start carry a code, so a client can tell "wait for
// the running drill" from "Restore Drills are turned off" (#855).
const (
	drillRunningCode   = "restore_drill_running"
	drillsDisabledCode = "restore_drills_disabled"
)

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
	job, err := h.db.GetJob(jobID)
	if err != nil {
		respondLookupError(w, err, "job not found")
		return
	}
	rp, skipped, err := drill.LatestRestorePoint(r.Context(), h.db, job)
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "this Job has no Restore Points yet")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if skipped != "" {
		h.db.LogActivity("info", "restore", fmt.Sprintf("Restore Drill for %q tests the backup on another Destination: %q does not support Restore Drills", job.Name, skipped),
			fmt.Sprintf(`{"job_id":%d}`, jobID))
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
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": drillRunningCode})
	case errors.Is(err, drill.ErrDisabled):
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": drillsDisabledCode})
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
	jobs, err := h.drillJobs(items)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	targets, err := h.db.ListDrillTargets(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"enabled": drill.Enabled(h.db), "active": active, "items": items, "jobs": jobs, "drill_targets": targets,
	})
}

// RecoveryDrillJob is a Job that owns DB-backed Backup Items, with its drill
// schedule, for the Disaster Recovery page (#855).
type RecoveryDrillJob struct {
	JobID         int64  `json:"job_id"`
	JobName       string `json:"job_name"`
	Enabled       bool   `json:"enabled"`
	DrillSchedule string `json:"drill_schedule"`
}

// drillJobs returns the Jobs of items, in the items' order, once each.
func (h *DrillHandler) drillJobs(items []db.DrillItemStatus) ([]RecoveryDrillJob, error) {
	out := []RecoveryDrillJob{}
	seen := map[int64]bool{}
	for _, it := range items {
		if seen[it.JobID] {
			continue
		}
		seen[it.JobID] = true
		job, err := h.db.GetJob(it.JobID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, RecoveryDrillJob{JobID: job.ID, JobName: job.Name, Enabled: job.Enabled, DrillSchedule: job.DrillSchedule})
	}
	return out, nil
}

// maxDrillScheduleBody bounds a drill schedule update.
const maxDrillScheduleBody = 4 << 10

// UpdateJobDrillSchedule sets only a Job's drill schedule, from the
// Disaster Recovery page (#855). An empty schedule means manual drills only.
//
//	PUT /api/v1/jobs/{id}/drill-schedule  {"drill_schedule": "0 5 * * 0"}
func (h *DrillHandler) UpdateJobDrillSchedule(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var body struct {
		DrillSchedule *string `json:"drill_schedule"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDrillScheduleBody)).Decode(&body); err != nil || body.DrillSchedule == nil {
		respondError(w, http.StatusBadRequest, "drill_schedule must be a cron expression, or empty for manual drills only")
		return
	}
	schedule := strings.TrimSpace(*body.DrillSchedule)
	if err := scheduler.ValidateSchedule(schedule); err != nil {
		respondError(w, http.StatusBadRequest, "invalid drill schedule: "+err.Error())
		return
	}
	job, err := h.db.GetJob(jobID)
	if err != nil {
		respondLookupError(w, err, "job not found")
		return
	}
	if job.IsLegacyHistory() {
		respondError(w, http.StatusUnprocessableEntity, drill.ErrLegacyRestorePoint.Error())
		return
	}
	if respondUnsupported(w, h.checkDrillSchedule(job, schedule)) {
		return
	}
	if err := h.db.UpdateJobDrillSchedule(r.Context(), jobID, schedule); err != nil {
		respondLookupError(w, err, "job not found")
		return
	}
	if h.reloadSchedule != nil {
		if err := h.reloadSchedule(); err != nil {
			log.Printf("drills: scheduler reload after the drill schedule of job %d changed: %v", jobID, err) // #nosec G706 -- jobID is a parsed integer; err comes from the scheduler
		}
	}
	if h.configChanged != nil {
		h.configChanged()
	}
	respondJSON(w, http.StatusOK, RecoveryDrillJob{JobID: job.ID, JobName: job.Name, Enabled: job.Enabled, DrillSchedule: schedule})
}

// checkDrillSchedule is Job Intake's check for this one field. A Destination
// that cannot be read is left out.
func (h *DrillHandler) checkDrillSchedule(job db.Job, schedule string) error {
	var dests []db.StorageDestination
	for _, id := range job.AllStorageDestIDs() {
		if dest, err := h.db.GetStorageDestination(id); err == nil {
			dests = append(dests, dest)
		}
	}
	return deststore.CheckOptions(db.Job{DrillSchedule: schedule}, dests)
}

// respondLookupError answers a failed lookup: 404 for a missing row.
func respondLookupError(w http.ResponseWriter, err error, notFound string) {
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, notFound)
		return
	}
	respondInternalError(w, err)
}
