package runner

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/retention"
	"github.com/tinkerologie/vault/internal/storage"
)

type fanoutItemKey struct {
	itemType string
	itemName string
}

// fanoutTarget represents one destination (Primary or Secondary) participating
// in a multi-Destination Backup Run (#803 / ADR 0014).
type fanoutTarget struct {
	dest         db.StorageDestination
	role         string             // db.JobRunDestRolePrimary or db.JobRunDestRoleSecondary
	override     *db.JobDestination // nil for Primary
	preflightErr error
	// breakerOpen records that the circuit breaker was open when the run
	// started. It no longer skips the Destination (#961); it only stops a
	// failed run from scheduling an automatic retry into it.
	breakerOpen bool
	// startCheckNote is the run-log line for a passed run-start check.
	startCheckNote string
	bt             backupTypeResult
	basePath       string
	// missingParents names the items whose parent manifest this
	// Deduplicated Destination no longer holds; they are captured in full.
	missingParents map[string]bool
	// imageMissing names the items whose parent manifest does not have the image
	// of the container (#1133).
	imageMissing map[string]bool
	// mixedParents names the items whose folder in this Destination's parent
	// Restore Point holds more than one item's files (#1045). They are
	// captured in full.
	mixedParents map[string]bool

	// Populated during fan-out.
	status         string
	errMsg         string
	restorePointID int64
	sizeBytes      int64
	itemsDone      int
	itemsFailed    int
	deliveredItems map[fanoutItemKey]int64
	unchangedItems map[fanoutItemKey]bool
	itemErrors     map[fanoutItemKey]string
	startedAt      time.Time
	completedAt    time.Time

	// itemFinished, when set, is told each time this Destination finishes
	// an item: errMsg is empty when the item was delivered.
	itemFinished func(key fanoutItemKey, size int64, errMsg string)

	// delivery is what this Destination has received so far; nil until
	// its first delivery (#956).
	delivery *fanoutDelivery
	// chainStage is where this Classic Destination's part of a full capture
	// is staged, nil when it takes the capture as it is (reduceToChanges).
	chainStage *db.StorageDestination
	// pbs is the run's snapshot on a PBS Destination; nil until its first item.
	pbs *pbsDelivery
}

func (t *fanoutTarget) healthy() bool {
	return t.preflightErr == nil && t.dest.ID > 0
}

type capturedItemEntry struct {
	engineItem  engine.BackupItem
	dbItem      db.JobItem
	tmpDir      string
	cleanup     func()
	result      *engine.BackupResult
	vmMeta      map[string]any
	fullCapture bool
	readFrom    engine.ReadStart
}

