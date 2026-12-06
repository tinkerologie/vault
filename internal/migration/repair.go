package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

// Classification statuses returned by ScanPreviousImports.
const (
	RepairStatusEligible        = "eligible"
	RepairStatusAlreadyRepaired = "already_repaired"
	RepairStatusAmbiguous       = "ambiguous"
)

// RepairCandidate describes one existing AppData Backup RestorePoint discovered
// during a read-only previous-import scan.
type RepairCandidate struct {
	RestorePointID            int64     `json:"restore_point_id"`
	JobID                     int64     `json:"job_id"`
	JobName                   string    `json:"job_name"`
	StorageDestID             int64     `json:"storage_dest_id"`
	StorageDestName           string    `json:"storage_dest_name,omitempty"`
	StoragePath               string    `json:"storage_path"`
	Status                    string    `json:"status"` // eligible | already_repaired | ambiguous
	Reason                    string    `json:"reason,omitempty"`
	SourceRoot                string    `json:"source_root,omitempty"`
	SourceIdentity            string    `json:"source_identity,omitempty"`
	SetName                   string    `json:"set_name,omitempty"`
	ArtifactName              string    `json:"artifact_name,omitempty"`
	ArtifactCount             int       `json:"artifact_count,omitempty"`
	SessionID                 int64     `json:"session_id,omitempty"`
	LegacyJobID               int64     `json:"legacy_job_id,omitempty"`
	ProductionJobID           int64     `json:"production_job_id,omitempty"`
	ProposedLegacyJobName     string    `json:"proposed_legacy_job_name,omitempty"`
	ProposedProductionJobName string    `json:"proposed_production_job_name,omitempty"`
	Warnings                  []Warning `json:"warnings"`
}

// RepairScanResult is returned by Service.ScanPreviousImports and POST .../repair/scan.
type RepairScanResult struct {
	EligibleCount        int               `json:"eligible_count"`
	AlreadyRepairedCount int               `json:"already_repaired_count"`
	AmbiguousCount       int               `json:"ambiguous_count"`
	Records              []RepairCandidate `json:"records"`
	Warnings             []Warning         `json:"warnings"`
}

// RepairApplyRequest is the JSON body for POST /api/v1/migrations/appdata/repair/apply.
type RepairApplyRequest struct {
	RecordIDs        []int64 `json:"record_ids,omitempty"`
	ConfirmConflicts bool    `json:"confirm_conflicts,omitempty"`
}

// RepairedSetOutcome describes the repair result for one ab_* backup set.
type RepairedSetOutcome struct {
	SessionID                 int64     `json:"session_id"`
	ScheduleKey               string    `json:"schedule_key"`
	SourceRoot                string    `json:"source_root"`
	SourceIdentity            string    `json:"source_identity"`
	SetID                     int64     `json:"set_id"`
	SetName                   string    `json:"set_name"`
	LegacyJobID               int64     `json:"legacy_job_id"`
	LegacyJobName             string    `json:"legacy_job_name"`
	ProductionJobID           int64     `json:"production_job_id,omitempty"`
	ProposedProductionJobName string    `json:"proposed_production_job_name,omitempty"`
	RestorePointID            int64     `json:"restore_point_id"`
	UpgradedRecordIDs         []int64   `json:"upgraded_record_ids"`
	ConsolidatedCount         int       `json:"consolidated_count"`
	ReusedCanonical           bool      `json:"reused_canonical"`
	ArtifactCount             int       `json:"artifact_count"`
	Warnings                  []Warning `json:"warnings"`
}

// RepairApplyResult is returned by Service.ApplyPreviousImportRepair and POST .../repair/apply.
type RepairApplyResult struct {
	RepairedSets     int                  `json:"repaired_sets"`
	RepairedRecords  int                  `json:"repaired_records"`
	AlreadyRepaired  int                  `json:"already_repaired"`
	SkippedAmbiguous int                  `json:"skipped_ambiguous"`
	SessionsAffected []int64              `json:"sessions_affected"`
	RetiredOldJobIDs []int64              `json:"retired_old_job_ids"`
	Conflicts        []ImportConflict     `json:"conflicts,omitempty"`
	Outcomes         []RepairedSetOutcome `json:"outcomes"`
	Warnings         []Warning            `json:"warnings"`
}

type existingSessionMatch struct {
	session  db.MigrationSession
	schedule db.MigrationSchedule
}

type detectedConfigMatch struct {
	sourceKind string
	configPath string
	schedule   ScheduleSettingsSummary
}

