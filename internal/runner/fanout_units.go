package runner

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// Stop Unit capture for fan-out Backup Runs (#956, ADR 0019). A run walks
// its Stop Units in order: it stages one unit, restarts the unit's
// containers, delivers the unit to every healthy Destination and frees its
// staging space before it starts the next, so staging peaks at the largest
// unit, not the whole run.

// stopUnitKind is what a Stop Unit stops together.
type stopUnitKind int

const (
	// unitItem is one item: a container in per-item mode (the engine stops
	// and restarts it around its own capture) or any non-container item.
	unitItem stopUnitKind = iota
	// unitGroup is a Container Group in per-item mode.
	unitGroup
	// unitStopAll is every container of a stop_all Job.
	unitStopAll
)

// stopUnit is the set of items stopped, captured and restarted together.
type stopUnit struct {
	kind  stopUnitKind
	group string
	items []db.JobItem
}

func (u stopUnit) label() string {
	switch u.kind {
	case unitGroup:
		return fmt.Sprintf("Container Group %q", u.group)
	case unitStopAll:
		return "all containers (stop_all)"
	default:
		return fmt.Sprintf("%s (%s)", u.items[0].ItemName, u.items[0].ItemType)
	}
}

// planStopUnits splits a run's ordered items into Stop Units. A Container
// Group's members are already back to back (layoutContainerUnits). The
// stop_all unit takes the place of the first container, so items that are
// not containers are never captured while every container is down.
func planStopUnits(job db.Job, items []db.JobItem) []stopUnit {
	var units []stopUnit
	stopAllAt := -1
	for _, item := range items {
		switch {
		case item.ItemType == "container" && job.ContainerMode == "stop_all":
			if stopAllAt < 0 {
				stopAllAt = len(units)
				units = append(units, stopUnit{kind: unitStopAll})
			}
			units[stopAllAt].items = append(units[stopAllAt].items, item)
		case item.ItemType == "container" && item.ContainerGroup() != "":
			g := item.ContainerGroup()
			if n := len(units); n > 0 && units[n-1].kind == unitGroup && units[n-1].group == g {
				units[n-1].items = append(units[n-1].items, item)
				continue
			}
			units = append(units, stopUnit{kind: unitGroup, group: g, items: []db.JobItem{item}})
		default:
			units = append(units, stopUnit{kind: unitItem, items: []db.JobItem{item}})
		}
	}
	return units
}

// captureStrategy is how a Stop Unit is captured and delivered.
type captureStrategy int

const (
	// captureStaged stages the whole unit, restarts it, then delivers it.
	captureStaged captureStrategy = iota
	// captureFallback captures and delivers item by item while the unit
	// stays stopped, because the unit does not fit in the staging space.
	captureFallback
	// captureStreaming chunks each item straight into the Job's only
	// Destination, a Deduplicated one, while its unit is stopped: nothing is
	// staged except Database Dumps (#957). Items with no chunked capture
	// (VMs, ZFS) are staged and delivered as captureStaged does.
	captureStreaming
)

// chooseCaptureStrategy picks the fallback only when the unit's estimate is
// known and larger than the known free staging space; shortfall is how much
// is missing.
func chooseCaptureStrategy(estimate int64, free uint64) (captureStrategy, int64) {
	if estimate <= 0 || free == 0 || uint64(estimate) <= free {
		return captureStaged, 0
	}
	return captureFallback, estimate - int64(free)
}

// streamingTarget returns the target a run streams into: the Primary, when
// it is the Job's only Destination and it is Deduplicated (#957).
func streamingTarget(job db.Job, healthy []*fanoutTarget) *fanoutTarget {
	if len(job.SecondaryDestinations) == 0 && len(healthy) == 1 && healthy[0].dest.Supports(destsupport.Streaming) {
		return healthy[0]
	}
	return nil
}