// runBackupPipeline executes every Backup Run: one pipeline for a Job's
// Primary and any Secondary Destinations (#803 / ADR 0014, ADR 0019):
//
//  1. A fresh, bounded connection test runs per Destination at run start
//     (#961), never a cached health result, so a broken Primary does not
//     prevent healthy Secondaries from completing.
//  2. The run walks its Stop Units (#956): each unit is stopped and captured
//     ONCE locally into a frozen staging capture, and its containers restart.
//  3. Healthy Destinations receive the unit's capture concurrently (bounded
//     by job.EffectiveUploadConcurrency()), supporting any mix of Classic and
//     Deduplicated Destinations; its staging space is then freed. A unit
//     larger than the free staging space is delivered item by item while it
//     stays stopped.
//  4. Each succeeded Destination records its own RestorePoint (with
//     storage_dest_id and independent Backup Chain), JobRunDestination row,
//     post-backup verification, and independent per-Destination retention.
//  5. Mixed outcomes finish as "partial" and skip automatic full-Job retries;
//     auto-retry fires only when all Destinations fail.
//
// Caller holds r.mu.
func (r *Runner) runBackupPipeline(job db.Job, items []db.JobItem, opts runOptions) {
	jobID := job.ID
	// The run's context: it bounds the run-start Destination checks and,
	// once the run is recorded, everything else the run does.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The run shows as running while it checks its Destinations, and
	// CancelJob can stop it then, before the run is recorded (#961).
	finishUnrecorded := r.announceRunStartChecks(job)
	recorded, endAnnounced := false, false
	defer func() {
		if !recorded {
			finishUnrecorded(ctx.Err() != nil, endAnnounced)
		}
	}()
	r.setRunStartCheck(jobID, cancel)
	defer r.setRunStartCheck(0, nil) // early returns
	targets := r.prepareFanoutTargets(ctx, job, items)
	if ctx.Err() != nil {
		// Like a run cancelled while queued, it records nothing.
		log.Printf("runner: job %d was cancelled while checking its destinations — skipping run", jobID)
		return
	}

	var healthy []*fanoutTarget
	anyPreflightFailed := false
	for i := range targets {
		if targets[i].healthy() {
			healthy = append(healthy, &targets[i])
		} else if _, unsupported := errors.AsType[*destsupport.UnsupportedError](targets[i].preflightErr); unsupported {
			continue // a retry would be refused again
		} else if targets[i].preflightErr != nil && !targets[i].breakerOpen {
			anyPreflightFailed = true
		}
	}

	// If every destination is down/open, record a skipped run (and schedule
	// a retry only when at least one failed preflight rather than all having
	// open breakers).
	if len(healthy) == 0 {
		// It records a skipped run and announces its end.
		endAnnounced = true
		r.recordAllDestinationsUnavailable(job, targets, opts, anyPreflightFailed)
		return
	}

	// Reconcile auto-include containers (#324).
	if job.AutoIncludeContainers {
		r.reconcileAutoIncludeContainers(job, &items)
	}

	// Adaptive backups gate (#240).
	if stop, announced := r.adaptiveGate(ctx, job, items, opts); stop {
		endAnnounced = announced
		return
	}

	// Resolve independent backup chain per healthy destination.
	for _, t := range healthy {
		t.bt = backupTypeResult{BackupType: "full"}
		if t.dest.Supports(destsupport.IncrementalBackups) {
			t.bt = r.resolveBackupTypeForDest(job, t.dest.ID, opts)
		}
	}
	runBackupType := healthy[0].bt.BackupType
	if targets[0].healthy() {
		runBackupType = targets[0].bt.BackupType
	}

	// Stale-item detection (#119 / #138). It follows the run's ctx: a
	// cancel there records nothing (#971).
	items, commitStaleItems, ok := r.filterStaleItems(ctx, job, items, runBackupType, opts, targets)
	if !ok {
		if ctx.Err() != nil {
			log.Printf("runner: job %d was cancelled while it prepared — skipping run", jobID)
			return
		}
		// It recorded a failed run and announced its end.
		endAnnounced = true
		return
	}

	// Pre-flight container image format check per classic target (#665, #875,
	// ADR 0018): evaluate each classic Destination independently against its
	// own parent chain while keeping Deduplicated Destinations unaffected.
	var promotionNotes []string
	needFormatPrecheck := false
	for _, t := range healthy {
		if !t.dest.DedupEnabled && t.bt.BackupType != "full" && t.bt.ParentRP != nil {
			needFormatPrecheck = true
			break
		}
	}
	if needFormatPrecheck {
		effectiveFormats := r.resolveEffectiveContainerImageFormats(ctx, job, items)
		for _, t := range healthy {
			if t.dest.DedupEnabled || t.bt.BackupType == "full" || t.bt.ParentRP == nil {
				continue
			}
			if promoted, reason := r.chainImageFormatTransition(t.bt.ParentRP, effectiveFormats); promoted {
				log.Printf("runner: job %d dest %d (%s): promoting %s backup to full: %s",
					jobID, t.dest.ID, t.dest.Name, t.bt.BackupType, reason)
				promotionNotes = append(promotionNotes, fmt.Sprintf("Destination %q promoted to full chain boundary: %s", t.dest.Name, reason))
				t.bt = backupTypeResult{BackupType: "full"}
			}
		}
		runBackupType = healthy[0].bt.BackupType
		if targets[0].healthy() {
			runBackupType = targets[0].bt.BackupType
		}
	}

	itemsToBackUp := len(items) - countCoordinateOnly(items)
	configuredItems := len(items)
	storedAs := make([]func(string) string, 0, len(targets))
	for _, t := range targets {
		storedAs = append(storedAs, func(folder string) string { return storage.StoredPath(t.dest.Type, folder) })
	}
	items, sharedItems, sharedOwners := db.SplitSharedStorageFolders(items, storedAs...)
	run := db.JobRun{
		JobID:        job.ID,
		Status:       "running",
		BackupType:   runBackupType,
		ItemsTotal:   itemsToBackUp,
		RetryAttempt: opts.retryAttempt,
		RetryOfRunID: opts.retryOfRunIDPtr(),
	}
	// Recording the run hands CancelJob over to the recorded run without a
	// gap; a cancel that already landed stops the run unrecorded (#971).
	runID, ok, err := r.recordRunHandingOverCancel(ctx, cancel, run)
	if err != nil {
		log.Printf("runner: failed to create job run for job %d: %v", jobID, err)
		return
	}
	if !ok {
		log.Printf("runner: job %d was cancelled while it prepared — skipping run", jobID)
		return
	}
	defer func() {
		r.cancelMu.Lock()
		r.cancelFn = nil
		r.cancellingJobID = 0
		r.cancellingRunID = 0
		r.cancelMu.Unlock()
	}()
	run.ID = runID
	recorded = true
	commitStaleItems(runID)
	jobStart := time.Now().UTC()
	defer r.forgetHealthGroup(runID)
	for _, note := range promotionNotes {
		r.runLog(runID, runLogLevelInfo, note, nil)
	}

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
				t.errMsg = redactStorageError(t.preflightErr.Error())
			} else {
				t.errMsg = "storage destination unavailable"
			}
			r.persistFanoutDest(runID, t)
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("Destination %q (%s) skipped: %s", t.dest.Name, t.role, t.errMsg),
				map[string]any{"storage_dest_id": t.dest.ID, "destination": t.dest.Name, "role": t.role, "error": t.errMsg})
		} else {
			t.status = "running"
			r.persistFanoutDest(runID, t)
			if t.startCheckNote != "" {
				r.runLog(runID, runLogLevelInfo, t.startCheckNote,
					map[string]any{"storage_dest_id": t.dest.ID, "destination": t.dest.Name, "role": t.role})
			}
		}
	}

	runDiag := r.newRunDiag(runID)
	ctx = storage.WithDiagStats(ctx, runDiag)
	ctx = r.withProgressReporter(ctx)

	defer func() {
		r.setRunStatus(nil)
		if rec := recover(); rec != nil {
			panicMsg := redactStorageError(fmt.Sprintf("Internal error (panic): %v", rec))
			log.Printf("runner: PANIC during job %d run %d: %s", jobID, runID, panicMsg)
			doneAt := time.Now().UTC()
			for i := range targets {
				t := &targets[i]
				if t.status == "" || t.status == "running" {
					t.status = "failed"
					t.errMsg = panicMsg
					t.completedAt = doneAt
					r.persistFanoutDest(runID, t)
					r.broadcastFanoutDestDone(jobID, runID, t)
				}
			}
			run.Status = "failed"
			run.Log = panicMsg
			r.runLog(runID, runLogLevelError, panicMsg, nil)
			if retryDest, ok := r.retryEligibleDest(targets); ok {
				r.scheduleRetryIfDue(&run, job, retryDest, opts)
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
	destLabels := make([]string, 0, len(targets))
	for _, t := range targets {
		destNames = append(destNames, t.dest.Name)
		destLabels = append(destLabels, fmt.Sprintf("%q (%s)", t.dest.Name, t.dest.Type))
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
	r.showRecordedRun(&RunStatus{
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
			job.Name, jobID, runID, strings.Join(destLabels, ", "), len(items), runBackupType),
		startedDetails)

	timestamp := time.Now().Format("2006-01-02_150405")
	for _, t := range healthy {
		if isPBS(t.dest) {
			defer func() { t.pbs.close() }()
			continue // a snapshot, not a folder of files
		}
		t.basePath = uniqueRunPath(t.dest, fmt.Sprintf("%s/%s", job.Name, timestamp), runID)
	}

	// Resolve encryption passphrase if job has age encryption enabled. A run
	// the operator already cancelled skips this failure and the pre-script:
	// it captures nothing and ends as an operator cancel (#971).
	var encryptPassphrase string
	if job.Encryption == "age" && usesPassphrase(healthy) {
		encryptPassphrase = r.resolvePassphrase()
		if encryptPassphrase == "" && ctx.Err() == nil {
			r.failAllHealthyTargets(runID, healthy, "encryption enabled but no passphrase configured in settings")
			run.Status = "failed"
			run.Log = "Encryption enabled but no passphrase configured in settings\n"
			r.runLog(runID, runLogLevelError, "Encryption enabled but no passphrase configured in settings", nil)
			if retryDest, ok := r.retryEligibleDest(targets); ok {
				r.scheduleRetryIfDue(&run, job, retryDest, opts)
			}
			_ = r.db.UpdateJobRun(run)
			r.broadcast(map[string]any{"type": "job_run_completed", "job_id": jobID, "run_id": runID, "status": "failed"})
			return
		}
	}

	// Execute pre-script if configured.
	if job.PreScript != "" && ctx.Err() == nil {
		output, err := runScript(job.PreScript, defaultScriptTimeout, scriptContextEnv(job, runID, "starting"))
		if err != nil {
			r.failAllHealthyTargets(runID, healthy, fmt.Sprintf("pre-script failed: %v", err))
			run.Status = "failed"
			run.Log = fmt.Sprintf("Pre-script failed: %v\nOutput: %s", err, output)
			r.runLog(runID, runLogLevelError, fmt.Sprintf("Pre-script failed: %v", err),
				map[string]any{"output": strings.TrimSpace(output)})
			if retryDest, ok := r.retryEligibleDest(targets); ok {
				r.scheduleRetryIfDue(&run, job, retryDest, opts)
			}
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

	// Choose staging destination for local frozen capture (#955): beside the
	// local Primary when it is set to stage beside, otherwise the tempdir
	// order, which falls back to the first healthy local Destination. Only
	// the Primary's stage-beside setting counts; a Secondary's never decides.
	stageDest := healthy[0].dest
	for _, t := range healthy {
		if t.dest.Type == "local" {
			stageDest = t.dest
			break
		}
	}
	if stageDest.ID != job.StorageDestID {
		stageDest.StageBesideDestination = false
	}

	// Container orchestration setup: containers stop ONCE per item / group /
	// stop_all batch and restart immediately after capture, before delivery
	// begins.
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
	r.markMissingDedupParents(ctx, runID, healthy, items)
	r.markMixedParents(healthy, items)
	keepChains(healthy, stageDest)

	globalExcludes := r.globalExcludePaths()
	labelExclusions, _ := r.db.GetSettingBool("label_exclusions_enabled", docsmeta.DefaultBool("label_exclusions_enabled"))
	appdataPath := r.appdataPath()

	probeItem := func(item db.JobItem) engine.BackupItem {
		return buildFanoutProbeItem(job, item, healthy, resolvedIDs, globalExcludes, appdataPath, labelExclusions)
	}

	var groups *containerOrchestration
	if job.ContainerMode != "stop_all" && hasContainerItems(items) {
		groups = r.newContainerOrchestration(runID, job, containerPlan, stageDest, probeItem)
		defer groups.abandon()
	}

	var stopAll *stopAllBatch
	if job.ContainerMode == "stop_all" && hasContainerItems(items) {
		stopAll = r.newStopAllBatch(runID, job, containerPlan, probeItem)
		defer stopAll.abandon()
	}

	maxConc := job.EffectiveUploadConcurrency()
	destWorkers := max(1, min(len(healthy), maxConc))
	p := &fanoutRun{
		r:                 r,
		job:               job,
		runID:             runID,
		items:             items,
		itemsToBackUp:     itemsToBackUp,
		healthy:           healthy,
		stageDest:         stageDest,
		resolvedIDs:       resolvedIDs,
		globalExcludes:    globalExcludes,
		appdataPath:       appdataPath,
		labelExclusions:   labelExclusions,
		encryptPassphrase: encryptPassphrase,
		groups:            groups,
		stopAll:           stopAll,
		allCapturedFull:   fanoutCapturesAllFull(healthy, items),
		destWorkers:       destWorkers,
		perDestConc:       max(1, maxConc/destWorkers),
		itemSizes:         r.previousItemSizes(jobID, healthy),
		streamTo:          streamingTarget(job, healthy),
		stopFailures:      map[string]error{},
		restartFailures:   map[string]error{},
		flashRuns:         map[string]flash.Options{},
	}
	defer p.cleanupAll()

	// Stop Unit capture (#956, ADR 0019): each Stop Unit is staged,
	// restarted, delivered to every healthy Destination and freed before
	// the next is stopped. Every Destination's shared maintenance lock is
	// held, in ascending ID order, from before the first stop until the
	// Restore Points are recorded, so garbage collection and Destination
	// deletion cannot race the writes; it is released before retention.
	// item_backup_done is sent for each item as soon as every Destination
	// has finished it.
	verify := r.effectiveVerify(runID, job, healthy)
	releaseDestHolds := func() {}
	if hold, holdErr := r.holdFanoutDestinations(ctx, runID, healthy); holdErr != nil {
		// Only a cancel ends the wait (HoldDestinationContext returns ctx's
		// error), so the Destinations end cancelled, like the run.
		r.settleAllHealthyTargets(runID, healthy, "cancelled", fmt.Sprintf("cancelled waiting for destination maintenance lock: %v", holdErr))
	} else {
		var once sync.Once
		releaseDestHolds = func() { once.Do(hold) }
		defer releaseDestHolds()
		r.failDeletedTargets(jobID, runID, healthy)
		p.liveItems = r.newFanoutItemProgress(jobID, runID, itemsToBackUp, verify, len(healthy), 0)
		for _, t := range healthy {
			name := t.dest.Name
			t.itemFinished = func(key fanoutItemKey, size int64, errMsg string) {
				p.liveItems.finish(key, size, name, errMsg)
			}
		}
		for n, item := range sharedItems {
			p.failSharedStorageFolder(item, sharedOwners[n])
		}
		if anyRunningTarget(healthy) {
			p.runUnits(ctx, planStopUnits(job, items))
		}
	}
	groups.finishActive(ctx)

	restartFailures := p.restartFailures
	if groups != nil {
		maps.Copy(restartFailures, groups.restartFailures)
	}
	if stopAll != nil {
		maps.Copy(restartFailures, stopAll.restartFailures)
	}
	vaultRestarted := map[string]bool{}
	if groups != nil {
		markBatchRestarted(vaultRestarted, groups.outcomes, restartFailures)
	}
	if stopAll != nil {
		markBatchRestarted(vaultRestarted, stopAll.outcomes, restartFailures)
	}

	capturedItems := p.captured
	captureFailedCount := p.captureFailedCount
	captureFailedNames := p.captureFailedNames
	captureNotes := append(p.vmShutdownNotes, p.stagingNotes...)
	vmShutdownAborts := p.vmShutdownAborts
	var itemsWithSkips, itemsWithDumpFailures int

	// Record item-level capture notes (skips, database dumps, snapshot-resume).
	baseItemResults := make([]map[string]any, 0, len(capturedItems))
	baseItemResults = append(baseItemResults, p.captureFailedResults...)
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
		if verify {
			resEntry["verified"] = true
		}
		if skipped := markSkippedFiles(resEntry, c.result); len(skipped) > 0 {
			itemsWithSkips++
			r.runLog(runID, runLogLevelWarn,
				skippedFilesMessage(c.dbItem.ItemName, c.dbItem.ItemType, skipped),
				map[string]any{"item_name": c.dbItem.ItemName, "item_type": c.dbItem.ItemType, "skipped_files": skipped})
		}
		r.noteSpecialFiles(runID, c.dbItem, c.result)
		if r.noteDatabaseDump(runID, jobID, c.dbItem.ItemName, resEntry, c.result) {
			itemsWithDumpFailures++
		}
		r.noteSnapshotResume(runID, c.dbItem.ItemName, resEntry, c.result)
		if c.dbItem.ItemType == "container" {
			r.noteContainerImageCapture(runID, c.dbItem.ItemName, resEntry, c.result)
		}
		markVaultRestarted(vaultRestarted, c.dbItem.ItemName, c.result)
		noteCapturedChainMeta(resEntry, c)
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

	// Settle each Destination once its last Stop Unit is delivered. A PBS
	// Destination comes last: its commit can wait for a server that hangs, and
	// must not keep the others from recording their Restore Points.
	settle := slices.Clone(healthy)
	slices.SortStableFunc(settle, func(a, b *fanoutTarget) int { return settleOrder(a) - settleOrder(b) })
	for _, t := range settle {
		switch {
		case t.status != "running":
			// Already failed (lock wait, deleted Destination, delivery panic).
		case t.delivery == nil:
			if ctx.Err() != nil {
				t.status = "cancelled"
				t.errMsg = "cancelled before delivery"
			} else {
				t.status = "failed"
				t.errMsg = "no items were captured for delivery"
			}
			t.completedAt = time.Now().UTC()
			r.persistFanoutDest(runID, t)
			r.removeUndeliveredRunFolder(job, runID, t)
		default:
			p.finishDelivery(ctx, t, timestamp, captureFailedCount, itemsWithSkips, itemsWithDumpFailures)
		}
	}
	releaseDestHolds()
	liveItems := p.liveItems

	// Reconcile per-item delivery results against actual persisted Restore
	// Points so items that captured cleanly but failed delivery on every
	// destination are downgraded to "failed" (protecting post-backup container
	// auto-update and run logs), then emit one terminal item_backup_done event
	// per item so browser progress rows transition cleanly out of staged/running.
	wasOK := make([]bool, len(baseItemResults))
	for i, res := range baseItemResults {
		wasOK[i] = res["status"] == "ok"
	}
	applyFanoutDeliveryResults(baseItemResults, targets)
	if ctx.Err() != nil {
		baseItemResults = dropUndeliveredItems(baseItemResults, wasOK)
	}
	r.broadcastFanoutItemsDone(jobID, runID, itemsToBackUp, verify, baseItemResults, liveItems.sentStatuses())

	// Compute overall run counters & status across all targets.
	cancelled := ctx.Err() != nil
	if cancelled {
		r.statusMu.RLock()
		if r.currentRun != nil && r.currentRun.Cancelling {
			userCancelled = true
		}
		r.statusMu.RUnlock()
	}
	outcome := summarizeFanoutOutcome(
		targets, configuredItems, itemsToBackUp, len(capturedItems),
		captureFailedCount, itemsWithSkips, itemsWithDumpFailures,
		cancelled, userCancelled, baseItemResults,
	)
	// A container Vault could not restart moves its item from done to
	// failed (applyRestartFailures).
	if n := len(restartFailedNames); n > 0 && !cancelled {
		outcome.itemsDone = max(0, outcome.itemsDone-n)
		if outcome.itemsDone == 0 && outcome.status == "partial" {
			outcome.status = "failed"
		}
	}
	destSucceeded := outcome.destSucceeded
	destFailed := outcome.destFailed
	totalSize := outcome.totalSize
	itemsDone := outcome.itemsDone
	itemsFailed := outcome.itemsFailed
	destSummaries := outcome.destSummaries
	status := outcome.status
	zeroItemsProcessed := outcome.zeroItemsProcessed
	failedNames := append([]string(nil), captureFailedNames...)

	run.Status = status
	run.Log = outcome.runLog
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
			if retryDest, ok := r.retryEligibleDest(targets); ok {
				r.scheduleRetryIfDue(&run, job, retryDest, opts)
			}
		}
	case "cancelled":
		if !userCancelled {
			if retryDest, ok := r.retryEligibleDest(targets); ok {
				r.scheduleRetryIfDue(&run, job, retryDest, opts)
			}
		}
	}
	if err := r.db.UpdateJobRun(run); err != nil {
		log.Printf("runner: failed to update job run %d: %v", runID, err)
	}

	log.Printf("runner: job %d run %d logically complete (%s, dests=%d ok / %d failed); finalizing",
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
			if t.status != "completed" && t.status != "partial" {
				continue
			}
			if dbBackupDest.ID == 0 || t.dest.Supports(destsupport.DatabaseBackup) {
				dbBackupDest = t.dest
			}
			if dbBackupDest.Supports(destsupport.DatabaseBackup) {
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

	// Before retention, which must not count a backup that no longer exists.
	r.runFinalizationStep("pbs-restore-points", jobID, runID, finalizePBSCheckTimeout, func(stepCtx context.Context) {
		r.checkPBSPointsOfJob(stepCtx, jobID, runID)
	})

	// Independent per-Destination retention pruning in deterministic ascending
	// Destination ID order (prevents lock-order inversion).
	var succeededTargets []*fanoutTarget
	for _, t := range healthy {
		if t.restorePointID > 0 {
			succeededTargets = append(succeededTargets, t)
		}
	}
	sort.Slice(succeededTargets, func(i, j int) bool { return succeededTargets[i].dest.ID < succeededTargets[j].dest.ID })
	for _, t := range succeededTargets {
		localDest := t.dest
		if retention.ForDestination(job, localDest.ID).Active() {
			r.runFinalizationStep(fmt.Sprintf("retention-dest-%d", localDest.ID), jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
				r.enforceRetention(stepCtx, localDest, job, runID)
			})
		}
	}
	// Destinations that still hold the Job's points but are no longer its
	// targets (#857), only after a completed run.
	if status == "completed" && !cancelled {
		currentDestIDs := make([]int64, 0, len(targets))
		for _, t := range targets {
			currentDestIDs = append(currentDestIDs, t.dest.ID)
		}
		r.runFinalizationStep("retention-stale-destinations", jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
			r.enforceStaleDestinationRetention(stepCtx, jobID, runID, currentDestIDs)
		})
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
			r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Post-script failed: %v", err),
				map[string]any{"output": strings.TrimSpace(output)})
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
	notifyNotes := append([]string(nil), captureNotes...)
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

func (r *Runner) prepareFanoutTargets(ctx context.Context, job db.Job, items []db.JobItem) []fanoutTarget {
	targets := make([]fanoutTarget, 0, 1+len(job.SecondaryDestinations))

	// Primary Destination first.
	prim := fanoutTarget{role: db.JobRunDestRolePrimary}
	if dest, err := r.db.GetStorageDestination(job.StorageDestID); err != nil {
		prim.dest = db.StorageDestination{ID: job.StorageDestID, Name: fmt.Sprintf("Destination #%d", job.StorageDestID)}
		prim.preflightErr = fmt.Errorf("primary storage destination %d not found: %w", job.StorageDestID, err)
	} else {
		prim.dest = dest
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
		}
		targets = append(targets, sec)
	}

	// Job Intake refuses such a Job, but the Job may be older than the check or
	// come from a restored database, or a Destination was changed later.
	var usable []db.StorageDestination
	for i := range targets {
		t := &targets[i]
		if t.preflightErr == nil {
			t.preflightErr = deststore.CheckTarget(t.dest, t.role == db.JobRunDestRoleSecondary, job, items)
		}
		if t.preflightErr == nil {
			t.preflightErr = deststore.CheckTogether(usable, t.dest)
		}
		if t.preflightErr == nil {
			usable = append(usable, t.dest)
		}
	}

	r.checkFanoutTargetsAtRunStart(ctx, targets)
	return targets
}

func (r *Runner) recordAllDestinationsUnavailable(job db.Job, targets []fanoutTarget, opts runOptions, anyPreflightFailed bool) {
	var reasons []string
	for _, t := range targets {
		errText := ""
		if t.preflightErr != nil {
			errText = redactStorageError(t.preflightErr.Error())
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s): %s", t.dest.Name, t.role, errText))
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
		log.Printf("runner: failed to create skipped run for job %d: %v", job.ID, err)
		return
	}
	now := time.Now().UTC()
	for i := range targets {
		t := targets[i]
		t.status = "failed"
		t.startedAt = now
		t.completedAt = now
		if t.preflightErr != nil {
			t.errMsg = redactStorageError(t.preflightErr.Error())
		}
		r.persistFanoutDest(runID, &t)
	}
	skipped.ID = runID
	skipped.Log = "All destinations unavailable: " + strings.Join(reasons, "; ")
	if len(targets) == 1 {
		skipped.Log = "Destination unavailable: " + reasons[0]
	}
	r.runLog(runID, runLogLevelWarn, skipped.Log, nil)
	if anyPreflightFailed {
		if retryDest, ok := r.retryEligibleDest(targets); ok {
			r.scheduleRetryIfDue(&skipped, job, retryDest, opts)
		}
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

// retryEligibleDest returns the first target whose circuit breaker is not open
// so scheduleRetryIfDue can schedule a retry even when Primary's breaker is
// already open while a Secondary failed a transient error. Falls back to
// targets[0].dest when all targets have open breakers so scheduleRetryIfDue
// declines to retry.
func (r *Runner) retryEligibleDest(targets []fanoutTarget) (db.StorageDestination, bool) {
	if len(targets) == 0 {
		return db.StorageDestination{}, false
	}
	for i := range targets {
		t := &targets[i]
		if t.breakerOpen || t.dest.BreakerState == "open" {
			continue
		}
		if t.dest.ID > 0 {
			if fresh, err := r.db.GetStorageDestination(t.dest.ID); err == nil {
				if fresh.BreakerState != "open" {
					return fresh, true
				}
				continue
			}
		}
		return t.dest, true
	}
	return targets[0].dest, true
}

// noteCapturedChainMeta records on an item result the chain metadata the
// engine reported: the ZFS dataset, snapshot and backup type, and the VM
// checkpoint and backup type (#954).
func noteCapturedChainMeta(resEntry map[string]any, c capturedItemEntry) {
	switch c.dbItem.ItemType {
	case "zfs":
		captureZFSResult(c.engineItem.Settings, c.result, c.dbItem.ItemName, map[string]string{}, resEntry)
	case "vm":
		if c.result == nil {
			return
		}
		if cp, ok := c.result.Meta["vm_checkpoint"].(string); ok && cp != "" {
			resEntry["vm_checkpoint"] = cp
		}
		if bt, ok := c.result.Meta["vm_backup_type"].(string); ok && bt != "" {
			resEntry["vm_backup_type"] = bt
		}
	}
}

// dropUndeliveredItems removes the captured items (wasOK) that
// applyFanoutDeliveryResults failed because no Destination kept them. On a
// cancelled run they were not failed but never delivered, and, as on the old
// single-Destination path, a cancel records no row for them.
func dropUndeliveredItems(results []map[string]any, wasOK []bool) []map[string]any {
	kept := results[:0]
	for i, res := range results {
		if wasOK[i] && res["status"] != "ok" {
			continue
		}
		kept = append(kept, res)
	}
	return kept
}

// applyFanoutDeliveryResults downgrades any Phase-1 captured item in
// baseItemResults to "failed" unless at least one Destination actually
// delivered that item AND persisted a usable Restore Point containing it, and
// marks a delivered item unchanged when every Destination holding it says so.
func applyFanoutDeliveryResults(baseItemResults []map[string]any, targets []fanoutTarget) {
	for _, res := range baseItemResults {
		if res["status"] != "ok" {
			continue
		}
		name, _ := res["name"].(string)
		typ, _ := res["type"].(string)
		key := fanoutItemKey{itemType: typ, itemName: name}

		var (
			delivered   bool
			unchanged   = true
			maxSize     int64
			deliveryErr []string
		)
		for i := range targets {
			t := &targets[i]
			if t.restorePointID > 0 {
				if sz, ok := t.deliveredItems[key]; ok {
					delivered = true
					unchanged = unchanged && t.unchangedItems[key]
					if sz > maxSize {
						maxSize = sz
					}
					continue
				}
			}
			if errMsg, ok := t.itemErrors[key]; ok && errMsg != "" {
				deliveryErr = append(deliveryErr, fmt.Sprintf("%s: %s", t.dest.Name, errMsg))
			} else if t.errMsg != "" {
				deliveryErr = append(deliveryErr, fmt.Sprintf("%s: %s", t.dest.Name, t.errMsg))
			}
		}
		if delivered {
			// An item is unchanged only when every Destination that holds it
			// says so; over-reporting a change is the safe direction (#326).
			if unchanged {
				res["unchanged"] = true
			}
			if existingSize, _ := res["size_bytes"].(int64); existingSize == 0 && maxSize > 0 {
				res["size_bytes"] = maxSize
			}
			continue
		}
		res["status"] = "failed"
		if len(deliveryErr) > 0 {
			res["error"] = redactStorageError(strings.Join(deliveryErr, "; "))
		} else {
			res["error"] = "delivery failed on all destinations"
		}
	}
}

// broadcastFanoutItemsDone emits one combined terminal item_backup_done event
// per item in baseItemResults so live UI progress transitions cleanly out of
// staged/running and overallDone reflects final delivery outcomes. An item
// whose live event (sent) already carried its final status is not sent again.
func (r *Runner) broadcastFanoutItemsDone(jobID, runID int64, itemsToBackUp int, verifyBackup bool, baseItemResults []map[string]any, sent map[fanoutItemKey]string) {
	var totalFailed int
	for _, res := range baseItemResults {
		if res["status"] != "ok" {
			totalFailed++
		}
	}
	var doneCount, failedCount int
	for _, res := range baseItemResults {
		name, _ := res["name"].(string)
		itemType, _ := res["type"].(string)
		sizeBytes, _ := res["size_bytes"].(int64)
		itemStatus := "completed"
		errStr := ""
		if res["status"] == "ok" {
			doneCount++
		} else {
			failedCount++
			itemStatus = "failed"
			if rawErr, _ := res["error"].(string); rawErr != "" {
				errStr = redactStorageError(rawErr)
			}
		}
		ev := map[string]any{
			"type":         "item_backup_done",
			"job_id":       jobID,
			"run_id":       runID,
			"item_name":    name,
			"item_type":    itemType,
			"items_total":  itemsToBackUp,
			"items_done":   doneCount,
			"items_failed": totalFailed,
			"size_bytes":   sizeBytes,
			"verified":     verifyBackup,
			"status":       itemStatus,
		}
		if errStr != "" {
			ev["error"] = errStr
		}
		if sent[fanoutItemKey{itemType: itemType, itemName: name}] == itemStatus {
			continue
		}
		r.broadcast(ev)
	}
	r.updateRunProgress(doneCount, failedCount, "")
}

// fanoutItemProgress sends item_backup_done for an item as soon as every
// delivering Destination has finished it, instead of after the whole fan-out
// (#954). broadcastFanoutItemsDone later sends only what this did not.
type fanoutItemProgress struct {
	r             *Runner
	jobID, runID  int64
	itemsToBackUp int
	verify        bool
	targets       int

	mu        sync.Mutex
	started   map[fanoutItemKey]time.Time
	size      int64
	finished  map[fanoutItemKey]int
	delivered map[fanoutItemKey]int64
	errs      map[fanoutItemKey][]string
	sent      map[fanoutItemKey]string
	// notRestarted holds the restart error of each container Vault could
	// not restart; the item is counted failed once.
	notRestarted map[fanoutItemKey]error
	done         int
	failed       int
}

// newFanoutItemProgress starts the item counters at the failures already
// known when delivery begins (capture and restart failures).
func (r *Runner) newFanoutItemProgress(jobID, runID int64, itemsToBackUp int, verify bool, targets, failed int) *fanoutItemProgress {
	return &fanoutItemProgress{
		r: r, jobID: jobID, runID: runID, itemsToBackUp: itemsToBackUp, verify: verify, targets: targets,
		started:   make(map[fanoutItemKey]time.Time),
		finished:  make(map[fanoutItemKey]int),
		delivered: make(map[fanoutItemKey]int64),
		errs:      make(map[fanoutItemKey][]string),
		sent:      make(map[fanoutItemKey]string),
		failed:    failed,

		notRestarted: make(map[fanoutItemKey]error),
	}
}

// finish records that one Destination finished an item; errMsg is empty
// when it delivered the item. The item is done, and its event sent, when the
// last Destination finishes it: completed if any Destination delivered it,
// failed otherwise.
func (p *fanoutItemProgress) finish(key fanoutItemKey, size int64, destName, errMsg string) {
	p.mu.Lock()
	p.finished[key]++
	if errMsg == "" {
		p.delivered[key] = max(p.delivered[key], size)
	} else {
		p.errs[key] = append(p.errs[key], fmt.Sprintf("%s: %s", destName, errMsg))
	}
	if p.finished[key] < p.targets {
		p.mu.Unlock()
		return
	}
	size, ok := p.delivered[key]
	status := "completed"
	errStr := ""
	if restartErr, notRestarted := p.notRestarted[key]; notRestarted {
		// Already counted failed by restartFailed.
		status = "failed"
		errStr = redactStorageError(fmt.Sprintf("restarting container after backup: %v", restartErr))
	} else if ok {
		p.done++
		p.size += size
	} else {
		p.failed++
		status = "failed"
		errStr = redactStorageError(strings.Join(p.errs[key], "; "))
	}
	p.sent[key] = status
	ev := map[string]any{
		"type":         "item_backup_done",
		"job_id":       p.jobID,
		"run_id":       p.runID,
		"item_name":    key.itemName,
		"item_type":    key.itemType,
		"items_total":  p.itemsToBackUp,
		"items_done":   p.done,
		"items_failed": p.failed,
		"size_bytes":   size,
		"verified":     p.verify,
		"status":       status,
	}
	if errStr != "" {
		ev["error"] = errStr
	}
	done, failed, total := p.done, p.failed, p.size
	elapsed := time.Since(p.started[key])
	p.mu.Unlock()
	p.r.broadcast(ev)
	if err := p.r.db.UpdateJobRunProgress(p.runID, done, failed, total); err != nil {
		log.Printf("runner: run %d progress: %v", p.runID, err)
	}
	p.r.updateRunProgress(done, failed, "")
	// A single-item run's summary already says this (#328 QA).
	if status == "completed" && p.itemsToBackUp > 1 {
		p.r.runLog(p.runID, runLogLevelInfo,
			fmt.Sprintf("Backed up %s (%s), size=%s, duration=%s, item=%d/%d",
				key.itemName, key.itemType, format.Bytes(float64(size)), format.Duration(elapsed), done+failed, p.itemsToBackUp),
			map[string]any{
				"item_name":        key.itemName,
				"item_type":        key.itemType,
				"size_bytes":       size,
				"items_total":      p.itemsToBackUp,
				"items_done":       done,
				"duration_seconds": int(elapsed.Seconds()),
				"duration_ms":      elapsed.Milliseconds(),
			})
	}
}

// start records when an item's capture began. Nil-safe.
func (p *fanoutItemProgress) start(key fanoutItemKey) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.started[key] = time.Now()
	p.mu.Unlock()
}

// restartFailed counts, once, an item whose container Vault could not
// restart as failed: an item already delivered moves from done to failed,
// and one not yet finished is finished as failed. Nil-safe.
func (p *fanoutItemProgress) restartFailed(key fanoutItemKey, err error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, seen := p.notRestarted[key]; seen {
		return
	}
	p.notRestarted[key] = err
	switch p.sent[key] {
	case "completed":
		p.done--
		p.failed++
	case "failed":
	default:
		p.failed++
	}
}

// counts returns the items done (delivered) and failed so far. Nil-safe.
func (p *fanoutItemProgress) counts() (done, failed int) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done, p.failed
}

// captureFailed counts an item that failed before delivery. Nil-safe.
func (p *fanoutItemProgress) captureFailed() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.failed++
	p.mu.Unlock()
}

// sentStatuses returns the status each live event carried, by item. It is
// nil-safe for runs that delivered nothing.
func (p *fanoutItemProgress) sentStatuses() map[fanoutItemKey]string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.sent)
}