// ScanPreviousImports performs a strictly read-only inspection of all Jobs and
// Restore Points to detect records created by Vault's previous AppData Backup
// importer and classify each as eligible, already_repaired, or ambiguous.
func (s *Service) ScanPreviousImports(ctx context.Context) (RepairScanResult, error) {
	if err := ctx.Err(); err != nil {
		return RepairScanResult{}, ErrOperationCancelled
	}

	result := RepairScanResult{
		Records:  []RepairCandidate{},
		Warnings: []Warning{},
	}

	jobs, err := s.db.ListJobsContext(ctx)
	if err != nil {
		return RepairScanResult{}, fmt.Errorf("list jobs for repair scan: %w", err)
	}

	destByID := make(map[int64]db.StorageDestination)
	dests, err := s.db.ListStorageDestinations()
	if err != nil {
		return RepairScanResult{}, fmt.Errorf("list storage destinations for repair scan: %w", err)
	}
	for _, d := range dests {
		destByID[d.ID] = d
	}

	existingByRoot, err := s.indexExistingSessionsByRoot(ctx)
	if err != nil {
		return RepairScanResult{}, err
	}
	detectedByRoot := s.indexDetectedConfigsByRoot(ctx)

	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return RepairScanResult{}, ErrOperationCancelled
		}
		rps, err := s.db.ListRestorePoints(job.ID)
		if err != nil {
			return RepairScanResult{}, fmt.Errorf("list restore points for job %d: %w", job.ID, err)
		}
		if len(rps) == 0 {
			continue
		}

		dest, hasDest := destByID[job.StorageDestID]
		destName := ""
		if hasDest {
			destName = dest.Name
		}

		// Pre-inspect whether this job contains any native (non-AppData) restore points
		// or non-imported runs or active schedules.
		hasNativeRP := false
		hasCandidateOldRP := false
		for _, rp := range rps {
			if isAlreadyRepairedAppdataRP(rp, job) {
				continue
			}
			if isOldAppdataRestorePoint(rp) {
				hasCandidateOldRP = true
			} else {
				hasNativeRP = true
			}
		}

		var hasNonImportedRuns bool
		if hasCandidateOldRP && !job.IsLegacyHistory() {
			runs, rErr := s.db.GetJobRuns(job.ID, 1000)
			if rErr == nil {
				for _, run := range runs {
					if run.Status != db.JobRunStatusImported {
						hasNonImportedRuns = true
						break
					}
				}
			}
		}

		jobIsMixed := hasNativeRP || hasNonImportedRuns || job.Enabled ||
			strings.TrimSpace(job.Schedule) != "" ||
			strings.TrimSpace(job.VerifySchedule) != "" ||
			strings.TrimSpace(job.FullBackupSchedule) != ""

		for _, rp := range rps {
			if err := ctx.Err(); err != nil {
				return RepairScanResult{}, ErrOperationCancelled
			}

			// Case 1: Already repaired / imported under the new Migration Session model.
			if isAlreadyRepairedAppdataRP(rp, job) {
				cand := RepairCandidate{
					RestorePointID:  rp.ID,
					JobID:           job.ID,
					JobName:         job.Name,
					StorageDestID:   job.StorageDestID,
					StorageDestName: destName,
					StoragePath:     rp.StoragePath,
					Status:          RepairStatusAlreadyRepaired,
					Reason:          "Already managed by a Migration Session and Legacy History Job.",
					SetName:         rp.StoragePath,
					SessionID:       job.MigrationSessionID,
					LegacyJobID:     job.ID,
					Warnings:        []Warning{},
				}
				if hasDest {
					if p, ok := extractLocalDestPath(dest.Config); ok {
						cand.SourceRoot = p
						if m, found := existingByRoot[p]; found {
							cand.SourceIdentity = m.session.SourceIdentity
							cand.ProductionJobID = m.schedule.ProductionJobID
							cand.ProposedLegacyJobName = m.schedule.ProposedLegacyJobName
							cand.ProposedProductionJobName = m.schedule.ProposedProductionJobName
						}
					}
				}
				result.Records = append(result.Records, cand)
				result.AlreadyRepairedCount++
				continue
			}

			// Skip unrelated native Vault restore points.
			if !isOldAppdataRestorePoint(rp) {
				continue
			}

			cand := s.classifyOldAppdataRP(ctx, job, rp, dest, hasDest, jobIsMixed, existingByRoot, detectedByRoot)
			result.Records = append(result.Records, cand)
			switch cand.Status {
			case RepairStatusEligible:
				result.EligibleCount++
			case RepairStatusAlreadyRepaired:
				result.AlreadyRepairedCount++
			default:
				result.AmbiguousCount++
				result.Warnings = append(result.Warnings, cand.Warnings...)
			}
		}
	}

	sort.Slice(result.Records, func(i, j int) bool {
		return result.Records[i].RestorePointID < result.Records[j].RestorePointID
	})
	return result, nil
}