// stagingFreeBytes returns the free bytes where the next staging directory
// for dest would be created (0 when unknown). Overridable in tests.
var stagingFreeBytes = func(dest db.StorageDestination, override string) uint64 {
	return tempdir.ResolveInfo([]tempdir.StorageConfig{{
		Type: dest.Type, Config: dest.Config, StageBeside: dest.StageBesideDestination,
	}}, override).DiskFreeBytes
}

// previousItemSizes returns, per item name, the largest size recorded by the
// last full and the last Restore Point of the Job on each healthy
// Destination. It is the Stop Unit size estimate: new items have none.
func (r *Runner) previousItemSizes(jobID int64, healthy []*fanoutTarget) map[string]int64 {
	sizes := map[string]int64{}
	for _, t := range healthy {
		var rps []db.RestorePoint
		if rp, err := r.db.GetLastRestorePointByTypeForDest(jobID, t.dest.ID, "full"); err == nil {
			rps = append(rps, rp)
		}
		if rp, err := r.db.GetLastRestorePointForDest(jobID, t.dest.ID); err == nil {
			rps = append(rps, rp)
		}
		for _, rp := range rps {
			s, _ := rp.ItemSizes()
			for name, n := range s {
				sizes[name] = max(sizes[name], n)
			}
		}
	}
	return sizes
}

// fanoutRun is one fan-out Backup Run's capture and delivery state while it
// walks its Stop Units.
type fanoutRun struct {
	r                 *Runner
	job               db.Job
	runID             int64
	items             []db.JobItem
	itemsToBackUp     int
	healthy           []*fanoutTarget
	stageDest         db.StorageDestination
	resolvedIDs       map[string]string
	globalExcludes    []string
	appdataPath       string
	labelExclusions   bool
	encryptPassphrase string
	groups            *containerOrchestration
	stopAll           *stopAllBatch
	liveItems         *fanoutItemProgress
	allCapturedFull   bool
	destWorkers       int
	perDestConc       int
	itemSizes         map[string]int64
	// streamTo is the Deduplicated Destination the run streams into, or
	// nil when it stages (#957).
	streamTo *fanoutTarget

	position             int
	stopFailures         map[string]error
	restartFailures      map[string]error
	flashRuns            map[string]flash.Options
	captured             []capturedItemEntry
	captureFailedCount   int
	captureFailedNames   []string
	captureFailedResults []map[string]any
	vmShutdownNotes      []string
	vmShutdownAborts     int
	stagingNotes         []string
}

// fanoutCapturesAllFull reports whether every item of the run will be
// captured in full, so a container's image format need not match its
// parent's: the Restore Points become full chain boundaries.
func fanoutCapturesAllFull(healthy []*fanoutTarget, items []db.JobItem) bool {
	for _, item := range items {
		if item.IsCoordinateOnly() {
			continue
		}
		earliest, needFull := selectFanoutEarliestParent(healthy, item)
		if needFull || earliest == nil {
			continue
		}
		if item.ItemType == "vm" || item.ItemType == "zfs" {
			return false
		}
		if classicDiffListingType(item.ItemType) && !earliest.dest.DedupEnabled {
			return false
		}
	}
	return true
}

// runUnits walks every Stop Unit until the run is cancelled.
func (p *fanoutRun) runUnits(ctx context.Context, units []stopUnit) {
	override, _ := p.r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	for _, u := range units {
		if ctx.Err() != nil {
			return
		}
		p.runUnit(ctx, u, override)
	}
}

// unitEstimate sums the previous sizes of the unit's captured items. A unit
// that stops its containers together also stages their Database Dumps
// before the stop, so it adds each dump's last recorded size.
func (p *fanoutRun) unitEstimate(u stopUnit) int64 {
	var total int64
	for _, item := range u.items {
		if !item.IsCoordinateOnly() {
			total += p.itemSizes[item.ItemName]
		}
		if u.kind != unitItem && wantsPreStopDump(item) {
			total += p.lastDumpBytes(item.ItemName)
		}
	}
	return total
}