// holdFanoutDestinations holds every healthy Destination's shared
// maintenance lock in ascending ID order. When maintenance (garbage
// collection or a deletion) holds one, the run logs that it is waiting.
func (r *Runner) holdFanoutDestinations(ctx context.Context, runID int64, healthy []*fanoutTarget) (func(), error) {
	seen := make(map[int64]struct{}, len(healthy))
	targets := make([]*fanoutTarget, 0, len(healthy))
	for _, t := range healthy {
		if t.dest.ID <= 0 {
			continue
		}
		if _, dup := seen[t.dest.ID]; dup {
			continue
		}
		seen[t.dest.ID] = struct{}{}
		targets = append(targets, t)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].dest.ID < targets[j].dest.ID })
	releases := make([]func(), 0, len(targets))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	// A context that is already done makes HoldDestinationContext a single
	// try, so the wait is logged only when there is one.
	tryCtx, cancelTry := context.WithCancel(ctx)
	cancelTry()
	for _, t := range targets {
		rel, err := maintlock.HoldDestinationContext(tryCtx, r.db, t.dest.ID)
		if err != nil && ctx.Err() == nil {
			r.runLog(runID, runLogLevelInfo,
				fmt.Sprintf("Waiting for maintenance on Destination %q to finish", t.dest.Name),
				map[string]any{"storage_dest_id": t.dest.ID, "destination": t.dest.Name})
			rel, err = maintlock.HoldDestinationContext(ctx, r.db, t.dest.ID)
		}
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, rel)
	}
	return releaseAll, nil
}

