package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// ErrImportConflict is returned when one or more proposed Legacy History Job
// or read-only Storage Destination names collide with existing Vault resources
// and the caller has not confirmed conflict resolution.
var ErrImportConflict = errors.New("migration import name conflict")

// ImportRequest is the JSON body for POST /api/v1/migrations/appdata/sessions/{id}/import.
type ImportRequest struct {
	SetIDs            []int64                           `json:"set_ids"`
	ScheduleOverrides map[string]ImportScheduleOverride `json:"schedule_overrides,omitempty"`
	ConfirmConflicts  bool                              `json:"confirm_conflicts,omitempty"`
}

// ImportScheduleOverride allows the caller to specify custom names for the
// Legacy History Job and/or read-only Storage Destination created for a schedule.
type ImportScheduleOverride struct {
	LegacyJobName string `json:"legacy_job_name,omitempty"`
	StorageName   string `json:"storage_name,omitempty"`
}

// ImportConflict describes a name collision with an existing Vault Job or
// Storage Destination. Existing resources are never renamed, merged, moved,
// or overwritten.
type ImportConflict struct {
	ScheduleKey   string `json:"schedule_key"`
	ResourceType  string `json:"resource_type"` // "job" | "storage_destination"
	ProposedName  string `json:"proposed_name"`
	SuggestedName string `json:"suggested_name"`
	ExistingID    int64  `json:"existing_id"`
	Reason        string `json:"reason"`
}

// ImportedSetInfo summarizes the import outcome for a single ab_* backup set.
type ImportedSetInfo struct {
	SetID            int64     `json:"set_id"`
	ScheduleKey      string    `json:"schedule_key"`
	SetName          string    `json:"set_name"`
	LegacyJobID      int64     `json:"legacy_job_id"`
	RestorePointID   int64     `json:"restore_point_id"`
	Reused           bool      `json:"reused"`
	ValidArtifacts   int       `json:"valid_artifacts"`
	WarningArtifacts int       `json:"warning_artifacts"`
	Warnings         []Warning `json:"warnings"`
}

// ImportResult is returned by Service.ImportSets and POST .../import.
type ImportResult struct {
	Session               SessionView       `json:"session"`
	Conflicts             []ImportConflict  `json:"conflicts,omitempty"`
	ImportedSets          int               `json:"imported_sets"`
	ReusedSets            int               `json:"reused_sets"`
	SkippedUnavailable    int               `json:"skipped_unavailable"`
	CreatedJobs           int               `json:"created_jobs"`
	ReusedJobs            int               `json:"reused_jobs"`
	CreatedDestinations   int               `json:"created_destinations"`
	ReusedDestinations    int               `json:"reused_destinations"`
	Warnings              []Warning         `json:"warnings"`
	ImportedRestorePoints []ImportedSetInfo `json:"imported_restore_points"`
}

// RemoveImportedHistoryResult summarizes the database records removed by
// RemoveImportedHistory.
type RemoveImportedHistoryResult = db.RemoveImportedHistoryResult

// RemoveImportedHistory atomically removes Vault's read-only database records
// for an Imported History Job (job_kind = 'legacy_history'), its imported
// Restore Points, its schedule/set links, and its unreferenced read-only legacy
// Destination without touching any files on disk or any standard Vault Job.
func (s *Service) RemoveImportedHistory(ctx context.Context, jobID int64) (RemoveImportedHistoryResult, error) {
	if jobID <= 0 {
		return RemoveImportedHistoryResult{}, fmt.Errorf("%w: job_id must be positive", ErrInvalidInput)
	}
	res, err := s.db.RemoveImportedHistory(ctx, jobID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return RemoveImportedHistoryResult{}, fmt.Errorf("%w: imported history job %d not found", ErrNotFound, jobID)
		}
		if errors.Is(err, db.ErrNotImportedHistory) {
			return RemoveImportedHistoryResult{}, fmt.Errorf("%w: job %d is not an imported history job", ErrConflict, jobID)
		}
		return RemoveImportedHistoryResult{}, err
	}
	return res, nil
}