// lastDumpBytes returns the item's last recorded Database Dump size, or 0.
func (p *fanoutRun) lastDumpBytes(itemName string) int64 {
	samples, err := p.r.db.ListDBDumpSamplesBefore(p.job.ID, itemName, p.runID, 1)
	if err != nil || len(samples) == 0 {
		return 0
	}
	return samples[0].UncompressedBytes
}

// runUnit stages, restarts, delivers and frees one Stop Unit, or, when it
// does not fit in the staging space, captures and delivers it item by item
// while it stays stopped.
func (p *fanoutRun) runUnit(ctx context.Context, u stopUnit, override string) {
	strategy := captureStreaming
	if p.streamTo == nil {
		estimate := p.unitEstimate(u)
		free := uint64(0)
		if estimate > 0 {
			free = stagingFreeBytes(p.stageDest, override)
		}
		var shortfall int64
		strategy, shortfall = chooseCaptureStrategy(estimate, free)
		if strategy == captureFallback {
			p.noteStagingShortfall(u, estimate, free, shortfall)
		}
	}

	unitCtx := ctx
	if u.kind == unitStopAll {
		var cleanupDumps func()
		unitCtx, cleanupDumps = p.r.preStopDatabaseDumps(ctx, p.runID, u.items, p.resolvedIDs, p.stageDest)
		defer cleanupDumps()
		maps.Copy(p.stopFailures, p.stopAll.begin(unitCtx, u.items, p.resolvedIDs))
	}

	var staged []int
	defer func() { p.cleanup(staged) }()
	for _, item := range u.items {
		if ctx.Err() != nil {
			break
		}
		p.groups.step(ctx, item, p.stopFailures)
		if u.kind == unitStopAll {
			p.stopAll.step(item.ItemName)
		}
		idx, ok := p.captureItem(unitCtx, item)
		if !ok {
			continue
		}
		if strategy == captureFallback {
			p.deliver(ctx, []int{idx})
			p.cleanup([]int{idx})
			continue
		}
		staged = append(staged, idx)
	}

	when := "after capture"
	switch {
	case ctx.Err() != nil:
		when = "after cancel"
	case strategy == captureStaged:
		when = "before delivery"
	}
	p.restartUnit(ctx, u, when)
	if len(staged) > 0 && ctx.Err() == nil {
		p.deliver(ctx, staged)
	}
}

// noteStagingShortfall records the fallback on the Backup Run: a run-log
// warning and a notification note naming the estimate, the free space and
// the shortfall. A one-item unit is captured and delivered as it would be
// anyway, so its notice says only that it may not fit.
func (p *fanoutRun) noteStagingShortfall(u stopUnit, estimate int64, free uint64, shortfall int64) {
	est, freeStr, short := format.Bytes(float64(estimate)), format.Bytes(float64(free)), format.Bytes(float64(shortfall))
	how := "the capture may run out of space"
	note := fmt.Sprintf("Stop Unit %s may not fit in staging: it needed about %s, %s was free (short by %s)",
		u.label(), est, freeStr, short)
	if len(u.items) > 1 {
		how = "capturing and delivering it item by item while it stays stopped"
		note = fmt.Sprintf("Stop Unit %s was delivered item by item: staging needed about %s, %s was free (short by %s)",
			u.label(), est, freeStr, short)
	}
	p.r.runLog(p.runID, runLogLevelWarn,
		fmt.Sprintf("Staging space is short for Stop Unit %s: it needs about %s but %s is free (short by %s); %s",
			u.label(), est, freeStr, short, how),
		map[string]any{
			"stop_unit":       u.label(),
			"estimate_bytes":  estimate,
			"free_bytes":      free,
			"shortfall_bytes": shortfall,
		})
	p.stagingNotes = append(p.stagingNotes, note)
}

