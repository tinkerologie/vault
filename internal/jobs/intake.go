// Package jobs implements the shared Job Intake policy for REST and MCP.
// Create and Update commit a Job and its items in one SQLite transaction.
// Scheduler reload, configuration flush scheduling and broadcast run afterward
// and have their own outcomes. Replication and import use separate paths.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// ScheduleReloader reloads the cron scheduler so a changed Job takes effect
// without a daemon restart. The scheduler never reloads on its own.
type ScheduleReloader = func() error

// ConfigChangeHook schedules a configuration flush after a mutation.
type ConfigChangeHook = func()

// PathValidator applies the browse handler's allowed-root policy to a
// caller-supplied folder path.
type PathValidator = func(string) error

// EmptyingCheck reports whether a Destination is being deleted together with its
// backup files. It is called inside a transaction, so it must not use the
// database. Destination Intake provides it.
type EmptyingCheck = func(destID int64) bool

// Runner is the slice of *runner.Runner that Job Intake needs. Declaring it
// here rather than taking the concrete type keeps the effects substitutable in
// tests without a live runner.
type Runner interface {
	Status() runner.RunStatus
	CancelJob(jobID int64) error
	CleanupJobStorageAsync(jobID int64, jobName string, dest db.StorageDestination, storagePaths []string)
	ForgetJobSnapshotsAsync(jobID int64, jobName string, dest db.StorageDestination, points []db.RestorePoint)
	SetJobFilesDeleted(jobID int64, deleted bool)
	Broadcast(data map[string]any)
}

// Intake is the Job Intake module. Construct one per process with New and
// share it between every adapter — REST and MCP both hold a pointer to the
// same instance, which makes "both enforce the same policy" a structural fact
// rather than a convention a future caller can break.
type Intake struct {
	db           *db.DB
	runner       Runner
	reload       ScheduleReloader
	onChange     ConfigChangeHook
	validatePath PathValidator
	emptying     EmptyingCheck
}

// New builds the Job Intake module.
//
// reload, onChange and validatePath may each be nil, in which case that effect
// or check is skipped — the daemon supplies all three, but the CLI and tests
// construct an Intake with fewer. reload in particular is passed as a
// late-bound closure by the API server, because routes are built before the
// scheduler exists.
func New(database *db.DB, r Runner, reload ScheduleReloader, onChange ConfigChangeHook, validatePath PathValidator) *Intake {
	return &Intake{db: database, runner: r, reload: reload, onChange: onChange, validatePath: validatePath}
}

// SetPathValidator installs the folder allow-list policy after construction.
// The browse handler that owns the policy is built after the Intake is.
func (i *Intake) SetPathValidator(fn PathValidator) { i.validatePath = fn }

// SetConfigChangeHook installs the configuration flush hook after construction.
func (i *Intake) SetConfigChangeHook(fn ConfigChangeHook) { i.onChange = fn }

// SetEmptyingCheck installs the check that keeps Jobs off a Destination while it
// is being deleted with its backup files. Without one, no Job is refused for it.
func (i *Intake) SetEmptyingCheck(fn EmptyingCheck) { i.emptying = fn }

// Create validates and commits a new Job and its items, then runs the effects.
func (i *Intake) Create(job db.Job, items []db.JobItem) (db.Job, []db.JobItem, error) {
	// New Jobs follow the Unraid Docker-tab order unless the caller chose
	// otherwise; the runner falls back to custom where userprefs.cfg is
	// absent (#798).
	if job.ContainerOrder == "" {
		job.ContainerOrder = db.ContainerOrderUnraid
	}
	if job.RespectAutostartDelays == nil {
		delays := job.ContainerOrder == db.ContainerOrderUnraid
		job.RespectAutostartDelays = &delays
	}
	// Cold VM backups keep the pre-#836 behaviour unless the caller chose.
	if job.VMShutdownTimeoutSeconds == 0 {
		job.VMShutdownTimeoutSeconds = db.DefaultVMShutdownTimeoutSeconds
	}
	if job.VMShutdownFailurePolicy == "" {
		job.VMShutdownFailurePolicy = db.VMShutdownPolicyForce
	}
	if job.AutoUpdateObserveSeconds == 0 {
		job.AutoUpdateObserveSeconds = db.DefaultAutoUpdateObserveSeconds
	}
	if err := i.checkRequest(&job, items); err != nil {
		return db.Job{}, nil, err
	}
	saved, savedItems, err := i.db.CreateJobWithItems(context.Background(), job, items, i.checkMutation(job, items))
	if err != nil {
		return db.Job{}, nil, saveError(err)
	}
	i.applyEffects()
	return saved, savedItems, nil
}