// LegacyRestorePointMetadata is stored in restore_points.metadata for each
// imported legacy ab_* set. It explicitly records the legacy source and typed
// artifact inventory rather than native Vault container item directories.
type LegacyRestorePointMetadata struct {
	Source               string                   `json:"source"`
	MigrationSessionID   int64                    `json:"migration_session_id"`
	ScheduleKey          string                   `json:"schedule_key"`
	SetID                int64                    `json:"set_id"`
	SetName              string                   `json:"set_name"`
	SetState             string                   `json:"set_state"`
	FlashOnly            bool                     `json:"flash_only"`
	Imported             bool                     `json:"imported"`
	LegacyHistory        bool                     `json:"legacy_history"`
	ValidArtifactCount   int                      `json:"valid_artifact_count"`
	WarningArtifactCount int                      `json:"warning_artifact_count"`
	Warnings             []Warning                `json:"warnings"`
	Artifacts            []LegacyArtifactMetadata `json:"artifacts"`
}

// LegacyArtifactMetadata describes one typed artifact inside an imported legacy
// Restore Point.
type LegacyArtifactMetadata struct {
	ArtifactID      int64     `json:"artifact_id"`
	Name            string    `json:"name"`
	Type            string    `json:"type"`
	ContainerName   string    `json:"container_name,omitempty"`
	Compression     string    `json:"compression,omitempty"`
	SizeBytes       int64     `json:"size_bytes"`
	IntegrityStatus string    `json:"integrity_status"`
	IntegrityError  string    `json:"integrity_error,omitempty"`
	Available       bool      `json:"available"`
	Supported       bool      `json:"supported"`
	Valid           bool      `json:"valid"`
	Warnings        []Warning `json:"warnings"`
}

type resolvedSchedulePlan struct {
	schedule        db.MigrationSchedule
	reuseJobID      int64
	reuseDestID     int64
	legacyJobName   string
	storageDestName string
	selectedSets    []db.MigrationSet
}

