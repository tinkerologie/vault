package migration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

const cutoverManualOnlyNotice = "Vault performs NONE of these cutover actions automatically. Vault never disables AppData Backup schedules, never uninstalls the AppData Backup plugin, never edits AppData Backup config.json, and never deletes legacy ab_* archives."

// CutoverGate explains the pass/fail status of one session-wide cutover readiness gate.
type CutoverGate struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason,omitempty"`
}

// CutoverChecklistItem describes a manual action the user performs outside Vault.
type CutoverChecklistItem struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Location   string `json:"location"`
	Detail     string `json:"detail"`
	Optional   bool   `json:"optional,omitempty"`
	ManualOnly bool   `json:"manual_only"`
}

// CutoverScheduleStatus summarizes per-schedule readiness for cutover.
type CutoverScheduleStatus struct {
	ScheduleKey               string `json:"schedule_key"`
	Label                     string `json:"label"`
	ProductionJobID           int64  `json:"production_job_id"`
	LegacyJobID               int64  `json:"legacy_job_id"`
	ReviewStatus              string `json:"review_status"`
	ArchiveVerificationStatus string `json:"archive_verification_status"`
	RestoreDrillStatus        string `json:"restore_drill_status"`
	ReadinessStatus           string `json:"readiness_status"`
	ScheduleLocked            bool   `json:"schedule_locked"`
	ScheduleEnabled           bool   `json:"schedule_enabled"`
	Ready                     bool   `json:"ready"`
}

// CutoverSummary is returned by GET /api/v1/migrations/appdata/sessions/{id}/cutover.
type CutoverSummary struct {
	SessionID              int64                   `json:"session_id"`
	Status                 string                  `json:"status"`
	ReadyForCutover        bool                    `json:"ready_for_cutover"`
	Completed              bool                    `json:"completed"`
	CutoverConfirmedAt     *time.Time              `json:"cutover_confirmed_at,omitempty"`
	Gates                  []CutoverGate           `json:"gates"`
	UnmetGates             []string                `json:"unmet_gates"`
	UnmetGateDetails       []CutoverGate           `json:"unmet_gate_details"`
	Schedules              []CutoverScheduleStatus `json:"schedules"`
	PendingRepairCount     int                     `json:"pending_repair_count"`
	LegacySetCount         int                     `json:"legacy_set_count"`
	ImportedLegacySetCount int                     `json:"imported_legacy_set_count"`
	ManualOnlyNotice       string                  `json:"manual_only_notice"`
	ManualChecklist        []CutoverChecklistItem  `json:"manual_checklist"`
}

// CompleteSessionRequest is the JSON body for POST /api/v1/migrations/appdata/sessions/{id}/complete.
type CompleteSessionRequest struct {
	Confirmed bool `json:"confirmed"`
}

// CompleteSessionResult is returned by POST /api/v1/migrations/appdata/sessions/{id}/complete.
type CompleteSessionResult struct {
	Session            SessionView    `json:"session"`
	Cutover            CutoverSummary `json:"cutover"`
	CutoverConfirmedAt *time.Time     `json:"cutover_confirmed_at,omitempty"`
	AlreadyCompleted   bool           `json:"already_completed,omitempty"`
}

// CutoverBlockedError wraps ErrCutoverBlocked with the unmet gates and current
// CutoverSummary so HTTP handlers can return 409 Conflict with structured details.
type CutoverBlockedError struct {
	SessionID  int64
	UnmetGates []string
	Cutover    CutoverSummary
}

func (e *CutoverBlockedError) Error() string {
	if len(e.UnmetGates) == 0 {
		return ErrCutoverBlocked.Error()
	}
	return fmt.Sprintf("%s: %s", ErrCutoverBlocked.Error(), e.UnmetGates[0])
}

func (e *CutoverBlockedError) Unwrap() error { return ErrCutoverBlocked }

// DefaultManualCutoverChecklist returns the manual post-migration cutover steps.
// Vault performs none of these actions automatically.
func DefaultManualCutoverChecklist() []CutoverChecklistItem {
	return []CutoverChecklistItem{
		{
			Key:        "disable_old_schedules",
			Title:      "Disable legacy AppData Backup schedules in Unraid",
			Location:   "Unraid WebGUI -> Settings -> Appdata Backup -> Disable schedule",
			Detail:     "Stop the old AppData Backup plugin from running overlapping container stops and backups now that Vault Production Jobs are validated.",
			Optional:   false,
			ManualOnly: true,
		},
		{
			Key:        "retain_or_remove_plugin",
			Title:      "Retain or uninstall the AppData Backup plugin (optional)",
			Location:   "Unraid WebGUI -> Plugins -> Installed Plugins -> Appdata Backup -> Remove",
			Detail:     "You may keep the plugin installed with schedules disabled while settling in, or remove it manually whenever you no longer need it.",
			Optional:   true,
			ManualOnly: true,
		},
		{
			Key:        "manage_legacy_archives",
			Title:      "Retain or archive legacy ab_* backup folders manually",
			Location:   "Your legacy AppData Backup destination folder(s)",
			Detail:     "Keep legacy ab_* folders read-only until Vault native retention meets your recovery window, then archive or prune them manually outside Vault.",
			Optional:   true,
			ManualOnly: true,
		},
	}
}