// ApplyPreviousImportRepair idempotently upgrades eligible previously imported
// AppData Backup Restore Points into the ADR 0011 Migration Session model.
// Ambiguous records are never modified or deleted; naming collisions with
// existing non-session Jobs/Destinations return ErrImportConflict unless
// req.ConfirmConflicts is true. Each backup set upgrade executes inside a
// single rollback-safe SQLite transaction.
func (s *Service) ApplyPreviousImportRepair(ctx context.Context, req RepairApplyRequest) (RepairApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return RepairApplyResult{}, ErrOperationCancelled
	}

	scan, err := s.ScanPreviousImports(ctx)
	if err != nil {
		return RepairApplyResult{}, err
	}

	result := RepairApplyResult{
		SessionsAffected: []int64{},
		RetiredOldJobIDs: []int64{},
		Outcomes:         []RepairedSetOutcome{},
		Warnings:         []Warning{},
	}

	byID := make(map[int64]RepairCandidate, len(scan.Records))
	for _, rec := range scan.Records {
		byID[rec.RestorePointID] = rec
	}

	var selected []RepairCandidate
	if len(req.RecordIDs) > 0 {
		seen := make(map[int64]struct{}, len(req.RecordIDs))
		for _, id := range req.RecordIDs {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			rec, ok := byID[id]
			if !ok {
				return RepairApplyResult{}, fmt.Errorf("%w: restore point %d is not a previous AppData Backup import record", ErrInvalidInput, id)
			}
			selected = append(selected, rec)
		}
	} else {
		selected = scan.Records
	}

	// Partition selected records by status and group eligible ones by sourceRoot -> setName.
	type setGroup struct {
		setName string
		records []RepairCandidate
	}
	type rootGroup struct {
		sourceRoot string
		sets       map[string]*setGroup
		setOrder   []string
	}
	roots := make(map[string]*rootGroup)
	var rootOrder []string

	for _, rec := range selected {
		switch rec.Status {
		case RepairStatusAlreadyRepaired:
			result.AlreadyRepaired++
		case RepairStatusAmbiguous:
			result.SkippedAmbiguous++
			result.Warnings = append(result.Warnings, rec.Warnings...)
		case RepairStatusEligible:
			rg, ok := roots[rec.SourceRoot]
			if !ok {
				rg = &rootGroup{
					sourceRoot: rec.SourceRoot,
					sets:       make(map[string]*setGroup),
				}
				roots[rec.SourceRoot] = rg
				rootOrder = append(rootOrder, rec.SourceRoot)
			}
			sg, ok := rg.sets[rec.SetName]
			if !ok {
				sg = &setGroup{setName: rec.SetName}
				rg.sets[rec.SetName] = sg
				rg.setOrder = append(rg.setOrder, rec.SetName)
			}
			sg.records = append(sg.records, rec)
		}
	}

	if len(rootOrder) == 0 {
		return result, nil
	}

	sort.Strings(rootOrder)
	existingByRoot, err := s.indexExistingSessionsByRoot(ctx)
	if err != nil {
		return RepairApplyResult{}, err
	}
	detectedByRoot := s.indexDetectedConfigsByRoot(ctx)

	// Phase 1: Pre-check naming collisions for any new Legacy History Job /
	// read-only Storage Destination BEFORE mutating any database state.
	type plannedRoot struct {
		rg              *rootGroup
		existingMatch   *existingSessionMatch
		detectedMatch   *detectedConfigMatch
		reuseLegacyJob  bool
		legacyJobName   string
		storageDestName string
	}

	plans := make([]plannedRoot, 0, len(rootOrder))
	conflicts := make([]ImportConflict, 0)
	plannedJobNames := make(map[string]struct{})
	plannedDestNames := make(map[string]struct{})

	for _, root := range rootOrder {
		rg := roots[root]
		sort.Strings(rg.setOrder)
		pr := plannedRoot{rg: rg}

		var proposedJobName string
		var schedKey = "main"
		var sessionIDHint int64

		if m, ok := existingByRoot[root]; ok {
			mc := m
			pr.existingMatch = &mc
			schedKey = m.schedule.ScheduleKey
			sessionIDHint = m.session.ID
			proposedJobName = strings.TrimSpace(m.schedule.ProposedLegacyJobName)
			if m.schedule.LegacyJobID != 0 {
				if j, jErr := s.db.GetJobContext(ctx, m.schedule.LegacyJobID); jErr == nil && j.IsLegacyHistory() && j.MigrationSessionID == m.session.ID {
					pr.reuseLegacyJob = true
					pr.legacyJobName = j.Name
				}
			}
		} else if dm, ok := detectedByRoot[root]; ok {
			dmc := dm
			pr.detectedMatch = &dmc
			schedKey = dm.schedule.ScheduleKey
			if dm.schedule.Label != "" && dm.schedule.ScheduleKey != "main" {
				proposedJobName = fmt.Sprintf("AppData Backup - %s (Legacy)", dm.schedule.Label)
			}
		}

		if !pr.reuseLegacyJob {
			if proposedJobName == "" {
				proposedJobName = "AppData Backup (Legacy)"
			}
			destName := fmt.Sprintf("%s Source", proposedJobName)

			resolvedJobName, jobConflict, err := s.resolveJobName(ctx, sessionIDHint, schedKey, proposedJobName, plannedJobNames, req.ConfirmConflicts)
			if err != nil {
				return RepairApplyResult{}, err
			}
			if jobConflict != nil {
				conflicts = append(conflicts, *jobConflict)
			}
			plannedJobNames[resolvedJobName] = struct{}{}
			pr.legacyJobName = resolvedJobName

			resolvedDestName, destConflict, err := s.resolveStorageName(ctx, sessionIDHint, schedKey, destName, plannedDestNames, req.ConfirmConflicts)
			if err != nil {
				return RepairApplyResult{}, err
			}
			if destConflict != nil {
				conflicts = append(conflicts, *destConflict)
			}
			plannedDestNames[resolvedDestName] = struct{}{}
			pr.storageDestName = resolvedDestName
		}

		plans = append(plans, pr)
	}

	if len(conflicts) > 0 {
		result.Conflicts = conflicts
		for _, c := range conflicts {
			result.Warnings = append(result.Warnings, Warning{
				Code:     "repair_name_conflict",
				Severity: WarningSeverityWarning,
				Message:  c.Reason,
				Subject:  c.ProposedName,
			})
		}
		return result, ErrImportConflict
	}

	// Phase 2: Ensure Migration Session + Legacy History Job exist for each root,
	// then atomically upgrade each ab_* set inside its own SQLite transaction.
	sessionsSeen := make(map[int64]struct{})
	retiredSeen := make(map[int64]struct{})

	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return RepairApplyResult{}, ErrOperationCancelled
		}

		sessView, scheduleKey, err := s.ensureRepairSession(ctx, plan.rg.sourceRoot, plan.existingMatch, plan.detectedMatch)
		if err != nil {
			return RepairApplyResult{}, err
		}

		sched, err := s.db.GetMigrationSchedule(ctx, sessView.ID, scheduleKey)
		if err != nil {
			return RepairApplyResult{}, fmt.Errorf("load migration schedule %q for session %d: %w", scheduleKey, sessView.ID, err)
		}

		legacyJobID, legacyJobName, err := s.ensureRepairLegacyJob(ctx, sessView.ID, sched, plan.legacyJobName, plan.storageDestName)
		if err != nil {
			return RepairApplyResult{}, err
		}

		if _, seen := sessionsSeen[sessView.ID]; !seen {
			sessionsSeen[sessView.ID] = struct{}{}
			result.SessionsAffected = append(result.SessionsAffected, sessView.ID)
		}

		// Re-fetch sets from DB after Discover/Refresh so we have current IDs and artifacts.
		dbSets, err := s.db.ListMigrationSets(ctx, sessView.ID)
		if err != nil {
			return RepairApplyResult{}, err
		}
		setByName := make(map[string]db.MigrationSet, len(dbSets))
		for _, ms := range dbSets {
			if ms.ScheduleKey == scheduleKey {
				setByName[ms.SetName] = ms
			}
		}

		for _, setName := range plan.rg.setOrder {
			if err := ctx.Err(); err != nil {
				return RepairApplyResult{}, ErrOperationCancelled
			}
			sg := plan.rg.sets[setName]
			ms, ok := setByName[setName]
			if !ok {
				result.SkippedAmbiguous += len(sg.records)
				result.Warnings = append(result.Warnings, Warning{
					Code:     "set_missing_after_inventory",
					Severity: WarningSeverityWarning,
					Message:  fmt.Sprintf("Backup set %q was not found during inventory of %q and was left untouched.", setName, plan.rg.sourceRoot),
					Subject:  setName,
				})
				continue
			}

			arts, err := s.db.ListMigrationArtifactsBySet(ctx, ms.ID)
			if err != nil {
				return RepairApplyResult{}, err
			}

			meta, setWarnings, validCount, warnCount := buildLegacyRestorePointMetadata(sessView.ID, ms, arts)
			metaBytes, err := json.Marshal(meta)
			if err != nil {
				return RepairApplyResult{}, fmt.Errorf("marshal repaired legacy metadata: %w", err)
			}

			oldRPIDs := make([]int64, 0, len(sg.records))
			touchedJobs := make([]int64, 0, len(sg.records))
			for _, rec := range sg.records {
				oldRPIDs = append(oldRPIDs, rec.RestorePointID)
				touchedJobs = append(touchedJobs, rec.JobID)
			}
			sort.Slice(oldRPIDs, func(i, j int) bool { return oldRPIDs[i] < oldRPIDs[j] })

			ts := time.Now().UTC()
			if ms.OriginalTimestamp != nil && !ms.OriginalTimestamp.IsZero() {
				ts = ms.OriginalTimestamp.UTC()
			}

			existingCanonicalID := int64(0)
			if ms.ImportedRestorePointID != 0 {
				if existingRP, rpErr := s.db.GetRestorePointContext(ctx, ms.ImportedRestorePointID); rpErr == nil && existingRP.JobID == legacyJobID {
					existingCanonicalID = existingRP.ID
				}
			}

			txRes, err := s.db.RepairLegacyRestorePointSetTx(ctx, db.RepairSetTxParams{
				SessionID:             sessView.ID,
				SetID:                 ms.ID,
				SetName:               ms.SetName,
				LegacyJobID:           legacyJobID,
				ExistingCanonicalRPID: existingCanonicalID,
				OldRestorePointIDs:    oldRPIDs,
				TouchedOldJobIDs:      touchedJobs,
				Metadata:              string(metaBytes),
				SizeBytes:             ms.SizeBytes,
				Available:             ms.Available,
				ItemsTotal:            len(arts),
				ItemsDone:             validCount,
				ItemsFailed:           warnCount,
				Timestamp:             ts,
			})
			if err != nil {
				return RepairApplyResult{}, err
			}

			for _, rjID := range txRes.RetiredOldJobIDs {
				if _, seen := retiredSeen[rjID]; !seen {
					retiredSeen[rjID] = struct{}{}
					result.RetiredOldJobIDs = append(result.RetiredOldJobIDs, rjID)
				}
			}

			result.RepairedSets++
			result.RepairedRecords += len(oldRPIDs)
			result.Warnings = append(result.Warnings, setWarnings...)
			result.Outcomes = append(result.Outcomes, RepairedSetOutcome{
				SessionID:                 sessView.ID,
				ScheduleKey:               scheduleKey,
				SourceRoot:                plan.rg.sourceRoot,
				SourceIdentity:            sessView.SourceIdentity,
				SetID:                     ms.ID,
				SetName:                   ms.SetName,
				LegacyJobID:               legacyJobID,
				LegacyJobName:             legacyJobName,
				ProductionJobID:           sched.ProductionJobID,
				ProposedProductionJobName: sched.ProposedProductionJobName,
				RestorePointID:            txRes.CanonicalRestorePointID,
				UpgradedRecordIDs:         oldRPIDs,
				ConsolidatedCount:         txRes.ConsolidatedCount,
				ReusedCanonical:           txRes.ReusedCanonical,
				ArtifactCount:             len(arts),
				Warnings:                  nonNilWarnings(setWarnings),
			})
		}

		// Refresh persisted summary counts for the session.
		dbSess, err := s.db.GetMigrationSession(ctx, sessView.ID)
		if err != nil {
			return RepairApplyResult{}, err
		}
		if _, err := s.refreshSessionSummary(ctx, dbSess); err != nil {
			return RepairApplyResult{}, err
		}
	}

	sort.Slice(result.SessionsAffected, func(i, j int) bool { return result.SessionsAffected[i] < result.SessionsAffected[j] })
	sort.Slice(result.RetiredOldJobIDs, func(i, j int) bool { return result.RetiredOldJobIDs[i] < result.RetiredOldJobIDs[j] })
	return result, nil
}