// ImportSets imports the selected ab_* backup sets from a Migration Session into
// durable Legacy History Jobs backed by read-only local Storage Destinations.
//
// Existing Vault Jobs and Destinations are never renamed, merged, moved, or
// overwritten. If any proposed name collides with an existing non-session
// resource and req.ConfirmConflicts is false, ImportSets performs no writes and
// returns ErrImportConflict along with the conflict details.
//
// Repeated and resumed imports are strictly idempotent.
func (s *Service) ImportSets(ctx context.Context, sessionID int64, req ImportRequest) (ImportResult, error) {
	if err := ctx.Err(); err != nil {
		return ImportResult{}, ErrOperationCancelled
	}
	if len(req.SetIDs) == 0 {
		return ImportResult{}, fmt.Errorf("%w: select at least one backup set to import", ErrInvalidInput)
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ImportResult{}, ErrNotFound
		}
		return ImportResult{}, err
	}

	dbSchedules, err := s.db.ListMigrationSchedules(ctx, sessionID)
	if err != nil {
		return ImportResult{}, err
	}
	schedByKey := make(map[string]db.MigrationSchedule, len(dbSchedules))
	for _, sc := range dbSchedules {
		schedByKey[sc.ScheduleKey] = sc
	}

	dbSets, err := s.db.ListMigrationSets(ctx, sessionID)
	if err != nil {
		return ImportResult{}, err
	}
	setByID := make(map[int64]db.MigrationSet, len(dbSets))
	for _, ms := range dbSets {
		setByID[ms.ID] = ms
	}

	// Validate and deduplicate requested set IDs, preserving order.
	seenSet := make(map[int64]struct{}, len(req.SetIDs))
	setsBySched := make(map[string][]db.MigrationSet)
	schedOrder := make([]string, 0, len(dbSchedules))
	seenSched := make(map[string]struct{}, len(dbSchedules))

	for _, id := range req.SetIDs {
		if _, dup := seenSet[id]; dup {
			continue
		}
		ms, ok := setByID[id]
		if !ok {
			return ImportResult{}, fmt.Errorf("%w: backup set %d does not belong to migration session %d", ErrInvalidInput, id, sessionID)
		}
		if _, ok := schedByKey[ms.ScheduleKey]; !ok {
			return ImportResult{}, fmt.Errorf("%w: schedule %q not found in migration session %d", ErrInvalidInput, ms.ScheduleKey, sessionID)
		}
		seenSet[id] = struct{}{}
		setsBySched[ms.ScheduleKey] = append(setsBySched[ms.ScheduleKey], ms)
		if _, seen := seenSched[ms.ScheduleKey]; !seen {
			seenSched[ms.ScheduleKey] = struct{}{}
			schedOrder = append(schedOrder, ms.ScheduleKey)
		}
	}

	// Phase 1: Plan per-schedule Legacy History Jobs and read-only Destinations
	// and detect name collisions BEFORE mutating any database state.
	plans := make([]resolvedSchedulePlan, 0, len(schedOrder))
	conflicts := make([]ImportConflict, 0)
	plannedJobNames := make(map[string]struct{})
	plannedDestNames := make(map[string]struct{})

	for _, key := range schedOrder {
		sc := schedByKey[key]
		plan := resolvedSchedulePlan{
			schedule:     sc,
			selectedSets: setsBySched[key],
		}

		// Check if this schedule already has a valid Legacy History Job for this session.
		if sc.LegacyJobID != 0 {
			existingJob, jErr := s.db.GetJobContext(ctx, sc.LegacyJobID)
			if jErr == nil && existingJob.IsLegacyHistory() && existingJob.MigrationSessionID == sessionID {
				plan.reuseJobID = existingJob.ID
				plan.reuseDestID = existingJob.StorageDestID
				plan.legacyJobName = existingJob.Name
				plans = append(plans, plan)
				continue
			}
		}

		if strings.TrimSpace(sc.SourceRoot) == "" {
			return ImportResult{}, fmt.Errorf("%w: schedule %q has no source root path", ErrInvalidInput, key)
		}

		override := req.ScheduleOverrides[key]
		jobName := strings.TrimSpace(override.LegacyJobName)
		if jobName == "" {
			jobName = strings.TrimSpace(sc.ProposedLegacyJobName)
		}
		if jobName == "" {
			jobName = "AppData Backup (Imported)"
		}

		destName := strings.TrimSpace(override.StorageName)
		if destName == "" {
			destName = fmt.Sprintf("%s Source", jobName)
		}

		// Check Job name collision against existing DB jobs and earlier schedules in this request.
		resolvedJobName, jobConflict, err := s.resolveJobName(ctx, sessionID, key, jobName, plannedJobNames, req.ConfirmConflicts)
		if err != nil {
			return ImportResult{}, err
		}
		if jobConflict != nil {
			conflicts = append(conflicts, *jobConflict)
		}
		plannedJobNames[resolvedJobName] = struct{}{}
		plan.legacyJobName = resolvedJobName

		// Check StorageDestination name collision against existing DB destinations and earlier schedules.
		resolvedDestName, destConflict, err := s.resolveStorageName(ctx, sessionID, key, destName, plannedDestNames, req.ConfirmConflicts)
		if err != nil {
			return ImportResult{}, err
		}
		if destConflict != nil {
			conflicts = append(conflicts, *destConflict)
		}
		plannedDestNames[resolvedDestName] = struct{}{}
		plan.storageDestName = resolvedDestName

		plans = append(plans, plan)
	}

	if len(conflicts) > 0 {
		view, err := s.hydrateSession(ctx, sess)
		if err != nil {
			return ImportResult{}, err
		}
		return ImportResult{
			Session:               view,
			Conflicts:             conflicts,
			Warnings:              []Warning{},
			ImportedRestorePoints: []ImportedSetInfo{},
		}, ErrImportConflict
	}

	// Phase 2: Execute idempotent import of Legacy History Jobs, read-only Destinations,
	// and one explicitly sourced Legacy Restore Point per selected ab_* set.
	result := ImportResult{
		Warnings:              []Warning{},
		ImportedRestorePoints: []ImportedSetInfo{},
	}

	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return ImportResult{}, ErrOperationCancelled
		}

		legacyJobID := plan.reuseJobID
		if legacyJobID != 0 {
			result.ReusedJobs++
			if plan.reuseDestID != 0 {
				result.ReusedDestinations++
			}
		} else {
			cfgBytes, err := json.Marshal(map[string]string{
				"path": plan.schedule.SourceRoot,
			})
			if err != nil {
				return ImportResult{}, fmt.Errorf("marshal legacy storage config: %w", err)
			}
			destID, err := s.db.CreateStorageDestination(db.StorageDestination{
				Name:            plan.storageDestName,
				Type:            "local",
				Config:          string(cfgBytes),
				DedupEnabled:    false,
				ReadOnly:        true,
				MigrationSource: SourceKindAppdataBackup,
			})
			if err != nil {
				return ImportResult{}, fmt.Errorf("create read-only legacy storage destination: %w", err)
			}
			result.CreatedDestinations++

			desc := fmt.Sprintf("Read-only imported AppData Backup history (%s)", plan.schedule.Label)
			if strings.TrimSpace(plan.schedule.Label) == "" {
				desc = fmt.Sprintf("Read-only imported AppData Backup history (%s)", plan.schedule.ScheduleKey)
			}
			jobID, err := s.db.CreateJob(db.Job{
				Name:               plan.legacyJobName,
				Description:        desc,
				Enabled:            false,
				Schedule:           "",
				VerifySchedule:     "",
				FullBackupSchedule: "",
				BackupTypeChain:    "full",
				RetentionCount:     0,
				RetentionDays:      0,
				StorageDestID:      destID,
				JobKind:            db.JobKindLegacyHistory,
				MigrationSessionID: sessionID,
				ScheduleLocked:     true,
			})
			if err != nil {
				return ImportResult{}, fmt.Errorf("create legacy history job: %w", err)
			}
			legacyJobID = jobID
			result.CreatedJobs++

			if err := s.db.UpdateMigrationScheduleLegacyJob(ctx, sessionID, plan.schedule.ScheduleKey, legacyJobID, plan.legacyJobName); err != nil {
				return ImportResult{}, err
			}
		}

		for _, ms := range plan.selectedSets {
			if err := ctx.Err(); err != nil {
				return ImportResult{}, ErrOperationCancelled
			}

			if !ms.Available && ms.ImportedRestorePointID == 0 {
				result.SkippedUnavailable++
				result.Warnings = append(result.Warnings, Warning{
					Code:     "set_unavailable",
					Severity: WarningSeverityWarning,
					Message:  fmt.Sprintf("Backup set %q is currently unavailable on disk and was skipped.", ms.SetName),
					Subject:  ms.SetName,
				})
				continue
			}

			arts, err := s.db.ListMigrationArtifactsBySet(ctx, ms.ID)
			if err != nil {
				return ImportResult{}, err
			}

			meta, setWarnings, validCount, warnCount := buildLegacyRestorePointMetadata(sessionID, ms, arts)
			metaBytes, err := json.Marshal(meta)
			if err != nil {
				return ImportResult{}, fmt.Errorf("marshal legacy restore point metadata: %w", err)
			}

			// Idempotent reuse if this set was already imported into this Legacy History Job.
			reused := false
			rpID := ms.ImportedRestorePointID
			if rpID != 0 {
				existingRP, rpErr := s.db.GetRestorePointContext(ctx, rpID)
				if rpErr == nil && existingRP.JobID == legacyJobID && existingRP.LegacySetID == ms.ID {
					if err := s.db.UpdateRestorePointLegacyMetadata(ctx, rpID, string(metaBytes), ms.SizeBytes, ms.Available); err != nil {
						return ImportResult{}, err
					}
					reused = true
					result.ReusedSets++
				} else {
					rpID = 0
				}
			}

			if !reused {
				ts := time.Now().UTC()
				if ms.OriginalTimestamp != nil && !ms.OriginalTimestamp.IsZero() {
					ts = ms.OriginalTimestamp.UTC()
				}
				_, newRPID, atomicReused, err := s.db.ImportLegacySetAtomic(ctx, ms.ID, db.JobRun{
					JobID:       legacyJobID,
					Status:      db.JobRunStatusImported,
					BackupType:  "full",
					RunType:     "backup",
					ItemsTotal:  len(arts),
					ItemsDone:   validCount,
					ItemsFailed: warnCount,
					SizeBytes:   ms.SizeBytes,
				}, db.RestorePoint{
					JobID:           legacyJobID,
					BackupType:      "full",
					StoragePath:     ms.SetName,
					Metadata:        string(metaBytes),
					SizeBytes:       ms.SizeBytes,
					LegacySource:    SourceKindAppdataBackup,
					LegacySetID:     ms.ID,
					LegacyAvailable: ms.Available,
				}, ts)
				if err != nil {
					return ImportResult{}, err
				}
				rpID = newRPID
				if atomicReused {
					reused = true
					result.ReusedSets++
				} else {
					result.ImportedSets++
				}
			}

			result.Warnings = append(result.Warnings, setWarnings...)
			result.ImportedRestorePoints = append(result.ImportedRestorePoints, ImportedSetInfo{
				SetID:            ms.ID,
				ScheduleKey:      ms.ScheduleKey,
				SetName:          ms.SetName,
				LegacyJobID:      legacyJobID,
				RestorePointID:   rpID,
				Reused:           reused,
				ValidArtifacts:   validCount,
				WarningArtifacts: warnCount,
				Warnings:         nonNilWarnings(setWarnings),
			})
		}
	}

	// Refresh persisted summary counts (including ImportedSetCount) and return hydrated session.
	view, err := s.refreshSessionSummary(ctx, sess)
	if err != nil {
		return ImportResult{}, err
	}
	result.Session = view
	return result, nil
}