func (r *Runner) failAllHealthyTargets(runID int64, healthy []*fanoutTarget, reason string) {
	r.settleAllHealthyTargets(runID, healthy, "failed", reason)
}

// settleAllHealthyTargets ends every healthy target with status and reason.
func (r *Runner) settleAllHealthyTargets(runID int64, healthy []*fanoutTarget, status, reason string) {
	safeReason := redactStorageError(reason)
	now := time.Now().UTC()
	for _, t := range healthy {
		t.status = status
		t.errMsg = safeReason
		t.completedAt = now
		r.persistFanoutDest(runID, t)
	}
}

func (r *Runner) persistFanoutDest(runID int64, t *fanoutTarget) {
	if t.errMsg != "" {
		t.errMsg = redactStorageError(t.errMsg)
	}
	rec := db.JobRunDestination{
		JobRunID:        runID,
		StorageDestID:   t.dest.ID,
		StorageDestName: t.dest.Name,
		Role:            t.role,
		Status:          t.status,
		Error:           t.errMsg,
		RestorePointID:  t.restorePointID,
		SizeBytes:       t.sizeBytes,
	}
	if !t.startedAt.IsZero() {
		started := t.startedAt
		rec.StartedAt = &started
	}
	if !t.completedAt.IsZero() {
		completed := t.completedAt
		rec.CompletedAt = &completed
	}
	if _, err := r.db.UpsertJobRunDestination(rec); err != nil {
		log.Printf("runner: failed to record run destination for run %d dest %d: %v", runID, t.dest.ID, err)
	}
}