// Update replaces the Job at id. Nil items preserve the saved selection and
// a non-nil slice replaces it. An empty slice clears the selection.
func (i *Intake) Update(id int64, job db.Job, items []db.JobItem) (db.Job, []db.JobItem, error) {
	return i.UpdateUnchanged(id, job, items, time.Time{})
}

// UpdateUnchanged is Update for a caller that read the Job earlier: it returns
// ErrJobChanged when the Job's updated_at is no longer readAt (#1046). A zero
// readAt skips the check.
func (i *Intake) UpdateUnchanged(id int64, job db.Job, items []db.JobItem, readAt time.Time) (db.Job, []db.JobItem, error) {
	if err := i.checkRequest(&job, items); err != nil {
		return db.Job{}, nil, err
	}
	if current, err := i.db.GetJob(id); err == nil {
		if current.IsLegacyHistory() {
			if job.JobKind != "" && job.JobKind != db.JobKindLegacyHistory {
				return db.Job{}, nil, invalid("job_kind", "legacy history job kind cannot be changed")
			}
			if job.Enabled {
				return db.Job{}, nil, invalid("enabled", "legacy history jobs cannot be enabled")
			}
			if job.Schedule != "" || job.VerifySchedule != "" || job.FullBackupSchedule != "" || job.DrillSchedule != "" {
				return db.Job{}, nil, invalid("schedule", "legacy history jobs cannot have backup or verify schedules")
			}
		} else if current.IsProductionLocked() && job.Enabled {
			return db.Job{}, nil, ErrScheduleLocked
		}
		// Preserve migration ownership and schedule-lock invariants across
		// ordinary Job edits so REST/MCP cannot bypass migration unlock (#761).
		job.JobKind = current.JobKind
		job.MigrationSessionID = current.MigrationSessionID
		job.ScheduleLocked = current.ScheduleLocked
		// A caller that predates #798 omits these; keep the saved values.
		if job.ContainerOrder == "" {
			job.ContainerOrder = current.ContainerOrder
		}
		if job.RespectAutostartDelays == nil {
			job.RespectAutostartDelays = current.RespectAutostartDelays
		}
		if job.DefaultStopTimeoutSeconds == nil {
			job.DefaultStopTimeoutSeconds = current.DefaultStopTimeoutSeconds
		}
		// A caller that predates #799 omits snapshot_resume.
		if job.SnapshotResume == nil {
			job.SnapshotResume = current.SnapshotResume
		}
		// A caller that predates #801 omits auto_update_containers.
		if job.AutoUpdateContainers == nil {
			job.AutoUpdateContainers = current.AutoUpdateContainers
		}
		if job.AutoUpdateObserveSeconds == 0 {
			job.AutoUpdateObserveSeconds = current.AutoUpdateObserveSeconds
		}
		// Likewise a caller that predates #836.
		if job.VMShutdownTimeoutSeconds == 0 {
			job.VMShutdownTimeoutSeconds = current.VMShutdownTimeoutSeconds
		}
		if job.VMShutdownFailurePolicy == "" {
			job.VMShutdownFailurePolicy = current.VMShutdownFailurePolicy
		}
	}
	saved, savedItems, err := i.db.UpdateJobWithItems(context.Background(), id, job, items, func(state db.JobMutationState) error {
		if !readAt.IsZero() && state.Current != nil && !state.Current.UpdatedAt.Equal(readAt) {
			return ErrJobChanged
		}
		return i.checkMutation(job, items)(state)
	})
	if errors.Is(err, db.ErrNotFound) {
		return db.Job{}, nil, ErrJobNotFound
	}
	if err != nil {
		return db.Job{}, nil, saveError(err)
	}
	i.applyEffects()
	return saved, savedItems, nil
}

