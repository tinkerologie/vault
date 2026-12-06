package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

// ValidationRunner optionally triggers real Vault Backup Runs and isolated
// Restore Runs through the existing runner rather than duplicating runner logic.
type ValidationRunner interface {
	TriggerBackupRun(ctx context.Context, jobID int64) (int64, error)
	TriggerIsolatedRestore(ctx context.Context, jobID int64, restorePointID int64, destPath string) (int64, error)
}

// AutomatedDrillChecks records factual automated checks from an isolated restore drill.
// Vault never claims generic automatic proof of application correctness.
type AutomatedDrillChecks struct {
	IsolatedDestination   string   `json:"isolated_destination,omitempty"`
	RestorePointID        int64    `json:"restore_point_id,omitempty"`
	CoveredItems          []string `json:"covered_items,omitempty"`
	ArchiveReadable       bool     `json:"archive_readable"`
	PathsVerified         bool     `json:"paths_verified"`
	FilesExtracted        bool     `json:"files_extracted"`
	ContainerStarted      bool     `json:"container_started"`
	ContainerStartSkipped bool     `json:"container_start_skipped,omitempty"`
	ContainerStartReason  string   `json:"container_start_reason,omitempty"`
}

// AppHealthCheckItem represents one explicit user-confirmed application-health check.
type AppHealthCheckItem struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Required bool   `json:"required"`
	Checked  bool   `json:"checked"`
	Notes    string `json:"notes,omitempty"`
}

// DefaultAppHealthChecklist returns the required user-confirmed application-health
// checks for a Production Job restore drill.
func DefaultAppHealthChecklist() []AppHealthCheckItem {
	return []AppHealthCheckItem{
		{
			Key:      "data_integrity",
			Label:    "Restored application data integrity verified",
			Required: true,
		},
		{
			Key:      "app_boots_cleanly",
			Label:    "Application starts and responds cleanly in isolated test",
			Required: true,
		},
		{
			Key:      "config_verified",
			Label:    "Restored configuration, paths, and permissions verified",
			Required: true,
		},
	}
}

// ValidationGate explains the pass/fail status of one schedule-unlock gate.
type ValidationGate struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason,omitempty"`
}

// ScheduleValidationView exposes separate Archive Verification, Restore Drill,
// and Cutover Readiness states plus explicit unlock gate details.
type ScheduleValidationView struct {
	ID                        int64                `json:"id,omitempty"`
	ScheduleKey               string               `json:"schedule_key"`
	ProductionJobID           int64                `json:"production_job_id"`
	BackupRunID               int64                `json:"backup_run_id"`
	BackupRunStatus           string               `json:"backup_run_status,omitempty"`
	BackupRestorePointID      int64                `json:"backup_restore_point_id,omitempty"`
	ExpectedContainers        []string             `json:"expected_containers"`
	CoveredContainers         []string             `json:"covered_containers"`
	MissingContainers         []string             `json:"missing_containers"`
	ArchiveVerificationStatus string               `json:"archive_verification_status"`
	RestoreRunID              int64                `json:"restore_run_id"`
	RestoreRunStatus          string               `json:"restore_run_status,omitempty"`
	RestoreDrillStatus        string               `json:"restore_drill_status"`
	AutomatedChecks           AutomatedDrillChecks `json:"automated_checks"`
	AppHealthChecklist        []AppHealthCheckItem `json:"app_health_checklist"`
	AppHealthConfirmedAt      *time.Time           `json:"app_health_confirmed_at,omitempty"`
	ReadinessStatus           string               `json:"readiness_status"`
	ScheduleLocked            bool                 `json:"schedule_locked"`
	ScheduleEnabled           bool                 `json:"schedule_enabled"`
	CanUnlock                 bool                 `json:"can_unlock"`
	Gates                     []ValidationGate     `json:"gates"`
	UnmetGates                []ValidationGate     `json:"unmet_gates"`
}

// ValidateScheduleRequest is the JSON body for
// POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/validate.
type ValidateScheduleRequest struct {
	TriggerBackup       bool                  `json:"trigger_backup,omitempty"`
	TriggerRestoreDrill bool                  `json:"trigger_restore_drill,omitempty"`
	BackupRunID         *int64                `json:"backup_run_id,omitempty"`
	RestoreRunID        *int64                `json:"restore_run_id,omitempty"`
	IsolatedDestination string                `json:"isolated_destination,omitempty"`
	AutomatedChecks     *AutomatedDrillChecks `json:"automated_checks,omitempty"`
	AppHealthChecklist  []AppHealthCheckItem  `json:"app_health_checklist,omitempty"`
	ConfirmAppHealth    *bool                 `json:"confirm_app_health,omitempty"`
}

// ValidateScheduleResult is returned by
// POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/validate.
type ValidateScheduleResult struct {
	Session    SessionView            `json:"session"`
	Validation ScheduleValidationView `json:"validation"`
}

// UnlockScheduleRequest is the JSON body for
// POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/unlock.
type UnlockScheduleRequest struct {
	EnableSchedule bool `json:"enable_schedule,omitempty"`
}

// UnlockScheduleResult is returned by
// POST /api/v1/migrations/appdata/sessions/{id}/schedules/{scheduleKey}/unlock.
type UnlockScheduleResult struct {
	Session         SessionView            `json:"session"`
	Validation      ScheduleValidationView `json:"validation"`
	ProductionJobID int64                  `json:"production_job_id"`
	ScheduleLocked  bool                   `json:"schedule_locked"`
	ScheduleEnabled bool                   `json:"schedule_enabled"`
}

// UnlockBlockedError wraps ErrValidationIncomplete with the exact unmet gates
// and current validation breakdown for 409 Conflict responses.
type UnlockBlockedError struct {
	ScheduleKey string
	Validation  ScheduleValidationView
	UnmetGates  []ValidationGate
}

func (e *UnlockBlockedError) Error() string {
	if len(e.UnmetGates) == 0 {
		return ErrValidationIncomplete.Error()
	}
	return fmt.Sprintf("%s: %s", ErrValidationIncomplete.Error(), e.UnmetGates[0].Reason)
}

func (e *UnlockBlockedError) Unwrap() error { return ErrValidationIncomplete }