func (s *Service) resolveJobName(
	ctx context.Context,
	sessionID int64,
	scheduleKey, proposed string,
	planned map[string]struct{},
	confirmConflicts bool,
) (string, *ImportConflict, error) {
	conflictExists, existingID, err := s.jobNameTaken(proposed, planned)
	if err != nil {
		return "", nil, err
	}
	if !conflictExists {
		return proposed, nil, nil
	}
	suggested, err := s.suggestUniqueJobName(sessionID, proposed, planned)
	if err != nil {
		return "", nil, err
	}
	if confirmConflicts {
		return suggested, nil, nil
	}
	return proposed, &ImportConflict{
		ScheduleKey:   scheduleKey,
		ResourceType:  "job",
		ProposedName:  proposed,
		SuggestedName: suggested,
		ExistingID:    existingID,
		Reason:        fmt.Sprintf("A Vault Job named %q already exists and will not be modified.", proposed),
	}, nil
}

func (s *Service) jobNameTaken(name string, planned map[string]struct{}) (bool, int64, error) {
	if _, ok := planned[name]; ok {
		return true, 0, nil
	}
	existing, err := s.db.GetJobByName(name)
	if err == nil {
		return true, existing.ID, nil
	}
	if errors.Is(err, db.ErrNotFound) {
		return false, 0, nil
	}
	return false, 0, err
}

