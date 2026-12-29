package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// ContainerInfo describes a currently installed Docker container on the host.
type ContainerInfo struct {
	Name         string
	ID           string
	Image        string
	State        string
	MountSources []string
}

// ContainerLister lists currently installed Docker containers for matching
// AppData Backup selections and detecting Stale Items.
type ContainerLister interface {
	ListContainers(ctx context.Context) ([]ContainerInfo, error)
}

// ReviewView is a hydrated manual settings review item inside SessionView.
type ReviewView struct {
	ID          int64      `json:"id"`
	SessionID   int64      `json:"session_id"`
	ScheduleKey string     `json:"schedule_key"`
	ReviewKey   string     `json:"review_key"`
	Category    string     `json:"category"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Resolution  string     `json:"resolution"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
}

// ReconstructRequest specifies user-confirmed names and destination settings
// for reconstructing Production Jobs from a Migration Session.
type ReconstructRequest struct {
	Schedules []ReconstructScheduleInput `json:"schedules,omitempty"`
}

// ReconstructScheduleInput configures the future Vault Job and Storage
// Destination (or existing Job target) for one schedule.
type ReconstructScheduleInput struct {
	ScheduleKey              string    `json:"schedule_key"`
	Mode                     string    `json:"mode,omitempty"`
	TargetJobID              int64     `json:"target_job_id,omitempty"`
	IncludeMissingContainers *bool     `json:"include_missing_containers,omitempty"`
	SelectedItemKeys         *[]string `json:"selected_item_keys,omitempty"`
	ProductionJobName        string    `json:"production_job_name,omitempty"`
	DestinationID            int64     `json:"destination_id,omitempty"`
	DestinationName          string    `json:"destination_name,omitempty"`
	DestinationType          string    `json:"destination_type,omitempty"`
	DestinationPath          string    `json:"destination_path,omitempty"`
	DestinationConfig        string    `json:"destination_config,omitempty"`
}

// ReconstructConflict describes a naming or destination collision that must be
// resolved by the user before reconstructing a Production Job.
type ReconstructConflict struct {
	ScheduleKey  string `json:"schedule_key"`
	Field        string `json:"field"`
	ProposedName string `json:"proposed_name,omitempty"`
	Reason       string `json:"reason"`
}

// ConflictError wraps ErrConflict with structured per-schedule conflicts.
type ConflictError struct {
	Conflicts []ReconstructConflict
}

func (e *ConflictError) Error() string {
	if len(e.Conflicts) == 0 {
		return ErrConflict.Error()
	}
	return fmt.Sprintf("%s: %s", ErrConflict.Error(), e.Conflicts[0].Reason)
}

func (e *ConflictError) Unwrap() error { return ErrConflict }

// TranslatedScheduleResult summarizes the reconstructed or updated Vault Job for one schedule.
type TranslatedScheduleResult struct {
	ScheduleKey           string            `json:"schedule_key"`
	Mode                  string            `json:"mode,omitempty"`
	ProductionJobID       int64             `json:"production_job_id"`
	ProductionJobName     string            `json:"production_job_name"`
	ProductionDestID      int64             `json:"production_dest_id"`
	ProductionDestName    string            `json:"production_dest_name"`
	ScheduleCron          string            `json:"schedule_cron"`
	Compression           string            `json:"compression"`
	ContainerMode         string            `json:"container_mode"`
	VerifyBackup          bool              `json:"verify_backup"`
	RetentionSummary      string            `json:"retention_summary"`
	ContainerCount        int               `json:"container_count"`
	AddedItemCount        int               `json:"added_item_count,omitempty"`
	SkippedDuplicateCount int               `json:"skipped_duplicate_count,omitempty"`
	StaleItems            []string          `json:"stale_items"`
	ReviewCount           int               `json:"review_count"`
	ScheduleLocked        bool              `json:"schedule_locked"`
	Notes                 []TranslationNote `json:"notes,omitempty"`
}

// ReconstructResult is returned by POST /api/v1/migrations/appdata/sessions/{id}/reconstruct.
type ReconstructResult struct {
	Session   SessionView                `json:"session"`
	Schedules []TranslatedScheduleResult `json:"schedules"`
}

// ResolveReviewRequest is the JSON body for POST /api/v1/migrations/appdata/sessions/{id}/reviews/{reviewId}.
type ResolveReviewRequest struct {
	Resolution string `json:"resolution"`
	Note       string `json:"note,omitempty"`
}

type plannedSchedule struct {
	dbSched          db.MigrationSchedule
	summary          ScheduleSettingsSummary
	mode             string
	includeMissing   *bool
	selectedItemKeys *[]string
	targetJob        db.Job
	jobName          string
	destID           int64
	destName         string
	destType         string
	destCfg          string
	destPath         string
	reuseDest        bool
	updateDest       bool
	translated       translatedSchedule
}

