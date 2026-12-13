package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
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
			JobID: jobID, RunID: runID, ItemName: itemName, UncompressedBytes: rep.Meta.UncompressedBytes,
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
	PreStopDatabaseDumpFor(ctx context.Context, containerID, itemName, stageDir string) *engine.LiveDatabaseDump
}

// newPreStopDumper builds the real dumper; tests replace it.
var newPreStopDumper = func() (preStopDumper, error) { return engine.NewContainerHandler() }

// preStopDatabaseDumps runs the pre-stop live-dump hook for every container
// item that asked for a Database Dump, BEFORE stop_all stops them, so the
// dump talks to a running server. It returns ctx carrying the captured dumps
// for the container backups to consume, and a cleanup for the staged files.
// Failures are carried in each dump's report (fail-soft Partial Backup).
func (r *Runner) preStopDatabaseDumps(ctx context.Context, runID int64, items []db.JobItem, resolvedIDs map[string]string) (context.Context, func()) {
	noop := func() {}
	var wanted []db.JobItem
	for _, item := range items {
		if item.ItemType == "container" && itemWantsDatabaseDump(item.Settings) {
			wanted = append(wanted, item)
		}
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
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Taking %d Database Dump(s) before stopping containers (stop_all mode)", len(wanted)), nil)
	dumps := make(map[string]*engine.LiveDatabaseDump, len(wanted))
	for _, item := range wanted {
		if ctx.Err() != nil {
			break
		}
		id := item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			id = resolved
		}
		if d := dumper.PreStopDatabaseDumpFor(ctx, id, item.ItemName, ""); d != nil {
			dumps[item.ItemName] = d
		}
	}
	return engine.WithPreStopDatabaseDumps(ctx, dumps), func() {
		for _, d := range dumps {
			d.Cleanup()
		}
	}
}

// itemWantsDatabaseDump reads the per-item database_dump opt-in from a Job
// Item's settings JSON.
func itemWantsDatabaseDump(settings string) bool {
	var s map[string]any
	if json.Unmarshal([]byte(settings), &s) != nil {
		return false
	}
	v, _ := s["database_dump"].(bool)
	return v
}