func (s *Service) suggestUniqueJobName(sessionID int64, base string, planned map[string]struct{}) (string, error) {
	candidates := []string{
		fmt.Sprintf("%s (Migration #%d)", base, sessionID),
	}
	for i := 2; i <= 50; i++ {
		candidates = append(candidates, fmt.Sprintf("%s (Migration #%d - %d)", base, sessionID, i))
	}
	for _, cand := range candidates {
		taken, _, err := s.jobNameTaken(cand, planned)
		if err != nil {
			return "", err
		}
		if !taken {
			return cand, nil
		}
	}
	return fmt.Sprintf("%s (Migration #%d - %d)", base, sessionID, time.Now().Unix()), nil
}

func (s *Service) resolveStorageName(
	ctx context.Context,
	sessionID int64,
	scheduleKey, proposed string,
	planned map[string]struct{},
	confirmConflicts bool,
) (string, *ImportConflict, error) {
	conflictExists, existingID, err := s.storageNameTaken(ctx, proposed, planned)
	if err != nil {
		return "", nil, err
	}
	if !conflictExists {
		return proposed, nil, nil
	}
	suggested, err := s.suggestUniqueStorageName(ctx, sessionID, proposed, planned)
	if err != nil {
		return "", nil, err
	}
	if confirmConflicts {
		return suggested, nil, nil
	}
	return proposed, &ImportConflict{
		ScheduleKey:   scheduleKey,
		ResourceType:  "storage_destination",
		ProposedName:  proposed,
		SuggestedName: suggested,
		ExistingID:    existingID,
		Reason:        fmt.Sprintf("A Vault Storage Destination named %q already exists and will not be modified.", proposed),
	}, nil
}