// GetCutoverSummary evaluates all session-wide cutover readiness gates and returns
// the manual cutover checklist without mutating any session or filesystem state.
func (s *Service) GetCutoverSummary(ctx context.Context, sessionID int64) (CutoverSummary, error) {
	if err := ctx.Err(); err != nil {
		return CutoverSummary{}, ErrOperationCancelled
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return CutoverSummary{}, ErrNotFound
		}
		return CutoverSummary{}, fmt.Errorf("load migration session %d: %w", sessionID, err)
	}

	schedules, err := s.db.ListMigrationSchedules(ctx, sessionID)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("list migration schedules: %w", err)
	}
	reviews, err := s.db.ListMigrationReviews(ctx, sessionID)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("list migration reviews: %w", err)
	}
	validations, err := s.db.ListMigrationValidations(ctx, sessionID)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("list migration validations: %w", err)
	}
	sets, err := s.db.ListMigrationSets(ctx, sessionID)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("list migration sets: %w", err)
	}
	artifacts, err := s.db.ListMigrationArtifactsBySession(ctx, sessionID)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("list migration artifacts: %w", err)
	}
	repairScan, err := s.ScanPreviousImports(ctx)
	if err != nil {
		return CutoverSummary{}, fmt.Errorf("scan previous imports for cutover: %w", err)
	}

	latestValBySched := make(map[string]db.MigrationValidation, len(validations))
	for _, v := range validations {
		if _, exists := latestValBySched[v.ScheduleKey]; !exists {
			latestValBySched[v.ScheduleKey] = v
		}
	}

	schedStatuses := make([]CutoverScheduleStatus, 0, len(schedules))
	var reviewFailures []string
	var backupFailures []string
	var drillFailures []string

	if len(schedules) == 0 {
		reviewFailures = append(reviewFailures, "no AppData Backup schedules are present in this session")
		backupFailures = append(backupFailures, "no Production Job exists to verify fresh Vault backups")
		drillFailures = append(drillFailures, "no Production Job exists to validate an isolated restore drill")
	}

	for _, sc := range schedules {
		st := CutoverScheduleStatus{
			ScheduleKey:               sc.ScheduleKey,
			Label:                     sc.Label,
			ProductionJobID:           sc.ProductionJobID,
			LegacyJobID:               sc.LegacyJobID,
			ReviewStatus:              sc.ReviewStatus,
			ArchiveVerificationStatus: ArchiveVerificationPending,
			RestoreDrillStatus:        RestoreDrillPending,
			ReadinessStatus:           sc.ReadinessStatus,
		}

		if sc.ProductionJobID <= 0 {
			reviewFailures = append(reviewFailures, fmt.Sprintf("schedule %q has no reconstructed Production Job yet", sc.ScheduleKey))
			backupFailures = append(backupFailures, fmt.Sprintf("schedule %q has no Production Job for fresh verified backups", sc.ScheduleKey))
			drillFailures = append(drillFailures, fmt.Sprintf("schedule %q has no Production Job for an isolated restore drill", sc.ScheduleKey))
			schedStatuses = append(schedStatuses, st)
			continue
		}

		var vPtr *db.MigrationValidation
		if v, ok := latestValBySched[sc.ScheduleKey]; ok {
			vCopy := v
			vPtr = &vCopy
		}

		valView, evalErr := s.evaluateScheduleValidation(ctx, sc, reviews, vPtr)
		if evalErr != nil {
			backupFailures = append(backupFailures, fmt.Sprintf("schedule %q validation could not be evaluated: %v", sc.ScheduleKey, evalErr))
			drillFailures = append(drillFailures, fmt.Sprintf("schedule %q restore drill could not be evaluated", sc.ScheduleKey))
			schedStatuses = append(schedStatuses, st)
			continue
		}

		st.ArchiveVerificationStatus = valView.ArchiveVerificationStatus
		st.RestoreDrillStatus = valView.RestoreDrillStatus
		st.ReadinessStatus = valView.ReadinessStatus
		st.ScheduleLocked = valView.ScheduleLocked
		st.ScheduleEnabled = valView.ScheduleEnabled
		st.Ready = valView.CanUnlock

		for _, g := range valView.Gates {
			if g.Passed {
				continue
			}
			msg := fmt.Sprintf("schedule %q: %s", sc.ScheduleKey, g.Reason)
			switch g.Key {
			case GateKeySettingsReview:
				reviewFailures = append(reviewFailures, msg)
			case GateKeyFreshVerifiedBackup:
				backupFailures = append(backupFailures, msg)
			case GateKeyIsolatedRestoreDrill, GateKeyAppHealthConfirmed:
				drillFailures = append(drillFailures, msg)
			}
		}

		schedStatuses = append(schedStatuses, st)
	}

	// Gate 1: Settings reviews completed for every schedule.
	reviewsGate := CutoverGate{
		Key:    "settings_reviews",
		Label:  "Settings reviews completed for every schedule",
		Passed: len(reviewFailures) == 0,
	}
	if !reviewsGate.Passed {
		reviewsGate.Reason = strings.Join(reviewFailures, "; ")
	}

	// Gate 2: Fresh verified Vault backup evidence for every selected current container on every Production Job.
	backupsGate := CutoverGate{
		Key:    "fresh_verified_backups",
		Label:  "Fresh verified Vault backups covering every selected container",
		Passed: len(backupFailures) == 0,
	}
	if !backupsGate.Passed {
		backupsGate.Reason = strings.Join(backupFailures, "; ")
	}

	// Gate 3: Isolated restore drill with automated checks + explicit app-health confirmation for every Production Job.
	drillsGate := CutoverGate{
		Key:    "restore_drills",
		Label:  "Isolated restore drill and application-health confirmation recorded",
		Passed: len(drillFailures) == 0,
	}
	if !drillsGate.Passed {
		drillsGate.Reason = strings.Join(drillFailures, "; ")
	}

	// Gate 4: Legacy restore capability verified / legacy history imported (or explicitly zero legacy sets).
	legacyGate, importedSetCount := evaluateLegacyRestoreCapabilityGate(schedules, sets, artifacts)

	// Gate 5: Previous-import repair decisions settled (no unresolved eligible previous ab_* imports).
	repairGate := CutoverGate{
		Key:    "previous_import_repair",
		Label:  "Previous AppData Backup import repair decisions settled",
		Passed: repairScan.EligibleCount == 0,
	}
	if !repairGate.Passed {
		repairGate.Reason = fmt.Sprintf(
			"%d eligible previous AppData Backup import record(s) still require repair before cutover",
			repairScan.EligibleCount,
		)
	}

	gates := []CutoverGate{reviewsGate, backupsGate, drillsGate, legacyGate, repairGate}
	unmetGates := make([]string, 0)
	unmetDetails := make([]CutoverGate, 0)
	for _, g := range gates {
		if !g.Passed {
			unmetGates = append(unmetGates, g.Reason)
			unmetDetails = append(unmetDetails, g)
		}
	}

	readyForCutover := len(unmetGates) == 0
	completed := sess.Status == SessionStatusCompleted && sess.CutoverConfirmedAt != nil
	status := sess.Status
	switch {
	case completed:
		status = SessionStatusCompleted
	case readyForCutover:
		status = SessionStatusReadyForCutover
	}

	return CutoverSummary{
		SessionID:              sess.ID,
		Status:                 status,
		ReadyForCutover:        readyForCutover,
		Completed:              completed,
		CutoverConfirmedAt:     sess.CutoverConfirmedAt,
		Gates:                  gates,
		UnmetGates:             unmetGates,
		UnmetGateDetails:       unmetDetails,
		Schedules:              schedStatuses,
		PendingRepairCount:     repairScan.EligibleCount,
		LegacySetCount:         len(sets),
		ImportedLegacySetCount: importedSetCount,
		ManualOnlyNotice:       cutoverManualOnlyNotice,
		ManualChecklist:        DefaultManualCutoverChecklist(),
	}, nil
}