// restartUnit restarts what the unit stopped. A per-item container was
// restarted by its engine handler after its capture. Each container Vault
// could not restart counts as one failed item. when says, for the run log,
// when the restart happens: "before delivery" (staged), "after capture"
// (streamed or delivered item by item) or "after cancel".
func (p *fanoutRun) restartUnit(ctx context.Context, u stopUnit, when string) {
	before := p.restartFailuresByName()
	switch u.kind {
	case unitGroup:
		p.groups.finishActive(ctx)
	case unitStopAll:
		p.stopAll.release()
		remaining := p.stopAll.remainingDown()
		if len(remaining) == 0 {
			return
		}
		stoppedIDs := make([]string, len(remaining))
		for i, c := range remaining {
			stoppedIDs[i] = c.ID
		}
		p.r.broadcast(map[string]any{
			"type":   "containers_restarting_all",
			"job_id": p.job.ID,
			"count":  len(stoppedIDs),
		})
		p.r.runLog(p.runID, runLogLevelInfo, fmt.Sprintf("Restarting %d container(s) %s", len(stoppedIDs), when), nil)
		maps.Copy(p.restartFailures, p.stopAll.restartRemaining(ctx))
		p.r.verifyRestartedContainers(ctx, p.runID, p.job, p.items, p.resolvedIDs, stoppedIDs)
	}
	for name, err := range p.restartFailuresByName() {
		if _, known := before[name]; !known {
			p.liveItems.restartFailed(fanoutItemKey{itemType: "container", itemName: name}, err)
		}
	}
}

// restartFailuresByName returns every container Vault could not restart so
// far, by name.
func (p *fanoutRun) restartFailuresByName() map[string]error {
	all := make(map[string]error, len(p.restartFailures))
	maps.Copy(all, p.restartFailures)
	if p.groups != nil {
		maps.Copy(all, p.groups.restartFailures)
	}
	return all
}

// cleanup frees the staging space of the given captured items.
func (p *fanoutRun) cleanup(idxs []int) {
	for _, i := range idxs {
		if c := p.captured[i].cleanup; c != nil {
			c()
			p.captured[i].cleanup = nil
		}
	}
}

// cleanupAll is the safety net for a panic: it frees whatever is still staged.
func (p *fanoutRun) cleanupAll() {
	for i := range p.captured {
		p.cleanup([]int{i})
	}
}

// fileClockStep is how far the kernel's clock for file times can be behind
// time.Now.
const fileClockStep = 10 * time.Millisecond

// flashClockStep is the step of file times on the flash drive (FAT). A change can
// have a time that is this much earlier.
const flashClockStep = 2 * time.Second