// ReconstructProductionJobs translates each schedule in a Migration Session into a
// disabled, schedule-unlocked standard Vault Job backed by a Vault-owned writable Destination,
// preserving Stale Items and persisting explicit review items for every unmatched behavior.
func (s *Service) ReconstructProductionJobs(ctx context.Context, sessionID int64, req ReconstructRequest) (ReconstructResult, error) {
	if err := ctx.Err(); err != nil {
		return ReconstructResult{}, ErrOperationCancelled
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ReconstructResult{}, ErrNotFound
		}
		return ReconstructResult{}, err
	}

	dbSchedules, err := s.db.ListMigrationSchedules(ctx, sessionID)
	if err != nil {
		return ReconstructResult{}, err
	}
	if len(dbSchedules) == 0 {
		return ReconstructResult{}, fmt.Errorf("%w: migration session has no discovered schedules", ErrInvalidInput)
	}

	inputsByKey := make(map[string]ReconstructScheduleInput, len(req.Schedules))
	for _, in := range req.Schedules {
		key := strings.TrimSpace(in.ScheduleKey)
		if key != "" {
			inputsByKey[key] = in
		}
	}

	existingJobs, err := s.db.ListJobsContext(ctx)
	if err != nil {
		return ReconstructResult{}, fmt.Errorf("list existing jobs: %w", err)
	}
	jobsByName := make(map[string]db.Job, len(existingJobs))
	jobsByID := make(map[int64]db.Job, len(existingJobs))
	jobsByDestID := make(map[int64][]int64)
	for _, j := range existingJobs {
		jobsByName[strings.ToLower(strings.TrimSpace(j.Name))] = j
		jobsByID[j.ID] = j
		if j.StorageDestID != 0 {
			jobsByDestID[j.StorageDestID] = append(jobsByDestID[j.StorageDestID], j.ID)
		}
	}

	existingDests, err := s.db.ListStorageDestinations()
	if err != nil {
		return ReconstructResult{}, fmt.Errorf("list existing destinations: %w", err)
	}
	destsByName := make(map[string]db.StorageDestination, len(existingDests))
	destsByID := make(map[int64]db.StorageDestination, len(existingDests))
	for _, d := range existingDests {
		destsByName[strings.ToLower(strings.TrimSpace(d.Name))] = d
		destsByID[d.ID] = d
	}

	legacyRoots := make([]string, 0, len(dbSchedules))
	for _, sc := range dbSchedules {
		if root := strings.TrimSpace(sc.SourceRoot); root != "" {
			legacyRoots = append(legacyRoots, filepath.Clean(root))
		}
	}

	hasConfig := strings.TrimSpace(sess.ConfigPath) != ""
	var inferredBySched map[string][]string
	if !hasConfig {
		dbSets, err := s.db.ListMigrationSets(ctx, sessionID)
		if err != nil {
			return ReconstructResult{}, fmt.Errorf("list migration sets: %w", err)
		}
		dbArtifacts, err := s.db.ListMigrationArtifactsBySession(ctx, sessionID)
		if err != nil {
			return ReconstructResult{}, fmt.Errorf("list migration artifacts: %w", err)
		}
		inferredBySched = inferredContainersBySchedule(dbSets, dbArtifacts)
	}

	// Phase 1: Plan & check all conflicts BEFORE mutating anything.
	var (
		plans          = make([]plannedSchedule, 0, len(dbSchedules))
		conflicts      []ReconstructConflict
		claimedJobName = make(map[string]string) // lower name -> schedule_key
		claimedDstName = make(map[string]string) // lower name -> destPath
	)

	for _, sc := range dbSchedules {
		var summary ScheduleSettingsSummary
		if err := json.Unmarshal([]byte(sc.SettingsSummaryJSON), &summary); err != nil || summary.ScheduleKey == "" {
			summary = ScheduleSettingsSummary{
				ScheduleKey: sc.ScheduleKey,
				Label:       sc.Label,
				Destination: sc.SourceRoot,
			}
		}
		summary = effectiveScheduleSummary(summary, hasConfig, inferredBySched[sc.ScheduleKey])

		in := inputsByKey[sc.ScheduleKey]
		mode := strings.ToLower(strings.TrimSpace(in.Mode))
		if mode == "" {
			mode = ReconstructModeCreateNew
		}
		switch mode {
		case ReconstructModeCreateNew, ReconstructModeAppendExisting, ReconstructModeSkip:
		default:
			return ReconstructResult{}, fmt.Errorf("%w: unsupported mode %q for schedule %q (must be create_new, append_existing, or skip)", ErrInvalidInput, in.Mode, sc.ScheduleKey)
		}

		if mode == ReconstructModeSkip {
			plans = append(plans, plannedSchedule{
				dbSched:        sc,
				summary:        summary,
				mode:           mode,
				includeMissing: in.IncludeMissingContainers,
			})
			continue
		}

		if mode == ReconstructModeAppendExisting {
			if in.TargetJobID <= 0 {
				return ReconstructResult{}, fmt.Errorf("%w: target_job_id is required when mode is append_existing for schedule %q", ErrInvalidInput, sc.ScheduleKey)
			}
			var targetJobPtr *db.Job
			if j, exists := jobsByID[in.TargetJobID]; exists {
				targetJobPtr = &j
			}
			var targetDestPtr *db.StorageDestination
			if targetJobPtr != nil && targetJobPtr.StorageDestID != 0 {
				if d, ok := destsByID[targetJobPtr.StorageDestID]; ok {
					targetDestPtr = &d
				}
			}
			if err := validateAppendTarget(targetJobPtr, in.TargetJobID, targetDestPtr); err != nil {
				return ReconstructResult{}, err
			}
			var targetDestName, targetDestType, targetDestCfg, targetDestPath string
			if targetDestPtr != nil {
				targetDestName = targetDestPtr.Name
				targetDestType = targetDestPtr.Type
				targetDestCfg = targetDestPtr.Config
				if targetDestPtr.Type == "local" {
					targetDestPath = parseLocalDestPath(targetDestPtr.Config)
				}
			}
			plans = append(plans, plannedSchedule{
				dbSched:          sc,
				summary:          summary,
				mode:             mode,
				includeMissing:   in.IncludeMissingContainers,
				selectedItemKeys: in.SelectedItemKeys,
				targetJob:        *targetJobPtr,
				jobName:          targetJobPtr.Name,
				destID:           targetJobPtr.StorageDestID,
				destName:         targetDestName,
				destType:         targetDestType,
				destCfg:          targetDestCfg,
				destPath:         targetDestPath,
			})
			continue
		}

		jobName := strings.TrimSpace(in.ProductionJobName)
		if jobName == "" {
			jobName = strings.TrimSpace(sc.ProposedProductionJobName)
		}
		if jobName == "" {
			jobName = defaultProductionJobName(sc.ScheduleKey)
		}

		// Check Job name collision against existing Vault Jobs (never rename/overwrite existing Jobs).
		lowerJob := strings.ToLower(jobName)
		if existing, exists := jobsByName[lowerJob]; exists {
			isOwnProdJob := sc.ProductionJobID != 0 && existing.ID == sc.ProductionJobID && existing.MigrationSessionID == sessionID
			if !isOwnProdJob {
				conflicts = append(conflicts, ReconstructConflict{
					ScheduleKey:  sc.ScheduleKey,
					Field:        "production_job_name",
					ProposedName: jobName,
					Reason:       fmt.Sprintf("a Vault Job named %q already exists; choose a different Job name", jobName),
				})
			}
		}
		if prevKey, dup := claimedJobName[lowerJob]; dup {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "production_job_name",
				ProposedName: jobName,
				Reason:       fmt.Sprintf("Job name %q duplicates schedule %q; each schedule requires a unique Job name", jobName, prevKey),
			})
		} else {
			claimedJobName[lowerJob] = sc.ScheduleKey
		}

		plan := plannedSchedule{
			dbSched:          sc,
			summary:          summary,
			mode:             mode,
			includeMissing:   in.IncludeMissingContainers,
			selectedItemKeys: in.SelectedItemKeys,
			jobName:          jobName,
		}

		// Resolve Destination (existing writable Vault destination or new Vault-owned destination).
		switch {
		case in.DestinationID < 0:
			return ReconstructResult{}, fmt.Errorf("%w: destination_id must be positive for schedule %q", ErrInvalidInput, sc.ScheduleKey)

		case in.DestinationID > 0:
			dest, ok := destsByID[in.DestinationID]
			if !ok {
				conflicts = append(conflicts, ReconstructConflict{
					ScheduleKey: sc.ScheduleKey,
					Field:       "destination_id",
					Reason:      fmt.Sprintf("storage destination %d was not found", in.DestinationID),
				})
			} else if dest.IsReadOnlyLegacy() {
				conflicts = append(conflicts, ReconstructConflict{
					ScheduleKey:  sc.ScheduleKey,
					Field:        "destination_id",
					ProposedName: dest.Name,
					Reason:       fmt.Sprintf("destination %q is a read-only imported AppData Backup source and cannot be used for a Vault Job", dest.Name),
				})
			} else if dest.Type == "local" && localDestOverlapsLegacy(dest.Config, legacyRoots) {
				conflicts = append(conflicts, ReconstructConflict{
					ScheduleKey:  sc.ScheduleKey,
					Field:        "destination_id",
					ProposedName: dest.Name,
					Reason:       fmt.Sprintf("destination %q points to or overlaps the imported AppData Backup source directory", dest.Name),
				})
			} else {
				plan.destID = dest.ID
				plan.destName = dest.Name
				plan.destType = dest.Type
				plan.destCfg = dest.Config
				if dest.Type == "local" {
					plan.destPath = parseLocalDestPath(dest.Config)
				}
				plan.reuseDest = true
			}

		case sc.ProductionDestID != 0 && strings.TrimSpace(in.DestinationName) == "" && strings.TrimSpace(in.DestinationPath) == "" && strings.TrimSpace(in.DestinationConfig) == "":
			if dest, ok := destsByID[sc.ProductionDestID]; ok && !dest.IsReadOnlyLegacy() && (dest.Type != "local" || !localDestOverlapsLegacy(dest.Config, legacyRoots)) {
				plan.destID = dest.ID
				plan.destName = dest.Name
				plan.destType = dest.Type
				plan.destCfg = dest.Config
				if dest.Type == "local" {
					plan.destPath = parseLocalDestPath(dest.Config)
				}
				plan.reuseDest = true
			} else {
				return ReconstructResult{}, fmt.Errorf("%w: select a writable storage destination or provide explicit destination configuration for schedule %q", ErrInvalidInput, sc.ScheduleKey)
			}

		default:
			var planErr error
			plan, conflicts, planErr = planNewDestination(plan, sc, in, destsByName, jobsByDestID, claimedDstName, legacyRoots, conflicts)
			if planErr != nil {
				return ReconstructResult{}, planErr
			}
		}

		plans = append(plans, plan)
	}

	if len(conflicts) > 0 {
		return ReconstructResult{}, &ConflictError{Conflicts: conflicts}
	}

	// Phase 2: Query currently installed Docker containers (if lister configured).
	liveContainers := make(map[string]ContainerInfo)
	var liveList []ContainerInfo
	containerListerFailed := false
	if s.containers != nil {
		listed, listErr := s.containers.ListContainers(ctx)
		if listErr != nil {
			containerListerFailed = true
		} else {
			liveList = listed
			for _, c := range listed {
				name := strings.TrimSpace(c.Name)
				if name != "" {
					liveContainers[name] = c
				}
			}
		}
	}

	// Phase 2.5: Pre-validate and translate all non-skipped schedules BEFORE
	// creating or mutating any Destinations or Jobs so a validation error on a
	// later schedule never leaves an earlier schedule partially committed.
	// Track reserved items per target Job when multiple schedules append to the
	// same Job so colliding folder basenames across schedules are disambiguated
	// instead of silently skipped during Phase 3.
	reservedAppendItems := make(map[int64][]db.JobItem)
	for i := range plans {
		if err := ctx.Err(); err != nil {
			return ReconstructResult{}, ErrOperationCancelled
		}
		plan := &plans[i]
		if plan.mode == ReconstructModeSkip {
			continue
		}
		if plan.mode == ReconstructModeAppendExisting {
			existingItems, ok := reservedAppendItems[plan.targetJob.ID]
			if !ok {
				var err error
				existingItems, err = s.db.GetJobItemsContext(ctx, plan.targetJob.ID)
				if err != nil {
					return ReconstructResult{}, fmt.Errorf("read target job %d items: %w", plan.targetJob.ID, err)
				}
				reservedAppendItems[plan.targetJob.ID] = existingItems
			}
			existingItemNames := make(map[string]struct{}, len(existingItems))
			for _, it := range existingItems {
				if plan.summary.FlashBackup && isFlashFolderItem(it) {
					continue
				}
				if name := strings.ToLower(strings.TrimSpace(it.ItemName)); name != "" {
					existingItemNames[name] = struct{}{}
				}
			}
			includeMissing := false
			if plan.includeMissing != nil {
				includeMissing = *plan.includeMissing
			}
			translated, selErr := translateSchedule(plan.summary, legacyRoots, plan.destPath, existingItemNames, liveContainers, liveList, containerListerFailed, includeMissing, plan.selectedItemKeys)
			if selErr != nil {
				return ReconstructResult{}, selErr
			}
			reservedAppendItems[plan.targetJob.ID] = append(reservedAppendItems[plan.targetJob.ID], translated.items...)
			plan.translated = translated
			continue
		}
		includeMissing := true
		if plan.includeMissing != nil {
			includeMissing = *plan.includeMissing
		}
		translated, selErr := translateSchedule(plan.summary, legacyRoots, plan.destPath, nil, liveContainers, liveList, containerListerFailed, includeMissing, plan.selectedItemKeys)
		if selErr != nil {
			return ReconstructResult{}, selErr
		}
		plan.translated = translated
	}

	for _, plan := range plans {
		if plan.mode == ReconstructModeSkip {
			continue
		}
		if err := checkPlanDestinations(plan, destsByID); err != nil {
			return ReconstructResult{}, fmt.Errorf("%w: schedule %q: %s", ErrInvalidInput, plan.dbSched.ScheduleKey, err.Error())
		}
	}

	// Phase 3: Create/update Destinations, Vault Jobs, JobItems (including Stale Items), and Notes/Reviews.
	now := time.Now().UTC()
	nowRFC3339 := now.Format(time.RFC3339)
	createdDestByName := make(map[string]int64)
	results := make([]TranslatedScheduleResult, 0, len(plans))
	anyMutated := false

	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return ReconstructResult{}, ErrOperationCancelled
		}

		if plan.mode == ReconstructModeSkip {
			results = append(results, TranslatedScheduleResult{
				ScheduleKey: plan.dbSched.ScheduleKey,
				Mode:        ReconstructModeSkip,
				StaleItems:  []string{},
				Notes:       collectTranslationNotes(plan.summary, legacyRoots),
			})
			continue
		}

		if plan.mode == ReconstructModeAppendExisting {
			res, err := s.executeAppendExistingPlan(ctx, sessionID, plan, nowRFC3339)
			if err != nil {
				return ReconstructResult{}, err
			}
			anyMutated = true
			results = append(results, res)
			continue
		}

		translated := plan.translated

		destID := plan.destID
		destName := plan.destName
		if plan.reuseDest {
			if plan.updateDest {
				if existing, ok := destsByID[plan.destID]; ok {
					existing.Name = plan.destName
					existing.Type = plan.destType
					existing.Config = plan.destCfg
					if updateErr := s.db.UpdateStorageDestination(existing); updateErr != nil {
						return ReconstructResult{}, fmt.Errorf("update destination %q: %w", plan.destName, updateErr)
					}
					destsByID[plan.destID] = existing
				}
			}
		} else {
			lowerDest := strings.ToLower(plan.destName)
			if existingID, ok := createdDestByName[lowerDest]; ok {
				destID = existingID
			} else {
				newID, createErr := s.db.CreateStorageDestination(db.StorageDestination{
					Name:            plan.destName,
					Type:            plan.destType,
					Config:          plan.destCfg,
					ReadOnly:        false,
					MigrationSource: "",
				})
				if createErr != nil {
					return ReconstructResult{}, fmt.Errorf("create destination %q: %w", plan.destName, createErr)
				}
				destID = newID
				createdDestByName[lowerDest] = newID
			}
		}

		jobModel := db.Job{
			Name:               plan.jobName,
			Description:        fmt.Sprintf("Migrated Vault Job from AppData Backup (%s)", plan.summary.Label),
			Enabled:            false, // Newly migrated standard Vault Jobs start disabled and unlocked (ADR 0013 / #813).
			Schedule:           translated.scheduleCron,
			BackupTypeChain:    "full",
			RetentionCount:     translated.retentionCount,
			RetentionDays:      translated.retentionDays,
			KeepDaily:          translated.keepDaily,
			KeepWeekly:         translated.keepWeekly,
			KeepMonthly:        translated.keepMonthly,
			KeepYearly:         translated.keepYearly,
			Compression:        translated.compression,
			Encryption:         "none",
			ContainerMode:      translated.containerMode,
			VMMode:             "snapshot",
			NotifyOn:           "failure",
			VerifyBackup:       translated.verifyBackup,
			StorageDestID:      destID,
			JobKind:            db.JobKindStandard,
			MigrationSessionID: sessionID,
			ScheduleLocked:     false,
		}

		var prodJobID int64
		if plan.dbSched.ProductionJobID != 0 {
			if existing, ok := jobsByID[plan.dbSched.ProductionJobID]; ok && existing.MigrationSessionID == sessionID {
				jobModel.ID = existing.ID
				if _, _, err := s.db.UpdateJobWithItems(ctx, existing.ID, jobModel, translated.items, nil); err != nil {
					return ReconstructResult{}, fmt.Errorf("update job %d: %w", existing.ID, err)
				}
				prodJobID = existing.ID
			}
		}
		if prodJobID == 0 {
			savedJob, _, err := s.db.CreateJobWithItems(ctx, jobModel, translated.items, nil)
			if err != nil {
				return ReconstructResult{}, fmt.Errorf("create job %q: %w", plan.jobName, err)
			}
			prodJobID = savedJob.ID
		}
		anyMutated = true

		// Stamp MissingSince on Stale Items when present in translated items.
		if len(translated.staleNames) > 0 {
			staleSet := make(map[string]struct{}, len(translated.staleNames))
			for _, name := range translated.staleNames {
				staleSet[name] = struct{}{}
			}
			persistedItems, err := s.db.GetJobItemsContext(ctx, prodJobID)
			if err != nil {
				return ReconstructResult{}, fmt.Errorf("read job items: %w", err)
			}
			var staleIDs []int64
			for _, it := range persistedItems {
				if _, isStale := staleSet[it.ItemName]; isStale {
					staleIDs = append(staleIDs, it.ID)
				}
			}
			if err := s.db.MarkJobItemsMissing(staleIDs, nowRFC3339); err != nil {
				return ReconstructResult{}, fmt.Errorf("mark stale job items: %w", err)
			}
		}

		// Persist advisory review items (idempotent; preserves existing resolutions).
		for _, rev := range translated.reviews {
			rev.SessionID = sessionID
			rev.ScheduleKey = plan.dbSched.ScheduleKey
			if _, err := s.db.UpsertMigrationReview(ctx, rev); err != nil {
				return ReconstructResult{}, fmt.Errorf("persist migration review %q: %w", rev.ReviewKey, err)
			}
		}

		// Compute schedule review_status from persisted reviews.
		schedReviewStatus, err := s.computeScheduleReviewStatus(ctx, sessionID, plan.dbSched.ScheduleKey)
		if err != nil {
			return ReconstructResult{}, err
		}

		updatedSched := plan.dbSched
		updatedSched.ProductionJobID = prodJobID
		updatedSched.ProductionDestID = destID
		updatedSched.ProposedProductionJobName = plan.jobName
		updatedSched.ProposedDestName = destName
		updatedSched.ReviewStatus = schedReviewStatus
		if _, err := s.db.UpsertMigrationSchedule(ctx, updatedSched); err != nil {
			return ReconstructResult{}, fmt.Errorf("update migration schedule %q: %w", plan.dbSched.ScheduleKey, err)
		}

		staleOut := translated.staleNames
		if staleOut == nil {
			staleOut = []string{}
		}
		results = append(results, TranslatedScheduleResult{
			ScheduleKey:        plan.dbSched.ScheduleKey,
			Mode:               ReconstructModeCreateNew,
			ProductionJobID:    prodJobID,
			ProductionJobName:  plan.jobName,
			ProductionDestID:   destID,
			ProductionDestName: destName,
			ScheduleCron:       translated.scheduleCron,
			Compression:        translated.compression,
			ContainerMode:      translated.containerMode,
			VerifyBackup:       translated.verifyBackup,
			RetentionSummary:   translated.retentionSummary,
			ContainerCount:     len(translated.items),
			AddedItemCount:     len(translated.items),
			StaleItems:         staleOut,
			ReviewCount:        len(translated.reviews),
			ScheduleLocked:     false,
			Notes:              notesFromReviews(translated.reviews),
		})
	}

	if err := s.recomputeSessionReviewState(ctx, sess); err != nil {
		return ReconstructResult{}, err
	}

	if anyMutated && s.schedReload != nil {
		if err := s.schedReload(); err != nil {
			return ReconstructResult{}, fmt.Errorf("reload scheduler after reconstruction: %w", err)
		}
	}

	view, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return ReconstructResult{}, err
	}
	return ReconstructResult{
		Session:   view,
		Schedules: results,
	}, nil
}