func evaluateLegacyRestoreCapabilityGate(
	schedules []db.MigrationSchedule,
	sets []db.MigrationSet,
	artifacts []db.MigrationArtifact,
) (CutoverGate, int) {
	gate := CutoverGate{
		Key:   "legacy_restore_capability",
		Label: "Legacy history imported and restore capability ready",
	}

	if len(sets) == 0 {
		gate.Passed = true
		return gate, 0
	}

	schedHasLegacyJob := make(map[string]bool, len(schedules))
	for _, sc := range schedules {
		if sc.LegacyJobID > 0 {
			schedHasLegacyJob[sc.ScheduleKey] = true
		}
	}

	supportedBySet := make(map[int64]int)
	availableRestorableBySet := make(map[int64]int)
	for _, a := range artifacts {
		if a.Supported && isRestorableArtifactType(a.ArtifactType) {
			supportedBySet[a.SetID]++
			if a.Available && a.IntegrityStatus != IntegrityStatusFailed {
				availableRestorableBySet[a.SetID]++
			}
		}
	}

	availableSets := 0
	restorableSets := 0
	importedSets := 0
	readyImportedSets := 0
	for _, ms := range sets {
		if ms.Available {
			availableSets++
			if supportedBySet[ms.ID] > 0 {
				restorableSets++
			}
		}
		if ms.ImportedRestorePointID > 0 {
			importedSets++
			if ms.Available && schedHasLegacyJob[ms.ScheduleKey] && (availableRestorableBySet[ms.ID] > 0 || supportedBySet[ms.ID] == 0) {
				readyImportedSets++
			}
		}
	}

	switch {
	case availableSets == 0:
		gate.Passed = false
		gate.Reason = "discovered legacy backup sets are currently unavailable; reconnect or refresh the legacy source before cutover"
	case restorableSets > 0 && importedSets == 0:
		gate.Passed = false
		gate.Reason = fmt.Sprintf("%d available legacy backup set(s) discovered but none have been imported into a Legacy History Job yet", restorableSets)
	case importedSets > 0 && readyImportedSets == 0:
		gate.Passed = false
		gate.Reason = "imported legacy backup sets have no available restorable artifacts; verify legacy source availability and integrity"
	default:
		gate.Passed = true
	}

	return gate, importedSets
}