// ValidateSchedule records or links fresh Backup Run evidence, isolated Restore Drill
// evidence + automated checks, and/or explicit application-health checklist confirmation
// for one schedule's Production Job.
func (s *Service) ValidateSchedule(
	ctx context.Context,
	sessionID int64,
	scheduleKey string,
	req ValidateScheduleRequest,
) (ValidateScheduleResult, error) {
	if err := ctx.Err(); err != nil {
		return ValidateScheduleResult{}, ErrOperationCancelled
	}
	scheduleKey = strings.TrimSpace(scheduleKey)
	if scheduleKey == "" {
		return ValidateScheduleResult{}, fmt.Errorf("%w: schedule_key is required", ErrInvalidInput)
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ValidateScheduleResult{}, ErrNotFound
		}
		return ValidateScheduleResult{}, err
	}

	sched, err := s.db.GetMigrationSchedule(ctx, sessionID, scheduleKey)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ValidateScheduleResult{}, fmt.Errorf("%w: schedule %q not found", ErrNotFound, scheduleKey)
		}
		return ValidateScheduleResult{}, err
	}
	if sched.ProductionJobID <= 0 {
		return ValidateScheduleResult{}, fmt.Errorf("%w: schedule %q has no reconstructed Production Job yet", ErrInvalidInput, scheduleKey)
	}

	opCtx, cleanup := s.registerNamedOperation(ctx, sessionID, "validate")
	defer cleanup()

	existing, err := s.findLatestValidation(opCtx, sessionID, scheduleKey)
	if err != nil {
		return ValidateScheduleResult{}, err
	}

	rec := db.MigrationValidation{
		SessionID:       sessionID,
		ScheduleKey:     scheduleKey,
		ProductionJobID: sched.ProductionJobID,
		Status:          "pending",
	}
	checks := AutomatedDrillChecks{}
	checklist := DefaultAppHealthChecklist()
	if existing != nil {
		rec = *existing
		rec.ProductionJobID = sched.ProductionJobID
		_ = json.Unmarshal([]byte(existing.AutomatedChecksJSON), &checks)
		var parsedChecklist []AppHealthCheckItem
		if err := json.Unmarshal([]byte(existing.AppHealthChecklistJSON), &parsedChecklist); err == nil && len(parsedChecklist) > 0 {
			checklist = parsedChecklist
		}
	}

	// Optional runner-triggered fresh backup run.
	if req.TriggerBackup {
		if s.valRunner == nil {
			return ValidateScheduleResult{}, fmt.Errorf("%w: live backup trigger is unavailable; run the Production Job and pass backup_run_id", ErrInvalidInput)
		}
		runID, runErr := s.valRunner.TriggerBackupRun(opCtx, sched.ProductionJobID)
		if runErr != nil {
			if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
				return ValidateScheduleResult{}, ErrOperationCancelled
			}
			return ValidateScheduleResult{}, fmt.Errorf("trigger backup run: %w", runErr)
		}
		rec.BackupRunID = runID
	}

	// Explicit backup run linking.
	if req.BackupRunID != nil {
		if *req.BackupRunID <= 0 {
			return ValidateScheduleResult{}, fmt.Errorf("%w: backup_run_id must be positive", ErrInvalidInput)
		}
		run, runErr := s.db.GetJobRun(*req.BackupRunID)
		if runErr != nil {
			if errors.Is(runErr, db.ErrNotFound) {
				return ValidateScheduleResult{}, fmt.Errorf("%w: backup run %d not found", ErrNotFound, *req.BackupRunID)
			}
			return ValidateScheduleResult{}, runErr
		}
		if run.JobID != sched.ProductionJobID {
			return ValidateScheduleResult{}, fmt.Errorf("%w: backup run %d does not belong to Production Job %d", ErrInvalidInput, run.ID, sched.ProductionJobID)
		}
		if !isBackupRunType(run.RunType) {
			return ValidateScheduleResult{}, fmt.Errorf("%w: run %d is a %q run, expected a backup run", ErrInvalidInput, run.ID, run.RunType)
		}
		rec.BackupRunID = run.ID
	}

	// Validate isolated destination if provided directly or inside AutomatedChecks.
	isoDest := strings.TrimSpace(req.IsolatedDestination)
	if req.AutomatedChecks != nil && strings.TrimSpace(req.AutomatedChecks.IsolatedDestination) != "" {
		isoDest = strings.TrimSpace(req.AutomatedChecks.IsolatedDestination)
	}
	if isoDest != "" {
		cleanDest, destErr := s.validateIsolatedDestination(opCtx, isoDest, sched.ProductionJobID)
		if destErr != nil {
			return ValidateScheduleResult{}, destErr
		}
		checks.IsolatedDestination = cleanDest
	}

	// Optional runner-triggered isolated restore drill.
	if req.TriggerRestoreDrill {
		if s.valRunner == nil {
			return ValidateScheduleResult{}, fmt.Errorf("%w: live restore drill trigger is unavailable; run an isolated restore and pass restore_run_id", ErrInvalidInput)
		}
		if checks.IsolatedDestination == "" {
			return ValidateScheduleResult{}, fmt.Errorf("%w: isolated_destination is required to trigger an isolated restore drill", ErrInvalidInput)
		}
		// Re-verify destination isolation immediately before launching the drill.
		cleanDest, destErr := s.validateIsolatedDestination(opCtx, checks.IsolatedDestination, sched.ProductionJobID)
		if destErr != nil {
			return ValidateScheduleResult{}, destErr
		}
		checks.IsolatedDestination = cleanDest
		rpID, rpErr := s.resolveBackupRestorePointID(opCtx, sched.ProductionJobID, rec.BackupRunID)
		if rpErr != nil {
			return ValidateScheduleResult{}, rpErr
		}
		restoreID, runErr := s.valRunner.TriggerIsolatedRestore(opCtx, sched.ProductionJobID, rpID, checks.IsolatedDestination)
		if runErr != nil {
			if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
				return ValidateScheduleResult{}, ErrOperationCancelled
			}
			return ValidateScheduleResult{}, fmt.Errorf("trigger isolated restore drill: %w", runErr)
		}
		if rec.RestoreRunID != restoreID {
			rec.AppHealthConfirmedAt = nil
		}
		rec.RestoreRunID = restoreID
		checks.RestorePointID = rpID
		if jobItems, itemsErr := s.db.GetJobItemsContext(opCtx, sched.ProductionJobID); itemsErr == nil {
			covered := make([]string, 0, len(jobItems))
			for _, it := range jobItems {
				if it.MissingSince == nil {
					covered = append(covered, it.ItemName)
				}
			}
			sort.Strings(covered)
			checks.CoveredItems = covered
		}
	}

	// Explicit restore run linking.
	if req.RestoreRunID != nil {
		if *req.RestoreRunID <= 0 {
			return ValidateScheduleResult{}, fmt.Errorf("%w: restore_run_id must be positive", ErrInvalidInput)
		}
		run, runErr := s.db.GetJobRun(*req.RestoreRunID)
		if runErr != nil {
			if errors.Is(runErr, db.ErrNotFound) {
				return ValidateScheduleResult{}, fmt.Errorf("%w: restore run %d not found", ErrNotFound, *req.RestoreRunID)
			}
			return ValidateScheduleResult{}, runErr
		}
		if run.JobID != sched.ProductionJobID {
			return ValidateScheduleResult{}, fmt.Errorf("%w: restore run %d does not belong to Production Job %d", ErrInvalidInput, run.ID, sched.ProductionJobID)
		}
		if !strings.EqualFold(run.RunType, "restore") {
			return ValidateScheduleResult{}, fmt.Errorf("%w: run %d is a %q run, expected a restore run", ErrInvalidInput, run.ID, run.RunType)
		}
		if rec.RestoreRunID != run.ID {
			// A new restore drill invalidates any prior application-health confirmation.
			rec.AppHealthConfirmedAt = nil
		}
		rec.RestoreRunID = run.ID
	}

	// Update automated checks.
	if req.AutomatedChecks != nil {
		dest := checks.IsolatedDestination
		prevRPID := checks.RestorePointID
		prevCovered := checks.CoveredItems
		checks = *req.AutomatedChecks
		if dest != "" {
			checks.IsolatedDestination = dest
		}
		if checks.RestorePointID == 0 && prevRPID > 0 {
			checks.RestorePointID = prevRPID
		}
		if len(checks.CoveredItems) == 0 && len(prevCovered) > 0 {
			checks.CoveredItems = prevCovered
		}
		checks.ContainerStartReason = strings.TrimSpace(checks.ContainerStartReason)
	}

	// Update application-health checklist.
	if len(req.AppHealthChecklist) > 0 {
		checklist = normalizeAppHealthChecklist(req.AppHealthChecklist)
		// Any unchecked required item clears prior confirmation.
		if !allRequiredHealthItemsChecked(checklist) {
			rec.AppHealthConfirmedAt = nil
		}
	}

	// Explicit user confirmation of application-health checklist.
	if req.ConfirmAppHealth != nil {
		if *req.ConfirmAppHealth {
			if !allRequiredHealthItemsChecked(checklist) {
				return ValidateScheduleResult{}, fmt.Errorf("%w: all required application-health checklist items must be checked before confirming", ErrInvalidInput)
			}
			now := time.Now().UTC()
			rec.AppHealthConfirmedAt = &now
		} else {
			rec.AppHealthConfirmedAt = nil
		}
	}

	checksBytes, err := json.Marshal(checks)
	if err != nil {
		return ValidateScheduleResult{}, fmt.Errorf("marshal automated checks: %w", err)
	}
	checklistBytes, err := json.Marshal(checklist)
	if err != nil {
		return ValidateScheduleResult{}, fmt.Errorf("marshal app health checklist: %w", err)
	}
	rec.AutomatedChecksJSON = string(checksBytes)
	rec.AppHealthChecklistJSON = string(checklistBytes)

	// Evaluate gates before saving status.
	dbReviews, err := s.db.ListMigrationReviews(opCtx, sessionID)
	if err != nil {
		return ValidateScheduleResult{}, err
	}
	valView, err := s.evaluateScheduleValidation(opCtx, sched, dbReviews, &rec)
	if err != nil {
		return ValidateScheduleResult{}, err
	}
	rec.Status = deriveValidationRecordStatus(valView)

	if rec.ID == 0 {
		created, createErr := s.db.CreateMigrationValidation(opCtx, rec)
		if createErr != nil {
			return ValidateScheduleResult{}, createErr
		}
		rec = created
		valView.ID = created.ID
	} else {
		if updateErr := s.db.UpdateMigrationValidation(opCtx, rec); updateErr != nil {
			return ValidateScheduleResult{}, updateErr
		}
	}

	// Persist schedule validation & readiness statuses.
	sched.ValidationStatus = rec.Status
	sched.ReadinessStatus = valView.ReadinessStatus
	if _, err := s.db.UpsertMigrationSchedule(opCtx, sched); err != nil {
		return ValidateScheduleResult{}, err
	}

	// Update overall session status.
	if err := s.syncSessionReadinessStatus(opCtx, sess); err != nil {
		return ValidateScheduleResult{}, err
	}

	updatedSess, err := s.GetSession(opCtx, sessionID)
	if err != nil {
		return ValidateScheduleResult{}, err
	}
	return ValidateScheduleResult{
		Session:    updatedSess,
		Validation: valView,
	}, nil
}