func (r *Runner) broadcastFanoutDestDone(jobID, runID int64, t *fanoutTarget) {
	r.broadcast(map[string]any{
		"type":              "destination_backup_done",
		"job_id":            jobID,
		"run_id":            runID,
		"storage_dest_id":   t.dest.ID,
		"storage_dest_name": t.dest.Name,
		"role":              t.role,
		"status":            t.status,
		"restore_point_id":  t.restorePointID,
		"size_bytes":        t.sizeBytes,
		"error":             t.errMsg,
	})
}

func (r *Runner) recoverFanoutWorkerPanic(jobID, runID int64, t *fanoutTarget, rec any) {
	t.status = "failed"
	t.errMsg = redactStorageError(fmt.Sprintf("internal error: panic during delivery: %v", rec))
	t.completedAt = time.Now().UTC()
	log.Printf("runner: PANIC during fan-out delivery to dest %d (%s) in run %d: %s", t.dest.ID, t.dest.Name, runID, t.errMsg)
	r.persistFanoutDest(runID, t)
	r.broadcastFanoutDestDone(jobID, runID, t)
}

func selectFanoutEarliestParent(healthy []*fanoutTarget, item db.JobItem) (*fanoutTarget, bool) {
	var earliest *fanoutTarget
	var earliestSince time.Time
	for _, t := range healthy {
		if t.bt.BackupType == "full" || t.bt.ParentRP == nil || !itemCapturedInParentRP(t.bt.ParentRP, item.ItemName) || t.mixedParents[item.ItemName] {
			return nil, true
		}
		if t.dest.DedupEnabled && engine.SupportsStagedChunking(item.ItemType) {
			if _, ok, _ := t.bt.ParentRP.ItemManifest(item.ItemName); !ok || t.missingParents[item.ItemName] {
				return nil, true
			}
		}
		if since, _, _ := t.bt.changedSince(item.ItemName); earliest == nil || since.Before(earliestSince) {
			earliest, earliestSince = t, since
		}
	}
	if earliest == nil {
		return nil, true
	}
	return earliest, false
}

// markMissingDedupParents records, for each Deduplicated target with a parent
// Restore Point, the items whose parent manifest its repository no longer
// holds. Those items are captured in full instead of failing delivery (#954).
func (r *Runner) markMissingDedupParents(ctx context.Context, runID int64, healthy []*fanoutTarget, items []db.JobItem) {
	for _, t := range healthy {
		if !t.dest.DedupEnabled || t.bt.BackupType == "full" || t.bt.ParentRP == nil {
			continue
		}
		ids := make(map[string]dedup.ID)
		for _, item := range items {
			if !engine.SupportsStagedChunking(item.ItemType) {
				continue
			}
			if id, ok, _ := t.bt.ParentRP.ItemManifest(item.ItemName); ok {
				ids[item.ItemName] = id
			}
		}
		if len(ids) > 0 {
			r.markMissingDedupParentsOn(ctx, runID, t, ids)
		}
	}
}

// markMixedParents records, for each target with a parent Restore Point, the
// items whose folder there was written by more than one item of that run: its
// contents are not the item's own, so nothing may be compared with them (#1045).
func (r *Runner) markMixedParents(healthy []*fanoutTarget, items []db.JobItem) {
	for _, t := range healthy {
		if t.bt.BackupType == "full" || t.bt.ParentRP == nil {
			continue
		}
		run, err := r.db.GetJobRun(t.bt.ParentRP.JobRunID)
		if err != nil {
			continue // An imported Restore Point has no run.
		}
		var results []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(run.Log), &results) != nil {
			continue
		}
		written := make(map[string]int, len(results))
		for _, res := range results {
			if res.Status == "ok" {
				written[storage.StoredPath(t.dest.Type, db.JobItem{ItemType: res.Type, ItemName: res.Name}.StorageFolder())]++
			}
		}
		for _, item := range items {
			if folder := item.StorageFolder(); folder != "" && written[storage.StoredPath(t.dest.Type, folder)] > 1 {
				if t.mixedParents == nil {
					t.mixedParents = make(map[string]bool)
				}
				t.mixedParents[item.ItemName] = true
			}
		}
	}
}