// captureItem stages one item, or streams it into p.streamTo. It returns
// the item's index in p.captured, or false when there is nothing left to
// deliver: the item was streamed, or not captured (a Coordinate stop/start
// only member, a stop failure, a capture failure, or a cancel).
func (p *fanoutRun) captureItem(ctx context.Context, item db.JobItem) (int, bool) {
	r, job, runID := p.r, p.job, p.runID
	p.position++
	var settings map[string]any
	if err := json.Unmarshal([]byte(item.Settings), &settings); err != nil {
		settings = make(map[string]any)
	}
	itemID := item.ItemID
	if resolved, ok := p.resolvedIDs[item.ItemName]; ok {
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
		if stopErr := p.stopFailures[item.ItemName]; stopErr != nil {
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("%s (Coordinate stop/start only, Container Group %q) did not stop: %v", item.ItemName, db.ContainerGroupName(settings), stopErr),
				map[string]any{"item_name": item.ItemName, "container_group": db.ContainerGroupName(settings), "error": stopErr.Error()})
		}
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Not backing up %s: only stopped and started with Container Group %q (Coordinate stop/start only)", item.ItemName, db.ContainerGroupName(settings)),
			map[string]any{"item_name": item.ItemName, "container_group": db.ContainerGroupName(settings), "skip_backup": true})
		return 0, false
	}

	if item.ItemType == "container" && p.stopFailures[item.ItemName] != nil {
		stopErr := p.stopFailures[item.ItemName]
		p.recordCaptureFailure(item, stopErr, nil)
		r.runLog(runID, runLogLevelError,
			fmt.Sprintf("Failed: %s (%s): %v", item.ItemName, item.ItemType, stopErr),
			map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stopErr.Error()})
		return 0, false
	}

	itemCtx := ctx
	if item.ItemType == "container" {
		maps.Copy(backupItem.Settings, containerItemSettings(job, settings, p.globalExcludes, p.appdataPath, p.labelExclusions))
		imageForPBS(p.healthy, backupItem.Settings)
		if job.ContainerMode == "stop_all" {
			backupItem.Settings["no_stop"] = true
			itemCtx = p.stopAll.prepare(ctx, item.ItemName, backupItem.Settings)
		} else {
			itemCtx = p.groups.prepare(ctx, item.ItemName, backupItem.Settings)
		}
	}

	p.configureBackupItem(&backupItem, item, itemID, settings)

	done, failed := p.liveItems.counts()
	r.broadcast(p.itemEvent("item_backup_start", item, map[string]any{
		"items_total": p.itemsToBackUp,
		"items_done":  done,
	}))
	chunked, streams := p.chunkedHandler(item.ItemType)
	if !streams {
		r.broadcast(p.itemEvent("backup_phase", item, map[string]any{"phase": "staging"}))
	}
	r.updateRunProgress(done, failed, item.ItemName)
	once := ""
	if len(p.healthy) > 1 {
		once = fmt.Sprintf(" once for %d destinations", len(p.healthy))
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Backing up %s (%s)%s — item %d of %d",
			item.ItemName, item.ItemType, once, p.position, len(p.items)),
		map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "destinations": len(p.healthy)})
	if item.ItemType == "plugin" {
		r.warnPluginInstallerOnly(runID, item)
	}
	p.liveItems.start(fanoutItemKey{itemType: item.ItemType, itemName: item.ItemName})

	stageCtx, vmCapture := withVMShutdownCapture(itemCtx, item.ItemType)
	// A container says more exactly when it was read: a wide margin would include
	// what it wrote while it stopped, and the next run would stop it for that.
	readFrom := engine.ReadStart{Item: time.Now().Add(-flashClockStep)}
	stageCtx = engine.WithReadStartReporter(stageCtx, func(start engine.ReadStart) {
		readFrom.Item, readFrom.Volumes = start.Item.Add(-fileClockStep), start.Volumes
		for source, from := range readFrom.Volumes {
			readFrom.Volumes[source] = from.Add(-fileClockStep)
		}
	})
	var (
		tmpDir      string
		stageResult *engine.BackupResult
		cleanup     func()
		stageErr    error
	)
	if streams {
		r.beginFanoutDelivery(job, runID, p.streamTo, p.allCapturedFull)
		stageResult, _, stageErr = r.backupItemChunked(stageCtx, runID, backupItem, p.streamTo.dest, p.streamTo.bt.ParentRP, chunked, job.VerifyBackup)
	} else {
		stage := r.beginPhase(runID, item.ItemName, "stage")
		tmpDir, stageResult, cleanup, stageErr = r.stageItemLocally(stageCtx, runID, backupItem, p.stageDest)
		stage.end(stageErr, nil)
	}
	vmMeta, vmNote := r.noteVMShutdown(runID, job, item.ItemName, vmCapture, stageErr)
	if vmNote != "" {
		p.vmShutdownNotes = append(p.vmShutdownNotes, vmNote)
		p.vmShutdownAborts++
	}
	if stageErr != nil {
		if ctx.Err() != nil {
			return 0, false
		}
		if streams {
			// A streamed capture opens the Destination's adapter and
			// repository, so its error can quote storage credentials.
			stageErr = errors.New(redactStorageError(stageErr.Error()))
		}
		p.recordCaptureFailure(item, stageErr, vmMeta)
		r.broadcast(p.itemEvent("item_backup_failed", item, map[string]any{
			"items_total": p.itemsToBackUp,
			"items_done":  done,
			"error":       stageErr.Error(),
		}))
		r.runLog(runID, runLogLevelError,
			fmt.Sprintf("Capture failed: %s (%s): %v", item.ItemName, item.ItemType, stageErr),
			map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stageErr.Error()})
		return 0, false
	}

	p.captured = append(p.captured, capturedItemEntry{
		engineItem:  backupItem,
		dbItem:      item,
		tmpDir:      tmpDir,
		cleanup:     cleanup,
		result:      stageResult,
		vmMeta:      vmMeta,
		fullCapture: capturedItemIsFull(item.ItemType, backupItem.Settings),
		readFrom:    readFrom,
	})
	if streams {
		p.noteStreamed(p.captured[len(p.captured)-1])
	} else {
		r.broadcast(p.itemEvent("item_staged", item, map[string]any{"items_total": p.itemsToBackUp}))
	}

	// In per-item mode the engine handler restarted the container after
	// its capture. A Container Group member is checked when its group
	// restarts.
	if item.ItemType == "container" && job.ContainerMode != "stop_all" && !p.groups.manages(item.ItemName) {
		r.startContainerHealthCheck(runID, job.ID, containerHealthID(item, p.resolvedIDs), item.ItemName)
	}
	return len(p.captured) - 1, !streams
}