// UnlockSchedule evaluates all required review and validation gates for a schedule's
// Production Job. Only when all gates pass does it clear jobs.schedule_locked (and
// optionally enable the Job and reload the scheduler). Otherwise it returns
// *UnlockBlockedError (mapped to 409 Conflict) with the exact unmet gates.
func (s *Service) UnlockSchedule(
	ctx context.Context,
	sessionID int64,
	scheduleKey string,
	req UnlockScheduleRequest,
) (UnlockScheduleResult, error) {
	if err := ctx.Err(); err != nil {
		return UnlockScheduleResult{}, ErrOperationCancelled
	}
	scheduleKey = strings.TrimSpace(scheduleKey)
	if scheduleKey == "" {
		return UnlockScheduleResult{}, fmt.Errorf("%w: schedule_key is required", ErrInvalidInput)
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return UnlockScheduleResult{}, ErrNotFound
		}
		return UnlockScheduleResult{}, err
	}

	sched, err := s.db.GetMigrationSchedule(ctx, sessionID, scheduleKey)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return UnlockScheduleResult{}, fmt.Errorf("%w: schedule %q not found", ErrNotFound, scheduleKey)
		}
		return UnlockScheduleResult{}, err
	}
	if sched.ProductionJobID <= 0 {
		return UnlockScheduleResult{}, fmt.Errorf("%w: schedule %q has no reconstructed Production Job yet", ErrInvalidInput, scheduleKey)
	}

	dbReviews, err := s.db.ListMigrationReviews(ctx, sessionID)
	if err != nil {
		return UnlockScheduleResult{}, err
	}
	existingVal, err := s.findLatestValidation(ctx, sessionID, scheduleKey)
	if err != nil {
		return UnlockScheduleResult{}, err
	}

	valView, err := s.evaluateScheduleValidation(ctx, sched, dbReviews, existingVal)
	if err != nil {
		return UnlockScheduleResult{}, err
	}

	if !valView.CanUnlock {
		return UnlockScheduleResult{}, &UnlockBlockedError{
			ScheduleKey: scheduleKey,
			Validation:  valView,
			UnmetGates:  valView.UnmetGates,
		}
	}

	if err := s.db.UnlockJobSchedule(ctx, sched.ProductionJobID, req.EnableSchedule); err != nil {
		return UnlockScheduleResult{}, fmt.Errorf("unlock production job schedule: %w", err)
	}
	if s.schedReload != nil {
		if err := s.schedReload(); err != nil {
			return UnlockScheduleResult{}, fmt.Errorf("reload scheduler after unlock: %w", err)
		}
	}

	sched.ValidationStatus = "passed"
	sched.ReadinessStatus = ReadinessReadyForCutover
	if _, err := s.db.UpsertMigrationSchedule(ctx, sched); err != nil {
		return UnlockScheduleResult{}, err
	}
	if err := s.syncSessionReadinessStatus(ctx, sess); err != nil {
		return UnlockScheduleResult{}, err
	}

	updatedJob, err := s.db.GetJobContext(ctx, sched.ProductionJobID)
	if err != nil {
		return UnlockScheduleResult{}, err
	}
	updatedSess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return UnlockScheduleResult{}, err
	}
	valView.ScheduleLocked = updatedJob.ScheduleLocked
	valView.ScheduleEnabled = updatedJob.Enabled

	return UnlockScheduleResult{
		Session:         updatedSess,
		Validation:      valView,
		ProductionJobID: updatedJob.ID,
		ScheduleLocked:  updatedJob.ScheduleLocked,
		ScheduleEnabled: updatedJob.Enabled,
	}, nil
}