// checkPlanDestinations refuses a plan that adds items to a Job whose
// Destination cannot store them.
func checkPlanDestinations(plan plannedSchedule, destsByID map[int64]db.StorageDestination) error {
	if plan.mode != ReconstructModeAppendExisting {
		dest := destsByID[plan.destID] // zero for a new Destination
		dest.Type = plan.destType
		return deststore.CheckTarget(dest, false, db.Job{}, plan.translated.items)
	}
	for i, id := range plan.targetJob.AllStorageDestIDs() {
		dest, ok := destsByID[id]
		if !ok {
			continue // the append itself reports it
		}
		if err := deststore.CheckTarget(dest, i > 0, plan.targetJob, plan.translated.items); err != nil {
			return err
		}
	}
	return nil
}

func validateAppendTarget(targetJob *db.Job, targetJobID int64, dest *db.StorageDestination) error {
	if targetJob == nil {
		return fmt.Errorf("%w: target job %d was not found", ErrNotFound, targetJobID)
	}
	if targetJob.IsLegacyHistory() {
		return fmt.Errorf("%w: cannot append items to read-only Imported History Job %q", ErrInvalidInput, targetJob.Name)
	}
	if targetJob.SourceID != 0 {
		return fmt.Errorf("%w: cannot append items to replicated Job %q", ErrInvalidInput, targetJob.Name)
	}
	if dest != nil && dest.IsReadOnlyLegacy() {
		return fmt.Errorf("%w: cannot append items to Job %q because its destination %q is read-only", ErrInvalidInput, targetJob.Name, dest.Name)
	}
	return nil
}