// markMissingDedupParentsOn checks one target's parent manifests. Only a
// manifest the repository does not hold is missing; any other read error is
// left to delivery, which opens the repository again and reports it.
func (r *Runner) markMissingDedupParentsOn(ctx context.Context, runID int64, t *fanoutTarget, ids map[string]dedup.ID) {
	getManifest, closeRepo, err := r.OpenDedupManifestsContext(ctx, t.dest)
	if err != nil {
		return
	}
	defer closeRepo()
	for name, id := range ids {
		m, gErr := getManifest(id)
		if gErr == nil && !engine.HasContainerImage(m) {
			if t.imageMissing == nil {
				t.imageMissing = make(map[string]bool)
			}
			t.imageMissing[name] = true
		}
		if gErr == nil || (!errors.Is(gErr, sql.ErrNoRows) && !errors.Is(gErr, fs.ErrNotExist)) {
			continue
		}
		if t.missingParents == nil {
			t.missingParents = make(map[string]bool)
		}
		t.missingParents[name] = true
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Parent manifest for %s is missing on %q; capturing it in full", name, t.dest.Name),
			map[string]any{"item_name": name, "destination": t.dest.Name, "error": redactStorageError(gErr.Error())})
	}
}

// buildFanoutProbeItem constructs the BackupItem passed to container stop/skip
// probes. When the earliest healthy destination is deduplicated, changed_since
// is omitted because Phase 1 takes a full capture for classic+dedup fan-out,
// unless the run streams into that Destination, which carries forward (#957).
func buildFanoutProbeItem(
	job db.Job,
	item db.JobItem,
	healthy []*fanoutTarget,
	resolvedIDs map[string]string,
	globalExcludes []string,
	appdataPath string,
	labelExclusions bool,
) engine.BackupItem {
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
	if earliest, needFull := selectFanoutEarliestParent(healthy, item); !needFull && earliest != nil && (!earliest.dest.DedupEnabled || streamingTarget(job, healthy) != nil) {
		earliest.bt.setChangedSince(bi.Settings, item.ItemType, item.ItemName)
		bi.Settings[engine.SettingStreamedCapture] = earliest.dest.DedupEnabled
	}
	return bi
}

func sharedFanoutParentToken(healthy []*fanoutTarget, extract func(parent db.RestorePoint) string) (string, bool) {
	var shared string
	for _, t := range healthy {
		if t.bt.ParentRP == nil {
			return "", false
		}
		tok := extract(*t.bt.ParentRP)
		if tok == "" {
			return "", false
		}
		if shared == "" {
			shared = tok
		} else if tok != shared {
			return "", false
		}
	}
	return shared, shared != ""
}

func capturedItemIsFull(itemType string, settings map[string]any) bool {
	switch itemType {
	case "vm", "zfs":
		bt, _ := settings["backup_type"].(string)
		return bt == "" || bt == "full"
	default:
		if classicDiffListingType(itemType) {
			cs, _ := settings["changed_since"].(string)
			return cs == ""
		}
		return true
	}
}

// configureBackupItem sets the capture settings of one item of the run:
// its parent chain against the earliest healthy Destination, excludes and
// the type-specific settings.
func (p *fanoutRun) configureBackupItem(backupItem *engine.BackupItem, item db.JobItem, itemID string, settings map[string]any) {
	r, job, runID, healthy := p.r, p.job, p.runID, p.healthy
	globalExcludes, encryptPassphrase, flashRuns := p.globalExcludes, p.encryptPassphrase, p.flashRuns
	earliestTarget, needFullCapture := selectFanoutEarliestParent(healthy, item)

	flashOpts, isFlash := forwardFlashSettings(backupItem.Settings, item.ItemType, settings)
	if isFlash {
		flashRuns[item.ItemName] = flashOpts
		if !needFullCapture {
			for _, t := range healthy {
				if flashScopeChanged(t.bt.ParentRP, item, flashOpts) {
					needFullCapture = true
					break
				}
			}
		}
	}

	if item.ItemType == "vm" {
		maps.Copy(backupItem.Settings, settings)
		backupItem.Settings["id"] = itemID
		backupItem.Settings["backup_mode"] = job.VMMode
		if !needFullCapture {
			if cp, ok := sharedFanoutParentToken(healthy, func(parent db.RestorePoint) string {
				return parent.LocalVMCheckpoints()[item.ItemName]
			}); ok {
				backupItem.Settings["backup_type"] = earliestTarget.bt.BackupType
				backupItem.Settings["parent_checkpoint"] = cp
			} else {
				needFullCapture = true
			}
		}
		if needFullCapture {
			backupItem.Settings["backup_type"] = "full"
		}
		backupItem.Settings["backup_run_id"] = runID
		applyVMShutdownSettings(backupItem.Settings, job)
	}

	if !needFullCapture && earliestTarget != nil && classicDiffListingType(item.ItemType) {
		earliestTarget.bt.setChangedSince(backupItem.Settings, item.ItemType, item.ItemName)
		if !earliestTarget.dest.DedupEnabled {
			if item.ItemType == "container" {
				if prevDigest, ok := sharedClassicFanoutParentDigest(healthy, item.ItemName); ok {
					backupItem.Settings[engine.SettingPrevImageDigest] = prevDigest
				}
			}
			var listingPaths []string
			var volumeListingPaths map[string][]string
			var volumeResolvedSources map[string]string
			if item.ItemType == "folder" || item.ItemType == "plugin" {
				listingPaths = r.loadParentListingPaths(earliestTarget.bt.ParentRP, earliestTarget.dest, item.ItemName, encryptPassphrase)
			} else {
				volumeListingPaths, volumeResolvedSources = r.loadParentVolumeListingPaths(earliestTarget.bt.ParentRP, earliestTarget.dest, item.ItemName, encryptPassphrase)
			}
			applyClassicDiffListing(backupItem.Settings, item.ItemType, listingPaths, volumeListingPaths, volumeResolvedSources)
		} else if _, streams := p.chunkedHandler(item.ItemType); !streams {
			// Dedup-backed earliest parent has no classic tar listing sidecar;
			// a staged capture takes a full local copy so classic destinations
			// and dedup chunking both have complete data, including new files
			// with old modification times. Only an item streamed into a lone
			// Deduplicated Destination carries forward from its parent
			// manifest (#957).
			delete(backupItem.Settings, "changed_since")
		}
	}
	if item.ItemType == "container" && slices.ContainsFunc(healthy, func(t *fanoutTarget) bool { return t.dest.DedupEnabled }) {
		backupItem.Settings[engine.SettingUnchangedVolumeLinks] = true
		backupItem.Settings[engine.SettingImageMissing] = slices.ContainsFunc(healthy, func(t *fanoutTarget) bool { return t.imageMissing[item.ItemName] })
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
		if !needFullCapture {
			if ps, ok := sharedFanoutParentToken(healthy, func(parent db.RestorePoint) string {
				return parent.LocalZFSSnapshots()[item.ItemName]
			}); ok {
				backupItem.Settings["backup_type"] = earliestTarget.bt.BackupType
				backupItem.Settings["parent_snapshot"] = ps
			} else {
				needFullCapture = true
			}
		}
		if needFullCapture {
			backupItem.Settings["backup_type"] = "full"
		}
	}
}

type fanoutRunOutcome struct {
	destSucceeded      int
	destFailed         int
	destPartial        int
	totalSize          int64
	itemsDone          int
	itemsFailed        int
	status             string
	runLog             string
	zeroItemsProcessed bool
	destSummaries      []map[string]any
}

func summarizeFanoutOutcome(
	targets []fanoutTarget,
	configuredItems int,
	itemsToBackUp int,
	capturedCount int,
	captureFailedCount int,
	itemsWithSkips int,
	itemsWithDumpFailures int,
	cancelled bool,
	userCancelled bool,
	baseItemResults []map[string]any,
) fanoutRunOutcome {
	out := fanoutRunOutcome{
		itemsFailed:   captureFailedCount,
		destSummaries: make([]map[string]any, 0, len(targets)),
	}
	var maxTargetItemsFailed int
	anyRestorePoint := false
	for i := range targets {
		t := &targets[i]
		anyRestorePoint = anyRestorePoint || t.restorePointID > 0
		if t.itemsDone > out.itemsDone {
			out.itemsDone = t.itemsDone
		}
		if t.itemsFailed > maxTargetItemsFailed {
			maxTargetItemsFailed = t.itemsFailed
		}
		if t.sizeBytes > out.totalSize {
			out.totalSize = t.sizeBytes
		}
		switch t.status {
		case "completed":
			out.destSucceeded++
		case "partial":
			out.destSucceeded++
			out.destPartial++
		case "failed":
			out.destFailed++
		}
		out.destSummaries = append(out.destSummaries, map[string]any{
			"storage_dest_id":   t.dest.ID,
			"storage_dest_name": t.dest.Name,
			"role":              t.role,
			"status":            t.status,
			"error":             t.errMsg,
			"restore_point_id":  t.restorePointID,
			"size_bytes":        t.sizeBytes,
		})
	}
	// A cancelled run's Destinations are not succeeded, but the Restore
	// Points they kept still hold the items delivered before the cancel.
	// A cancel, as on the old single-Destination path, counts neither the
	// item it interrupted nor the captured items it never delivered as failed.
	if out.destSucceeded == 0 && !anyRestorePoint && capturedCount > 0 {
		out.itemsDone = 0
		if !cancelled {
			out.itemsFailed = itemsToBackUp
		}
	} else if out.destPartial > 0 && out.itemsFailed == 0 {
		out.itemsFailed = max(out.itemsFailed, maxTargetItemsFailed)
	}

	switch {
	case cancelled:
		out.status = "cancelled"
		if userCancelled {
			out.runLog = "Job was cancelled by user"
		} else {
			out.runLog = fmt.Sprintf("Job cancelled: no data transferred for %v (stall watchdog)", stallCancelTimeout)
		}
	case out.destSucceeded == 0:
		out.status = "failed"
	case out.destFailed > 0 || out.destPartial > 0 || captureFailedCount > 0 || itemsWithSkips > 0 || itemsWithDumpFailures > 0:
		out.status = "partial"
	default:
		out.status = "completed"
	}

	// Nothing backed up and nothing failed (#138): every item was skipped,
	// or every remaining container is Coordinate stop/start only.
	out.zeroItemsProcessed = (out.status == "completed" || out.status == "failed") &&
		out.itemsDone == 0 && out.itemsFailed == 0 && configuredItems > 0
	if out.zeroItemsProcessed {
		out.status = "failed"
	}
	switch {
	case out.status == "cancelled":
	case out.zeroItemsProcessed && itemsToBackUp == 0:
		out.runLog = fmt.Sprintf("No items were backed up: all %d remaining container(s) are Coordinate stop/start only.", configuredItems)
	case out.zeroItemsProcessed:
		out.runLog = fmt.Sprintf("No items were backed up despite %d item(s) being configured.", itemsToBackUp)
	default:
		out.runLog = structuredDetails(baseItemResults)
	}
	return out
}