func (s *Service) findLatestValidation(ctx context.Context, sessionID int64, scheduleKey string) (*db.MigrationValidation, error) {
	rows, err := s.db.ListMigrationValidations(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.ScheduleKey == scheduleKey {
			rCopy := r
			return &rCopy, nil
		}
	}
	return nil, nil
}

func (s *Service) resolveBackupRestorePointID(ctx context.Context, jobID, backupRunID int64) (int64, error) {
	rps, err := s.db.ListRestorePointsContext(ctx, jobID)
	if err != nil {
		return 0, err
	}
	if backupRunID > 0 {
		for _, rp := range rps {
			if rp.JobRunID == backupRunID {
				return rp.ID, nil
			}
		}
	}
	if len(rps) > 0 {
		return rps[0].ID, nil
	}
	return 0, fmt.Errorf("%w: no Restore Point exists for Production Job %d; run a fresh backup first", ErrInvalidInput, jobID)
}

func (s *Service) evaluateScheduleValidation(
	ctx context.Context,
	sched db.MigrationSchedule,
	allReviews []db.MigrationReview,
	valRec *db.MigrationValidation,
) (ScheduleValidationView, error) {
	job, err := s.db.GetJobContext(ctx, sched.ProductionJobID)
	if err != nil {
		return ScheduleValidationView{}, err
	}
	items, err := s.db.GetJobItemsContext(ctx, job.ID)
	if err != nil {
		return ScheduleValidationView{}, err
	}

	expectedContainers := make([]string, 0)
	for _, it := range items {
		if it.ItemType == "container" && it.MissingSince == nil {
			expectedContainers = append(expectedContainers, it.ItemName)
		}
	}
	sort.Strings(expectedContainers)

	view := ScheduleValidationView{
		ScheduleKey:               sched.ScheduleKey,
		ProductionJobID:           job.ID,
		ExpectedContainers:        expectedContainers,
		CoveredContainers:         []string{},
		MissingContainers:         append([]string(nil), expectedContainers...),
		ArchiveVerificationStatus: ArchiveVerificationPending,
		RestoreDrillStatus:        RestoreDrillPending,
		AppHealthChecklist:        DefaultAppHealthChecklist(),
		ScheduleLocked:            job.ScheduleLocked,
		ScheduleEnabled:           job.Enabled,
	}

	if valRec != nil {
		view.ID = valRec.ID
		view.BackupRunID = valRec.BackupRunID
		view.RestoreRunID = valRec.RestoreRunID
		view.AppHealthConfirmedAt = valRec.AppHealthConfirmedAt
		_ = json.Unmarshal([]byte(valRec.AutomatedChecksJSON), &view.AutomatedChecks)
		var parsedChecklist []AppHealthCheckItem
		if err := json.Unmarshal([]byte(valRec.AppHealthChecklistJSON), &parsedChecklist); err == nil && len(parsedChecklist) > 0 {
			view.AppHealthChecklist = parsedChecklist
		}
	}

	// Gate 1: Settings reviews completed.
	pendingReviews := 0
	for _, r := range allReviews {
		if r.ScheduleKey == sched.ScheduleKey && (r.Resolution == "" || r.Resolution == ReviewResolutionPending) {
			pendingReviews++
		}
	}
	reviewsPassed := sched.ReviewStatus == ReviewStatusCompleted && pendingReviews == 0
	reviewsGate := ValidationGate{
		Key:    GateKeySettingsReview,
		Label:  "Settings reviews completed",
		Passed: reviewsPassed,
	}
	if !reviewsPassed {
		if pendingReviews > 0 {
			reviewsGate.Reason = fmt.Sprintf("%d settings review item(s) still pending for schedule %q", pendingReviews, sched.ScheduleKey)
		} else {
			reviewsGate.Reason = fmt.Sprintf("settings review status for schedule %q is %q, expected %q", sched.ScheduleKey, sched.ReviewStatus, ReviewStatusCompleted)
		}
	}

	// Gate 2: Fresh verified backup covering all selected current containers.
	freshAfter := job.CreatedAt
	if job.UpdatedAt.After(freshAfter) {
		freshAfter = job.UpdatedAt
	}
	backupGate, backupRun := s.evaluateBackupEvidence(ctx, job.ID, freshAfter, expectedContainers, &view)

	// Gate 3 & Gate 4: Isolated restore drill + explicit application-health confirmation.
	drillGate, healthGate := s.evaluateRestoreDrillEvidence(ctx, job.ID, freshAfter, backupRun, expectedContainers, &view)

	view.Gates = []ValidationGate{reviewsGate, backupGate, drillGate, healthGate}
	view.UnmetGates = make([]ValidationGate, 0)
	for _, g := range view.Gates {
		if !g.Passed {
			view.UnmetGates = append(view.UnmetGates, g)
		}
	}
	view.CanUnlock = len(view.UnmetGates) == 0

	// Compute ReadinessStatus (distinct from ArchiveVerificationStatus and RestoreDrillStatus).
	switch {
	case !reviewsPassed:
		view.ReadinessStatus = ReadinessNeedsReview
	case view.CanUnlock:
		view.ReadinessStatus = ReadinessReadyForCutover
	case view.BackupRunID == 0 && view.RestoreRunID == 0 &&
		view.ArchiveVerificationStatus == ArchiveVerificationPending &&
		view.RestoreDrillStatus == RestoreDrillPending:
		view.ReadinessStatus = ReadinessReadyForBackup
	default:
		view.ReadinessStatus = ReadinessValidationRequired
	}

	return view, nil
}