func (s *Service) classifyOldAppdataRP(
	ctx context.Context,
	job db.Job,
	rp db.RestorePoint,
	dest db.StorageDestination,
	hasDest bool,
	jobIsMixed bool,
	existingByRoot map[string]existingSessionMatch,
	detectedByRoot map[string]detectedConfigMatch,
) RepairCandidate {
	destName := ""
	if hasDest {
		destName = dest.Name
	}
	cand := RepairCandidate{
		RestorePointID:  rp.ID,
		JobID:           job.ID,
		JobName:         job.Name,
		StorageDestID:   job.StorageDestID,
		StorageDestName: destName,
		StoragePath:     rp.StoragePath,
		Warnings:        []Warning{},
	}

	markAmbiguous := func(code, msg string) RepairCandidate {
		cand.Status = RepairStatusAmbiguous
		cand.Reason = msg
		cand.Warnings = append(cand.Warnings, Warning{
			Code:     code,
			Severity: WarningSeverityWarning,
			Message:  msg,
			Subject:  rp.StoragePath,
		})
		return cand
	}

	subPrefix, setName, fileName, ok := parseOldAppdataStoragePath(rp.StoragePath)
	if !ok {
		return markAmbiguous("unrecognized_storage_path",
			fmt.Sprintf("Restore point #%d (%q) is tagged as AppData Backup but does not match an ab_YYYYMMDD_HHMMSS archive path; left untouched for manual review.", rp.ID, rp.StoragePath))
	}
	cand.SetName = setName
	cand.ArtifactName = fileName

	if !hasDest {
		return markAmbiguous("destination_missing",
			fmt.Sprintf("Storage destination #%d for job %q no longer exists; restore point #%d cannot be verified and was left untouched.", job.StorageDestID, job.Name, rp.ID))
	}
	if dest.Type != "local" {
		return markAmbiguous("remote_destination_unsupported",
			fmt.Sprintf("Storage destination %q (%s) is remote; guided AppData Backup repair only supports local paths, so restore point #%d was left untouched.", dest.Name, dest.Type, rp.ID))
	}

	destPath, ok := extractLocalDestPath(dest.Config)
	if !ok {
		return markAmbiguous("invalid_destination_path",
			fmt.Sprintf("Storage destination %q does not have a valid local path; restore point #%d was left untouched.", dest.Name, rp.ID))
	}

	sourceRoot := destPath
	if subPrefix != "" {
		joined, err := safepath.JoinUnderBase(destPath, subPrefix, false)
		if err != nil {
			return markAmbiguous("invalid_subpath",
				fmt.Sprintf("Subfolder %q in restore point #%d failed path validation; left untouched.", subPrefix, rp.ID))
		}
		sourceRoot = filepath.Clean(joined)
	}
	cand.SourceRoot = sourceRoot

	// Check mixed/shared Vault job before touching anything.
	if jobIsMixed {
		return markAmbiguous("mixed_production_job",
			fmt.Sprintf("Job %q contains native Vault backups, non-imported runs, or active schedules alongside old AppData Backup restore point #%d; left untouched for manual review.", job.Name, rp.ID))
	}

	// Verify source directory, set directory, and archive file exist on disk (no symlinks).
	srcInfo, err := os.Lstat(sourceRoot)
	if err != nil || srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return markAmbiguous("source_dir_missing",
			fmt.Sprintf("Source directory %q is missing or unreadable on disk; restore point #%d cannot be verified and was left untouched.", sourceRoot, rp.ID))
	}
	setPath := filepath.Join(sourceRoot, setName)
	setInfo, err := os.Lstat(setPath)
	if err != nil || setInfo.Mode()&os.ModeSymlink != 0 || !setInfo.IsDir() {
		return markAmbiguous("set_dir_missing",
			fmt.Sprintf("Backup set directory %q is missing on disk; restore point #%d cannot be verified and was left untouched.", setName, rp.ID))
	}
	archivePath := filepath.Join(setPath, fileName)
	archInfo, err := os.Lstat(archivePath)
	if err != nil || archInfo.Mode()&os.ModeSymlink != 0 || archInfo.IsDir() {
		return markAmbiguous("archive_file_missing",
			fmt.Sprintf("Archive file %q inside %q is missing on disk; restore point #%d cannot be verified and was left untouched.", fileName, setName, rp.ID))
	}

	// Count artifacts inside setPath for preview.
	if entries, err := os.ReadDir(setPath); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				cand.ArtifactCount++
			}
		}
	}

	// Resolve stable Migration Session, Legacy History Job, and Production Job identities.
	if m, found := existingByRoot[sourceRoot]; found {
		// Verify no conflicting set path exists in that session for this set name.
		sets, sErr := s.db.ListMigrationSets(ctx, m.session.ID)
		if sErr == nil {
			for _, ms := range sets {
				if ms.SetName == setName && filepath.Clean(ms.SetPath) != filepath.Clean(setPath) {
					return markAmbiguous("conflicting_source_path",
						fmt.Sprintf("Migration Session #%d already tracks set %q at a different path; restore point #%d was left untouched.", m.session.ID, setName, rp.ID))
				}
			}
		}
		cand.SessionID = m.session.ID
		cand.SourceIdentity = m.session.SourceIdentity
		cand.LegacyJobID = m.schedule.LegacyJobID
		cand.ProductionJobID = m.schedule.ProductionJobID
		cand.ProposedLegacyJobName = m.schedule.ProposedLegacyJobName
		cand.ProposedProductionJobName = m.schedule.ProposedProductionJobName
	} else if dm, found := detectedByRoot[sourceRoot]; found {
		cand.SourceIdentity = ComputeSourceIdentity(dm.sourceKind, dm.configPath, []string{sourceRoot})
		if dm.schedule.ScheduleKey == "main" || strings.TrimSpace(dm.schedule.Label) == "" {
			cand.ProposedLegacyJobName = "AppData Backup (Legacy)"
			cand.ProposedProductionJobName = "AppData Backup (Production)"
		} else {
			cand.ProposedLegacyJobName = fmt.Sprintf("AppData Backup - %s (Legacy)", dm.schedule.Label)
			cand.ProposedProductionJobName = fmt.Sprintf("AppData Backup - %s (Production)", dm.schedule.Label)
		}
	} else {
		cand.SourceIdentity = ComputeSourceIdentity(SourceKindManual, "", []string{sourceRoot})
		cand.ProposedLegacyJobName = "AppData Backup (Legacy)"
		cand.ProposedProductionJobName = "AppData Backup (Production)"
	}

	cand.Status = RepairStatusEligible
	cand.Reason = "Verified on disk and ready to upgrade into a read-only Legacy History Job."
	return cand
}

