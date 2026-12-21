package runner

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// noteDatabaseDump applies the fail-soft Database Dump policy (#790) to one
// successfully backed-up item: it records the outcome on the item's result
// entry, warns in the run log on failure, and records a captured dump's size
// for the db_dump_size_drop detector. It returns true when the item's dump
// failed, which makes the Backup Run a Partial Backup.
func (r *Runner) noteDatabaseDump(runID, jobID int64, itemName string, resEntry map[string]any, result *engine.BackupResult) bool {
	rep, ok := engine.DatabaseDumpReportFrom(result)
	if !ok {
		return false
	}
	entry := map[string]any{
		"captured":           rep.Captured,
		"kind":               string(rep.Meta.Kind),
		"uncompressed_bytes": rep.Meta.UncompressedBytes,
		"validated":          rep.Meta.Validated,
		"oplog":              rep.Meta.Oplog,
	}
	if rep.Failed() {
		entry["error"] = rep.Failure
	}
	if len(rep.Warnings) > 0 {
		entry["warnings"] = rep.Warnings
	}
	resEntry["database_dump"] = entry

	for _, w := range rep.Warnings {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Database Dump warning for %s: %s", itemName, w),
			map[string]any{"item_name": itemName, "warning": w})
	}
	if rep.Failed() {
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Database Dump failed for %s; the volume files were still backed up: %s", itemName, rep.Failure),
			map[string]any{"item_name": itemName, "database_kind": string(rep.Meta.Kind), "error": rep.Failure})
		return true
	}
	if rep.Captured {
		if err := r.db.RecordDBDumpSample(db.DBDumpSample{
			JobID: jobID, RunID: runID, ItemName: itemName, Kind: string(rep.Meta.Kind), UncompressedBytes: rep.Meta.UncompressedBytes,
		}); err != nil {
			log.Printf("runner: recording database dump size for %s: %v", itemName, err)
		}
	}
	return false
}

// captureDatabaseDumpReport returns a context that collects the Database Dump
// report a chunked container backup makes, and a func that copies it onto the
// item's synthetic BackupResult — BackupChunked returns only a manifest ID.
func captureDatabaseDumpReport(ctx context.Context) (context.Context, func(*engine.BackupResult)) {
	var (
		mu  sync.Mutex
		got *engine.DatabaseDumpReport
	)
	ctx = engine.WithDatabaseDumpReporter(ctx, func(rep engine.DatabaseDumpReport) {
		mu.Lock()
		defer mu.Unlock()
		got = &rep
	})
	return ctx, func(res *engine.BackupResult) {
		mu.Lock()
		defer mu.Unlock()
		if got == nil || res == nil {
			return
		}
		if res.Meta == nil {
			res.Meta = map[string]any{}
		}
		res.Meta[engine.MetaDatabaseDump] = *got
	}
}

// backupRunStatus classifies a Backup Run that was not cancelled. Items that
// succeeded but skipped unreadable files (#393) or whose Database Dump failed
// (#790) make the run a Partial Backup, never a clean success.
//
//nolint:unused // only the old single-Destination pipeline uses it since #957; #958 deletes it
func backupRunStatus(itemsDone, itemsFailed, itemsWithSkips, itemsWithDumpFailures int) string {
	switch {
	case itemsFailed > 0 && itemsDone == 0:
		return "failed"
	case itemsFailed > 0, itemsWithSkips > 0, itemsWithDumpFailures > 0:
		return "partial"
	default:
		return "completed"
	}
}

// preStopDumper is the engine seam for the pre-stop live-dump hook.
type preStopDumper interface {
	PreStopDatabaseDumpFor(ctx context.Context, containerID, itemName, stageDir string, progress engine.ProgressFunc) *engine.LiveDatabaseDump
}

// newPreStopDumper builds the real dumper; tests replace it.
var newPreStopDumper = func() (preStopDumper, error) { return engine.NewContainerHandler() }

// dumpStagingDir creates a Vault staging directory for uncompressed Database
// Dumps — the same cache/array cascade classic backups stage in, never the
// RAM-backed /tmp unless nothing else is usable. Leftovers of a crashed run
// are removed by tempdir.CleanupStale at startup.
func (r *Runner) dumpStagingDir(dest db.StorageDestination) (string, func(), error) {
	override, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	dir, cleanup, err := tempdir.CreateBackupDir(tempdir.StorageConfig{
		Type: dest.Type, Config: dest.Config, StageBeside: dest.StageBesideDestination,
	}, override)
	if err != nil {
		return "", nil, fmt.Errorf("creating database dump staging directory: %w", err)
	}
	return dir, cleanup, nil
}