func (s *Service) evaluateBackupEvidence(
	ctx context.Context,
	jobID int64,
	freshAfter time.Time,
	expectedContainers []string,
	view *ScheduleValidationView,
) (ValidationGate, *db.JobRun) {
	gate := ValidationGate{
		Key:   GateKeyFreshVerifiedBackup,
		Label: "Fresh verified backup covering all selected containers",
	}

	var run *db.JobRun
	if view.BackupRunID > 0 {
		loaded, err := s.db.GetJobRun(view.BackupRunID)
		if err == nil && loaded.JobID == jobID && isBackupRunType(loaded.RunType) {
			run = &loaded
		}
	} else {
		runs, err := s.db.GetJobRuns(jobID, 25)
		if err == nil {
			for i := range runs {
				if isBackupRunType(runs[i].RunType) {
					rCopy := runs[i]
					run = &rCopy
					view.BackupRunID = rCopy.ID
					break
				}
			}
		}
	}

	if run == nil {
		view.ArchiveVerificationStatus = ArchiveVerificationPending
		gate.Reason = "no fresh Vault Backup Run recorded for this Production Job yet"
		return gate, nil
	}

	view.BackupRunStatus = run.Status

	if !isSuccessfulRunStatus(run.Status) || run.ItemsFailed > 0 {
		view.ArchiveVerificationStatus = ArchiveVerificationFailed
		gate.Reason = fmt.Sprintf("latest backup run #%d has status %q (items_failed=%d); a fresh successful run is required", run.ID, run.Status, run.ItemsFailed)
		return gate, run
	}

	if run.StartedAt.Truncate(time.Second).Before(freshAfter.Truncate(time.Second)) {
		view.ArchiveVerificationStatus = ArchiveVerificationStale
		gate.Reason = fmt.Sprintf("backup run #%d predates the Production Job's latest configuration change and is stale", run.ID)
		return gate, run
	}

	// Locate RestorePoint produced by this Backup Run.
	rps, err := s.db.ListRestorePointsContext(ctx, jobID)
	if err != nil {
		view.ArchiveVerificationStatus = ArchiveVerificationPending
		gate.Reason = fmt.Sprintf("could not inspect restore points for backup run #%d", run.ID)
		return gate, run
	}
	var rp *db.RestorePoint
	for i := range rps {
		if rps[i].JobRunID == run.ID {
			rpCopy := rps[i]
			rp = &rpCopy
			break
		}
	}
	if rp == nil {
		view.ArchiveVerificationStatus = ArchiveVerificationIncomplete
		gate.Reason = fmt.Sprintf("backup run #%d has no recorded Restore Point", run.ID)
		return gate, run
	}
	view.BackupRestorePointID = rp.ID

	// Check container coverage for every selected current (non-stale) container.
	backedUp, known := rp.BackedUpItems()
	covered := make([]string, 0, len(expectedContainers))
	missing := make([]string, 0)
	for _, name := range expectedContainers {
		if known {
			if _, ok := backedUp[name]; ok {
				covered = append(covered, name)
				continue
			}
		}
		missing = append(missing, name)
	}
	view.CoveredContainers = covered
	view.MissingContainers = missing

	if len(missing) > 0 {
		view.ArchiveVerificationStatus = ArchiveVerificationIncomplete
		gate.Reason = fmt.Sprintf("backup run #%d does not cover all selected current containers (missing: %s)", run.ID, strings.Join(missing, ", "))
		return gate, run
	}

	// Check Archive Verification evidence (verify_runs table first, then inline RestorePoint metadata).
	verifyStatus, verifyReason := s.checkRestorePointVerification(ctx, *rp)
	view.ArchiveVerificationStatus = verifyStatus
	if verifyStatus != ArchiveVerificationVerified {
		gate.Reason = verifyReason
		return gate, run
	}

	gate.Passed = true
	return gate, run
}