func (s *Service) executeAppendExistingPlan(
	ctx context.Context,
	sessionID int64,
	plan plannedSchedule,
	nowRFC3339 string,
) (TranslatedScheduleResult, error) {
	translated := plan.translated

	staleSet := make(map[string]struct{}, len(translated.staleNames))
	for _, name := range translated.staleNames {
		staleSet[name] = struct{}{}
	}

	skippedDup := 0
	var destName string
	currentJob, totalItems, addedCount, err := s.db.AppendJobItems(ctx, plan.targetJob.ID, func(state db.JobMutationState) ([]db.JobItem, error) {
		var dest *db.StorageDestination
		if state.DestinationFound {
			d := state.Destination
			dest = &d
			destName = d.Name
		}
		if err := validateAppendTarget(state.Current, plan.targetJob.ID, dest); err != nil {
			return nil, err
		}

		seenByName := make(map[string]struct{}, len(state.Items))
		seenByID := make(map[string]struct{}, len(state.Items))
		maxSort := -1
		for _, it := range state.Items {
			itemType := strings.ToLower(strings.TrimSpace(it.ItemType))
			itemName := strings.ToLower(strings.TrimSpace(it.ItemName))
			itemID := strings.ToLower(strings.TrimSpace(it.ItemID))
			seenByName[itemType+":"+itemName] = struct{}{}
			if itemID != "" {
				seenByID[itemType+":"+itemID] = struct{}{}
			}
			if it.SortOrder > maxSort {
				maxSort = it.SortOrder
			}
		}

		liveLocalDest := ""
		if dest != nil && dest.Type == "local" {
			liveLocalDest = parseLocalDestPath(dest.Config)
		}

		skippedDup = 0
		var appended []db.JobItem
		for _, cand := range translated.items {
			if liveLocalDest != "" && cand.ItemType == "folder" {
				if folderPath := migrationFolderItemPath(cand); folderPath != "" && pathsOverlapMigration(folderPath, liveLocalDest) {
					continue
				}
			}
			itemType := strings.ToLower(strings.TrimSpace(cand.ItemType))
			itemName := strings.ToLower(strings.TrimSpace(cand.ItemName))
			itemID := strings.ToLower(strings.TrimSpace(cand.ItemID))
			nameKey := itemType + ":" + itemName
			if _, dup := seenByName[nameKey]; dup {
				skippedDup++
				continue
			}
			if itemID != "" {
				if _, dup := seenByID[itemType+":"+itemID]; dup {
					skippedDup++
					continue
				}
				seenByID[itemType+":"+itemID] = struct{}{}
			}
			seenByName[nameKey] = struct{}{}
			maxSort++
			cand.SortOrder = maxSort
			if _, isNewStale := staleSet[cand.ItemName]; isNewStale {
				ts := nowRFC3339
				cand.MissingSince = &ts
			}
			appended = append(appended, cand)
		}
		return appended, nil
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return TranslatedScheduleResult{}, fmt.Errorf("%w: target job %d was not found", ErrNotFound, plan.targetJob.ID)
		}
		return TranslatedScheduleResult{}, fmt.Errorf("append items to job %d: %w", plan.targetJob.ID, err)
	}
	if destName == "" {
		destName = plan.destName
	}

	// Persist advisory review items (non-blocking).
	for _, rev := range translated.reviews {
		rev.SessionID = sessionID
		rev.ScheduleKey = plan.dbSched.ScheduleKey
		if _, err := s.db.UpsertMigrationReview(ctx, rev); err != nil {
			return TranslatedScheduleResult{}, fmt.Errorf("persist migration review %q: %w", rev.ReviewKey, err)
		}
	}

	schedReviewStatus, err := s.computeScheduleReviewStatus(ctx, sessionID, plan.dbSched.ScheduleKey)
	if err != nil {
		return TranslatedScheduleResult{}, err
	}

	updatedSched := plan.dbSched
	updatedSched.ProductionJobID = currentJob.ID
	updatedSched.ProductionDestID = currentJob.StorageDestID
	updatedSched.ProposedProductionJobName = currentJob.Name
	if destName != "" {
		updatedSched.ProposedDestName = destName
	}
	updatedSched.ReviewStatus = schedReviewStatus
	if _, err := s.db.UpsertMigrationSchedule(ctx, updatedSched); err != nil {
		return TranslatedScheduleResult{}, fmt.Errorf("update migration schedule %q: %w", plan.dbSched.ScheduleKey, err)
	}

	staleOut := translated.staleNames
	if staleOut == nil {
		staleOut = []string{}
	}
	return TranslatedScheduleResult{
		ScheduleKey:           plan.dbSched.ScheduleKey,
		Mode:                  ReconstructModeAppendExisting,
		ProductionJobID:       currentJob.ID,
		ProductionJobName:     currentJob.Name,
		ProductionDestID:      currentJob.StorageDestID,
		ProductionDestName:    destName,
		ScheduleCron:          currentJob.Schedule,
		Compression:           currentJob.Compression,
		ContainerMode:         currentJob.ContainerMode,
		VerifyBackup:          currentJob.VerifyBackup,
		RetentionSummary:      translated.retentionSummary,
		ContainerCount:        totalItems,
		AddedItemCount:        addedCount,
		SkippedDuplicateCount: skippedDup,
		StaleItems:            staleOut,
		ReviewCount:           len(translated.reviews),
		ScheduleLocked:        currentJob.ScheduleLocked,
		Notes:                 notesFromReviews(translated.reviews),
	}, nil
}

// ResolveReview records an explicit user decision (accepted, replaced, or removed)
// for a settings review item and updates schedule and session review state.
func (s *Service) ResolveReview(ctx context.Context, sessionID, reviewID int64, req ResolveReviewRequest) (SessionView, error) {
	if err := ctx.Err(); err != nil {
		return SessionView{}, ErrOperationCancelled
	}

	res := strings.ToLower(strings.TrimSpace(req.Resolution))
	switch res {
	case ReviewResolutionAccepted, ReviewResolutionReplaced, ReviewResolutionRemoved:
	default:
		return SessionView{}, fmt.Errorf("%w: resolution must be one of accepted, replaced, or removed", ErrInvalidInput)
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return SessionView{}, ErrNotFound
		}
		return SessionView{}, err
	}

	reviews, err := s.db.ListMigrationReviews(ctx, sessionID)
	if err != nil {
		return SessionView{}, err
	}
	var target *db.MigrationReview
	for i := range reviews {
		if reviews[i].ID == reviewID {
			target = &reviews[i]
			break
		}
	}
	if target == nil {
		return SessionView{}, fmt.Errorf("%w: review %d not found in session %d", ErrNotFound, reviewID, sessionID)
	}

	now := time.Now().UTC()
	if err := s.db.UpdateMigrationReviewResolution(ctx, reviewID, res, &now); err != nil {
		return SessionView{}, fmt.Errorf("update migration review: %w", err)
	}

	schedReviewStatus, err := s.computeScheduleReviewStatus(ctx, sessionID, target.ScheduleKey)
	if err != nil {
		return SessionView{}, err
	}

	sched, err := s.db.GetMigrationSchedule(ctx, sessionID, target.ScheduleKey)
	if err != nil {
		return SessionView{}, err
	}
	sched.ReviewStatus = schedReviewStatus
	if _, err := s.db.UpsertMigrationSchedule(ctx, sched); err != nil {
		return SessionView{}, err
	}

	if err := s.recomputeSessionReviewState(ctx, sess); err != nil {
		return SessionView{}, err
	}
	return s.GetSession(ctx, sessionID)
}

func (s *Service) computeScheduleReviewStatus(ctx context.Context, sessionID int64, scheduleKey string) (string, error) {
	reviews, err := s.db.ListMigrationReviews(ctx, sessionID)
	if err != nil {
		return "", err
	}
	for _, r := range reviews {
		if r.ScheduleKey == scheduleKey && r.Resolution == ReviewResolutionPending {
			return ReviewStatusPending, nil
		}
	}
	return ReviewStatusCompleted, nil
}

func (s *Service) recomputeSessionReviewState(ctx context.Context, sess db.MigrationSession) error {
	schedules, err := s.db.ListMigrationSchedules(ctx, sess.ID)
	if err != nil {
		return err
	}
	allReconstructed := len(schedules) > 0
	allReviewed := len(schedules) > 0
	for _, sc := range schedules {
		if sc.ProductionJobID == 0 {
			allReconstructed = false
		}
		if sc.ReviewStatus != ReviewStatusCompleted {
			allReviewed = false
		}
	}

	switch {
	case allReconstructed && allReviewed:
		sess.Status = SessionStatusReadyForBackup
		sess.NeedsAttention = false
	case allReconstructed:
		sess.Status = SessionStatusNeedsReview
		sess.NeedsAttention = true
	}
	return s.db.UpdateMigrationSession(ctx, sess)
}

func defaultProductionJobName(scheduleKey string) string {
	if scheduleKey == "main" || scheduleKey == "" {
		return "AppData Backup"
	}
	return fmt.Sprintf("AppData Backup %s", strings.ToUpper(scheduleKey[:1])+scheduleKey[1:])
}

func defaultProductionDestName(scheduleKey string) string {
	if scheduleKey == "main" || scheduleKey == "" {
		return "Vault AppData Backups"
	}
	return fmt.Sprintf("Vault AppData Backups %s", strings.ToUpper(scheduleKey[:1])+scheduleKey[1:])
}

func destReferencedByOtherJob(destID, ownJobID int64, jobsByDestID map[int64][]int64) bool {
	for _, jid := range jobsByDestID[destID] {
		if jid != ownJobID {
			return true
		}
	}
	return false
}

func parseLocalDestPath(cfg string) string {
	var parsed struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(cfg), &parsed); err == nil {
		return strings.TrimSpace(parsed.Path)
	}
	return ""
}