func (s *Service) ensureRepairSession(
	ctx context.Context,
	sourceRoot string,
	existing *existingSessionMatch,
	detected *detectedConfigMatch,
) (SessionView, string, error) {
	if existing != nil {
		view, err := s.RefreshSession(ctx, existing.session.ID)
		if err != nil {
			return SessionView{}, "", fmt.Errorf("refresh existing migration session %d: %w", existing.session.ID, err)
		}
		return view, existing.schedule.ScheduleKey, nil
	}
	if detected != nil {
		view, err := s.Discover(ctx, DiscoverRequest{
			Mode:       "manual",
			ConfigPath: detected.configPath,
		})
		if err != nil {
			return SessionView{}, "", fmt.Errorf("discover config-backed migration session: %w", err)
		}
		for _, sc := range view.Schedules {
			if cleanOptionalPath(sc.SourceRoot) == cleanOptionalPath(sourceRoot) {
				return view, sc.ScheduleKey, nil
			}
		}
		if len(view.Schedules) > 0 {
			return view, view.Schedules[0].ScheduleKey, nil
		}
	}
	view, err := s.Discover(ctx, DiscoverRequest{
		Mode:       "manual",
		SourcePath: sourceRoot,
	})
	if err != nil {
		return SessionView{}, "", fmt.Errorf("discover manual migration session for %q: %w", sourceRoot, err)
	}
	return view, "main", nil
}