func (s *Service) checkRestorePointVerification(ctx context.Context, rp db.RestorePoint) (string, string) {
	vRuns, err := s.db.ListVerifyRunsForRestorePointContext(ctx, rp.ID, 10)
	if err == nil {
		for _, vr := range vRuns {
			switch strings.ToLower(vr.Status) {
			case "passed":
				if vr.FilesFailed == 0 {
					return ArchiveVerificationVerified, ""
				}
				return ArchiveVerificationFailed, fmt.Sprintf("archive verification run #%d reported %d failed file(s)", vr.ID, vr.FilesFailed)
			case "failed":
				msg := fmt.Sprintf("archive verification run #%d failed", vr.ID)
				if strings.TrimSpace(vr.ErrorSummary) != "" {
					msg += ": " + strings.TrimSpace(vr.ErrorSummary)
				}
				return ArchiveVerificationFailed, msg
			}
		}
	}

	// Fall back to inline verification recorded on RestorePoint metadata during backup.
	if rp.Metadata != "" {
		var meta struct {
			Verified bool `json:"verified"`
		}
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err == nil && meta.Verified {
			return ArchiveVerificationVerified, ""
		}
	}

	return ArchiveVerificationPending, fmt.Sprintf("restore point #%d has no passed archive verification yet", rp.ID)
}

type restoreRunEvidence struct {
	restorePointID   int64
	hasDest          bool
	destination      string
	hasIsolatedDrill bool
	isolatedDrill    bool
	coveredItems     map[string]bool
	hasItemEvidence  bool
}

func (s *Service) extractRestoreRunEvidence(ctx context.Context, run db.JobRun) restoreRunEvidence {
	ev := restoreRunEvidence{
		coveredItems: make(map[string]bool),
	}
	if logs, err := s.db.ListRunLogEntries(ctx, run.ID, 0, 100); err == nil {
		for _, entry := range logs {
			if strings.TrimSpace(entry.Data) == "" {
				continue
			}
			var details map[string]any
			if err := json.Unmarshal([]byte(entry.Data), &details); err != nil {
				continue
			}
			if rawRP, ok := details["restore_point_id"]; ok {
				if f, ok := rawRP.(float64); ok && int64(f) > 0 {
					ev.restorePointID = int64(f)
				}
			}
			if rawDest, ok := details["restore_destination"]; ok {
				if d, ok := rawDest.(string); ok {
					ev.hasDest = true
					ev.destination = strings.TrimSpace(d)
				}
			}
			if rawIso, ok := details["isolated_drill"]; ok {
				if b, ok := rawIso.(bool); ok {
					ev.hasIsolatedDrill = true
					ev.isolatedDrill = b
				}
			}
			if rawItems, ok := details["items_list"]; ok {
				if arr, ok := rawItems.([]any); ok && len(arr) > 0 {
					for _, item := range arr {
						if name, ok := item.(string); ok && strings.TrimSpace(name) != "" {
							ev.coveredItems[strings.TrimSpace(name)] = true
							ev.hasItemEvidence = true
						}
					}
				}
			}
		}
	}
	// run.Log is a JSON array of item results written by Runner on completion;
	// if present, only items with status=="ok" count as restored.
	if trimmed := strings.TrimSpace(run.Log); strings.HasPrefix(trimmed, "[") {
		var itemResults []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal([]byte(trimmed), &itemResults); err == nil && len(itemResults) > 0 {
			ev.coveredItems = make(map[string]bool, len(itemResults))
			ev.hasItemEvidence = true
			for _, ir := range itemResults {
				if strings.EqualFold(ir.Status, "ok") && strings.TrimSpace(ir.Name) != "" {
					ev.coveredItems[strings.TrimSpace(ir.Name)] = true
				}
			}
		}
	}
	return ev
}