// Patch sets a Job's name, its enabled switch, or both, and leaves every other
// setting as saved (#1046). A nil field is not changed.
func (i *Intake) Patch(id int64, name *string, enabled *bool) (db.Job, []db.JobItem, error) {
	if name == nil && enabled == nil {
		return db.Job{}, nil, invalid("", "name or enabled is required")
	}
	if name != nil {
		if err := normalizeName(name); err != nil {
			return db.Job{}, nil, err
		}
	}
	saved, items, err := i.db.PatchJob(context.Background(), id, name, enabled, func(current db.Job) error {
		if enabled == nil || !*enabled {
			return nil
		}
		if current.IsLegacyHistory() {
			return invalid("enabled", "legacy history jobs cannot be enabled")
		}
		if current.IsProductionLocked() {
			return ErrScheduleLocked
		}
		return nil
	})
	if errors.Is(err, db.ErrNotFound) {
		return db.Job{}, nil, ErrJobNotFound
	}
	if err != nil {
		return db.Job{}, nil, err
	}
	i.applyEffects()
	return saved, items, nil
}

// saveError reports a Notification Channel selection naming a
// missing channel as a validation error, and so a container designated a
// Drill Target after checkDrillTargets ran (the database refuses the item).
func saveError(err error) error {
	if errors.Is(err, db.ErrUnknownNotificationChannel) || errors.Is(err, db.ErrTooManyNotificationChannels) {
		return invalidCause("notification_channel_ids", err, "%s", err.Error())
	}
	if errors.Is(err, db.ErrContainerIsDrillTarget) {
		return invalidCause("items", err, "%s; remove it as a drill target in Disaster Recovery first", strings.TrimPrefix(err.Error(), "insert job item: "))
	}
	return err
}

// DeleteOptions controls how far a Delete goes.
type DeleteOptions struct {
	// DeleteFiles also removes the Job's backup data from its storage
	// destination. The sweep runs asynchronously because a large backup on a
	// slow remote takes far longer than any caller will wait.
	DeleteFiles bool
}

// DeleteOutcome reports what the delete actually did, so an adapter can tell
// its caller whether work is still running in the background.
type DeleteOutcome struct {
	// CleanupStarted is true when a background storage sweep was launched.
	CleanupStarted bool
}

