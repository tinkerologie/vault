package runner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/storage"
)

// fanoutTarget represents one destination (Primary or Secondary) participating
// in a multi-Destination Backup Run (#803 / ADR 0014).
type fanoutTarget struct {
	dest         db.StorageDestination
	role         string             // db.JobRunDestRolePrimary or db.JobRunDestRoleSecondary
	override     *db.JobDestination // nil for Primary
	preflightErr error
	breakerOpen  bool
	bt           backupTypeResult
	basePath     string

	// Populated during fan-out.
	status         string
	errMsg         string
	restorePointID int64
	sizeBytes      int64
	itemsDone      int
	itemsFailed    int
	startedAt      time.Time
	completedAt    time.Time
}

func (t *fanoutTarget) healthy() bool {
	return t.preflightErr == nil && !t.breakerOpen && t.dest.ID > 0
}

type capturedItemEntry struct {
	engineItem engine.BackupItem
	dbItem     db.JobItem
	tmpDir     string
	cleanup    func()
	result     *engine.BackupResult
	vmMeta     map[string]any
}

// runMultiDestJob executes a Backup Run for a Job with one or more Secondary
// Destinations (#803 / ADR 0014):
//
//  1. Preflight & circuit-breaker checks run per Destination so a broken
//     Primary does not prevent healthy Secondaries from completing.
//  2. Workloads (including Docker containers) are stopped and captured ONCE
//     locally into a frozen staging capture, then containers restart at once.
//  3. Healthy Destinations receive the frozen capture concurrently (bounded by
//     job.EffectiveUploadConcurrency()), supporting any mix of Classic and
//     Deduplicated Destinations.
//  4. Each succeeded Destination records its own RestorePoint (with
//     storage_dest_id and independent Backup Chain), JobRunDestination row,
//     post-backup verification, and independent per-Destination retention.
//  5. Mixed outcomes finish as "partial" and skip automatic full-Job retries;
//     auto-retry fires only when all Destinations fail.
//
// Caller holds r.mu.
func (r *Runner) runMultiDestJob(job db.Job, items []db.JobItem, opts runOptions) {
	jobID := job.ID
	targets := r.prepareFanoutTargets(job)

	var healthy []*fanoutTarget
	anyPreflightFailed := false
	for i := range targets {
		if targets[i].healthy() {
			healthy = append(healthy, &targets[i])
		} else if targets[i].preflightErr != nil && !targets[i].breakerOpen {
			anyPreflightFailed = true
		}
	}

	// If every destination is down/open, record a skipped run just like the
	// single-destination path (and schedule a retry only when at least one
	// failed preflight rather than all having open breakers).
	if len(healthy) == 0 {
		r.recordAllDestinationsUnavailable(job, targets, opts, anyPreflightFailed)
		return
	}

	// Reconcile auto-include containers (#324).
	if job.AutoIncludeContainers {
		r.reconcileAutoIncludeContainers(job, &items)
	}

	// Adaptive backups gate (#240).
	if job.AdaptiveEnabled && !opts.manual {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		reason := r.adaptiveBusyReason(probeCtx, items)
		probeCancel()
		if reason != "" && r.adaptivePostpone(jobID, job.Name, reason) {
			return
		}
	}
	r.adaptiveClearPostpone(jobID)

	// Resolve independent backup chain per healthy destination.
	for _, t := range healthy {
		t.bt = r.resolveBackupTypeForDest(job, t.dest.ID, opts)
	}
	runBackupType := healthy[0].bt.BackupType
	if targets[0].healthy() {
		runBackupType = targets[0].bt.BackupType
	}

	// Stale-item detection (#119 / #138).
	var ok bool
	items, ok = r.filterStaleItems(job, items, runBackupType, opts)
	if !ok {
		return
	}

	itemsToBackUp := len(items) - countCoordinateOnly(items)
	run := db.JobRun{
		JobID:        job.ID,
		Status:       "running",
		BackupType:   runBackupType,
		ItemsTotal:   itemsToBackUp,
		RetryAttempt: opts.retryAttempt,
		RetryOfRunID: opts.retryOfRunIDPtr(),
	}
	runID, err := r.db.CreateJobRun(run)
	if err != nil {
		log.Printf("runner: failed to create job run for job %d: %v", jobID, err)
		return
	}
	run.ID = runID
	jobStart := time.Now().UTC()
	defer r.forgetHealthGroup(runID)

	userCancelled := false
	if r.deadMansSwitch != nil {
		r.deadMansSwitch.JobStarted(job.ID)
		defer func() { r.reportDeadMansSwitch(job, run, opts, userCancelled) }()
	}

	// Persist initial per-destination rows immediately so live observers see
	// every target (including any that already failed preflight/breaker).
	for i := range targets {
		t := &targets[i]
		t.startedAt = jobStart
		if !t.healthy() {
			doneAt := time.Now().UTC()
			t.status = "failed"
			t.completedAt = doneAt
			if t.preflightErr != nil {
				t.errMsg = t.preflightErr.Error()
			} else {
				t.errMsg = "storage destination unavailable"
			}
			_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
				JobRunID:        runID,
				StorageDestID:   t.dest.ID,
				StorageDestName: t.dest.Name,
				Role:            t.role,
				Status:          t.status,
				Error:           t.errMsg,
				StartedAt:       &t.startedAt,
				CompletedAt:     &t.completedAt,
			})
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("Destination %q (%s) skipped: %s", t.dest.Name, t.role, t.errMsg),
				map[string]any{"storage_dest_id": t.dest.ID, "destination": t.dest.Name, "role": t.role, "error": t.errMsg})
		} else {
			t.status = "running"
			_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
				JobRunID:        runID,
				StorageDestID:   t.dest.ID,
				StorageDestName: t.dest.Name,
				Role:            t.role,
				Status:          "running",
				StartedAt:       &t.startedAt,
			})
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDiag := r.newRunDiag(runID)
	ctx = storage.WithDiagStats(ctx, runDiag)
	ctx = r.withProgressReporter(ctx)

	r.cancelMu.Lock()
	r.cancelFn = cancel
	r.cancellingJobID = jobID
	r.cancellingRunID = runID
	r.cancelMu.Unlock()
	defer func() {
		r.cancelMu.Lock()
		r.cancelFn = nil
		r.cancellingJobID = 0
		r.cancellingRunID = 0
		r.cancelMu.Unlock()
	}()

	defer func() {
		r.setRunStatus(nil)
		if rec := recover(); rec != nil {
			log.Printf("runner: PANIC during multi-dest job %d run %d: %v", jobID, runID, rec)
			run.Status = "failed"
			run.Log = fmt.Sprintf("Internal error (panic): %v", rec)
			r.runLog(runID, runLogLevelError, fmt.Sprintf("Internal error (panic): %v", rec), nil)
			if len(healthy) > 0 {
				r.scheduleRetryIfDue(&run, job, healthy[0].dest, opts)
			}
			_ = r.db.UpdateJobRun(run)
			r.broadcast(map[string]any{
				"type":   "job_run_completed",
				"job_id": jobID,
				"run_id": runID,
				"status": "failed",
			})
			if r.evaluator != nil {
				r.evaluator.EnqueueRun(runID)
			}
		}
	}()

	destNames := make([]string, 0, len(targets))
	for _, t := range targets {
		destNames = append(destNames, t.dest.Name)
	}
	r.broadcast(map[string]any{
		"type":         "job_run_started",
		"job_id":       jobID,
		"run_id":       runID,
		"job_name":     job.Name,
		"run_type":     "backup",
		"items_total":  itemsToBackUp,
		"destinations": destNames,
	})
	r.setRunStatus(&RunStatus{
		Active:     true,
		JobID:      jobID,
		RunID:      runID,
		JobName:    job.Name,
		RunType:    "backup",
		ItemsTotal: itemsToBackUp,
		StartedAt:  time.Now().Format(time.RFC3339),
	})

	r.lastProgressMu.Lock()
	r.lastProgress = time.Now()
	r.lastProgressMu.Unlock()

	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	r.startStallWatchdog(ctx, watchdogDone, cancel, jobID, runID, 5*time.Minute, stallWarnInterval, stallCancelTimeout)

	startedDetails := map[string]any{
		"job_id":       jobID,
		"run_id":       runID,
		"items":        len(items),
		"items_list":   jobItemNames(items),
		"job_name":     job.Name,
		"backup_type":  runBackupType,
		"destination":  targets[0].dest.Name,
		"destinations": destNames,
	}
	if job.Schedule != "" {
		startedDetails["schedule"] = job.Schedule
	}
	r.logActivity("info", "backup", fmt.Sprintf("Backup started, job=%q", job.Name), structuredDetails(startedDetails))
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Run details: job=%q, job_id=%d, run_id=%d, destinations=%s, items=%d, backup_type=%s",
			job.Name, jobID, runID, strings.Join(destNames, ", "), len(items), runBackupType),
		startedDetails)

	timestamp := time.Now().Format("2006-01-02_150405")
	for _, t := range healthy {
		t.basePath = uniqueRunPath(t.dest, fmt.Sprintf("%s/%s", job.Name, timestamp), runID)
	}

	// Resolve encryption passphrase if job has age encryption enabled.
	var encryptPassphrase string
	if job.Encryption == "age" {
		encryptPassphrase = r.resolvePassphrase()
		if encryptPassphrase == "" {
			r.failAllHealthyTargets(runID, healthy, "encryption enabled but no passphrase configured in settings")
			run.Status = "failed"
			run.Log = "Encryption enabled but no passphrase configured in settings\n"
			r.runLog(runID, runLogLevelError, "Encryption enabled but no passphrase configured in settings", nil)
			r.scheduleRetryIfDue(&run, job, healthy[0].dest, opts)
			_ = r.db.UpdateJobRun(run)
			r.broadcast(map[string]any{"type": "job_run_completed", "job_id": jobID, "run_id": runID, "status": "failed"})
			return
		}
	}

	// Execute pre-script if configured.
	if job.PreScript != "" {
		output, err := runScript(job.PreScript, defaultScriptTimeout, scriptContextEnv(job, runID, "starting"))
		if err != nil {
			r.failAllHealthyTargets(runID, healthy, fmt.Sprintf("pre-script failed: %v", err))
			run.Status = "failed"
			run.Log = fmt.Sprintf("Pre-script failed: %v\nOutput: %s", err, output)
			r.runLog(runID, runLogLevelError, fmt.Sprintf("Pre-script failed: %v", err),
				map[string]any{"output": strings.TrimSpace(output)})
			r.scheduleRetryIfDue(&run, job, healthy[0].dest, opts)
			_ = r.db.UpdateJobRun(run)
			r.logActivity("error", "backup",
				fmt.Sprintf("Pre-script failed, job=%q", job.Name),
				terminalDetails(map[string]any{
					"job_id": jobID, "run_id": runID, "script": job.PreScript, "error": err.Error(),
				}))
			r.broadcast(map[string]any{"type": "job_run_completed", "job_id": jobID, "run_id": runID, "status": "failed"})
			return
		}
	}

	// Choose staging destination for local frozen capture: prefer healthy local
	// primary (respecting StageBesideDestination), else first healthy local,
	// else primary.
	stageDest := healthy[0].dest
	for _, t := range healthy {
		if t.dest.Type == "local" {
			stageDest = t.dest
			break
		}
	}

	// Container orchestration setup (identical to single-dest: containers stop
	// ONCE per item / group / stop_all batch and restart immediately after
	// capture before remote fan-out begins).
	var containerPlan containerOrderPlan
	if hasContainerItems(items) {
		containerPlan = r.resolveContainerOrder(job, items)
		if job.ContainerMode == "stop_all" {
			items = applyContainerOrder(items, containerPlan.Start)
		} else {
			items = layoutContainerUnits(items, groupContainerUnits(containerPlan.Start))
		}
		r.logContainerOrder(runID, containerPlan)
		r.reconcileContainerUpdates(ctx, runID)
	}

	resolvedIDs := make(map[string]string)
	if hasContainerItems(items) {
		if ch, err := engine.NewContainerHandler(); err == nil {
			if current, err := ch.ListItems(); err == nil {
				byName := make(map[string]string, len(current))
				for _, c := range current {
					if id, ok := c.Settings["id"].(string); ok {
						byName[c.Name] = id
					}
				}
				for _, item := range items {
					if item.ItemType == "container" {
						if currentID, ok := byName[item.ItemName]; ok && currentID != item.ItemID {
							resolvedIDs[item.ItemName] = currentID
						}
					}
				}
			}
		}
	}

	if anySnapshotResume(job, items) {
		r.reapSnapshots(ctx, runID)
	}

	globalExcludes := r.globalExcludePaths()
	labelExclusions, _ := r.db.GetSettingBool("label_exclusions_enabled", docsmeta.DefaultBool("label_exclusions_enabled"))
	appdataPath := r.appdataPath()

	// Earliest parent across healthy destinations for probeItem (nil if any
	// healthy destination needs a full capture).
	probeParent := func(item db.JobItem) *db.RestorePoint {
		var earliest *db.RestorePoint
		for _, t := range healthy {
			if t.bt.BackupType == "full" || t.bt.ParentRP == nil || !itemCapturedInParentRP(t.bt.ParentRP, item.ItemName) {
				return nil
			}
			if earliest == nil || t.bt.ParentRP.CreatedAt.Before(earliest.CreatedAt) {
				earliest = t.bt.ParentRP
			}
		}
		return earliest
	}
	probeItem := func(item db.JobItem) engine.BackupItem {
		settings, _ := item.ParsedSettings()
		bi := engine.BackupItem{
			Name:     item.ItemName,
			Type:     item.ItemType,
			Settings: containerItemSettings(job, settings, globalExcludes, appdataPath, labelExclusions),
		}
		bi.Settings["id"] = item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			bi.Settings["id"] = resolved
		}
		if p := probeParent(item); p != nil {
			bi.Settings["changed_since"] = p.CreatedAt.Format(time.RFC3339)
		}
		return bi
	}

	var groups *containerOrchestration
	if job.ContainerMode != "stop_all" && hasContainerItems(items) {
		groups = r.newContainerOrchestration(runID, job, containerPlan, stageDest, probeItem)
		defer groups.abandon()
	}

	if job.ContainerMode == "stop_all" {
		var cleanupDumps func()
		ctx, cleanupDumps = r.preStopDatabaseDumps(ctx, runID, items, resolvedIDs, stageDest)
		defer cleanupDumps()
	}

	stopFailures := map[string]error{}
	var stopAll *stopAllBatch
	if job.ContainerMode == "stop_all" && hasContainerItems(items) {
		stopAll = r.newStopAllBatch(runID, job, containerPlan, probeItem)
		defer stopAll.abandon()
		stopFailures = stopAll.begin(ctx, items, resolvedIDs)
	}

	// Phase 1: Single-capture every Backup Item locally into a frozen staging dir.
	var (
		capturedItems         []capturedItemEntry
		captureFailedCount    int
		captureFailedNames    []string
		captureFailedResults  []map[string]any
		itemsWithSkips        int
		itemsWithDumpFailures int
		vmShutdownNotes       []string
		vmShutdownAborts      int
		vaultRestarted        = map[string]bool{}
		flashRuns             = map[string]flash.Options{}
	)
	defer func() {
		for _, c := range capturedItems {
			if c.cleanup != nil {
				c.cleanup()
			}
		}
	}()

	for itemIdx, item := range items {
		if ctx.Err() != nil {
			break
		}
		groups.step(ctx, item, stopFailures)
		stopAll.step(item.ItemName)

		var settings map[string]any
		if err := json.Unmarshal([]byte(item.Settings), &settings); err != nil {
			settings = make(map[string]any)
		}
		itemID := item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			itemID = resolved
		}

		backupItem := engine.BackupItem{
			Name: item.ItemName,
			Type: item.ItemType,
			Settings: map[string]any{
				"id":    itemID,
				"image": settings["image"],
				"state": settings["state"],
			},
			Compression: engine.JoinCompression(job.Compression, job.CompressionLevel),
		}

		if db.CoordinateOnly(settings) && item.ItemType == "container" {
			if stopErr := stopFailures[item.ItemName]; stopErr != nil {
				r.runLog(runID, runLogLevelWarn,
					fmt.Sprintf("%s (Coordinate stop/start only, Container Group %q) did not stop: %v", item.ItemName, db.ContainerGroupName(settings), stopErr),
					map[string]any{"item_name": item.ItemName, "container_group": db.ContainerGroupName(settings), "error": stopErr.Error()})
			}
			continue
		}

		if item.ItemType == "container" && stopFailures[item.ItemName] != nil {
			stopErr := stopFailures[item.ItemName]
			captureFailedCount++
			captureFailedNames = append(captureFailedNames, item.ItemName)
			captureFailedResults = append(captureFailedResults, map[string]any{
				"name":     item.ItemName,
				"type":     item.ItemType,
				"item_id":  item.ItemID,
				"settings": item.Settings,
				"status":   "failed",
				"error":    stopErr.Error(),
			})
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Failed: %s (%s): %v", item.ItemName, item.ItemType, stopErr),
				map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stopErr.Error()})
			continue
		}

		itemCtx := ctx
		if item.ItemType == "container" {
			maps.Copy(backupItem.Settings, containerItemSettings(job, settings, globalExcludes, appdataPath, labelExclusions))
			if job.ContainerMode == "stop_all" {
				backupItem.Settings["no_stop"] = true
				itemCtx = stopAll.prepare(ctx, item.ItemName, backupItem.Settings)
			} else {
				itemCtx = groups.prepare(ctx, item.ItemName, backupItem.Settings)
			}
		}

		// Determine whether ANY healthy destination requires a full capture of
		// this item (e.g. newly attached Secondary or missed run).
		needFullCapture := false
		var earliestTarget *fanoutTarget
		for _, t := range healthy {
			if t.bt.BackupType == "full" || t.bt.ParentRP == nil || !itemCapturedInParentRP(t.bt.ParentRP, item.ItemName) {
				needFullCapture = true
				break
			}
			if earliestTarget == nil || t.bt.ParentRP.CreatedAt.Before(earliestTarget.bt.ParentRP.CreatedAt) {
				earliestTarget = t
			}
		}

		flashOpts, isFlash := forwardFlashSettings(backupItem.Settings, item.ItemType, settings)
		if isFlash {
			flashRuns[item.ItemName] = flashOpts
			if !needFullCapture && earliestTarget != nil && flashScopeChanged(earliestTarget.bt.ParentRP, item, flashOpts) {
				needFullCapture = true
			}
		}

		if item.ItemType == "vm" {
			maps.Copy(backupItem.Settings, settings)
			backupItem.Settings["id"] = itemID
			backupItem.Settings["backup_mode"] = job.VMMode
			if needFullCapture {
				backupItem.Settings["backup_type"] = "full"
			} else {
				backupItem.Settings["backup_type"] = earliestTarget.bt.BackupType
				if cp := vmCheckpointFromRPMeta(earliestTarget.bt.ParentRP.Metadata, item.ItemName); cp != "" {
					backupItem.Settings["parent_checkpoint"] = cp
				}
			}
			backupItem.Settings["backup_run_id"] = runID
			applyVMShutdownSettings(backupItem.Settings, job)
		}

		if !needFullCapture && earliestTarget != nil && classicDiffListingType(item.ItemType) {
			backupItem.Settings["changed_since"] = earliestTarget.bt.ParentRP.CreatedAt.Format(time.RFC3339)
			r.setSQLiteReference(backupItem.Settings, item.ItemType, earliestTarget.bt.ParentRP)
			// Load parent listing from earliest Classic target so stale-mtime
			// new files are never missed (#320). If no Classic parent listing
			// is available, degrade to full capture.
			if !earliestTarget.dest.DedupEnabled {
				var listingPaths []string
				var volumeListingPaths map[string][]string
				var volumeResolvedSources map[string]string
				if item.ItemType == "folder" || item.ItemType == "plugin" {
					listingPaths = r.loadParentListingPaths(earliestTarget.bt.ParentRP, earliestTarget.dest, item.ItemName, encryptPassphrase)
				} else {
					volumeListingPaths, volumeResolvedSources = r.loadParentVolumeListingPaths(earliestTarget.bt.ParentRP, earliestTarget.dest, item.ItemName, encryptPassphrase)
				}
				applyClassicDiffListing(backupItem.Settings, item.ItemType, listingPaths, volumeListingPaths, volumeResolvedSources)
			} else {
				// Dedup-backed earliest parent has no classic tar listing
				// sidecar; take a full local capture so classic destinations
				// and dedup chunking both have complete data.
				delete(backupItem.Settings, "changed_since")
			}
		}

		if item.ItemType == "folder" {
			backupItem.Settings["path"] = settings["path"]
			backupItem.Settings["preset"] = settings["preset"]
			if merged := mergeExclusions(settings["exclude_paths"], globalExcludes); len(merged) > 0 {
				backupItem.Settings["exclude_paths"] = merged
			}
		}
		forwardSQLiteSetting(backupItem.Settings, item.ItemType, settings)
		if item.ItemType == "plugin" {
			if merged := mergeExclusions(settings["exclude_paths"], globalExcludes); len(merged) > 0 {
				backupItem.Settings["exclude_paths"] = merged
			}
		}
		if item.ItemType == "zfs" {
			maps.Copy(backupItem.Settings, settings)
			if needFullCapture {
				backupItem.Settings["backup_type"] = "full"
			} else {
				backupItem.Settings["backup_type"] = earliestTarget.bt.BackupType
				if ps := zfsSnapshotFromRPMeta(earliestTarget.bt.ParentRP.Metadata, item.ItemName); ps != "" {
					backupItem.Settings["parent_snapshot"] = ps
				}
			}
		}

		r.broadcast(map[string]any{
			"type":        "item_backup_start",
			"job_id":      jobID,
			"run_id":      runID,
			"item_name":   item.ItemName,
			"item_type":   item.ItemType,
			"items_total": itemsToBackUp,
			"items_done":  len(capturedItems),
		})
		r.broadcast(map[string]any{
			"type":      "backup_phase",
			"job_id":    jobID,
			"run_id":    runID,
			"phase":     "staging",
			"item_name": item.ItemName,
			"item_type": item.ItemType,
		})
		r.updateRunProgress(len(capturedItems), captureFailedCount, item.ItemName)
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Capturing %s (%s) once for %d destination(s) — item %d of %d",
				item.ItemName, item.ItemType, len(healthy), itemIdx+1, len(items)),
			map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "destinations": len(healthy)})

		stageCtx, vmCapture := withVMShutdownCapture(itemCtx, item.ItemType)
		tmpDir, stageResult, cleanup, stageErr := r.stageItemLocally(stageCtx, runID, backupItem, stageDest)
		vmMeta, vmNote := r.noteVMShutdown(runID, job, item.ItemName, vmCapture, stageErr)
		if vmNote != "" {
			vmShutdownNotes = append(vmShutdownNotes, vmNote)
			vmShutdownAborts++
		}
		if stageErr != nil {
			if ctx.Err() != nil {
				break
			}
			captureFailedCount++
			captureFailedNames = append(captureFailedNames, item.ItemName)
			failedEntry := map[string]any{
				"name":     item.ItemName,
				"type":     item.ItemType,
				"item_id":  item.ItemID,
				"settings": item.Settings,
				"status":   "failed",
				"error":    stageErr.Error(),
			}
			maps.Copy(failedEntry, vmMeta)
			captureFailedResults = append(captureFailedResults, failedEntry)
			r.broadcast(map[string]any{
				"type":        "item_backup_failed",
				"job_id":      jobID,
				"run_id":      runID,
				"item_name":   item.ItemName,
				"item_type":   item.ItemType,
				"items_total": itemsToBackUp,
				"items_done":  len(capturedItems),
				"error":       stageErr.Error(),
			})
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Capture failed: %s (%s): %v", item.ItemName, item.ItemType, stageErr),
				map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stageErr.Error()})
			continue
		}

		capturedItems = append(capturedItems, capturedItemEntry{
			engineItem: backupItem,
			dbItem:     item,
			tmpDir:     tmpDir,
			cleanup:    cleanup,
			result:     stageResult,
			vmMeta:     vmMeta,
		})
		r.broadcast(map[string]any{
			"type":        "item_staged",
			"job_id":      jobID,
			"run_id":      runID,
			"item_name":   item.ItemName,
			"item_type":   item.ItemType,
			"items_total": itemsToBackUp,
		})
	}

	// Containers restart IMMEDIATELY after single capture, before fan-out starts!
	groups.finishActive(ctx)
	stopAll.release()

	var restartFailures map[string]error
	if remaining := stopAll.remainingDown(); len(remaining) > 0 {
		stoppedIDs := make([]string, len(remaining))
		for i, c := range remaining {
			stoppedIDs[i] = c.ID
		}
		r.broadcast(map[string]any{
			"type":   "containers_restarting_all",
			"job_id": jobID,
			"count":  len(stoppedIDs),
		})
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Restarting %d container(s) before multi-destination fan-out", len(stoppedIDs)), nil)
		restartFailures = stopAll.restartRemaining(ctx)
	}
	if restartFailures == nil {
		restartFailures = map[string]error{}
	}
	if groups != nil {
		maps.Copy(restartFailures, groups.restartFailures)
	}
	if stopAll != nil {
		maps.Copy(restartFailures, stopAll.restartFailures)
	}
	if groups != nil {
		markBatchRestarted(vaultRestarted, groups.outcomes, restartFailures)
	}
	if stopAll != nil {
		markBatchRestarted(vaultRestarted, stopAll.outcomes, restartFailures)
	}

	// Record item-level capture notes (skips, database dumps, snapshot-resume).
	baseItemResults := make([]map[string]any, 0, len(capturedItems)+len(captureFailedResults))
	baseItemResults = append(baseItemResults, captureFailedResults...)
	for _, c := range capturedItems {
		var itemSize int64
		if c.result != nil {
			for _, f := range c.result.Files {
				itemSize += f.Size
			}
		}
		resEntry := map[string]any{
			"name":       c.dbItem.ItemName,
			"type":       c.dbItem.ItemType,
			"item_id":    c.dbItem.ItemID,
			"settings":   c.dbItem.Settings,
			"status":     "ok",
			"size_bytes": itemSize,
		}
		if job.VerifyBackup {
			resEntry["verified"] = true
		}
		markUnchanged(resEntry, c.result)
		if skipped := markSkippedFiles(resEntry, c.result); len(skipped) > 0 {
			itemsWithSkips++
			r.runLog(runID, runLogLevelWarn,
				skippedFilesMessage(c.dbItem.ItemName, c.dbItem.ItemType, skipped),
				map[string]any{"item_name": c.dbItem.ItemName, "item_type": c.dbItem.ItemType, "skipped_files": skipped})
		}
		if r.noteDatabaseDump(runID, jobID, c.dbItem.ItemName, resEntry, c.result) {
			itemsWithDumpFailures++
		}
		r.noteSnapshotResume(runID, c.dbItem.ItemName, resEntry, c.result)
		markVaultRestarted(vaultRestarted, c.dbItem.ItemName, c.result)
		maps.Copy(resEntry, c.vmMeta)
		baseItemResults = append(baseItemResults, resEntry)
	}
	if groups != nil {
		annotateBatchResults(baseItemResults, groups.outcomes)
	}
	if stopAll != nil {
		annotateBatchResults(baseItemResults, stopAll.outcomes)
	}
	restartFailedNames := applyRestartFailures(baseItemResults, restartFailures)
	var unreportedRestart []string
	baseItemResults, unreportedRestart = addUnreportedRestartFailures(baseItemResults, restartFailures)
	for _, name := range append(restartFailedNames, unreportedRestart...) {
		captureFailedCount++
		captureFailedNames = append(captureFailedNames, name)
	}

	// Phase 2: Bounded concurrent fan-out from frozen capture to all healthy destinations.
	// Hold destination shared maintenance locks in deterministic ascending ID
	// order across delivery so concurrent GC / orphan deletion cannot race with
	// writes (released before retention pruning acquires exclusive locks).
	if len(capturedItems) > 0 && ctx.Err() == nil {
		releaseDestHolds, holdErr := r.holdFanoutDestinations(ctx, healthy)
		if holdErr != nil {
			r.failAllHealthyTargets(runID, healthy, fmt.Sprintf("cancelled waiting for destination maintenance lock: %v", holdErr))
		} else {
			r.broadcast(map[string]any{
				"type":         "backup_phase",
				"job_id":       jobID,
				"run_id":       runID,
				"phase":        "uploading",
				"count":        len(capturedItems),
				"destinations": len(healthy),
			})
			r.runLog(runID, runLogLevelInfo,
				fmt.Sprintf("Fan-out phase: delivering %d captured item(s) to %d destination(s)", len(capturedItems), len(healthy)),
				map[string]any{"items": len(capturedItems), "destinations": len(healthy)})

			maxConc := job.EffectiveUploadConcurrency()
			destWorkers := min(len(healthy), maxConc)
			if destWorkers < 1 {
				destWorkers = 1
			}
			perDestConc := max(1, maxConc/destWorkers)

			sem := make(chan struct{}, destWorkers)
			var wg sync.WaitGroup
			for _, target := range healthy {
				t := target
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer guardPanic(fmt.Sprintf("fanout dest %d", t.dest.ID))
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-ctx.Done():
						t.status = "cancelled"
						t.errMsg = ctx.Err().Error()
						t.completedAt = time.Now().UTC()
						_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
							JobRunID:        runID,
							StorageDestID:   t.dest.ID,
							StorageDestName: t.dest.Name,
							Role:            t.role,
							Status:          t.status,
							Error:           t.errMsg,
							StartedAt:       &t.startedAt,
							CompletedAt:     &t.completedAt,
						})
						return
					}
					r.deliverCapturedItemsToDest(ctx, job, items, runID, timestamp, encryptPassphrase, flashRuns, capturedItems, captureFailedCount, itemsWithSkips, itemsWithDumpFailures, t, perDestConc)
				}()
			}
			wg.Wait()
			releaseDestHolds()
		}
	} else {
		// Nothing captured (or cancelled during capture): finalize healthy targets.
		doneAt := time.Now().UTC()
		for _, t := range healthy {
			if ctx.Err() != nil {
				t.status = "cancelled"
				t.errMsg = "cancelled before delivery"
			} else {
				t.status = "failed"
				t.errMsg = "no items were captured for delivery"
			}
			t.completedAt = doneAt
			_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
				JobRunID:        runID,
				StorageDestID:   t.dest.ID,
				StorageDestName: t.dest.Name,
				Role:            t.role,
				Status:          t.status,
				Error:           t.errMsg,
				StartedAt:       &t.startedAt,
				CompletedAt:     &t.completedAt,
			})
		}
	}

	// Compute overall run counters & status across all targets.
	var (
		destSucceeded int
		destFailed    int
		destPartial   int
		totalSize     int64
		itemsDone     int
		itemsFailed   = captureFailedCount
		failedNames   = append([]string(nil), captureFailedNames...)
		destSummaries = make([]map[string]any, 0, len(targets))
	)
	for i := range targets {
		t := &targets[i]
		if t.itemsDone > itemsDone {
			itemsDone = t.itemsDone
		}
		if t.sizeBytes > totalSize {
			totalSize = t.sizeBytes
		}
		switch t.status {
		case "completed":
			destSucceeded++
		case "partial":
			destSucceeded++
			destPartial++
		case "failed":
			destFailed++
		}
		destSummaries = append(destSummaries, map[string]any{
			"storage_dest_id":   t.dest.ID,
			"storage_dest_name": t.dest.Name,
			"role":              t.role,
			"status":            t.status,
			"error":             t.errMsg,
			"restore_point_id":  t.restorePointID,
			"size_bytes":        t.sizeBytes,
		})
	}
	if destSucceeded == 0 && len(capturedItems) > 0 {
		itemsDone = 0
		itemsFailed = itemsToBackUp
	}

	var status string
	if ctx.Err() != nil {
		status = "cancelled"
		r.statusMu.RLock()
		if r.currentRun != nil && r.currentRun.Cancelling {
			userCancelled = true
		}
		r.statusMu.RUnlock()
		if userCancelled {
			run.Log = "Job was cancelled by user"
		} else {
			run.Log = fmt.Sprintf("Job cancelled: no data transferred for %v (stall watchdog)", stallCancelTimeout)
		}
	} else if destSucceeded == 0 {
		status = "failed"
	} else if destFailed > 0 || destPartial > 0 || captureFailedCount > 0 || itemsWithSkips > 0 || itemsWithDumpFailures > 0 {
		status = "partial"
	} else {
		status = "completed"
	}

	zeroItemsProcessed := status == "completed" && itemsDone == 0 && itemsFailed == 0 && len(items) > 0
	if zeroItemsProcessed {
		status = "failed"
	}

	run.Status = status
	switch {
	case status == "cancelled":
		// Keep cancellation message set above.
	case zeroItemsProcessed && run.ItemsTotal == 0:
		run.Log = fmt.Sprintf("No items were backed up: all %d remaining container(s) are Coordinate stop/start only.", len(items))
	case zeroItemsProcessed:
		run.Log = fmt.Sprintf("No items were backed up despite %d item(s) being configured.", run.ItemsTotal)
	default:
		run.Log = structuredDetails(baseItemResults)
	}
	run.ItemsDone = itemsDone
	run.ItemsFailed = itemsFailed
	run.SizeBytes = totalSize

	// CRITICAL RETRY SEMANTICS (ADR 0014 / #803):
	// Partial Backup (at least one Destination succeeded) MUST NOT trigger
	// automatic full-Job retries so healthy containers are not stopped again.
	// Auto-retry fires ONLY when ALL Destinations fail (or stall-watchdog cancel).
	switch status {
	case "failed":
		if !r.skipRetryForShutdownAborts(runID, itemsFailed, vmShutdownAborts) {
			r.scheduleRetryIfDue(&run, job, healthy[0].dest, opts)
		}
	case "cancelled":
		if !userCancelled {
			r.scheduleRetryIfDue(&run, job, healthy[0].dest, opts)
		}
	}
	if err := r.db.UpdateJobRun(run); err != nil {
		log.Printf("runner: failed to update multi-dest job run %d: %v", runID, err)
	}

	log.Printf("runner: multi-dest job %d run %d logically complete (%s, dests=%d ok / %d failed); finalizing",
		jobID, runID, status, destSucceeded, destFailed)
	r.setRunStatus(nil)

	// Per-destination circuit breaker updates and recovery marking.
	for _, t := range healthy {
		freshDest, ferr := r.db.GetStorageDestination(t.dest.ID)
		if ferr != nil {
			continue
		}
		switch t.status {
		case "completed", "partial":
			r.breaker.RecordSuccess(r.db, freshDest)
			if t.itemsDone > 0 && freshDest.LastHealthCheckStatus == "failed" {
				if recovered, recErr := r.db.MarkHealthRecoveredByBackup(t.dest.ID, jobStart); recErr == nil && recovered {
					r.broadcastStorageHealth(t.dest.ID, "ok", "")
					r.scheduleSnapshotFlush()
				}
			}
		case "failed":
			r.breaker.RecordFailure(r.db, freshDest)
		}
	}

	// Database backup and config snapshot flush if at least one destination succeeded.
	if destSucceeded > 0 {
		var dbBackupDest db.StorageDestination
		for _, t := range healthy {
			if t.status == "completed" || t.status == "partial" {
				dbBackupDest = t.dest
				break
			}
		}
		r.runFinalizationStep("database-backup", jobID, runID, finalizeDBBackupTimeout, func(stepCtx context.Context) {
			r.finalizeDatabaseBackup(stepCtx, dbBackupDest, jobID, runID)
		})
		if sm := r.snapshotManager.Load(); sm != nil {
			r.runFinalizationStep("snapshot-usb", jobID, runID, finalizeSnapshotTimeout, func(stepCtx context.Context) {
				if err := sm.SaveSnapshotAndUSBBackupContext(stepCtx); err != nil {
					log.Printf("runner: snapshot save error: %v", err)
				}
			})
		}
	}

	// Independent per-Destination retention pruning in deterministic ascending
	// Destination ID order (prevents lock-order inversion).
	var succeededTargets []*fanoutTarget
	for _, t := range healthy {
		if t.restorePointID > 0 {
			succeededTargets = append(succeededTargets, t)
		}
	}
	sort.Slice(succeededTargets, func(i, j int) bool { return succeededTargets[i].dest.ID < succeededTargets[j].dest.ID })
	overrideByDest := make(map[int64]db.JobDestination, len(job.SecondaryDestinations))
	for _, sd := range job.SecondaryDestinations {
		overrideByDest[sd.StorageDestID] = sd
	}
	for _, t := range succeededTargets {
		localDest := t.dest
		ltr, keepCount, keepDays := effectiveRetentionForDest(job, localDest.ID, overrideByDest)
		if ltr.IsActive() {
			localLTR := ltr
			r.runFinalizationStep(fmt.Sprintf("retention-ltr-dest-%d", localDest.ID), jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
				r.enforceRetentionLTR(stepCtx, localDest, jobID, localLTR)
			})
		} else if keepCount > 0 || keepDays > 0 {
			kc, kd := keepCount, keepDays
			r.runFinalizationStep(fmt.Sprintf("retention-dest-%d", localDest.ID), jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
				r.enforceRetention(stepCtx, localDest, jobID, kc, kd)
			})
		}
	}

	// Post-backup container auto-update (#801) when at least one Restore Point was recorded.
	if destSucceeded > 0 && ctx.Err() == nil && !zeroItemsProcessed && hasContainerItems(items) {
		r.waitForHealthChecks(runID)
		if r.autoUpdateContainers(ctx, autoUpdatePhase{
			runID: runID, jobID: jobID, job: job, plan: containerPlan,
			results: baseItemResults, restarted: vaultRestarted, resolvedIDs: resolvedIDs,
		}) {
			run.Log = structuredDetails(baseItemResults)
			_ = r.db.UpdateJobRun(run)
		}
	}

	// Execute post-script if configured.
	if job.PostScript != "" {
		output, err := runScript(job.PostScript, defaultScriptTimeout, scriptContextEnv(job, runID, run.Status))
		if output != "" {
			log.Printf("runner: post-script output: %s", strings.TrimSpace(output))
		}
		if err != nil {
			r.logActivity("warn", "backup",
				fmt.Sprintf("Post-script failed: %s", job.Name),
				terminalDetails(map[string]any{
					"job_id": jobID, "run_id": runID, "script": job.PostScript, "error": err.Error(),
				}))
		}
	}

	r.broadcast(map[string]any{
		"type":         "job_run_completed",
		"job_id":       jobID,
		"run_id":       runID,
		"status":       status,
		"items_done":   itemsDone,
		"items_failed": itemsFailed,
		"size_bytes":   totalSize,
		"destinations": destSummaries,
	})
	if r.evaluator != nil {
		r.evaluator.EnqueueRun(runID)
	}

	runElapsed := time.Since(jobStart)
	r.logActivity(logLevelForStatus(status), "backup",
		fmt.Sprintf("Backup %s: %s", status, job.Name),
		terminalDetails(map[string]any{
			"job_id": jobID, "job_name": job.Name,
			"run_id": runID, "backup_type": runBackupType,
			"destination":  targets[0].dest.Name,
			"destinations": destSummaries,
			"items_done":   itemsDone, "items_failed": itemsFailed,
			"size_bytes": totalSize, "duration_seconds": int(runElapsed.Seconds()),
			"failed_items": failedNames,
		}))

	level, msg, summaryData := runSummaryMessage("Backup", job.Name, status, itemsDone, itemsFailed, run.ItemsTotal, totalSize, runElapsed)
	msg = addDiagTotals(msg, summaryData, runDiag.Snapshot())
	summaryData["job_id"] = jobID
	summaryData["backup_type"] = runBackupType
	summaryData["destination"] = targets[0].dest.Name
	summaryData["destinations"] = destSummaries
	if len(failedNames) > 0 {
		summaryData["failed_items"] = failedNames
	}
	r.runLog(runID, level, msg, summaryData)

	// Add destination failure notes to notification payload so operators see
	// which destinations failed on a Partial Backup.
	notifyNotes := append([]string(nil), vmShutdownNotes...)
	for i := range targets {
		if targets[i].status == "failed" {
			notifyNotes = append(notifyNotes, fmt.Sprintf("Destination %q (%s) failed: %s", targets[i].dest.Name, targets[i].role, targets[i].errMsg))
		}
	}
	localJob := job
	notificationStatus := status
	if status == "cancelled" && !userCancelled {
		notificationStatus = "stalled"
	}
	r.runFinalizationStep("notify", jobID, runID, finalizeNotifyTimeout, func(context.Context) {
		r.sendNotification(localJob, notificationStatus, itemsDone, itemsFailed, totalSize, runElapsed, failedNames, notifyNotes...)
	})
}