func (s *Service) evaluateRestoreDrillEvidence(
	ctx context.Context,
	jobID int64,
	freshAfter time.Time,
	backupRun *db.JobRun,
	expectedContainers []string,
	view *ScheduleValidationView,
) (ValidationGate, ValidationGate) {
	drillGate := ValidationGate{
		Key:   GateKeyIsolatedRestoreDrill,
		Label: "Isolated restore drill automated checks passed",
	}
	healthGate := ValidationGate{
		Key:   GateKeyAppHealthConfirmed,
		Label: "Application-health checklist explicitly confirmed",
	}

	if view.RestoreRunID <= 0 {
		view.RestoreDrillStatus = RestoreDrillPending
		drillGate.Reason = "no isolated restore drill has been recorded for this Production Job"
		healthGate.Reason = "complete an isolated restore drill and confirm the application-health checklist"
		return drillGate, healthGate
	}

	run, err := s.db.GetJobRun(view.RestoreRunID)
	if err != nil || run.JobID != jobID || !strings.EqualFold(run.RunType, "restore") {
		view.RestoreDrillStatus = RestoreDrillPending
		drillGate.Reason = fmt.Sprintf("linked restore drill run #%d could not be found for this Production Job", view.RestoreRunID)
		healthGate.Reason = "confirm the application-health checklist after a successful isolated restore drill"
		return drillGate, healthGate
	}

	view.RestoreRunStatus = run.Status
	if !isSuccessfulRunStatus(run.Status) || run.ItemsFailed > 0 {
		view.RestoreDrillStatus = RestoreDrillChecksFailed
		drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d has status %q (items_failed=%d)", run.ID, run.Status, run.ItemsFailed)
		healthGate.Reason = "application-health confirmation requires a successful isolated restore drill"
		return drillGate, healthGate
	}

	if run.StartedAt.Truncate(time.Second).Before(freshAfter.Truncate(time.Second)) {
		view.RestoreDrillStatus = RestoreDrillPending
		drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d predates the Production Job's latest configuration change and is stale", run.ID)
		healthGate.Reason = "re-confirm application health after running a fresh isolated restore drill"
		return drillGate, healthGate
	}

	if backupRun != nil && run.StartedAt.Truncate(time.Second).Before(backupRun.StartedAt.Truncate(time.Second)) {
		view.RestoreDrillStatus = RestoreDrillPending
		drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d predates the latest fresh backup run #%d", run.ID, backupRun.ID)
		healthGate.Reason = "re-confirm application health after drilling the latest backup"
		return drillGate, healthGate
	}

	// Verify actual drill source Restore Point, isolated_drill flag, item coverage, and isolated destination.
	runEv := s.extractRestoreRunEvidence(ctx, run)

	if runEv.hasIsolatedDrill && !runEv.isolatedDrill {
		view.RestoreDrillStatus = RestoreDrillChecksFailed
		drillGate.Reason = fmt.Sprintf("restore run #%d was not executed as an isolated drill", run.ID)
		healthGate.Reason = "run a non-destructive isolated restore drill to an alternate destination"
		return drillGate, healthGate
	}

	actualRPID := runEv.restorePointID
	if actualRPID <= 0 {
		actualRPID = view.AutomatedChecks.RestorePointID
	}
	if view.BackupRestorePointID > 0 {
		if actualRPID <= 0 {
			view.RestoreDrillStatus = RestoreDrillChecksFailed
			drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d does not record which Restore Point it restored", run.ID)
			healthGate.Reason = "run an isolated restore drill from the latest verified Restore Point"
			return drillGate, healthGate
		}
		if actualRPID != view.BackupRestorePointID {
			view.RestoreDrillStatus = RestoreDrillChecksFailed
			drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d restored Restore Point #%d, expected fresh verified Restore Point #%d", run.ID, actualRPID, view.BackupRestorePointID)
			healthGate.Reason = "run an isolated restore drill from the latest verified Restore Point"
			return drillGate, healthGate
		}
	}

	coveredSet := runEv.coveredItems
	if !runEv.hasItemEvidence && len(view.AutomatedChecks.CoveredItems) > 0 {
		coveredSet = make(map[string]bool, len(view.AutomatedChecks.CoveredItems))
		for _, item := range view.AutomatedChecks.CoveredItems {
			coveredSet[strings.TrimSpace(item)] = true
		}
	}
	if len(expectedContainers) > 0 {
		var missingDrill []string
		for _, name := range expectedContainers {
			if !coveredSet[name] {
				missingDrill = append(missingDrill, name)
			}
		}
		if len(missingDrill) > 0 {
			view.RestoreDrillStatus = RestoreDrillChecksFailed
			drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d did not cover all selected containers (missing: %s)", run.ID, strings.Join(missingDrill, ", "))
			healthGate.Reason = "isolated restore drill must cover every selected container on the Production Job"
			return drillGate, healthGate
		}
	}

	claimedDest := strings.TrimSpace(view.AutomatedChecks.IsolatedDestination)
	actualDest := claimedDest
	if runEv.hasDest {
		actualDest = runEv.destination
		if claimedDest != "" {
			normActual := resolveLongestExistingPrefix(filepath.Clean(actualDest))
			normClaimed := resolveLongestExistingPrefix(filepath.Clean(claimedDest))
			if normActual != normClaimed && filepath.Clean(actualDest) != filepath.Clean(claimedDest) {
				view.RestoreDrillStatus = RestoreDrillChecksFailed
				drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d restored to %q, which does not match claimed isolated_destination %q", run.ID, actualDest, claimedDest)
				healthGate.Reason = "run the restore drill to the specified isolated alternate destination"
				return drillGate, healthGate
			}
		}
	}
	if strings.TrimSpace(actualDest) == "" {
		view.RestoreDrillStatus = RestoreDrillChecksFailed
		drillGate.Reason = fmt.Sprintf("isolated restore drill run #%d did not restore to an isolated destination", run.ID)
		healthGate.Reason = "run the restore drill to an isolated alternate destination"
		return drillGate, healthGate
	}
	if _, destErr := s.validateIsolatedDestination(ctx, actualDest, jobID); destErr != nil {
		view.RestoreDrillStatus = RestoreDrillChecksFailed
		drillGate.Reason = fmt.Sprintf("isolated restore drill destination %q is not safely isolated: %v", actualDest, destErr)
		healthGate.Reason = "run the restore drill to an isolated alternate destination"
		return drillGate, healthGate
	}

	// Check automated drill evidence.
	if missingChecks := missingAutomatedChecks(view.AutomatedChecks); len(missingChecks) > 0 {
		view.RestoreDrillStatus = RestoreDrillChecksFailed
		drillGate.Reason = fmt.Sprintf("isolated restore drill automated checks incomplete: %s", strings.Join(missingChecks, ", "))
		healthGate.Reason = "all automated restore drill checks must pass before confirming application health"
		return drillGate, healthGate
	}

	drillGate.Passed = true

	// Check explicit application-health checklist confirmation.
	if !allRequiredHealthItemsChecked(view.AppHealthChecklist) || view.AppHealthConfirmedAt == nil {
		view.RestoreDrillStatus = RestoreDrillAwaitingHealthCheck
		healthGate.Reason = "explicit user confirmation of all required application-health checklist items is required"
		return drillGate, healthGate
	}

	healthGate.Passed = true
	view.RestoreDrillStatus = RestoreDrillPassed
	return drillGate, healthGate
}

func (s *Service) syncSessionReadinessStatus(ctx context.Context, sess db.MigrationSession) error {
	schedules, err := s.db.ListMigrationSchedules(ctx, sess.ID)
	if err != nil {
		return err
	}
	reviews, err := s.db.ListMigrationReviews(ctx, sess.ID)
	if err != nil {
		return err
	}
	validations, err := s.db.ListMigrationValidations(ctx, sess.ID)
	if err != nil {
		return err
	}
	latestVal := make(map[string]db.MigrationValidation, len(validations))
	for _, v := range validations {
		if _, ok := latestVal[v.ScheduleKey]; !ok {
			latestVal[v.ScheduleKey] = v
		}
	}

	allReadyForCutover := len(schedules) > 0
	anyNeedsReview := false
	anyValidationRequired := false
	anyReadyForBackup := false

	for _, sc := range schedules {
		if sc.ProductionJobID <= 0 {
			allReadyForCutover = false
			continue
		}
		var vPtr *db.MigrationValidation
		if v, ok := latestVal[sc.ScheduleKey]; ok {
			vCopy := v
			vPtr = &vCopy
		}
		valView, evalErr := s.evaluateScheduleValidation(ctx, sc, reviews, vPtr)
		if evalErr != nil {
			allReadyForCutover = false
			continue
		}
		switch valView.ReadinessStatus {
		case ReadinessReadyForCutover:
		case ReadinessNeedsReview:
			allReadyForCutover = false
			anyNeedsReview = true
		case ReadinessReadyForBackup:
			allReadyForCutover = false
			anyReadyForBackup = true
		default:
			allReadyForCutover = false
			anyValidationRequired = true
		}
	}

	switch {
	case allReadyForCutover:
		sess.Status = SessionStatusReadyForCutover
	case anyNeedsReview:
		sess.Status = SessionStatusNeedsReview
	case anyValidationRequired:
		sess.Status = SessionStatusValidationRequired
	case anyReadyForBackup:
		sess.Status = SessionStatusReadyForBackup
	}
	return s.db.UpdateMigrationSession(ctx, sess)
}