func planNewDestination(
	plan plannedSchedule,
	sc db.MigrationSchedule,
	in ReconstructScheduleInput,
	destsByName map[string]db.StorageDestination,
	jobsByDestID map[int64][]int64,
	claimedDstName map[string]string,
	legacyRoots []string,
	conflicts []ReconstructConflict,
) (plannedSchedule, []ReconstructConflict, error) {
	destName := strings.TrimSpace(in.DestinationName)
	if destName == "" {
		if sc.ScheduleKey == "main" {
			destName = strings.TrimSpace(sc.ProposedDestName)
		}
		if destName == "" {
			destName = defaultProductionDestName(sc.ScheduleKey)
		}
	}

	rawType := strings.ToLower(strings.TrimSpace(in.DestinationType))
	rawPath := strings.TrimSpace(in.DestinationPath)
	rawCfg := strings.TrimSpace(in.DestinationConfig)

	lowerDest := strings.ToLower(destName)
	existing, exists := destsByName[lowerDest]
	isOwnDest := exists && sc.ProductionDestID != 0 && existing.ID == sc.ProductionDestID

	// When re-submitting a schedule's own linked destination with omitted path/config
	// (e.g., reopening the settings step and clicking "Update Production Jobs"),
	// preserve the saved destination configuration verbatim instead of overwriting it.
	if isOwnDest && rawPath == "" && rawCfg == "" && (rawType == "" || rawType == existing.Type) {
		if existing.IsReadOnlyLegacy() {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "destination_name",
				ProposedName: destName,
				Reason:       fmt.Sprintf("destination %q is a read-only imported AppData Backup source and cannot be used for a Vault Job", existing.Name),
			})
			return plan, conflicts, nil
		}
		if existing.Type == "local" && localDestOverlapsLegacy(existing.Config, legacyRoots) {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "destination_name",
				ProposedName: destName,
				Reason:       fmt.Sprintf("destination %q points to or overlaps the imported AppData Backup source directory", existing.Name),
			})
			return plan, conflicts, nil
		}
		existingPath := ""
		if existing.Type == "local" {
			existingPath = parseLocalDestPath(existing.Config)
		}
		if prevPath, dup := claimedDstName[lowerDest]; dup && prevPath != existingPath {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "destination_name",
				ProposedName: destName,
				Reason:       fmt.Sprintf("Storage Destination name %q is already assigned to a different path in this session", destName),
			})
		} else {
			claimedDstName[lowerDest] = existingPath
		}
		plan.destID = existing.ID
		plan.reuseDest = true
		plan.updateDest = false
		plan.destName = existing.Name
		plan.destType = existing.Type
		plan.destPath = existingPath
		plan.destCfg = existing.Config
		return plan, conflicts, nil
	}

	destType := rawType
	if destType == "" {
		if isOwnDest && existing.Type != "" {
			destType = existing.Type
		} else {
			destType = "local"
		}
	}

	destPath := rawPath
	destCfg := rawCfg

	if destType == "local" {
		if destPath == "" && destCfg != "" {
			destPath = parseLocalDestPath(destCfg)
		}
		if destPath == "" {
			return plan, conflicts, fmt.Errorf("%w: destination_id or explicit destination_path is required for schedule %q", ErrInvalidInput, sc.ScheduleKey)
		}
		cleanPath, pathErr := validateProductionLocalPath(destPath, legacyRoots)
		if pathErr != nil {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "destination_path",
				ProposedName: destPath,
				Reason:       pathErr.Error(),
			})
		} else {
			destPath = cleanPath
			cfgBytes, _ := json.Marshal(map[string]string{"path": destPath})
			destCfg = string(cfgBytes)
		}
	} else if destCfg == "" {
		conflicts = append(conflicts, ReconstructConflict{
			ScheduleKey:  sc.ScheduleKey,
			Field:        "destination_config",
			ProposedName: destName,
			Reason:       fmt.Sprintf("destination %q of type %q requires configuration JSON", destName, destType),
		})
	}

	if exists {
		if !isOwnDest {
			conflicts = append(conflicts, ReconstructConflict{
				ScheduleKey:  sc.ScheduleKey,
				Field:        "destination_name",
				ProposedName: destName,
				Reason:       fmt.Sprintf("a Storage Destination named %q already exists; choose a different name or select the existing destination", destName),
			})
		} else {
			changed := existing.Name != destName || existing.Type != destType || existing.Config != destCfg
			if changed && destReferencedByOtherJob(existing.ID, sc.ProductionJobID, jobsByDestID) {
				conflicts = append(conflicts, ReconstructConflict{
					ScheduleKey:  sc.ScheduleKey,
					Field:        "destination_path",
					ProposedName: destPath,
					Reason:       fmt.Sprintf("Storage Destination %q is shared with another Vault Job and cannot be modified in place; choose a different destination name or leave its configuration unchanged", existing.Name),
				})
			} else {
				plan.destID = existing.ID
				plan.reuseDest = true
				plan.updateDest = changed
			}
		}
	}
	if prevPath, dup := claimedDstName[lowerDest]; dup && prevPath != destPath {
		conflicts = append(conflicts, ReconstructConflict{
			ScheduleKey:  sc.ScheduleKey,
			Field:        "destination_name",
			ProposedName: destName,
			Reason:       fmt.Sprintf("Storage Destination name %q is already assigned to a different path in this session", destName),
		})
	} else {
		claimedDstName[lowerDest] = destPath
	}

	plan.destName = destName
	plan.destType = destType
	plan.destPath = destPath
	plan.destCfg = destCfg
	return plan, conflicts, nil
}

func validateProductionLocalPath(p string, legacyRoots []string) (string, error) {
	cleaned, err := ValidateLocalPath(p)
	if err != nil {
		return "", err
	}
	for _, legacy := range legacyRoots {
		if pathsOverlapMigration(cleaned, legacy) {
			return "", fmt.Errorf("destination path %q must not equal or overlap imported AppData Backup source %q", cleaned, legacy)
		}
	}
	return cleaned, nil
}

func localDestOverlapsLegacy(configJSON string, legacyRoots []string) bool {
	var cfg struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil || strings.TrimSpace(cfg.Path) == "" {
		return false
	}
	cleaned := filepath.Clean(strings.TrimSpace(cfg.Path))
	for _, legacy := range legacyRoots {
		if pathsOverlapMigration(cleaned, legacy) {
			return true
		}
	}
	return false
}

func pathsOverlapMigration(a, b string) bool {
	if rawPathsOverlap(a, b) {
		return true
	}
	return rawPathsOverlap(resolveLongestExistingPrefix(a), resolveLongestExistingPrefix(b))
}

func rawPathsOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	if rel, err := filepath.Rel(a, b); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	if rel, err := filepath.Rel(b, a); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	return false
}

type translatedSchedule struct {
	scheduleCron     string
	retentionCount   int
	retentionDays    int
	keepDaily        int
	keepWeekly       int
	keepMonthly      int
	keepYearly       int
	retentionSummary string
	compression      string
	containerMode    string
	verifyBackup     bool
	items            []db.JobItem
	staleNames       []string
	reviews          []db.MigrationReview
}

func translateSchedule(
	sc ScheduleSettingsSummary,
	legacyRoots []string,
	targetDestPath string,
	existingItemNames map[string]struct{},
	liveContainers map[string]ContainerInfo,
	liveList []ContainerInfo,
	containerListerFailed bool,
	includeMissing bool,
	selectedItemKeys *[]string,
) (translatedSchedule, error) {
	var out translatedSchedule

	// 1. Schedule (allowlisted frequency mapping).
	cronExpr, schedReview := translateCronSchedule(sc)
	out.scheduleCron = cronExpr
	if schedReview != nil {
		out.reviews = append(out.reviews, *schedReview)
	}

	// 2. Retention (age / gfs).
	retReviews := translateRetention(sc, &out)
	out.reviews = append(out.reviews, retReviews...)

	// 3. Compression.
	comp, compReview := translateCompression(sc.Compression)
	out.compression = comp
	if compReview != nil {
		out.reviews = append(out.reviews, *compReview)
	}

	// 4. Container stop / backup method.
	mode, modeReview := translateContainerMode(sc.BackupMethod)
	out.containerMode = mode
	if modeReview != nil {
		out.reviews = append(out.reviews, *modeReview)
	}

	// 5. Verification.
	out.verifyBackup = sc.DefaultVerifyBackup

	// 6. Container selection, Container Groups, ordering, exclusions, and Stale Items.
	// When explicit checklist keys are provided, generate all candidate containers
	// (including missing/stale ones) so any operator-checked stale container is honored.
	includeAllStale := includeMissing || selectedItemKeys != nil
	items, staleNames, containerReviews := translateContainerItems(sc, liveContainers, liveList, containerListerFailed, includeAllStale)

	// 7. Native Flash Drive Backup and valid non-overlapping extra included folders.
	usedItemNames := make(map[string]struct{}, len(existingItemNames)+len(items))
	for name := range existingItemNames {
		usedItemNames[name] = struct{}{}
	}
	for _, it := range items {
		if name := strings.ToLower(strings.TrimSpace(it.ItemName)); name != "" {
			usedItemNames[name] = struct{}{}
		}
	}
	extraItems, extraReviews := translateExtraItems(sc, legacyRoots, targetDestPath, usedItemNames, len(items))
	items = append(items, extraItems...)

	// Apply explicit checklist selection when supplied.
	if selectedItemKeys != nil {
		if len(*selectedItemKeys) == 0 {
			return translatedSchedule{}, fmt.Errorf("%w: select at least one item for schedule %q", ErrInvalidInput, sc.ScheduleKey)
		}
		allow := make(map[string]struct{}, len(*selectedItemKeys))
		for _, k := range *selectedItemKeys {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				allow[trimmed] = struct{}{}
			}
		}
		filtered := make([]db.JobItem, 0, len(items))
		selectedContainers := make(map[string]struct{}, len(items))
		for _, it := range items {
			if _, ok := allow[jobItemSelectionKey(it)]; !ok {
				continue
			}
			it.SortOrder = len(filtered)
			filtered = append(filtered, it)
			if it.ItemType == "container" {
				selectedContainers[it.ItemName] = struct{}{}
			}
		}
		if len(filtered) == 0 {
			return translatedSchedule{}, fmt.Errorf("%w: select at least one valid item for schedule %q", ErrInvalidInput, sc.ScheduleKey)
		}
		items = filtered
		var filteredStale []string
		for _, name := range staleNames {
			if _, ok := selectedContainers[name]; ok {
				filteredStale = append(filteredStale, name)
			}
		}
		staleNames = filteredStale
		filteredReviews := make([]db.MigrationReview, 0, len(containerReviews))
		for _, r := range containerReviews {
			if strings.HasPrefix(r.ReviewKey, "stale_container_") {
				cname := strings.TrimPrefix(r.ReviewKey, "stale_container_")
				if _, ok := selectedContainers[cname]; !ok {
					continue
				}
			}
			filteredReviews = append(filteredReviews, r)
		}
		containerReviews = filteredReviews
	}

	out.items = items
	out.staleNames = staleNames
	out.reviews = append(out.reviews, containerReviews...)
	out.reviews = append(out.reviews, extraReviews...)

	// 8. Advisory translation notes (never silently approximated, never execute/log scripts).
	out.reviews = append(out.reviews, collectMandatoryReviews(sc)...)

	return out, nil
}