func (r *Runner) prepareFanoutTargets(job db.Job) []fanoutTarget {
	targets := make([]fanoutTarget, 0, 1+len(job.SecondaryDestinations))

	// Primary Destination first.
	prim := fanoutTarget{role: db.JobRunDestRolePrimary}
	if dest, err := r.db.GetStorageDestination(job.StorageDestID); err != nil {
		prim.dest = db.StorageDestination{ID: job.StorageDestID, Name: fmt.Sprintf("Destination #%d", job.StorageDestID)}
		prim.preflightErr = fmt.Errorf("primary storage destination %d not found: %w", job.StorageDestID, err)
	} else {
		prim.dest = dest
		r.checkFanoutTargetHealth(&prim)
	}
	targets = append(targets, prim)

	// Secondary Destinations in sort_order.
	for i := range job.SecondaryDestinations {
		sd := job.SecondaryDestinations[i]
		sec := fanoutTarget{role: db.JobRunDestRoleSecondary, override: &sd}
		if dest, err := r.db.GetStorageDestination(sd.StorageDestID); err != nil {
			name := sd.StorageDestName
			if name == "" {
				name = fmt.Sprintf("Destination #%d", sd.StorageDestID)
			}
			sec.dest = db.StorageDestination{ID: sd.StorageDestID, Name: name}
			sec.preflightErr = fmt.Errorf("secondary storage destination %d not found: %w", sd.StorageDestID, err)
		} else {
			sec.dest = dest
			r.checkFanoutTargetHealth(&sec)
		}
		targets = append(targets, sec)
	}

	return targets
}