func (s *Service) ensureRepairLegacyJob(
	ctx context.Context,
	sessionID int64,
	sched db.MigrationSchedule,
	jobName, destName string,
) (int64, string, error) {
	if sched.LegacyJobID != 0 {
		existingJob, err := s.db.GetJobContext(ctx, sched.LegacyJobID)
		if err == nil && existingJob.IsLegacyHistory() && existingJob.MigrationSessionID == sessionID {
			return existingJob.ID, existingJob.Name, nil
		}
	}

	if strings.TrimSpace(jobName) == "" {
		jobName = strings.TrimSpace(sched.ProposedLegacyJobName)
		if jobName == "" {
			jobName = "AppData Backup (Legacy)"
		}
	}
	if strings.TrimSpace(destName) == "" {
		destName = fmt.Sprintf("%s Source", jobName)
	}

	cfgBytes, err := json.Marshal(map[string]string{
		"path": sched.SourceRoot,
	})
	if err != nil {
		return 0, "", fmt.Errorf("marshal legacy storage config: %w", err)
	}

	destID, err := s.db.CreateStorageDestination(db.StorageDestination{
		Name:            destName,
		Type:            "local",
		Config:          string(cfgBytes),
		DedupEnabled:    false,
		ReadOnly:        true,
		MigrationSource: SourceKindAppdataBackup,
	})
	if err != nil {
		return 0, "", fmt.Errorf("create read-only legacy storage destination: %w", err)
	}

	desc := fmt.Sprintf("Read-only imported AppData Backup legacy history (%s)", sched.Label)
	if strings.TrimSpace(sched.Label) == "" {
		desc = fmt.Sprintf("Read-only imported AppData Backup legacy history (%s)", sched.ScheduleKey)
	}
	jobID, err := s.db.CreateJob(db.Job{
		Name:               jobName,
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
		return 0, "", fmt.Errorf("create legacy history job: %w", err)
	}

	if err := s.db.UpdateMigrationScheduleLegacyJob(ctx, sessionID, sched.ScheduleKey, jobID, jobName); err != nil {
		return 0, "", err
	}
	return jobID, jobName, nil
}

func (s *Service) indexExistingSessionsByRoot(ctx context.Context) (map[string]existingSessionMatch, error) {
	out := make(map[string]existingSessionMatch)
	sessions, err := s.db.ListMigrationSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list migration sessions: %w", err)
	}
	for _, sess := range sessions {
		if sess.Status == SessionStatusCancelled {
			continue
		}
		schedules, err := s.db.ListMigrationSchedules(ctx, sess.ID)
		if err != nil {
			return nil, fmt.Errorf("list schedules for session %d: %w", sess.ID, err)
		}
		for _, sc := range schedules {
			root := cleanOptionalPath(sc.SourceRoot)
			if root == "" {
				continue
			}
			if _, exists := out[root]; !exists {
				out[root] = existingSessionMatch{session: sess, schedule: sc}
			}
		}
	}
	return out, nil
}