func (s *Service) storageNameTaken(ctx context.Context, name string, planned map[string]struct{}) (bool, int64, error) {
	if _, ok := planned[name]; ok {
		return true, 0, nil
	}
	existing, err := s.db.GetStorageDestinationByName(ctx, name)
	if err == nil {
		return true, existing.ID, nil
	}
	if errors.Is(err, db.ErrNotFound) {
		return false, 0, nil
	}
	return false, 0, err
}

func (s *Service) suggestUniqueStorageName(ctx context.Context, sessionID int64, base string, planned map[string]struct{}) (string, error) {
	candidates := []string{
		fmt.Sprintf("%s (Migration #%d)", base, sessionID),
	}
	for i := 2; i <= 50; i++ {
		candidates = append(candidates, fmt.Sprintf("%s (Migration #%d - %d)", base, sessionID, i))
	}
	for _, cand := range candidates {
		taken, _, err := s.storageNameTaken(ctx, cand, planned)
		if err != nil {
			return "", err
		}
		if !taken {
			return cand, nil
		}
	}
	return fmt.Sprintf("%s (Migration #%d - %d)", base, sessionID, time.Now().Unix()), nil
}

func isArtifactValidForImport(a db.MigrationArtifact) bool {
	if !a.Available || !a.Supported {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(a.IntegrityStatus)) {
	case "corrupt", "checksum_mismatch", "failed", IntegrityStatusMissing:
		return false
	default:
		return true
	}
}