func (r *Runner) checkFanoutTargetHealth(t *fanoutTarget) {
	if r.breaker.IsOpen(t.dest) {
		openedAt := ""
		if t.dest.BreakerOpenedAt != nil {
			openedAt = t.dest.BreakerOpenedAt.Format(time.RFC3339)
		}
		t.breakerOpen = true
		t.preflightErr = fmt.Errorf("breaker open for destination %q since %s", t.dest.Name, openedAt)
		return
	}
	if err := preflight(context.Background(), t.dest, r.backgroundWork.Go); err != nil {
		t.preflightErr = fmt.Errorf("pre-flight check failed: %w", err)
		r.breaker.RecordFailure(r.db, t.dest)
	}
}

func (r *Runner) recordAllDestinationsUnavailable(job db.Job, targets []fanoutTarget, opts runOptions, anyPreflightFailed bool) {
	var reasons []string
	for _, t := range targets {
		reasons = append(reasons, fmt.Sprintf("%s (%s): %v", t.dest.Name, t.role, t.preflightErr))
	}
	skipped := db.JobRun{
		JobID:        job.ID,
		Status:       "skipped",
		BackupType:   r.resolveBackupTypeForDest(job, job.StorageDestID, opts).BackupType,
		RetryAttempt: opts.retryAttempt,
		RetryOfRunID: opts.retryOfRunIDPtr(),
	}
	runID, err := r.db.CreateJobRun(skipped)
	if err != nil {
		log.Printf("runner: failed to create multi-dest skipped run for job %d: %v", job.ID, err)
		return
	}
	now := time.Now().UTC()
	for _, t := range targets {
		errText := ""
		if t.preflightErr != nil {
			errText = t.preflightErr.Error()
		}
		_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
			JobRunID:        runID,
			StorageDestID:   t.dest.ID,
			StorageDestName: t.dest.Name,
			Role:            t.role,
			Status:          "failed",
			Error:           errText,
			StartedAt:       &now,
			CompletedAt:     &now,
		})
	}
	skipped.ID = runID
	skipped.Log = "All destinations unavailable: " + strings.Join(reasons, "; ")
	r.runLog(runID, runLogLevelWarn, skipped.Log, nil)
	if anyPreflightFailed && len(targets) > 0 {
		r.scheduleRetryIfDue(&skipped, job, targets[0].dest, opts)
	}
	_ = r.db.UpdateJobRun(skipped)
	r.broadcast(map[string]any{
		"type":   "job_run_completed",
		"job_id": job.ID,
		"run_id": runID,
		"status": "skipped",
	})
	r.reportDeadMansSwitch(job, skipped, opts, false)
}