// Delete removes a Job and, optionally, its backup data.
//
// Returns ErrRestoreInProgress when a restore for this Job is running:
// interrupting one mid-write leaves half-restored data, and the delete would
// cascade-delete the restore's own records. A Job that is merely running (or
// queued) is cancelled first, best-effort — before this guard existed, delete
// removed the rows while the backup goroutine kept going, which is what made
// "delete" look like the only way to stop a job (issue #235).
//
// Where Proxmox Backup Server manages the retention, the backups stay on the
// server whatever opts says: only Vault's records go.
func (i *Intake) Delete(id int64, opts DeleteOptions) (DeleteOutcome, error) {
	// Refuse deleting any Legacy History Job regardless of deleteFiles so
	// imported legacy Restore Points are never cascade-deleted (ADR 0011).
	if job, jErr := i.db.GetJob(id); jErr == nil && job.IsLegacyHistory() {
		return DeleteOutcome{}, ErrLegacyHistoryProtected
	} else if jErr != nil && !errors.Is(jErr, db.ErrNotFound) {
		return DeleteOutcome{}, jErr
	}

	if i.runner != nil {
		if st := i.runner.Status(); st.Active && st.JobID == id && st.RunType == "restore" {
			return DeleteOutcome{}, ErrRestoreInProgress
		}
		_ = i.runner.CancelJob(id)
	}

	// When deleting backup files too, capture everything the cleanup needs
	// BEFORE removing the job row — the job and its restore points
	// cascade-delete, so they're gone once DeleteJob runs.
	type destCleanup struct {
		dest   db.StorageDestination
		paths  []string
		points []db.RestorePoint // for a PBS Destination, which has no paths; known after the delete
	}
	var (
		cleanupJobName string
		job            db.Job
		cleanups       []destCleanup
	)
	if opts.DeleteFiles && i.runner != nil {
		var jErr error
		job, jErr = i.db.GetJob(id)
		switch {
		case jErr == nil:
			if job.IsLegacyHistory() {
				return DeleteOutcome{}, invalid("deleteFiles", "cannot delete files on a legacy history job")
			}
			rps, rErr := i.db.ListRestorePoints(id)
			if rErr != nil {
				// A real DB error here means we can't enumerate what to
				// clean; fail loudly rather than silently leaking files.
				return DeleteOutcome{}, rErr
			}
			pathsByDest := make(map[int64][]string)
			destOrder := make([]int64, 0, 1+len(job.SecondaryDestinations))
			addDest := func(destID int64) {
				if destID <= 0 {
					return
				}
				if _, seen := pathsByDest[destID]; !seen {
					pathsByDest[destID] = nil
					destOrder = append(destOrder, destID)
				}
			}
			addDest(job.StorageDestID)
			for _, sd := range job.SecondaryDestinations {
				addDest(sd.StorageDestID)
			}
			for _, rp := range rps {
				effDest := db.EffectiveStorageDestID(rp, job)
				addDest(effDest)
				if rp.StoragePath != "" && effDest > 0 {
					pathsByDest[effDest] = append(pathsByDest[effDest], rp.StoragePath)
				}
			}
			for _, destID := range destOrder {
				dest, dErr := i.db.GetStorageDestination(destID)
				switch {
				case dErr == nil:
					if dest.IsReadOnlyLegacy() {
						return DeleteOutcome{}, invalid("deleteFiles", "cannot delete files on a read-only legacy storage destination")
					}
					if err := dest.Check(destsupport.DeleteBackups); err != nil {
						return DeleteOutcome{}, invalidCause("deleteFiles", err, "%s", err.Error())
					}
					if dest.Type == pbsdest.Type && !deststore.AppliesRetention(dest) {
						continue // PBS deletes the snapshots
					}
					cleanups = append(cleanups, destCleanup{dest: dest, paths: pathsByDest[destID]})
				case errors.Is(dErr, db.ErrNotFound):
					// Orphaned job/destination (issue #113): no destination to clean.
					log.Printf("job %d destination %d no longer exists; skipping storage cleanup for it", id, destID) // #nosec G706 //nolint:gosec // IDs are int64
				default:
					return DeleteOutcome{}, dErr
				}
			}
			cleanupJobName = job.Name
		case errors.Is(jErr, db.ErrNotFound):
			// Job already gone; DeleteJob below is idempotent.
		default:
			return DeleteOutcome{}, jErr
		}
	}

	pbsPoints, err := i.db.DeleteJobWithPBSPoints(id, func() {
		if i.runner != nil {
			i.runner.SetJobFilesDeleted(id, opts.DeleteFiles)
		}
	})
	if err != nil {
		if errors.Is(err, db.ErrApprovedRestoreRunning) {
			return DeleteOutcome{}, ErrRestoreInProgress
		}
		return DeleteOutcome{}, err
	}
	for _, rp := range pbsPoints {
		for n := range cleanups {
			if cleanups[n].dest.Type == pbsdest.Type && cleanups[n].dest.ID == db.EffectiveStorageDestID(rp, job) {
				cleanups[n].points = append(cleanups[n].points, rp)
			}
		}
	}
	cleanups = slices.DeleteFunc(cleanups, func(c destCleanup) bool { return c.dest.Type == pbsdest.Type && len(c.points) == 0 })
	for _, c := range cleanups {
		if c.dest.Type == pbsdest.Type {
			i.runner.ForgetJobSnapshotsAsync(id, cleanupJobName, c.dest, c.points)
			continue
		}
		i.runner.CleanupJobStorageAsync(id, cleanupJobName, c.dest, c.paths)
	}
	i.applyEffects()
	if i.runner != nil {
		i.runner.Broadcast(anomaly.ScopeDeletedEvent("job_id", id))
	}
	return DeleteOutcome{CleanupStarted: len(cleanups) > 0}, nil
}

// checkRequest validates fields and caller-supplied paths before taking the
// database write lock. The injected path validator can use the pool.
func (i *Intake) checkRequest(job *db.Job, items []db.JobItem) error {
	if err := normalize(job); err != nil {
		return err
	}
	if err := validateContainerItemSettings(items); err != nil {
		return err
	}
	if err := validateSQLiteItemSettings(items); err != nil {
		return err
	}
	if err := validateDrillImageSettings(items); err != nil {
		return err
	}
	if err := i.checkDrillTargets(items); err != nil {
		return err
	}
	return i.checkFolderPaths(items)
}