// itemEvent is the WebSocket event typ for one item of the run, with extra
// fields.
func (p *fanoutRun) itemEvent(typ string, item db.JobItem, extra map[string]any) map[string]any {
	ev := map[string]any{
		"type":      typ,
		"job_id":    p.job.ID,
		"run_id":    p.runID,
		"item_name": item.ItemName,
		"item_type": item.ItemType,
	}
	maps.Copy(ev, extra)
	return ev
}

// chunkedHandler returns the item type's chunked capture when the run
// streams into a Deduplicated Destination and the type has one. Once that
// Destination has failed, items are staged instead, and delivery finishes
// them as failed there.
func (p *fanoutRun) chunkedHandler(itemType string) (engine.ChunkedHandler, bool) {
	if p.streamTo == nil || p.streamTo.status != "running" {
		return nil, false
	}
	handler, err := newHandler(itemType)
	if itemType == "container" {
		handler, err = p.r.newContainerBackupHandler()
	}
	if err != nil {
		return nil, false
	}
	chunked, ok := handler.(engine.ChunkedHandler)
	return chunked, ok
}

// noteStreamed records a streamed item as delivered to p.streamTo.
func (p *fanoutRun) noteStreamed(c capturedItemEntry) {
	d := p.streamTo.delivery
	if mid, ok := c.result.Meta["manifest_id"].([]byte); ok && len(mid) == 32 {
		d.itemManifests[c.dbItem.ItemName] = hex.EncodeToString(mid)
	}
	if verified, _ := c.result.Meta[metaDedupVerified].(bool); verified {
		d.dedupVerified = true
	}
	var size int64
	for _, f := range c.result.Files {
		size += f.Size
	}
	unchanged, _ := c.result.Meta[engine.MetaUnchanged].(bool)
	noteItemDelivered(p.streamTo, c, size, nil, unchanged)
}

func (p *fanoutRun) recordCaptureFailure(item db.JobItem, err error, extra map[string]any) {
	p.captureFailedCount++
	p.captureFailedNames = append(p.captureFailedNames, item.ItemName)
	entry := map[string]any{
		"name":     item.ItemName,
		"type":     item.ItemType,
		"item_id":  item.ItemID,
		"settings": item.Settings,
		"status":   "failed",
		"error":    err.Error(),
	}
	maps.Copy(entry, extra)
	p.captureFailedResults = append(p.captureFailedResults, entry)
	p.liveItems.captureFailed()
}

