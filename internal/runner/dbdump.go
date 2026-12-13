package runner

import (
	"context"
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