func collectTranslationNotes(sc ScheduleSettingsSummary, legacyRoots []string) []TranslationNote {
	var reviews []db.MigrationReview
	if _, schedReview := translateCronSchedule(sc); schedReview != nil {
		reviews = append(reviews, *schedReview)
	}
	var tmp translatedSchedule
	reviews = append(reviews, translateRetention(sc, &tmp)...)
	if _, compReview := translateCompression(sc.Compression); compReview != nil {
		reviews = append(reviews, *compReview)
	}
	if _, modeReview := translateContainerMode(sc.BackupMethod); modeReview != nil {
		reviews = append(reviews, *modeReview)
	}
	_, extraReviews := translateExtraItems(sc, legacyRoots, "", nil, 0)
	reviews = append(reviews, extraReviews...)
	reviews = append(reviews, collectMandatoryReviews(sc)...)
	return notesFromReviews(reviews)
}

func jobItemSelectionKey(it db.JobItem) string {
	if it.ItemType == "container" {
		return "container:" + it.ItemName
	}
	if it.ItemType == "folder" {
		var settings struct {
			Path   string `json:"path"`
			Preset string `json:"preset"`
		}
		_ = json.Unmarshal([]byte(it.Settings), &settings)
		if settings.Preset == "flash" {
			return "flash:/boot"
		}
		if settings.Path != "" {
			return "folder:" + settings.Path
		}
	}
	return it.ItemType + ":" + it.ItemName
}

func translateExtraItems(
	sc ScheduleSettingsSummary,
	legacyRoots []string,
	targetDestPath string,
	seedUsedNames map[string]struct{},
	startSort int,
) ([]db.JobItem, []db.MigrationReview) {
	var items []db.JobItem
	var reviews []db.MigrationReview
	sortIdx := startSort
	usedItemNames := make(map[string]struct{}, len(seedUsedNames))
	for name := range seedUsedNames {
		usedItemNames[name] = struct{}{}
	}

	cleanTargetDest := strings.TrimSpace(targetDestPath)
	if cleanTargetDest != "" {
		cleanTargetDest = filepath.Clean(cleanTargetDest)
	}

	var skippedReasons []string

	if sc.FlashBackup {
		if cleanTargetDest != "" && pathsOverlapMigration("/boot", cleanTargetDest) {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (overlaps Vault backup Destination %q)", "/boot", cleanTargetDest))
		} else {
			flashName := uniqueComponentName("Flash Drive", "", usedItemNames)
			flashSettings, _ := json.Marshal(map[string]string{
				"path":   "/boot",
				"preset": "flash",
			})
			items = append(items, db.JobItem{
				ItemType:  "folder",
				ItemName:  flashName,
				ItemID:    "",
				Settings:  string(flashSettings),
				SortOrder: sortIdx,
			})
			usedItemNames[strings.ToLower(flashName)] = struct{}{}
			sortIdx++
		}
	}

	var acceptedPaths []string
	for _, raw := range sc.IncludeFiles {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		cleaned, err := ValidateLocalPath(trimmed)
		if err != nil {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (invalid path)", trimmed))
			continue
		}
		if _, err := safepath.CheckFolderLocation(cleaned); err != nil {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (protected system path)", cleaned))
			continue
		}
		if info, statErr := os.Stat(cleaned); statErr == nil && !info.IsDir() {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (regular files cannot be backed up as folders)", cleaned))
			continue
		}
		if sc.FlashBackup && pathsOverlapMigration(cleaned, "/boot") {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (overlaps Flash Drive Backup /boot)", cleaned))
			continue
		}
		overlapsLegacy := false
		for _, legacy := range legacyRoots {
			if pathsOverlapMigration(cleaned, legacy) {
				overlapsLegacy = true
				break
			}
		}
		if overlapsLegacy {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (overlaps AppData Backup source folder)", cleaned))
			continue
		}
		if cleanTargetDest != "" && pathsOverlapMigration(cleaned, cleanTargetDest) {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (overlaps Vault backup Destination %q)", cleaned, cleanTargetDest))
			continue
		}
		overlapsExisting := false
		for _, prev := range acceptedPaths {
			if pathsOverlapMigration(cleaned, prev) {
				overlapsExisting = true
				break
			}
		}
		if overlapsExisting {
			skippedReasons = append(skippedReasons, fmt.Sprintf("%q (overlaps another included folder)", cleaned))
			continue
		}

		acceptedPaths = append(acceptedPaths, cleaned)
		itemName := uniqueFolderItemName(cleaned, usedItemNames)
		usedItemNames[strings.ToLower(itemName)] = struct{}{}
		settingsJSON, _ := json.Marshal(map[string]string{
			"path":   cleaned,
			"preset": "",
		})
		items = append(items, db.JobItem{
			ItemType:  "folder",
			ItemName:  itemName,
			ItemID:    cleaned,
			Settings:  string(settingsJSON),
			SortOrder: sortIdx,
		})
		sortIdx++
	}

	if len(skippedReasons) > 0 {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "skipped_include_paths",
			Category:    "extra_targets",
			Title:       "Some extra include paths were skipped",
			Description: fmt.Sprintf("Skipped invalid or overlapping AppData Backup includeFiles path(s): %s.", strings.Join(skippedReasons, "; ")),
		})
	}

	return items, reviews
}