// failSharedStorageFolder fails an item that would be stored in the folder of
// owner, whose backup it would replace (#1045).
func (p *fanoutRun) failSharedStorageFolder(item, owner db.JobItem) {
	err := fmt.Errorf("not backed up: it would be stored in the same backup folder as %s %q and replace it; edit the Job and remove one of the two, or add it again under another name", owner.ItemType, owner.ItemName)
	p.r.runLog(p.runID, runLogLevelError, fmt.Sprintf("%s %q was %s", item.ItemType, item.ItemName, err),
		map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": err.Error()})
	p.recordCaptureFailure(item, err, nil)
}

// deliver sends captured items to every healthy Destination concurrently,
// bounded by the Job's upload concurrency. Nothing is sent after a cancel.
func (p *fanoutRun) deliver(ctx context.Context, idxs []int) {
	if ctx.Err() != nil {
		return
	}
	batch := make([]capturedItemEntry, len(idxs))
	for i, idx := range idxs {
		batch[i] = p.captured[idx]
	}
	p.r.broadcast(map[string]any{
		"type":         "backup_phase",
		"job_id":       p.job.ID,
		"run_id":       p.runID,
		"phase":        "uploading",
		"count":        len(batch),
		"destinations": len(p.healthy),
	})
	p.r.runLog(p.runID, runLogLevelInfo,
		fmt.Sprintf("Delivering %d captured item(s) to %d destination(s)", len(batch), len(p.healthy)),
		map[string]any{"items": len(batch), "destinations": len(p.healthy)})

	sem := make(chan struct{}, p.destWorkers)
	done := make(chan struct{}, len(p.healthy))
	started := 0
	for _, t := range p.healthy {
		if t.status != "running" {
			// The Destination already failed (a delivery panic): its
			// items are finished as failed so live progress completes.
			for _, c := range batch {
				if t.itemFinished != nil {
					t.itemFinished(fanoutItemKey{itemType: c.dbItem.ItemType, itemName: c.dbItem.ItemName}, 0, t.errMsg)
				}
			}
			continue
		}
		started++
		go func() {
			defer func() { done <- struct{}{} }()
			defer func() {
				if rec := recover(); rec != nil {
					p.r.recoverFanoutWorkerPanic(p.job.ID, p.runID, t, rec)
				}
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			p.r.beginFanoutDelivery(p.job, p.runID, t, p.allCapturedFull)
			p.r.deliverItemsToDest(ctx, p.job, p.runID, p.encryptPassphrase, batch, t, p.perDestConc)
		}()
	}
	for range started {
		<-done
	}
}

// failDeletedTargets fails closed every target whose Destination was
// deleted while the run waited for its shared maintenance lock: nothing is
// written there and no Restore Point is recorded. Other targets continue.
func (r *Runner) failDeletedTargets(jobID, runID int64, healthy []*fanoutTarget) {
	for _, t := range healthy {
		if t.status != "running" {
			continue
		}
		if _, err := r.db.GetStorageDestination(t.dest.ID); err == nil {
			continue
		} else if errors.Is(err, db.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			t.errMsg = "destination was deleted before the backup could write to it"
		} else {
			t.errMsg = fmt.Sprintf("could not re-read destination: %v", err)
		}
		t.status = "failed"
		t.completedAt = time.Now().UTC()
		r.persistFanoutDest(runID, t)
		r.broadcastFanoutDestDone(jobID, runID, t)
		r.runLog(runID, runLogLevelError,
			fmt.Sprintf("Destination %q (%s) failed: %s", t.dest.Name, t.role, t.errMsg),
			map[string]any{"storage_dest_id": t.dest.ID, "destination": t.dest.Name, "role": t.role, "error": t.errMsg})
	}
}

func anyRunningTarget(healthy []*fanoutTarget) bool {
	for _, t := range healthy {
		if t.status == "running" {
			return true
		}
	}
	return false
}