// fanoutDelivery is what one Destination has received so far in a fan-out
// Backup Run. Each Stop Unit adds to it, and the Destination's Restore Point
// is recorded from it once, at the end of the run (#956).
type fanoutDelivery struct {
	itemSizes        map[string]int64
	itemTypes        map[string]string
	itemChecksums    map[string]map[string]string
	itemManifests    map[string]string
	itemImageFormats map[string]string
	itemImageDigests map[string]string
	itemReadFrom     map[string]string
	volumesReadFrom  map[string]map[string]string
	vmCheckpoints    map[string]string
	zfsSnapshots     map[string]string
	dedupVerified    bool
	allDeliveredFull bool
	// allCapturedFull: every item of the run is captured in full, so a
	// container's image format is not checked against its parent.
	allCapturedFull bool
	errors          []string
}

// beginFanoutDelivery announces a Destination's delivery once, before its
// first item.
func (r *Runner) beginFanoutDelivery(job db.Job, runID int64, t *fanoutTarget, allCapturedFull bool) {
	if t.delivery != nil {
		return
	}
	t.delivery = &fanoutDelivery{
		itemSizes:        make(map[string]int64),
		itemTypes:        make(map[string]string),
		itemChecksums:    make(map[string]map[string]string),
		itemManifests:    make(map[string]string),
		itemImageFormats: make(map[string]string),
		itemImageDigests: make(map[string]string),
		itemReadFrom:     make(map[string]string),
		volumesReadFrom:  make(map[string]map[string]string),
		vmCheckpoints:    make(map[string]string),
		zfsSnapshots:     make(map[string]string),
		allDeliveredFull: true,
		allCapturedFull:  allCapturedFull && t.chainStage == nil,
	}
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

}

// deliverItemsToDest delivers captured items to one Destination, after
// beginFanoutDelivery. It stops at a cancel.
func (r *Runner) deliverItemsToDest(
	ctx context.Context,
	job db.Job,
	runID int64,
	encryptPassphrase string,
	captured []capturedItemEntry,
	t *fanoutTarget,
	concurrency int,
) {
	d := t.delivery
	for _, c := range captured {
		if ctx.Err() != nil {
			d.errors = append(d.errors, ctx.Err().Error())
			break
		}

		var (
			itemSize  int64
			checksums map[string]string
			itemErr   error
			unchanged bool
		)

		if isPBS(t.dest) {
			itemSize, itemErr = r.deliverItemToPBS(ctx, job, runID, c, t)
			if c.result != nil {
				unchanged, _ = c.result.Meta[engine.MetaUnchanged].(bool)
			}
		} else if t.dest.DedupEnabled && engine.SupportsStagedChunking(c.dbItem.ItemType) {
			var manifestID []byte
			var verified bool
			itemSize, manifestID, verified, unchanged, itemErr = r.deliverStagedItemDedup(ctx, runID, c, t, job.VerifyBackup)
			if itemErr == nil {
				if len(manifestID) == 32 {
					d.itemManifests[c.dbItem.ItemName] = hex.EncodeToString(manifestID)
				}
				if verified {
					d.dedupVerified = true
				}
			}
		} else {
			var release func()
			c, release = r.reduceToChanges(ctx, runID, c, t, encryptPassphrase)
			if c.dbItem.ItemType == "container" && !d.allCapturedFull {
				itemErr = r.checkCapturedContainerFormatAgainstParent(c.dbItem.ItemName, t.bt.BackupType, t.dest.DedupEnabled, t.bt.ParentRP, c.result)
			}
			if itemErr == nil {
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
					unchanged, _ = c.result.Meta[engine.MetaUnchanged].(bool)
				}
			}
			release()
		}

		itemKey := fanoutItemKey{itemType: c.dbItem.ItemType, itemName: c.dbItem.ItemName}
		if itemErr != nil && ctx.Err() != nil {
			// A cancel interrupted the item: it is undelivered, not failed,
			// so live progress is not told it failed.
			d.errors = append(d.errors, ctx.Err().Error())
			break
		}
		if itemErr != nil {
			t.itemsFailed++
			safeErr := redactStorageError(itemErr.Error())
			if t.itemErrors == nil {
				t.itemErrors = make(map[fanoutItemKey]string)
			}
			t.itemErrors[itemKey] = safeErr
			d.errors = append(d.errors, fmt.Sprintf("%s: %s", c.dbItem.ItemName, safeErr))
			if t.itemFinished != nil {
				t.itemFinished(itemKey, 0, safeErr)
			}
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Delivery to %q (%s) failed for %s: %s", t.dest.Name, t.role, c.dbItem.ItemName, safeErr),
				map[string]any{
					"storage_dest_id": t.dest.ID,
					"destination":     t.dest.Name,
					"role":            t.role,
					"item_name":       c.dbItem.ItemName,
					"error":           safeErr,
				})
			continue
		}

		noteItemDelivered(t, c, itemSize, checksums, unchanged)
	}
}

// noteItemDelivered records one item that reached Destination t, after
// beginFanoutDelivery.
func noteItemDelivered(t *fanoutTarget, c capturedItemEntry, itemSize int64, checksums map[string]string, unchanged bool) {
	d := t.delivery
	itemKey := fanoutItemKey{itemType: c.dbItem.ItemType, itemName: c.dbItem.ItemName}
	t.itemsDone++
	if t.deliveredItems == nil {
		t.deliveredItems = make(map[fanoutItemKey]int64)
	}
	t.deliveredItems[itemKey] = itemSize
	if t.itemFinished != nil {
		t.itemFinished(itemKey, itemSize, "")
	}
	if unchanged {
		if t.unchangedItems == nil {
			t.unchangedItems = make(map[fanoutItemKey]bool)
		}
		t.unchangedItems[itemKey] = true
	}
	if !c.fullCapture {
		d.allDeliveredFull = false
	}
	t.sizeBytes += itemSize
	d.itemSizes[c.dbItem.ItemName] = itemSize
	d.noteReadStart(c)
	if prior, found := d.itemTypes[c.dbItem.ItemName]; found && prior != c.dbItem.ItemType {
		d.itemTypes[c.dbItem.ItemName] = ""
	} else {
		d.itemTypes[c.dbItem.ItemName] = c.dbItem.ItemType
	}
	if len(checksums) > 0 {
		d.itemChecksums[c.dbItem.ItemName] = checksums
	}
	if c.dbItem.ItemType == "zfs" && c.result != nil {
		captureZFSResult(c.engineItem.Settings, c.result, c.dbItem.ItemName, d.zfsSnapshots, map[string]any{})
	}
	if c.dbItem.ItemType == "vm" && c.result != nil {
		if cp, ok := c.result.Meta["vm_checkpoint"].(string); ok && cp != "" {
			d.vmCheckpoints[c.dbItem.ItemName] = cp
		}
	}
	if c.dbItem.ItemType == "container" && !t.dest.DedupEnabled && c.result != nil {
		if ref := pbsImageRef(c.result); ref != nil && isPBS(t.dest) {
			if parsed, err := engine.ParseContainerImageRef(ref); err == nil {
				d.itemImageFormats[c.dbItem.ItemName] = db.ImageFormatDigest
				d.itemImageDigests[c.dbItem.ItemName] = parsed.Digest
			}
			return
		}
		if fmtStr, ok := c.result.Meta[engine.MetaContainerImageFormat].(string); ok && fmtStr != "" {
			d.itemImageFormats[c.dbItem.ItemName] = fmtStr
		}
		if digestStr, ok := c.result.Meta[engine.MetaContainerImageDigest].(string); ok && digestStr != "" {
			d.itemImageDigests[c.dbItem.ItemName] = digestStr
		}
	}
}

// noteReadStart records from when on a change to the item may be missing.
func (d *fanoutDelivery) noteReadStart(c capturedItemEntry) {
	name := c.dbItem.ItemName
	if !classicDiffListingType(c.dbItem.ItemType) || c.readFrom.Item.IsZero() {
		return
	}
	// Two items can share a name: the earlier time is right for both.
	prior, err := time.Parse(time.RFC3339, d.itemReadFrom[name])
	if err != nil || c.readFrom.Item.Before(prior) {
		d.itemReadFrom[name] = c.readFrom.Item.UTC().Format(time.RFC3339Nano)
	}
	if len(c.readFrom.Volumes) > 0 {
		volumes := make(map[string]string, len(c.readFrom.Volumes))
		for source, from := range c.readFrom.Volumes {
			volumes[source] = from.UTC().Format(time.RFC3339Nano)
		}
		d.volumesReadFrom[name] = volumes
	}
}