func (i *Intake) checkMutation(job db.Job, items []db.JobItem) func(db.JobMutationState) error {
	destID := job.StorageDestID
	return func(state db.JobMutationState) error {
		// Legacy History Jobs are read-only groupings of imported archives (ADR 0011).
		if current := state.Current; current != nil && current.IsLegacyHistory() {
			if job.Enabled {
				return invalid("enabled", "legacy history jobs cannot be enabled")
			}
			if job.Schedule != "" || job.VerifySchedule != "" || job.FullBackupSchedule != "" || job.DrillSchedule != "" {
				return invalid("schedule", "legacy history jobs cannot have backup or verify schedules")
			}
			if destID != current.StorageDestID {
				return invalid("storage_dest_id", "legacy history job destination cannot be changed")
			}
			if job.JobKind != "" && job.JobKind != db.JobKindLegacyHistory {
				return invalid("job_kind", "legacy history job kind cannot be changed")
			}
			if len(job.SecondaryDestinations) > 0 {
				return invalid("secondary_destinations", "legacy history jobs cannot have secondary destinations")
			}
		} else if current != nil && current.IsProductionLocked() && job.Enabled {
			return ErrScheduleLocked
		}
		// The persisted origin owns the destination of a replicated Job.
		if current := state.Current; current != nil && current.SourceID != 0 {
			if destID != current.StorageDestID {
				return invalid("storage_dest_id", "the destination of a replicated job follows its replication source and cannot be changed")
			}
			if len(job.SecondaryDestinations) > 0 {
				return invalid("secondary_destinations", "replicated jobs cannot have secondary destinations")
			}
		}
		if destID != 0 && !state.DestinationFound {
			return invalid("storage_dest_id", "storage destination %d not found", destID)
		}
		if state.DestinationFound && state.Destination.IsReadOnlyLegacy() && (state.Current == nil || !state.Current.IsLegacyHistory()) {
			return invalid("storage_dest_id", "cannot assign a backup job to a read-only legacy storage destination")
		}
		if i.emptying != nil && i.emptying(destID) {
			return ErrDestinationEmptying
		}
		var attached []db.StorageDestination
		overlapItems := items
		if overlapItems == nil {
			overlapItems = state.Items
		}
		if state.DestinationFound {
			if err := deststore.CheckTarget(state.Destination, false, job, overlapItems); err != nil {
				return invalidCause("storage_dest_id", err, "%s", err.Error())
			}
			attached = append(attached, state.Destination)
		}
		if reason, bad := folderSourceOverlap(localDestPath(state.Destination), overlapItems); bad {
			return invalid("", "%s", reason)
		}
		// Validate Secondary Destinations (#803 / ADR 0014).
		effectiveSecondaries := job.SecondaryDestinations
		if effectiveSecondaries == nil && state.Current != nil {
			effectiveSecondaries = state.Current.SecondaryDestinations
			for _, sd := range effectiveSecondaries {
				if destID > 0 && sd.StorageDestID == destID {
					return invalid("storage_dest_id", "primary storage destination %d is already attached as a secondary destination", destID)
				}
			}
		}
		for _, sd := range effectiveSecondaries {
			secDest, ok := state.SecondaryDestinations[sd.StorageDestID]
			if !ok {
				return invalid("secondary_destinations", "secondary storage destination %d not found", sd.StorageDestID)
			}
			if i.emptying != nil && i.emptying(sd.StorageDestID) {
				return ErrDestinationEmptying
			}
			if secDest.IsReadOnlyLegacy() {
				return invalid("secondary_destinations", "cannot assign a read-only legacy storage destination as a secondary destination")
			}
			if err := deststore.CheckTarget(secDest, true, job, overlapItems); err != nil {
				return invalidCause("secondary_destinations", err, "%s", err.Error())
			}
			if err := deststore.CheckTogether(attached, secDest); err != nil {
				return invalidCause("secondary_destinations", err, "%s", err.Error())
			}
			attached = append(attached, secDest)
			if reason, bad := folderSourceOverlap(localDestPath(secDest), overlapItems); bad {
				return invalid("", "%s", reason)
			}
		}
		if err := deststore.CheckOptions(job, attached); err != nil {
			return invalidCause("", err, "%s", err.Error())
		}
		return checkSharedStorageFolders(state, overlapItems, destID, effectiveSecondaries)
	}
}