func (s *Service) collectLiveDrillDeniedRoots(ctx context.Context, jobID int64) []string {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; !ok {
			seen[cleaned] = struct{}{}
			roots = append(roots, cleaned)
		}
		if resolved := resolveLongestExistingPrefix(cleaned); resolved != "" && resolved != cleaned {
			if _, ok := seen[resolved]; !ok {
				seen[resolved] = struct{}{}
				roots = append(roots, resolved)
			}
		}
	}

	addRoot("/mnt/user/appdata")
	addRoot("/mnt/cache/appdata")
	for _, p := range s.configuredAppdataPaths() {
		addRoot(p)
	}
	if s.containers != nil {
		if containers, err := s.containers.ListContainers(ctx); err == nil {
			for _, c := range containers {
				for _, m := range c.MountSources {
					addRoot(m)
				}
			}
		}
	}
	if s.db != nil && jobID > 0 {
		if items, err := s.db.GetJobItemsContext(ctx, jobID); err == nil {
			for _, it := range items {
				if strings.TrimSpace(it.Settings) == "" {
					continue
				}
				var cfg map[string]any
				if err := json.Unmarshal([]byte(it.Settings), &cfg); err != nil {
					continue
				}
				if p, ok := cfg["path"].(string); ok {
					addRoot(p)
				}
			}
		}
	}
	return roots
}

func (s *Service) validateIsolatedDestination(ctx context.Context, raw string, jobID int64) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", fmt.Errorf("%w: isolated_destination is required", ErrInvalidInput)
	}
	if err := safepath.RejectControlChars(cleaned); err != nil {
		return "", fmt.Errorf("%w: invalid isolated_destination: %w", ErrInvalidInput, err)
	}
	norm, err := safepath.CheckCustomRestoreDestination(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: isolated_destination must be a safe alternate directory: %w", ErrInvalidInput, err)
	}
	norm = filepath.Clean(norm)
	resolved := resolveLongestExistingPrefix(norm)

	// Re-check resolved path against custom restore destination policy so a
	// symlink alias cannot redirect the drill outside allowed roots.
	if _, err := safepath.CheckCustomRestoreDestination(resolved); err != nil {
		return "", fmt.Errorf("%w: resolved isolated_destination %q is not a safe alternate directory: %w", ErrInvalidInput, resolved, err)
	}

	extraDenied := s.collectLiveDrillDeniedRoots(ctx, jobID)
	if err := rejectLiveHostTarget(norm, extraDenied...); err != nil {
		return "", fmt.Errorf("%w: isolated_destination %q targets live appdata or host path; choose an isolated alternate path", ErrInvalidInput, norm)
	}
	if resolved != norm {
		if err := rejectLiveHostTarget(resolved, extraDenied...); err != nil {
			return "", fmt.Errorf("%w: isolated_destination %q resolves to live appdata or host path %q; choose an isolated alternate path", ErrInvalidInput, norm, resolved)
		}
	}
	return resolved, nil
}

func missingAutomatedChecks(c AutomatedDrillChecks) []string {
	var missing []string
	if strings.TrimSpace(c.IsolatedDestination) == "" {
		missing = append(missing, "isolated_destination")
	}
	if !c.ArchiveReadable {
		missing = append(missing, "archive_readable")
	}
	if !c.PathsVerified {
		missing = append(missing, "paths_verified")
	}
	if !c.FilesExtracted {
		missing = append(missing, "files_extracted")
	}
	if !c.ContainerStarted {
		if !c.ContainerStartSkipped || strings.TrimSpace(c.ContainerStartReason) == "" {
			missing = append(missing, "container_started (or skip with reason)")
		}
	}
	return missing
}

func normalizeAppHealthChecklist(items []AppHealthCheckItem) []AppHealthCheckItem {
	defaults := DefaultAppHealthChecklist()
	byKey := make(map[string]AppHealthCheckItem, len(items))
	var custom []AppHealthCheckItem
	defaultKeys := make(map[string]bool, len(defaults))
	for _, d := range defaults {
		defaultKeys[d.Key] = true
	}
	for _, it := range items {
		k := strings.TrimSpace(it.Key)
		if k == "" {
			continue
		}
		it.Key = k
		it.Label = strings.TrimSpace(it.Label)
		it.Notes = strings.TrimSpace(it.Notes)
		byKey[k] = it
		if !defaultKeys[k] {
			custom = append(custom, it)
		}
	}
	out := make([]AppHealthCheckItem, 0, len(defaults)+len(custom))
	for _, d := range defaults {
		if incoming, ok := byKey[d.Key]; ok {
			d.Checked = incoming.Checked
			d.Notes = incoming.Notes
			if incoming.Label != "" {
				d.Label = incoming.Label
			}
		}
		out = append(out, d)
	}
	out = append(out, custom...)
	return out
}

func allRequiredHealthItemsChecked(items []AppHealthCheckItem) bool {
	if len(items) == 0 {
		return false
	}
	requiredFound := false
	for _, it := range items {
		if it.Required {
			requiredFound = true
			if !it.Checked {
				return false
			}
		}
	}
	return requiredFound
}

func isBackupRunType(runType string) bool {
	rt := strings.ToLower(strings.TrimSpace(runType))
	return rt == "" || rt == "backup"
}

func isSuccessfulRunStatus(status string) bool {
	st := strings.ToLower(strings.TrimSpace(status))
	return st == "success" || st == "completed"
}

func deriveValidationRecordStatus(v ScheduleValidationView) string {
	if v.ArchiveVerificationStatus == ArchiveVerificationVerified && v.RestoreDrillStatus == RestoreDrillPassed {
		return "passed"
	}
	if v.ArchiveVerificationStatus == ArchiveVerificationFailed || v.RestoreDrillStatus == RestoreDrillChecksFailed {
		return "failed"
	}
	if v.BackupRunID > 0 || v.RestoreRunID > 0 {
		return "in_progress"
	}
	return "pending"
}