// CompleteSession marks a MigrationSession Completed only after explicit user
// confirmation (confirmed == true) AND every cutover readiness gate passes.
// Vault performs zero actions on the AppData Backup plugin, its schedules,
// its config.json, or its legacy archives.
func (s *Service) CompleteSession(
	ctx context.Context,
	sessionID int64,
	req CompleteSessionRequest,
) (CompleteSessionResult, error) {
	if err := ctx.Err(); err != nil {
		return CompleteSessionResult{}, ErrOperationCancelled
	}
	if !req.Confirmed {
		return CompleteSessionResult{}, fmt.Errorf("%w: explicit user confirmation (confirmed: true) is required to mark the migration session completed", ErrInvalidInput)
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return CompleteSessionResult{}, ErrNotFound
		}
		return CompleteSessionResult{}, fmt.Errorf("load migration session %d: %w", sessionID, err)
	}

	// Idempotent completion if already confirmed and marked completed.
	if sess.Status == SessionStatusCompleted && sess.CutoverConfirmedAt != nil {
		summary, err := s.GetCutoverSummary(ctx, sessionID)
		if err != nil {
			return CompleteSessionResult{}, err
		}
		view, err := s.GetSession(ctx, sessionID)
		if err != nil {
			return CompleteSessionResult{}, err
		}
		return CompleteSessionResult{
			Session:            view,
			Cutover:            summary,
			CutoverConfirmedAt: sess.CutoverConfirmedAt,
			AlreadyCompleted:   true,
		}, nil
	}

	summary, err := s.GetCutoverSummary(ctx, sessionID)
	if err != nil {
		return CompleteSessionResult{}, err
	}
	if !summary.ReadyForCutover {
		return CompleteSessionResult{}, &CutoverBlockedError{
			SessionID:  sessionID,
			UnmetGates: summary.UnmetGates,
			Cutover:    summary,
		}
	}

	now := s.inPlaceClock().UTC().Truncate(time.Second)
	sess.CutoverConfirmedAt = &now
	sess.Status = SessionStatusCompleted
	sess.NeedsAttention = false
	if err := s.db.UpdateMigrationSession(ctx, sess); err != nil {
		return CompleteSessionResult{}, fmt.Errorf("mark migration session completed: %w", err)
	}

	updatedView, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return CompleteSessionResult{}, err
	}
	updatedSummary, err := s.GetCutoverSummary(ctx, sessionID)
	if err != nil {
		return CompleteSessionResult{}, err
	}

	return CompleteSessionResult{
		Session:            updatedView,
		Cutover:            updatedSummary,
		CutoverConfirmedAt: &now,
	}, nil
}

func isRestorableArtifactType(artifactType string) bool {
	switch artifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeTemplate, ArtifactTypeExtraFiles, ArtifactTypeVMMetadata, ArtifactTypeFlashBackup:
		return true
	default:
		return false
	}
}