func isFlashFolderItem(it db.JobItem) bool {
	if it.ItemType != "folder" {
		return false
	}
	var settings struct {
		Preset string `json:"preset"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal([]byte(it.Settings), &settings); err == nil {
		if strings.EqualFold(strings.TrimSpace(settings.Preset), "flash") {
			return true
		}
		if p := strings.TrimSpace(settings.Path); p != "" && filepath.Clean(p) == "/boot" {
			return true
		}
	}
	return false
}

func migrationFolderItemPath(it db.JobItem) string {
	var settings struct {
		Path string `json:"path"`
	}
	if it.Settings != "" {
		if err := json.Unmarshal([]byte(it.Settings), &settings); err == nil && strings.TrimSpace(settings.Path) != "" {
			return filepath.Clean(strings.TrimSpace(settings.Path))
		}
	}
	if p := strings.TrimSpace(it.ItemID); strings.HasPrefix(p, "/") {
		return filepath.Clean(p)
	}
	return ""
}

func sanitizeItemComponent(raw string) string {
	replaced := strings.NewReplacer("/", "-", `\`, "-").Replace(strings.TrimSpace(raw))
	cleaned, err := safepath.NormalizeComponent(replaced)
	if err != nil {
		return ""
	}
	return cleaned
}

func uniqueComponentName(base, parent string, used map[string]struct{}) string {
	cleanBase := sanitizeItemComponent(base)
	if cleanBase == "" {
		cleanBase = "folder"
	}
	if _, taken := used[strings.ToLower(cleanBase)]; !taken {
		return cleanBase
	}
	if cleanParent := sanitizeItemComponent(parent); cleanParent != "" {
		cand := cleanParent + "-" + cleanBase
		if _, err := safepath.NormalizeComponent(cand); err == nil {
			if _, taken := used[strings.ToLower(cand)]; !taken {
				return cand
			}
		}
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", cleanBase, n)
		if _, err := safepath.NormalizeComponent(cand); err == nil {
			if _, taken := used[strings.ToLower(cand)]; !taken {
				return cand
			}
		}
	}
}

func uniqueFolderItemName(cleanPath string, used map[string]struct{}) string {
	base := filepath.Base(cleanPath)
	parent := filepath.Base(filepath.Dir(cleanPath))
	if parent == "." || parent == string(filepath.Separator) {
		parent = ""
	}
	return uniqueComponentName(base, parent, used)
}

func previewItemsForSchedule(
	sc ScheduleSettingsSummary,
	legacyRoots []string,
	liveContainers map[string]ContainerInfo,
	liveList []ContainerInfo,
) []PreviewItem {
	selected := orderedSelectedContainers(sc, liveList)
	preview := make([]PreviewItem, 0, len(selected)+len(sc.IncludeFiles)+1)

	usedItemNames := make(map[string]struct{}, len(selected))
	for _, name := range selected {
		usedItemNames[strings.ToLower(name)] = struct{}{}
		ov := sc.ContainerOverrides[name]
		stale := false
		if liveContainers != nil {
			_, live := liveContainers[name]
			stale = !live
		}
		preview = append(preview, PreviewItem{
			Key:        "container:" + name,
			ItemType:   "container",
			ItemName:   name,
			Group:      strings.TrimSpace(ov.Group),
			Stale:      stale,
			PreChecked: !stale,
		})
	}

	extraItems, _ := translateExtraItems(sc, legacyRoots, "", usedItemNames, 0)
	for _, it := range extraItems {
		var settings struct {
			Path   string `json:"path"`
			Preset string `json:"preset"`
		}
		_ = json.Unmarshal([]byte(it.Settings), &settings)
		preview = append(preview, PreviewItem{
			Key:        jobItemSelectionKey(it),
			ItemType:   it.ItemType,
			ItemName:   it.ItemName,
			Path:       settings.Path,
			Preset:     settings.Preset,
			PreChecked: true,
		})
	}

	return preview
}

func notesFromReviews(reviews []db.MigrationReview) []TranslationNote {
	out := make([]TranslationNote, 0, len(reviews))
	for _, r := range reviews {
		out = append(out, TranslationNote{
			Key:         r.ReviewKey,
			Category:    r.Category,
			Title:       r.Title,
			Description: r.Description,
		})
	}
	return out
}

func missingContainersForSchedule(
	sc ScheduleSettingsSummary,
	liveContainers map[string]ContainerInfo,
	liveList []ContainerInfo,
) []string {
	selected := orderedSelectedContainers(sc, liveList)
	missing := []string{}
	for _, name := range selected {
		if _, ok := liveContainers[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

func translateCronSchedule(sc ScheduleSettingsSummary) (string, *db.MigrationReview) {
	freq := strings.ToLower(strings.TrimSpace(sc.Frequency))
	switch freq {
	case "", "disabled":
		return "", nil
	case "daily":
		expr := fmt.Sprintf("%d %d * * *", clampRange(sc.FrequencyMinute, 0, 59), clampRange(sc.FrequencyHour, 0, 23))
		return expr, nil
	case "weekly":
		expr := fmt.Sprintf("%d %d * * %d", clampRange(sc.FrequencyMinute, 0, 59), clampRange(sc.FrequencyHour, 0, 23), clampRange(sc.FrequencyWeekday, 0, 6))
		return expr, nil
	case "monthly":
		expr := fmt.Sprintf("%d %d %d * *", clampRange(sc.FrequencyMinute, 0, 59), clampRange(sc.FrequencyHour, 0, 23), clampRange(sc.FrequencyDayOfMonth, 1, 31))
		return expr, nil
	case "custom":
		raw := strings.TrimSpace(sc.FrequencyCustom)
		if raw == "" || hasDcronSuffix(raw) || scheduler.ValidateSchedule(raw) != nil {
			return "", &db.MigrationReview{
				ReviewKey:   "custom_schedule",
				Category:    "schedule",
				Title:       "Custom cron schedule requires review",
				Description: "AppData Backup uses a custom cron expression with dcron-specific directives or non-standard syntax. Vault left the Vault Job schedule blank so you can configure a standard 5-field cron expression.",
			}
		}
		return raw, nil
	default:
		return "", &db.MigrationReview{
			ReviewKey:   "unsupported_schedule_frequency",
			Category:    "schedule",
			Title:       "Unrecognized backup frequency requires review",
			Description: fmt.Sprintf("AppData Backup frequency %q has no direct Vault equivalent. Vault left the Vault Job schedule blank for manual configuration.", sc.Frequency),
		}
	}
}

func clampRange(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func translateRetention(sc ScheduleSettingsSummary, out *translatedSchedule) []db.MigrationReview {
	var reviews []db.MigrationReview
	mode := strings.ToLower(strings.TrimSpace(sc.RetentionMode))
	switch mode {
	case "gfs":
		out.keepDaily = max(sc.KeepDaily, 0)
		out.keepWeekly = max(sc.KeepWeekly, 0)
		out.keepMonthly = max(sc.KeepMonthly, 0)
		out.keepYearly = max(sc.KeepYearly, 0)
		out.retentionSummary = fmt.Sprintf("GFS (%dd/%dw/%dm/%dy)", out.keepDaily, out.keepWeekly, out.keepMonthly, out.keepYearly)
	case "", "age":
		out.retentionDays = max(sc.DeleteBackupsOlderThan, 0)
		out.retentionCount = max(sc.KeepMinBackups, 0)
		out.retentionSummary = fmt.Sprintf("Age (%d days, count %d)", out.retentionDays, out.retentionCount)
		if out.retentionDays > 0 && out.retentionCount > 0 {
			reviews = append(reviews, db.MigrationReview{
				ReviewKey:   "retention_age_floor",
				Category:    "retention",
				Title:       "Combined age and minimum-keep retention semantics differ",
				Description: fmt.Sprintf("AppData Backup deletes sets older than %d day(s) while keeping at least %d good backup(s) as a floor. Vault applies retention days and retention count independently as pruning caps. Review the Vault Job retention policy before enabling its schedule.", out.retentionDays, out.retentionCount),
			})
		}
	default:
		out.retentionSummary = "Unmatched (" + sc.RetentionMode + ")"
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "unsupported_retention_mode",
			Category:    "retention",
			Title:       "Unrecognized retention mode requires review",
			Description: fmt.Sprintf("AppData Backup retention mode %q has no direct Vault equivalent. Configure retention on the Vault Job.", sc.RetentionMode),
		})
	}
	return reviews
}

func translateCompression(raw string) (string, *db.MigrationReview) {
	switch strings.TrimSpace(raw) {
	case "no":
		return "none", nil
	case "yes":
		return "gzip", nil
	case "yesMulticore", "":
		return "zstd", nil
	default:
		return "zstd", &db.MigrationReview{
			ReviewKey:   "unsupported_compression",
			Category:    "compression",
			Title:       "Unrecognized compression setting defaulted to zstd",
			Description: fmt.Sprintf("AppData Backup compression %q has no direct Vault equivalent; Vault defaulted the Vault Job to zstd.", raw),
		}
	}
}

func translateContainerMode(raw string) (string, *db.MigrationReview) {
	switch strings.TrimSpace(raw) {
	case "", "oneAfterTheOther":
		return "one_by_one", nil
	case "stopAll":
		return "stop_all", nil
	case "flashOnly":
		return "one_by_one", &db.MigrationReview{
			ReviewKey:   "flash_only_method",
			Category:    "backup_method",
			Title:       "Flash-only backup method has no direct container-mode equivalent",
			Description: "AppData Backup was set to flashOnly mode. Vault set container mode to one_by_one and requires you to review whether this Vault Job should back up USB flash or containers.",
		}
	default:
		return "one_by_one", &db.MigrationReview{
			ReviewKey:   "unsupported_backup_method",
			Category:    "backup_method",
			Title:       "Unrecognized container stop mode requires review",
			Description: fmt.Sprintf("AppData Backup backupMethod %q has no direct Vault equivalent; Vault defaulted container mode to one_by_one.", raw),
		}
	}
}

func translateContainerItems(
	sc ScheduleSettingsSummary,
	liveContainers map[string]ContainerInfo,
	liveList []ContainerInfo,
	containerListerFailed bool,
	includeMissing bool,
) ([]db.JobItem, []string, []db.MigrationReview) {
	var reviews []db.MigrationReview
	if containerListerFailed {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "container_discovery_unavailable",
			Category:    "stale_items",
			Title:       "Docker container discovery was unavailable during reconstruction",
			Description: "Vault could not query the Docker daemon to verify which selected containers currently exist. Review the Vault Job container list before running backups.",
		})
	}

	selected := orderedSelectedContainers(sc, liveList)
	items := make([]db.JobItem, 0, len(selected))
	var renamedGroups []string
	var staleNames []string
	sortIdx := 0

	for _, name := range selected {
		ov := sc.ContainerOverrides[name]
		itemSettings := map[string]any{}

		exclusions := mergeUniqueStrings(sc.GlobalExclusions, ov.Exclude)
		if len(exclusions) > 0 {
			itemSettings["exclude_paths"] = exclusions
		}

		backupExt := sc.DefaultBackupExtVols
		if ov.BackupExtVolumes != "" {
			backupExt = isYes(ov.BackupExtVolumes)
		}
		itemSettings["appdata_only"] = !backupExt

		dontStop := sc.DefaultDontStop
		if ov.DontStop != "" {
			dontStop = isYes(ov.DontStop)
		}
		if dontStop {
			itemSettings["no_stop"] = true
		}

		// Container Group names must pass Job validation (#800), or the
		// converted Job could not be saved again from the Job editor.
		if grp, changed := db.NormalizeContainerGroupName(ov.Group); grp != "" {
			itemSettings["group"] = grp
			if changed {
				renamedGroups = append(renamedGroups, name)
			}
		}

		itemID := ""
		if live, ok := liveContainers[name]; ok {
			itemID = live.ID
			if live.Image != "" {
				itemSettings["image"] = live.Image
			}
			if live.State != "" {
				itemSettings["state"] = live.State
			}
		} else if len(liveContainers) > 0 || !containerListerFailed {
			if !includeMissing {
				continue
			}
			// Container was selected in AppData Backup config but is missing from
			// currently installed containers -> preserve as a Stale Item.
			staleNames = append(staleNames, name)
			reviews = append(reviews, db.MigrationReview{
				ReviewKey:   "stale_container_" + name,
				Category:    "stale_items",
				Title:       fmt.Sprintf("Missing container %q preserved as Stale Item", name),
				Description: fmt.Sprintf("Container %q was selected in AppData Backup but does not exist on this host. Vault preserved it as a Stale Item on the Job so you can keep or remove it.", name),
			})
		}

		settingsJSON, _ := json.Marshal(itemSettings)
		items = append(items, db.JobItem{
			ItemType:  "container",
			ItemName:  name,
			ItemID:    itemID,
			Settings:  string(settingsJSON),
			SortOrder: sortIdx,
		})
		sortIdx++
	}

	if len(renamedGroups) > 0 {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey: "container_group_names",
			Category:  "container_groups",
			Title:     "Container Group names were shortened or cleaned",
			Description: fmt.Sprintf("Vault Container Group names are at most %d characters without control characters. The group names of %s were adjusted; review them in the Job editor.",
				db.MaxContainerGroupNameRunes, strings.Join(renamedGroups, ", ")),
		})
	}
	return items, staleNames, reviews
}

func orderedSelectedContainers(sc ScheduleSettingsSummary, liveList []ContainerInfo) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || strings.HasPrefix(name, "__grp__") {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}

	if sc.ScheduleKey == "extra" {
		allowed := make(map[string]struct{}, len(sc.ExtraContainers))
		for _, c := range sc.ExtraContainers {
			c = strings.TrimSpace(c)
			if c != "" {
				allowed[c] = struct{}{}
			}
		}
		for _, c := range sc.ContainerOrder {
			if _, ok := allowed[strings.TrimSpace(c)]; ok {
				add(c)
			}
		}
		for _, c := range sc.ExtraContainers {
			add(c)
		}
		return out
	}

	isSkipped := func(name string) bool {
		if ov, ok := sc.ContainerOverrides[name]; ok && ov.Skip != "" {
			return isYes(ov.Skip)
		}
		return sc.DefaultSkip
	}

	groupMembers := make(map[string][]string)
	for name, ov := range sc.ContainerOverrides {
		if grp := strings.TrimSpace(ov.Group); grp != "" {
			groupMembers[grp] = append(groupMembers[grp], name)
		}
	}
	for grp := range groupMembers {
		sort.Strings(groupMembers[grp])
	}

	for _, name := range sc.ContainerOrder {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "__grp__") {
			grp := strings.TrimSpace(strings.TrimPrefix(trimmed, "__grp__"))
			for _, member := range groupMembers[grp] {
				if !isSkipped(member) {
					add(member)
				}
			}
			continue
		}
		if !isSkipped(trimmed) {
			add(trimmed)
		}
	}

	overrideNames := make([]string, 0, len(sc.ContainerOverrides))
	for name := range sc.ContainerOverrides {
		overrideNames = append(overrideNames, name)
	}
	sort.Strings(overrideNames)
	for _, name := range overrideNames {
		if !isSkipped(name) {
			add(name)
		}
	}

	if !sc.DefaultSkip {
		liveNames := make([]string, 0, len(liveList))
		for _, c := range liveList {
			liveNames = append(liveNames, c.Name)
		}
		sort.Strings(liveNames)
		for _, name := range liveNames {
			if !isSkipped(name) {
				add(name)
			}
		}
	}

	return out
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

func collectMandatoryReviews(sc ScheduleSettingsSummary) []db.MigrationReview {
	var reviews []db.MigrationReview

	if sc.SnapshotMode {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "snapshot_mode",
			Category:    "snapshots",
			Title:       "Snapshot mode requires manual review",
			Description: "AppData Backup had snapshotMode enabled to snapshot ZFS/Btrfs volumes before restarting containers. Vault does not silently approximate plugin snapshot hooks; review how you want container quiescing handled in Vault.",
		})
	}

	updateContainers := collectOverriddenContainers(sc, func(ov ContainerOverride) bool {
		return isYes(ov.UpdateContainer)
	})
	if sc.DefaultUpdateContainer || len(updateContainers) > 0 {
		desc := "AppData Backup was configured to auto-update containers after backup."
		if len(updateContainers) > 0 {
			desc = fmt.Sprintf("AppData Backup was configured to auto-update containers after backup (explicitly enabled for: %s).", strings.Join(updateContainers, ", "))
		}
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "update_after_backup",
			Category:    "update_after_backup",
			Title:       "Update-after-backup is not automatically migrated",
			Description: desc + " Vault separates backups from container updates; decide how you want to manage container updates.",
		})
	}

	if len(sc.ConfiguredHookSlots) > 0 {
		// SECURITY: List ONLY hook slot names — NEVER script file paths, contents, or secrets.
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "hook_scripts",
			Category:    "scripts",
			Title:       "Custom hook scripts require manual review",
			Description: fmt.Sprintf("AppData Backup defines custom script(s) in hook slot(s): %s. Vault never imports or executes migrated scripts automatically; review and replace any required pre/post actions manually.", strings.Join(sc.ConfiguredHookSlots, ", ")),
		})
	}

	if (sc.Notification != "" && !strings.EqualFold(sc.Notification, "disabled")) || sc.SuccessLogWanted || sc.UpdateLogWanted {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "notifications",
			Category:    "notifications",
			Title:       "Notification settings differ between AppData Backup and Vault",
			Description: fmt.Sprintf("AppData Backup notification level was %q (success log: %t, update log: %t). Vault manages notifications per-job and globally in Settings; review your Vault notification preferences.", sc.Notification, sc.SuccessLogWanted, sc.UpdateLogWanted),
		})
	}

	if sc.HasFlashBackupCopy {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "flash_backup_copy",
			Category:    "flash_backup_copy",
			Title:       "Secondary flash backup copy path requires review",
			Description: "AppData Backup copied USB flash archives to a secondary path (flashBackupCopy). Vault uses Replication or separate Jobs for secondary copies; decide whether to replicate or remove this behavior.",
		})
	}

	skipBackupContainers := collectOverriddenContainers(sc, func(ov ContainerOverride) bool {
		return isYes(ov.SkipBackup)
	})
	if sc.DefaultSkipBackup || len(skipBackupContainers) > 0 {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "skip_backup",
			Category:    "skip_backup",
			Title:       "Stop-without-backup behavior requires review",
			Description: "AppData Backup had skipBackup enabled (stopping/starting containers without archiving their data). Vault does not silently approximate stop-only containers; review your container selection.",
		})
	}

	ignoreErrContainers := collectOverriddenContainers(sc, func(ov ContainerOverride) bool {
		return isYes(ov.IgnoreErrors)
	})
	if sc.DefaultIgnoreErrors || len(ignoreErrContainers) > 0 {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "ignore_errors",
			Category:    "ignore_errors",
			Title:       "Ignore-backup-errors behavior is not migrated",
			Description: "AppData Backup was configured with ignoreBackupErrors. Vault always surfaces backup errors rather than silently ignoring them.",
		})
	}

	if sc.IgnoreExclusionCase {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "ignore_exclusion_case",
			Category:    "exclusions",
			Title:       "Case-insensitive exclusion matching requires review",
			Description: "AppData Backup had ignoreExclusionCase enabled. Vault evaluates path exclusions case-sensitively on Linux; review your exclusion patterns.",
		})
	}

	if sc.BackupVMMeta {
		reviews = append(reviews, db.MigrationReview{
			ReviewKey:   "extra_backup_targets",
			Category:    "extra_targets",
			Title:       "VM XML-only metadata requires manual review",
			Description: "AppData Backup backed up libvirt VM XML metadata only. Vault backs up full VMs (XML and disks); add any required VMs directly to this Vault Job or a dedicated Vault Job.",
		})
	}

	return reviews
}

func inferredContainersBySchedule(sets []db.MigrationSet, artifacts []db.MigrationArtifact) map[string][]string {
	setSched := make(map[int64]string, len(sets))
	for _, s := range sets {
		setSched[s.ID] = s.ScheduleKey
	}
	seenBySched := make(map[string]map[string]struct{})
	for _, a := range artifacts {
		if a.ArtifactType != ArtifactTypeContainerArchive {
			continue
		}
		name := strings.TrimSpace(a.ContainerName)
		if name == "" {
			continue
		}
		schedKey := setSched[a.SetID]
		if schedKey == "" {
			continue
		}
		if seenBySched[schedKey] == nil {
			seenBySched[schedKey] = make(map[string]struct{})
		}
		seenBySched[schedKey][name] = struct{}{}
	}
	out := make(map[string][]string, len(seenBySched))
	for schedKey, set := range seenBySched {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		out[schedKey] = names
	}
	return out
}

func effectiveScheduleSummary(sc ScheduleSettingsSummary, hasConfig bool, inferredContainers []string) ScheduleSettingsSummary {
	if hasConfig || sc.SettingsVersion > 0 || len(inferredContainers) == 0 {
		return sc
	}
	eff := sc
	eff.DefaultSkip = true
	eff.ContainerOrder = append([]string(nil), inferredContainers...)
	eff.ContainerOverrides = make(map[string]ContainerOverride, len(inferredContainers))
	for _, name := range inferredContainers {
		eff.ContainerOverrides[name] = ContainerOverride{Skip: "no"}
	}
	return eff
}

func collectOverriddenContainers(sc ScheduleSettingsSummary, pred func(ContainerOverride) bool) []string {
	var names []string
	for name, ov := range sc.ContainerOverrides {
		if pred(ov) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
