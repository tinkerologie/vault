package runner

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// enforceStaleDestinationRetention applies the Job's retention policy to each
// Destination that still holds the Job's Restore Points but is no longer one
// of its targets: a former Primary or a detached Secondary (#857). Per-target
// retention only ever sees the Job's current Destinations, so without this
// sweep points left behind after a Destination change were never pruned.
//
// It runs once per Backup Run, from the pipeline's finalise step, and only
// after a completed run, so the Job has fresh copies on its current targets.
// Only the stale Destination's own points are pruned, through the same
// protection and delete path as ordinary retention: chain ancestors of kept
// points, legacy points and the Destination's exclusive maintenance lock
// (ADR 0006), which defers the sweep while a Restore Drill, import or sync
// holds it. A Destination that is deleted, read-only, unhealthy or unreachable
// is skipped with a run-log line; nothing here can fail the run.
//
// currentDestIDs are the run's targets. The Job is re-read so a Destination
// attached during the run counts as current too.
func (r *Runner) enforceStaleDestinationRetention(ctx context.Context, jobID, runID int64, currentDestIDs []int64) {
	job, err := r.db.GetJobContext(ctx, jobID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d: read job: %v", jobID, err)
		return
	}
	if job.IsLegacyHistory() {
		return
	}
	ltr := ltrPolicyFromJob(job)
	keepCount, keepDays := job.RetentionCount, job.RetentionDays
	if !ltr.IsActive() && keepCount <= 0 && keepDays <= 0 {
		return
	}

	current := make(map[int64]struct{}, len(currentDestIDs)+1+len(job.SecondaryDestinations))
	for _, id := range currentDestIDs {
		current[id] = struct{}{}
	}
	current[job.StorageDestID] = struct{}{}
	for _, sd := range job.SecondaryDestinations {
		current[sd.StorageDestID] = struct{}{}
	}

	holding, err := r.db.ListRestorePointDestIDsForJob(ctx, jobID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d: %v", jobID, err)
		return
	}
	var stale []int64
	for _, id := range holding {
		if _, ok := current[id]; !ok {
			stale = append(stale, id)
		}
	}
	if len(stale) == 0 {
		return
	}

	protect := func(points []db.RestorePoint) map[int64]struct{} {
		if ltr.IsActive() {
			return ltrProtectedRestorePointIDs(points, ltr, time.Local)
		}
		return protectedRestorePointIDs(points, keepCount, keepDays, time.Now())
	}

	// Counting per Destination must never delete the only copy of a point
	// the Job still needs. Points the policy keeps across all of the Job's
	// Restore Points, and the Job's newest point, are kept wherever they are.
	all, err := r.db.ListRestorePointsContext(ctx, jobID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d: list restore points: %v", jobID, err)
		return
	}
	all = sortRestorePointsNewest(all)
	jobKeeps := protect(all)
	if len(all) > 0 {
		jobKeeps[all[0].ID] = struct{}{}
	}

	for _, destID := range stale {
		if ctx.Err() != nil {
			return
		}
		r.pruneStaleDestination(ctx, jobID, runID, destID, protect, jobKeeps)
	}
}

// pruneStaleDestination prunes one stale Destination's points for the Job.
func (r *Runner) pruneStaleDestination(ctx context.Context, jobID, runID, destID int64, protect func([]db.RestorePoint) map[int64]struct{}, jobKeeps map[int64]struct{}) {
	skip := func(name, reason string) {
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Retention skipped %s, which still holds Restore Points of this Job but is no longer one of its Destinations: %s", name, reason),
			map[string]any{"storage_dest_id": destID, "reason": reason})
	}

	dest, err := r.db.GetStorageDestination(destID)
	if err != nil {
		skip(fmt.Sprintf("Destination #%d", destID), "the Destination no longer exists")
		return
	}
	name := fmt.Sprintf("%q", dest.Name)
	switch {
	case dest.IsReadOnlyLegacy():
		skip(name, "the Destination is read-only")
		return
	case r.breaker.IsOpen(dest) || dest.LastHealthCheckStatus == "failed":
		skip(name, "the Destination is unhealthy")
		return
	}
	if err := preflight(ctx, dest, r.backgroundWork.Go); err != nil {
		skip(name, "the Destination is unreachable: "+redactStorageError(err.Error()))
		return
	}

	points, err := r.db.ListRestorePointsForDest(ctx, jobID, destID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d dest %d: %v", jobID, destID, err)
		return
	}
	protected := protect(points)
	for _, rp := range points {
		if _, ok := jobKeeps[rp.ID]; ok {
			protected[rp.ID] = struct{}{}
		}
	}

	deleted, deferred := r.deleteExpiredRestorePoints(ctx, dest, jobID, "stale-destination retention", points, protected)
	switch {
	case deferred:
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Retention deferred on %s: another operation holds the Destination; its old Restore Points are pruned after a later run", name),
			map[string]any{"storage_dest_id": destID})
	case deleted > 0:
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Retention pruned %d Restore Point(s) from %s, which is no longer one of this Job's Destinations", deleted, name),
			map[string]any{"storage_dest_id": destID, "deleted": deleted})
	}
}