// checkSharedStorageFolders refuses items that would be stored in one folder,
// where the later one replaces the earlier (#1045). A clash the Job already
// has is let through, so that the Job can still be edited and repaired; its
// runs back up the first item and fail the others.
func checkSharedStorageFolders(state db.JobMutationState, items []db.JobItem, destID int64, secondaries []db.JobDestination) error {
	attached := map[int64]bool{}
	if state.Current != nil {
		attached[state.Current.StorageDestID] = true
		for _, sd := range state.Current.SecondaryDestinations {
			attached[sd.StorageDestID] = true
		}
	}
	var storedAs, storedAsBefore []func(string) string
	add := func(id int64, dest db.StorageDestination) {
		form := func(folder string) string { return storage.StoredPath(dest.Type, folder) }
		storedAs = append(storedAs, form)
		if attached[id] {
			storedAsBefore = append(storedAsBefore, form)
		}
	}
	add(destID, state.Destination)
	for _, sd := range secondaries {
		add(sd.StorageDestID, state.SecondaryDestinations[sd.StorageDestID])
	}
	_, shared, owners := db.SplitSharedStorageFolders(items, storedAs...)
	if len(shared) == 0 {
		return nil
	}
	_, had, _ := db.SplitSharedStorageFolders(state.Items, storedAsBefore...)
	known := make(map[string]int, len(had))
	for _, item := range had {
		known[item.StorageFolder()]++
	}
	for n, item := range shared {
		if folder := item.StorageFolder(); known[folder] > 0 {
			known[folder]--
			continue
		}
		return invalid("items", "%s %q and %s %q would be stored in the same backup folder, and one would replace the other; give one of them another name or remove it",
			owners[n].ItemType, owners[n].ItemName, item.ItemType, item.ItemName)
	}
	return nil
}

// checkFolderPaths applies the allowed-root policy to every folder item.
func (i *Intake) checkFolderPaths(items []db.JobItem) error {
	for _, item := range items {
		if item.ItemType == "plugin" {
			// The name becomes a path component under the plugins directory.
			if _, err := safepath.NormalizeComponent(item.ItemName); err != nil {
				return invalid("items", "plugin item name must be a single folder name")
			}
			continue
		}
		if item.ItemType != "folder" {
			continue
		}
		if err := checkFlashSettings(item); err != nil {
			return err
		}
		path, err := folderSourcePath(item)
		if err != nil {
			return invalid("items", "folder item settings must be valid JSON")
		}
		if path == "" {
			continue
		}
		if i.validatePath != nil {
			if err = i.validatePath(path); err != nil {
				return invalid("items", "folder path must be under /mnt, /boot, or a discovered ZFS mountpoint")
			}
		}
		// The allow-list above is lexical; this also follows symlinks.
		if _, err = safepath.CheckFolderLocation(path); err != nil {
			return invalid("items", "%s", err.Error())
		}
	}
	return nil
}

// localDestPath returns the configured local path, if any.
func localDestPath(dest db.StorageDestination) string {
	if dest.Type != "local" {
		return ""
	}
	var cfg struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(dest.Config), &cfg) != nil {
		return ""
	}
	return cfg.Path
}

// applyEffects runs after persistence. Reload errors are logged and the later
// effects still run. The daemon's hook schedules a best-effort flush.
// Broadcast may block while queuing and does not guarantee client delivery.
// A panic stops the later effects without undoing the committed write.
func (i *Intake) applyEffects() {
	if i.reload != nil {
		if err := i.reload(); err != nil {
			log.Printf("Warning: scheduler reload failed: %v", err)
		}
	}
	if i.onChange != nil {
		i.onChange()
	}
	if i.runner != nil {
		// A `config_changed` WebSocket event so dashboards / 3-2-1 compliance
		// widgets / recovery plans re-fetch derived state without a full page
		// reload.
		i.runner.Broadcast(map[string]any{
			"type":   "config_changed",
			"entity": "job",
		})
	}
}

// checkFlashSettings validates the scope settings of a Flash Drive item. Other
// folder items are left alone; malformed JSON is reported by the path check.
func checkFlashSettings(item db.JobItem) error {
	var settings map[string]any
	if json.Unmarshal([]byte(item.Settings), &settings) != nil || !flash.IsItem(item.ItemType, settings) {
		return nil
	}
	if err := flash.ValidateSettings(settings); err != nil {
		return invalidCause("items", err, "Flash Drive item: %s", err.Error())
	}
	return nil
}