// preStopDatabaseDumps runs the pre-stop live-dump hook for every container
// item that asked for a Database Dump and that a batch (stop_all or a
// Container Group, #800) will stop (Keep
// running items stay up and dump in their own turn), BEFORE the ordered stop,
// so each dump talks to a running server. It returns ctx carrying the dumps
// for the container backups — each backup removes its staged dump as soon as
// it is stored — and a cleanup for whatever was never consumed.
// Failures are carried in each dump's report (fail-soft Partial Backup).
func (r *Runner) preStopDatabaseDumps(ctx context.Context, runID int64, items []db.JobItem, resolvedIDs map[string]string, dest db.StorageDestination) (context.Context, func()) {
	noop := func() {}
	var wanted []db.JobItem
	for _, item := range items {
		if item.ItemType != "container" {
			continue
		}
		settings, _ := item.ParsedSettings()
		if dump, _ := settings["database_dump"].(bool); !dump {
			continue
		}
		if db.KeepRunning(settings) {
			continue
		}
		// Coordinate stop/start only (#800): never archived, so no dump.
		if db.CoordinateOnly(settings) {
			continue
		}
		wanted = append(wanted, item)
	}
	if len(wanted) == 0 {
		return ctx, noop
	}
	dumper, err := newPreStopDumper()
	if err != nil {
		// The container backups will report each dump as failed.
		log.Printf("runner: pre-stop database dumps unavailable: %v", err)
		return ctx, noop
	}
	stageDir, cleanupStage, err := r.dumpStagingDir(dest)
	if err != nil {
		// Without staging the dumps cannot be held across the stop; each
		// backup then reports its dump as failed (the container is stopped).
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Database Dumps skipped before stopping containers: %v", err), nil)
		return ctx, noop
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Taking %d Database Dump(s) before stopping containers", len(wanted)), nil)
	dumps := make(map[string]*engine.LiveDatabaseDump, len(wanted))
	for _, item := range wanted {
		if ctx.Err() != nil {
			break
		}
		id := item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			id = resolved
		}
		// The phase shows as the item being dumped, and every milestone and
		// byte heartbeat refreshes the stall watchdog.
		r.setCurrentItem(item.ItemName)
		progress := r.preStopProgress(runID)
		progress(item.ItemName, 0, "dumping database before stopping containers")
		if d := dumper.PreStopDatabaseDumpFor(ctx, id, item.ItemName, stageDir, progress); d != nil {
			dumps[item.ItemName] = d
		}
	}
	r.setCurrentItem("")
	return engine.WithPreStopDatabaseDumps(ctx, dumps), func() {
		for _, d := range dumps {
			d.Cleanup()
		}
		cleanupStage()
	}
}

// preStopProgress is the progress callback for pre-stop dumps: it refreshes
// the stall watchdog and the polled run status on every call, and broadcasts
// at most once a second.
func (r *Runner) preStopProgress(runID int64) engine.ProgressFunc {
	admit := newBroadcastThrottle()
	return func(name string, pct int, msg string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
		r.updateCurrentItemProgress("container", pct, msg)
		r.mirrorEngineMilestone(runID, "container", name, pct, msg)
		if !admit(pct) {
			return
		}
		r.broadcastProgress(map[string]any{
			"type": "backup_progress", "item": name, "item_type": "container", "percent": pct, "message": msg,
		})
	}
}

// withChunkedDumpStaging gives a dedup backup that will take its own Database
// Dump, or SQLite Online Backup snapshots (#791), a Vault staging directory
// for it, instead of /tmp.
func (r *Runner) withChunkedDumpStaging(ctx context.Context, item engine.BackupItem, dest db.StorageDestination) (context.Context, func()) {
	dump, _ := item.Settings["database_dump"].(bool)
	dump = dump && item.Type == "container"
	if !dump && !engine.SQLiteOnlineBackupEnabled(item.Type, item.Settings) {
		return ctx, func() {}
	}
	dir, cleanup, err := r.dumpStagingDir(dest)
	if err != nil {
		// The engine falls back to the system temp directory.
		log.Printf("runner: %s: %v", item.Name, err)
		return ctx, func() {}
	}
	return engine.WithDatabaseDumpStageDir(ctx, dir), cleanup
}