func (r *Runner) holdFanoutDestinations(ctx context.Context, healthy []*fanoutTarget) (func(), error) {
	seen := make(map[int64]struct{}, len(healthy))
	ids := make([]int64, 0, len(healthy))
	for _, t := range healthy {
		if t.dest.ID <= 0 {
			continue
		}
		if _, dup := seen[t.dest.ID]; dup {
			continue
		}
		seen[t.dest.ID] = struct{}{}
		ids = append(ids, t.dest.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	releases := make([]func(), 0, len(ids))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, id := range ids {
		rel, err := maintlock.HoldDestinationContext(ctx, r.db, id)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, rel)
	}
	return releaseAll, nil
}

func (r *Runner) failAllHealthyTargets(runID int64, healthy []*fanoutTarget, reason string) {
	now := time.Now().UTC()
	for _, t := range healthy {
		t.status = "failed"
		t.errMsg = reason
		t.completedAt = now
		_, _ = r.db.UpsertJobRunDestination(db.JobRunDestination{
			JobRunID:        runID,
			StorageDestID:   t.dest.ID,
			StorageDestName: t.dest.Name,
			Role:            t.role,
			Status:          "failed",
			Error:           reason,
			StartedAt:       &t.startedAt,
			CompletedAt:     &now,
		})
	}
}

// deliverCapturedItemsToDest fans out every frozen captured item to one
// Destination (either via Classic staged upload or via Dedup stream-chunking),
// verifies per job.VerifyBackup, records the Destination's RestorePoint and
// manifest.json, and persists its JobRunDestination outcome.
func (r *Runner) deliverCapturedItemsToDest(
	ctx context.Context,
	job db.Job,
	allItems []db.JobItem,
	runID int64,
	timestamp string,
	encryptPassphrase string,
	flashRuns map[string]flash.Options,
	captured []capturedItemEntry,
	captureFailedCount int,
	itemsWithSkips int,
	itemsWithDumpFailures int,
	t *fanoutTarget,
	concurrency int,
) {
	r.broadcast(map[string]any{
		"type":              "destination_backup_start",
		"job_id":            job.ID,
		"run_id":            runID,
		"storage_dest_id":   t.dest.ID,
		"storage_dest_name": t.dest.Name,
		"role":              t.role,
		"backup_type":       t.bt.BackupType,
	})
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Delivering to %q (%s, type=%s, dedup=%t, backup_type=%s)",
			t.dest.Name, t.role, t.dest.Type, t.dest.DedupEnabled, t.bt.BackupType),
		map[string]any{
			"storage_dest_id": t.dest.ID,
			"destination":     t.dest.Name,
			"role":            t.role,
			"storage_type":    t.dest.Type,
			"dedup":           t.dest.DedupEnabled,
			"backup_type":     t.bt.BackupType,
		})

	var (
		itemSizes     = make(map[string]int64, len(captured))
		itemTypes     = make(map[string]string, len(captured))
		itemChecksums = make(map[string]map[string]string)
		itemManifests = make(map[string]string)
		vmCheckpoints = make(map[string]string)
		zfsSnapshots  = make(map[string]string)
		dedupVerified bool
		destErrors    []string
	)

	for _, c := range captured {
		if ctx.Err() != nil {
			destErrors = append(destErrors, ctx.Err().Error())
			break
		}

		var (
			itemSize  int64
			checksums map[string]string
			itemErr   error
		)

		if t.dest.DedupEnabled && engine.SupportsStagedChunking(c.dbItem.ItemType) {
			var manifestID []byte
			var verified bool
			itemSize, manifestID, verified, itemErr = r.deliverStagedItemDedup(ctx, runID, c, t, job.VerifyBackup)
			if itemErr == nil {
				if len(manifestID) == 32 {
					itemManifests[c.dbItem.ItemName] = hex.EncodeToString(manifestID)
				}
				if verified {
					dedupVerified = true
				}
			}
		} else {
			itemPath := filepath.Join(t.basePath, c.dbItem.ItemName)
			checksums, itemErr = r.uploadStagedFilesN(
				ctx, runID, c.tmpDir, t.dest, itemPath,
				job.VerifyBackup, encryptPassphrase, job.Compression,
				c.dbItem.ItemType, c.dbItem.ItemName, concurrency,
			)
			if itemErr == nil && c.result != nil {
				for _, f := range c.result.Files {
					itemSize += f.Size
				}
			}
		}

		if itemErr != nil {
			t.itemsFailed++
			destErrors = append(destErrors, fmt.Sprintf("%s: %v", c.dbItem.ItemName, itemErr))
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Delivery to %q (%s) failed for %s: %v", t.dest.Name, t.role, c.dbItem.ItemName, itemErr),
				map[string]any{
					"storage_dest_id": t.dest.ID,
					"destination":     t.dest.Name,
					"role":            t.role,
					"item_name":       c.dbItem.ItemName,
					"error":           itemErr.Error(),
				})
			continue
		}

		t.itemsDone++
		t.sizeBytes += itemSize
		itemSizes[c.dbItem.ItemName] = itemSize
		if prior, found := itemTypes[c.dbItem.ItemName]; found && prior != c.dbItem.ItemType {
			itemTypes[c.dbItem.ItemName] = ""
		} else {
			itemTypes[c.dbItem.ItemName] = c.dbItem.ItemType
		}
		if len(checksums) > 0 {
			itemChecksums[c.dbItem.ItemName] = checksums
		}
		if c.dbItem.ItemType == "zfs" && c.result != nil {
			captureZFSResult(c.engineItem.Settings, c.result, c.dbItem.ItemName, zfsSnapshots, map[string]any{})
		}
		if c.dbItem.ItemType == "vm" && c.result != nil {
			if cp, ok := c.result.Meta["vm_checkpoint"].(string); ok && cp != "" {
				vmCheckpoints[c.dbItem.ItemName] = cp
			}
		}
	}

	t.completedAt = time.Now().UTC()
	if ctx.Err() != nil {
		t.status = "cancelled"
	} else if t.itemsDone == 0 {
		t.status = "failed"
	} else if t.itemsFailed > 0 || captureFailedCount > 0 || itemsWithSkips > 0 || itemsWithDumpFailures > 0 {
		t.status = "partial"
	} else {
		t.status = "completed"
	}
	if len(destErrors) > 0 {
		t.errMsg = strings.Join(destErrors, "; ")
	}

	// Create independent RestorePoint and write manifest.json when at least one
	// item landed on this Destination.
	if t.itemsDone > 0 && ctx.Err() == nil {
		rpMeta := map[string]any{
			"items":        t.itemsDone,
			"items_failed": t.itemsFailed + captureFailedCount,
			"job_name":     job.Name,
			"backup_type":  t.bt.BackupType,
		}
		if len(itemSizes) > 0 {
			rpMeta["item_sizes"] = itemSizes
		}
		if len(itemTypes) > 0 {
			rpMeta["item_types"] = itemTypes
		}
		if fi := flashItemsMeta(flashRuns, itemTypes); len(fi) > 0 {
			rpMeta[flash.MetadataKey] = fi
		}
		if job.VerifyBackup && len(itemChecksums) > 0 {
			rpMeta["checksums"] = itemChecksums
		}
		if job.VerifyBackup && (len(itemChecksums) > 0 || dedupVerified) {
			rpMeta["verified"] = true
		}
		var parentID int64
		if t.bt.ParentRP != nil {
			parentID = t.bt.ParentRP.ID
			rpMeta["parent_restore_point_id"] = parentID
		}
		if len(vmCheckpoints) > 0 {
			rpMeta["vm_checkpoints"] = vmCheckpoints
		}
		if len(zfsSnapshots) > 0 {
			rpMeta["zfs_snapshots"] = zfsSnapshots
		}
		if len(itemManifests) > 0 {
			rpMeta["item_manifests"] = itemManifests
		}
		metadata, _ := json.Marshal(rpMeta)

		rp := db.RestorePoint{
			JobRunID:             runID,
			JobID:                job.ID,
			StorageDestID:        t.dest.ID,
			BackupType:           t.bt.BackupType,
			StoragePath:          t.basePath,
			Metadata:             string(metadata),
			SizeBytes:            t.sizeBytes,
			ParentRestorePointID: parentID,
		}
		if len(itemManifests) == 1 {
			for _, hexID := range itemManifests {
				if decoded, err := hex.DecodeString(hexID); err == nil && len(decoded) == 32 {
					rp.ManifestID = decoded
				}
			}
		}
		rpID, rpErr := r.db.CreateRestorePoint(rp)
		if rpErr != nil {
			log.Printf("runner: failed to create restore point for run %d dest %d: %v", runID, t.dest.ID, rpErr)
			t.status = "failed"
			t.errMsg = fmt.Sprintf("recording restore point: %v", rpErr)
		} else {
			t.restorePointID = rpID
			if rp.ManifestID != nil {
				if err := r.db.SetRestorePointManifestID(rpID, rp.ManifestID); err != nil {
					log.Printf("runner: failed to persist manifest_id for rp %d: %v", rpID, err)
				}
			}
			localDest := t.dest
			localBase := t.basePath
			localBT := t.bt.BackupType
			localDone := t.itemsDone
			localFailed := t.itemsFailed + captureFailedCount
			localSize := t.sizeBytes
			r.runFinalizationStep(fmt.Sprintf("manifest-dest-%d", localDest.ID), job.ID, runID, finalizeManifestTimeout, func(stepCtx context.Context) {
				r.writeManifest(stepCtx, localDest, localBase, job, allItems, runID, localBT, localDone, localFailed, localSize, itemChecksums, itemManifests, timestamp, encryptPassphrase)
			})
		}
	}

	if _, rdErr := r.db.UpsertJobRunDestination(db.JobRunDestination{
		JobRunID:        runID,
		StorageDestID:   t.dest.ID,
		StorageDestName: t.dest.Name,
		Role:            t.role,
		Status:          t.status,
		Error:           t.errMsg,
		RestorePointID:  t.restorePointID,
		SizeBytes:       t.sizeBytes,
		StartedAt:       &t.startedAt,
		CompletedAt:     &t.completedAt,
	}); rdErr != nil {
		log.Printf("runner: failed to record run destination for run %d dest %d: %v", runID, t.dest.ID, rdErr)
	}

	r.broadcast(map[string]any{
		"type":              "destination_backup_done",
		"job_id":            job.ID,
		"run_id":            runID,
		"storage_dest_id":   t.dest.ID,
		"storage_dest_name": t.dest.Name,
		"role":              t.role,
		"status":            t.status,
		"restore_point_id":  t.restorePointID,
		"size_bytes":        t.sizeBytes,
		"error":             t.errMsg,
	})
	lvl := runLogLevelInfo
	switch t.status {
	case "failed":
		lvl = runLogLevelError
	case "partial":
		lvl = runLogLevelWarn
	}
	r.runLog(runID, lvl,
		fmt.Sprintf("Destination %q (%s) %s: items=%d, size=%s",
			t.dest.Name, t.role, t.status, t.itemsDone, format.Bytes(float64(t.sizeBytes))),
		map[string]any{
			"storage_dest_id":  t.dest.ID,
			"destination":      t.dest.Name,
			"role":             t.role,
			"status":           t.status,
			"restore_point_id": t.restorePointID,
			"size_bytes":       t.sizeBytes,
			"error":            t.errMsg,
		})
}

