package runner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// effectiveSnapshotResume resolves Snapshot-and-Resume for one container
// item (#799): the item's "on"/"off" override wins, "inherit" or no
// override follows the Job toggle.
func effectiveSnapshotResume(job db.Job, settings map[string]any) bool {
	switch v, _ := settings["snapshot_resume"].(string); v {
	case "on":
		return true
	case "off":
		return false
	default:
		return job.SnapshotResumeEnabled()
	}
}

// anySnapshotResume reports whether any container item of the run may take
// a snapshot.
func anySnapshotResume(job db.Job, items []db.JobItem) bool {
	for _, it := range items {
		if it.ItemType != "container" {
			continue
		}
		settings, err := it.ParsedSettings()
		if err != nil {
			continue
		}
		if effectiveSnapshotResume(job, settings) {
			return true
		}
	}
	return false
}

// reapSnapshots removes Snapshot-and-Resume leftovers of an earlier run
// before this run creates its own (pre-run orphan reaper, ADR 0017).
func (r *Runner) reapSnapshots(ctx context.Context, runID int64) {
	reap := r.snapshotReaper
	if reap == nil {
		reap = snapresume.Default.ReapOrphans
	}
	rep := reap(ctx)
	if len(rep.Removed) > 0 {
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Removed %d leftover Snapshot-and-Resume snapshot(s): %s", len(rep.Removed), strings.Join(rep.Removed, ", ")),
			map[string]any{"removed": rep.Removed})
	}
	for _, err := range rep.Errors {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Could not remove a leftover Snapshot-and-Resume snapshot: %v", err), nil)
	}
}

// noteSnapshotResume records a container item's Snapshot-and-Resume outcome
// on its result entry (snapshot_mode, snapshot_fallback_reason,
// container_downtime_ms) and in the run log. A fallback is informational:
// it never makes the run a Partial Backup.
func (r *Runner) noteSnapshotResume(runID int64, itemName string, resEntry map[string]any, result *engine.BackupResult) {
	rep, ok := engine.SnapshotResumeReportFrom(result)
	if !ok {
		return
	}
	resEntry["snapshot_mode"] = rep.Mode
	if rep.FallbackReason != "" {
		resEntry["snapshot_fallback_reason"] = rep.FallbackReason
	}
	if rep.Downtime > 0 {
		resEntry["container_downtime_ms"] = rep.Downtime.Milliseconds()
	}
	down := rep.Downtime.Round(100 * time.Millisecond)
	fields := map[string]any{"item_name": itemName, "snapshot_mode": rep.Mode, "container_downtime_ms": rep.Downtime.Milliseconds()}
	switch rep.Mode {
	case engine.SnapshotModeZFS, engine.SnapshotModeBtrfs:
		label := "ZFS"
		if rep.Mode == engine.SnapshotModeBtrfs {
			label = "btrfs"
		}
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Snapshot-and-Resume (%s) for %s: container down for %s, archived from the snapshot", label, itemName, down), fields)
	case engine.SnapshotModeFallback:
		fields["snapshot_fallback_reason"] = rep.FallbackReason
		level := runLogLevelInfo
		if rep.CreateFailed {
			level = runLogLevelWarn
		}
		r.runLog(runID, level,
			fmt.Sprintf("Snapshot-and-Resume not used for %s, archived while stopped (down for %s): %s", itemName, down, rep.FallbackReason), fields)
	}
}

// captureSnapshotResumeReport collects the report a chunked container
// backup makes and copies it onto the item's synthetic BackupResult.
func captureSnapshotResumeReport(ctx context.Context) (context.Context, func(*engine.BackupResult)) {
	var (
		mu  sync.Mutex
		got *engine.SnapshotResumeReport
	)
	ctx = engine.WithSnapshotResumeReporter(ctx, func(rep engine.SnapshotResumeReport) {
		mu.Lock()
		defer mu.Unlock()
		got = &rep
	})
	return ctx, func(res *engine.BackupResult) {
		mu.Lock()
		defer mu.Unlock()
		if got != nil && res != nil {
			engine.ReportSnapshotResume(context.Background(), res, *got)
		}
	}
}