func (s *Service) indexDetectedConfigsByRoot(ctx context.Context) map[string]detectedConfigMatch {
	out := make(map[string]detectedConfigMatch)
	for _, cand := range s.candidates {
		if ctx.Err() != nil {
			break
		}
		if _, err := os.Lstat(cand.ConfigPath); err != nil {
			continue
		}
		parsed, err := ParseConfigFile(cand.ConfigPath)
		if err != nil {
			continue
		}
		for _, sc := range parsed.Schedules {
			root := cleanOptionalPath(sc.Destination)
			if root == "" {
				continue
			}
			if _, exists := out[root]; !exists {
				out[root] = detectedConfigMatch{
					sourceKind: cand.SourceKind,
					configPath: filepath.Clean(cand.ConfigPath),
					schedule:   sc,
				}
			}
		}
	}
	return out
}

func isAlreadyRepairedAppdataRP(rp db.RestorePoint, job db.Job) bool {
	if rp.LegacySource == SourceKindAppdataBackup {
		return true
	}
	if rp.LegacySetID > 0 && job.IsLegacyHistory() {
		return true
	}
	return false
}

func isOldAppdataRestorePoint(rp db.RestorePoint) bool {
	if rp.IsLegacy() {
		return false
	}
	if rp.Metadata != "" {
		var meta map[string]any
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err == nil {
			if src, _ := meta["source"].(string); strings.EqualFold(strings.TrimSpace(src), SourceKindAppdataBackup) {
				return true
			}
		}
	}
	_, _, _, ok := parseOldAppdataStoragePath(rp.StoragePath)
	return ok
}