// deliverStagedItemDedup streams a single frozen staged item into a
// Deduplicated Destination's own dedup.Repo with file-level CDC, flushes packs,
// and runs post-backup chunk verification when verify is enabled.
func (r *Runner) deliverStagedItemDedup(
	ctx context.Context,
	runID int64,
	c capturedItemEntry,
	t *fanoutTarget,
	verify bool,
) (logicalBytes int64, manifestID []byte, verified bool, err error) {
	adapter, err := newRunAdapter(ctx, t.dest)
	if err != nil {
		return 0, nil, false, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	heartbeat := &heartbeatAdapter{Adapter: adapter, beat: func(int64) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
	}}

	repo, err := r.openDedupRepoContext(ctx, heartbeat, t.dest)
	if err != nil {
		return 0, nil, false, fmt.Errorf("open dedup repo: %w", err)
	}
	if repo.UnlockedByPassphrase() {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf(
			"Destination %q was opened with the backup passphrase because this server's vault.key does not match it. %s",
			t.dest.Name, dedup.KeyMismatchHint), map[string]any{"destination": t.dest.Name})
	} else {
		r.ensureDedupEscrow(repo, t.dest)
	}

	var parent *dedup.Manifest
	if t.bt.ParentRP != nil {
		if pid, ok := resolveManifestID(*t.bt.ParentRP, c.dbItem.ItemName); ok {
			if pm, gErr := repo.GetManifest(pid); gErr == nil {
				parent = &pm
			}
		}
	}

	progress := func(_ string, _ int, _ string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
	}

	mid, err := engine.ChunkStagedItem(ctx, c.engineItem, c.tmpDir, repo, parent, progress)
	if err != nil {
		return 0, nil, false, fmt.Errorf("chunk staged item: %w", err)
	}
	if err := repo.Flush(); err != nil {
		return 0, nil, false, fmt.Errorf("repo flush: %w", err)
	}

	if verify {
		if vErr := r.verifyChunkedItem(ctx, runID, c.engineItem, repo, mid, progress); vErr != nil {
			return 0, nil, false, vErr
		}
		verified = true
	}

	stats := repo.Stats()
	logical := repo.SessionLogicalBytes()
	dedupRatio := 0.0
	if stats.PhysicalBytes > 0 {
		dedupRatio = float64(logical) / float64(stats.PhysicalBytes)
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Dedup %s -> %q: chunks=%d, packs=%d, logical=%s, physical=%s, ratio=%.2f",
			c.dbItem.ItemName, t.dest.Name, stats.TotalChunks, stats.TotalPacks,
			format.Bytes(float64(logical)), format.Bytes(float64(stats.PhysicalBytes)), dedupRatio),
		map[string]any{
			"item_name":      c.dbItem.ItemName,
			"destination":    t.dest.Name,
			"chunks":         stats.TotalChunks,
			"packs":          stats.TotalPacks,
			"logical_bytes":  logical,
			"physical_bytes": stats.PhysicalBytes,
			"dedup_ratio":    dedupRatio,
		})

	return logical, append([]byte(nil), mid[:]...), verified, nil
}