func buildLegacyRestorePointMetadata(
	sessionID int64,
	ms db.MigrationSet,
	arts []db.MigrationArtifact,
) (LegacyRestorePointMetadata, []Warning, int, int) {
	var setWarnings []Warning
	_ = json.Unmarshal([]byte(ms.WarningsJSON), &setWarnings)
	collectedWarnings := append([]Warning(nil), setWarnings...)

	if ms.SetState == SetStateFailed && !hasWarningCode(collectedWarnings, "set_failed") {
		collectedWarnings = append(collectedWarnings, Warning{
			Code:     "set_failed",
			Severity: WarningSeverityWarning,
			Message:  fmt.Sprintf("Backup set %q is marked failed; valid artifacts were imported with warnings.", ms.SetName),
			Subject:  ms.SetName,
		})
	} else if ms.SetState == SetStateIncomplete && !hasWarningCode(collectedWarnings, "set_incomplete") {
		collectedWarnings = append(collectedWarnings, Warning{
			Code:     "set_incomplete",
			Severity: WarningSeverityWarning,
			Message:  fmt.Sprintf("Backup set %q is incomplete; valid artifacts were imported with warnings.", ms.SetName),
			Subject:  ms.SetName,
		})
	}

	artMetas := make([]LegacyArtifactMetadata, 0, len(arts))
	validCount := 0
	warnCount := 0

	for _, a := range arts {
		var aw []Warning
		_ = json.Unmarshal([]byte(a.WarningsJSON), &aw)
		valid := isArtifactValidForImport(a)

		if !a.Available && !hasWarningCode(aw, "artifact_unavailable") {
			aw = append(aw, Warning{
				Code:     "artifact_unavailable",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Artifact %q is currently unavailable on disk.", a.ArtifactName),
				Subject:  a.ArtifactName,
			})
		}
		if (!a.Supported || a.ArtifactType == ArtifactTypeUnknown) && !hasWarningCode(aw, "artifact_unsupported") {
			aw = append(aw, Warning{
				Code:     "artifact_unsupported",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Artifact %q has an unknown or unsupported format and cannot be restored automatically.", a.ArtifactName),
				Subject:  a.ArtifactName,
			})
		}
		if !valid && a.Available && a.Supported && !hasWarningCode(aw, "artifact_integrity_failed") {
			aw = append(aw, Warning{
				Code:     "artifact_integrity_failed",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Artifact %q failed integrity verification (%s).", a.ArtifactName, a.IntegrityStatus),
				Subject:  a.ArtifactName,
			})
		}

		if valid {
			validCount++
		} else {
			warnCount++
			collectedWarnings = append(collectedWarnings, aw...)
		}

		artMetas = append(artMetas, LegacyArtifactMetadata{
			ArtifactID:      a.ID,
			Name:            a.ArtifactName,
			Type:            a.ArtifactType,
			ContainerName:   a.ContainerName,
			Compression:     a.Compression,
			SizeBytes:       a.SizeBytes,
			IntegrityStatus: a.IntegrityStatus,
			IntegrityError:  a.IntegrityError,
			Available:       a.Available,
			Supported:       a.Supported,
			Valid:           valid,
			Warnings:        nonNilWarnings(aw),
		})
	}

	meta := LegacyRestorePointMetadata{
		Source:               SourceKindAppdataBackup,
		MigrationSessionID:   sessionID,
		ScheduleKey:          ms.ScheduleKey,
		SetID:                ms.ID,
		SetName:              ms.SetName,
		SetState:             ms.SetState,
		FlashOnly:            ms.FlashOnly,
		Imported:             true,
		LegacyHistory:        true,
		ValidArtifactCount:   validCount,
		WarningArtifactCount: warnCount,
		Warnings:             nonNilWarnings(collectedWarnings),
		Artifacts:            artMetas,
	}
	return meta, nonNilWarnings(collectedWarnings), validCount, warnCount
}

func hasWarningCode(warnings []Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func (s *Service) refreshSessionSummary(ctx context.Context, sess db.MigrationSession) (SessionView, error) {
	view, err := s.hydrateSession(ctx, sess)
	if err != nil {
		return SessionView{}, err
	}
	summary := computeSessionSummary(view.Schedules, view.Sets, view.Warnings)
	summaryJSON, _ := json.Marshal(summary)
	sess.SummaryJSON = string(summaryJSON)
	if err := s.db.UpdateMigrationSession(ctx, sess); err != nil {
		return SessionView{}, err
	}
	updated, err := s.db.GetMigrationSession(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}
	return s.hydrateSession(ctx, updated)
}