// finishDelivery settles a Destination's outcome after its last Stop
// Unit: it records the Restore Point when at least one item landed, writes
// manifest.json, and persists and announces the outcome. Without a Restore
// Point, it removes the run folder when nothing is left in it (#969).
func (p *fanoutRun) finishDelivery(ctx context.Context, t *fanoutTarget, timestamp string, captureFailedCount, itemsWithSkips, itemsWithDumpFailures int) {
	r, job, allItems, runID := p.r, p.job, p.items, p.runID
	encryptPassphrase, flashRuns := p.encryptPassphrase, p.flashRuns
	d := t.delivery
	if ctx.Err() != nil && len(d.errors) == 0 {
		d.errors = append(d.errors, ctx.Err().Error())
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
	if len(d.errors) > 0 {
		t.errMsg = redactStorageError(strings.Join(d.errors, "; "))
	}

	// Create independent RestorePoint and write manifest.json when at least one
	// item landed on this Destination, also when the run was cancelled during
	// delivery: the items delivered before the cancel stay restorable (#954).
	if t.itemsDone > 0 {
		record := db.RestorePointRecord{
			BackupType:       t.bt.BackupType,
			Encrypted:        encryptPassphrase != "",
			Verified:         job.VerifyBackup && (len(d.itemChecksums) > 0 || d.dedupVerified),
			SizeBytes:        t.sizeBytes,
			ItemsDone:        t.itemsDone,
			ItemsFailed:      t.itemsFailed + captureFailedCount,
			ItemSizes:        d.itemSizes,
			ItemTypes:        d.itemTypes,
			FlashItems:       flashItemsMeta(flashRuns, d.itemTypes),
			Checksums:        d.itemChecksums,
			ItemManifests:    d.itemManifests,
			ItemImageFormats: d.itemImageFormats,
			ItemImageDigests: d.itemImageDigests,
			ItemReadFrom:     d.itemReadFrom,
			VolumesReadFrom:  d.volumesReadFrom,
			VMCheckpoints:    d.vmCheckpoints,
			ZFSSnapshots:     d.zfsSnapshots,
		}
		if d.allDeliveredFull {
			record.BackupType = "full"
		} else if t.bt.ParentRP != nil {
			record.ParentID, record.ParentStoragePath = t.bt.ParentRP.ID, t.bt.ParentRP.StoragePath
		}
		manifestItems := allItems
		if ctx.Err() != nil {
			// A cancelled run's Restore Point holds only the items that
			// reached this Destination; standalone recovery lists the
			// manifest's items, so it must not name the others.
			manifestItems = deliveredJobItems(allItems, t.deliveredItems)
		}
		if t.pbs != nil {
			record.PBS = &t.pbs.snap
			if err := r.commitPBSSnapshot(ctx, job, manifestItems, runID, record, timestamp, t); err != nil {
				t.undoDelivery(err)
				r.runLog(runID, runLogLevelError, fmt.Sprintf("%q: %s", t.dest.Name, t.errMsg), map[string]any{"storage_dest_id": t.dest.ID, "snapshot": t.pbs.ref.String()})
				if ctx.Err() == nil {
					t.status = "failed"
				}
			}
		}
		if t.itemsDone > 0 {
			p.recordRestorePoint(t, record, manifestItems, timestamp)
			if t.pbs != nil {
				r.notePBSJobName(ctx, job, runID, t.pbs)
			}
		}
	}
	t.pbs.close() // without a commit, PBS drops the snapshot now

	r.persistFanoutDest(runID, t)
	r.broadcastFanoutDestDone(job.ID, runID, t)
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
	r.removeUndeliveredRunFolder(job, runID, t)
}

func settleOrder(t *fanoutTarget) int {
	if isPBS(t.dest) {
		return 1
	}
	return 0
}

// recordRestorePoint stores the Restore Point of what Destination t received,
// and its manifest.json. A PBS snapshot has its manifest already.
func (p *fanoutRun) recordRestorePoint(t *fanoutTarget, record db.RestorePointRecord, items []db.JobItem, timestamp string) {
	r, job, runID := p.r, p.job, p.runID
	rp := record.RestorePoint(job.Name)
	rp.JobRunID, rp.JobID, rp.StorageDestID, rp.StoragePath = runID, job.ID, t.dest.ID, t.basePath
	create := r.db.CreateRestorePoint
	if t.pbs != nil {
		create = func(rp db.RestorePoint) (int64, error) { return r.db.CreatePBSRestorePoint(context.Background(), rp) }
	}
	rpID, err := create(rp)
	if err != nil {
		log.Printf("runner: failed to create restore point for run %d dest %d: %v", runID, t.dest.ID, err)
		t.status = "failed"
		t.errMsg = redactStorageError(fmt.Sprintf("recording restore point: %v", err))
		if t.pbs != nil && r.dropUnrecordedSnapshot(job, t.dest, rp) {
			t.errMsg = "the Job was deleted with its backups during the run, so Vault also deletes the snapshot of this run"
		} else if t.pbs != nil {
			t.errMsg += fmt.Sprintf(". The snapshot %s is complete on Proxmox Backup Server: import it on the Storage page, or delete it there", t.pbs.ref)
		}
		return
	}
	t.restorePointID = rpID
	if rp.ManifestID != nil {
		if err := r.db.SetRestorePointManifestID(rpID, rp.ManifestID); err != nil {
			log.Printf("runner: failed to persist manifest_id for rp %d: %v", rpID, err)
		}
	}
	if t.pbs != nil {
		return
	}
	dest, base := t.dest, t.basePath
	r.runFinalizationStep(fmt.Sprintf("manifest-dest-%d", dest.ID), job.ID, runID, finalizeManifestTimeout, func(stepCtx context.Context) {
		r.writeManifest(stepCtx, dest, base, job, items, runID, record, timestamp, p.encryptPassphrase)
	})
}

// deliveredJobItems returns the items of items that reached a Destination,
// in Job order.
func deliveredJobItems(items []db.JobItem, delivered map[fanoutItemKey]int64) []db.JobItem {
	out := make([]db.JobItem, 0, len(delivered))
	for _, it := range items {
		if _, ok := delivered[fanoutItemKey{itemType: it.ItemType, itemName: it.ItemName}]; ok {
			out = append(out, it)
		}
	}
	return out
}

// deliverStagedItemDedup streams a single frozen staged item into a
// Deduplicated Destination's own dedup.Repo with file-level CDC, flushes packs,
// and runs post-backup chunk verification when verify is enabled. unchanged
// reports whether the new manifest matches the parent's (chunkedItemUnchanged).
func (r *Runner) deliverStagedItemDedup(
	ctx context.Context,
	runID int64,
	c capturedItemEntry,
	t *fanoutTarget,
	verify bool,
) (logicalBytes int64, manifestID []byte, verified, unchanged bool, err error) {
	adapter, err := newRunAdapter(ctx, t.dest, destsupport.FileStorage)
	if err != nil {
		return 0, nil, false, false, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	heartbeat := &heartbeatAdapter{Adapter: adapter, beat: func(int64) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
	}}

	repo, err := r.openDedupRepoContext(ctx, heartbeat, t.dest)
	if err != nil {
		return 0, nil, false, false, fmt.Errorf("open dedup repo: %w", err)
	}
	if repo.UnlockedByPassphrase() {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf(
			"Destination %q was opened with the backup passphrase because this server's vault.key does not match it. %s",
			t.dest.Name, dedup.KeyMismatchHint), map[string]any{"destination": t.dest.Name})
	} else {
		r.ensureDedupEscrow(repo, t.dest)
	}

	changedSince, _ := c.engineItem.Settings["changed_since"].(string)
	isIncremental := changedSince != ""
	var parent *dedup.Manifest
	if t.bt.ParentRP != nil {
		if pid, ok, _ := t.bt.ParentRP.ItemManifest(c.dbItem.ItemName); ok {
			pm, gErr := repo.GetManifest(pid)
			if gErr != nil {
				if isIncremental {
					return 0, nil, false, false, fmt.Errorf("load parent manifest for incremental capture: %w", gErr)
				}
			} else {
				parent = &pm
			}
		}
	}
	if isIncremental && parent == nil {
		return 0, nil, false, false, fmt.Errorf("incremental capture requires parent manifest for item %q on destination %q", c.dbItem.ItemName, t.dest.Name)
	}

	progress := func(_ string, _ int, _ string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
	}

	opts := engine.StagedChunkOptions{Incremental: isIncremental}
	if c.result != nil {
		opts.VolumeLinks = c.result.VolumeLinks
	}
	mid, err := engine.ChunkStagedItem(ctx, c.engineItem, c.tmpDir, repo, parent, opts, progress)
	if err != nil {
		return 0, nil, false, false, fmt.Errorf("chunk staged item: %w", err)
	}
	if err := repo.Flush(); err != nil {
		return 0, nil, false, false, fmt.Errorf("repo flush: %w", err)
	}

	if verify {
		if vErr := r.verifyChunkedItem(ctx, runID, c.engineItem, repo, mid, progress); vErr != nil {
			return 0, nil, false, false, vErr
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

	unchanged = chunkedItemUnchanged(repo, mid, parent, c.dbItem.ItemName)
	return logical, append([]byte(nil), mid[:]...), verified, unchanged, nil
}