// parseOldAppdataStoragePath parses a storage_path produced by the old
// ScanAppdataBackups/ImportBackups path, e.g.:
//   - "ab_20260304_040001/plex.tar.gz"
//   - "sub/dir/ab_20260304_040001-failed/tower-flash-backup-2026.zip"
//
// It returns (subPrefix, setName, fileName, true) if the path matches an
// AppData Backup archive file inside an ab_YYYYMMDD_HHMMSS[-failed] directory.
func parseOldAppdataStoragePath(storagePath string) (subPrefix, setName, fileName string, ok bool) {
	cleaned := strings.TrimSpace(strings.ReplaceAll(storagePath, `\`, "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || strings.Contains(cleaned, "..") {
		return "", "", "", false
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) < 2 {
		return "", "", "", false
	}
	fileName = parts[len(parts)-1]
	setName = parts[len(parts)-2]
	if !setDirPattern.MatchString(setName) {
		return "", "", "", false
	}
	lower := strings.ToLower(fileName)
	if !strings.HasSuffix(lower, ".tar.gz") &&
		!strings.HasSuffix(lower, ".tar.zst") &&
		!strings.HasSuffix(lower, ".tar") &&
		!strings.HasSuffix(lower, ".zip") {
		return "", "", "", false
	}
	if len(parts) > 2 {
		subPrefix = path.Join(parts[:len(parts)-2]...)
	}
	return subPrefix, setName, fileName, true
}

func extractLocalDestPath(configJSON string) (string, bool) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return "", false
	}
	raw, _ := cfg["path"].(string)
	cleaned, err := ValidateLocalPath(raw)
	if err != nil {
		return "", false
	}
	return cleaned, true
}
