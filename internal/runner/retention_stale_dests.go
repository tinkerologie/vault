package runner

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
)

// probeStaleDestination checks that a stale Destination is reachable before
// its lock is taken. A variable only so tests can change state mid-probe.
var probeStaleDestination = preflight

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
// currentDestIDs are the run's targets; the Job's own Destinations, re-read
// from the database, count as current too.
func (r *Runner) enforceStaleDestinationRetention(ctx context.Context, jobID, runID int64, currentDestIDs []int64) {
	job, err := r.db.GetJobContext(ctx, jobID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d: read job: %v", jobID, err)
		return
	}
	if !staleRetentionApplies(job) {
		return
	}
	holding, err := r.db.ListRestorePointDestIDsForJob(ctx, jobID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d: %v", jobID, err)
		return
	}
	for _, destID := range holding {
		if ctx.Err() != nil {
			return
		}
		if !isCurrentDestination(job, currentDestIDs, destID) {
			r.pruneStaleDestination(ctx, jobID, runID, destID, currentDestIDs)
		}
	}
}

// staleRetentionApplies reports whether the Job has a retention policy that
// stale-Destination retention may enforce.
func staleRetentionApplies(job db.Job) bool {
	return !job.IsLegacyHistory() &&
		(ltrPolicyFromJob(job).IsActive() || job.RetentionCount > 0 || job.RetentionDays > 0)
}

// isCurrentDestination reports whether destID is one of the run's targets or
// one of the Job's Destinations.
func isCurrentDestination(job db.Job, currentDestIDs []int64, destID int64) bool {
	if destID == job.StorageDestID || slices.Contains(currentDestIDs, destID) {
		return true
	}
	for _, sd := range job.SecondaryDestinations {
		if sd.StorageDestID == destID {
			return true
		}
	}
	return false
}

// pruneStaleDestination prunes one stale Destination's points for the Job.
//
// The Destination is chosen and probed before its lock is taken, and the Job
// can be edited or the Destination deleted meanwhile. So once the lock is
// held, the Job and the Destination are read again, the policy and the points
// come from that read, and the same check runs again before each point is
// deleted, all under the one lock.
func (r *Runner) pruneStaleDestination(ctx context.Context, jobID, runID, destID int64, currentDestIDs []int64) {
	skip := func(name, reason string) {
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Retention skipped %s, which still holds Restore Points of this Job but is no longer one of its Destinations: %s", name, reason),
			map[string]any{"storage_dest_id": destID, "reason": reason})
	}
	const gone = "the Destination no longer exists"

	probed, err := r.db.GetStorageDestination(destID)
	if err != nil {
		skip(fmt.Sprintf("Destination #%d", destID), gone)
		return
	}
	name := fmt.Sprintf("%q", probed.Name)
	switch {
	case probed.IsReadOnlyLegacy():
		skip(name, "the Destination is read-only")
		return
	case !probed.HealthCheckOnDemand && (r.breaker.IsOpen(probed) || probed.LastHealthCheckStatus == "failed"):
		// An on-demand Destination's last check is from whenever it was
		// last awake (#961), so only the probe below decides.
		skip(name, "the Destination is unhealthy")
		return
	}
	if err := probeStaleDestination(ctx, probed, r.backgroundWork.Go); err != nil {
		if probed.HealthCheckOnDemand {
			// Storage that sleeps between backups is expected to be away:
			// note it once, without a warning (#961).
			r.runLog(runID, runLogLevelInfo,
				fmt.Sprintf("Retention waits for %s, which is not reachable now (it checks health only when a backup starts); its old Restore Points are pruned after a later run", name),
				map[string]any{"storage_dest_id": destID})
			return
		}
		skip(name, "the Destination is unreachable: "+redactStorageError(err.Error()))
		return
	}

	release, claimed := maintlock.TryExclusiveDestination(r.db, destID)
	if !claimed {
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Retention deferred on %s: another operation holds the Destination; its old Restore Points are pruned after a later run", name),
			map[string]any{"storage_dest_id": destID})
		return
	}
	defer release()

	// recheck reads the Job and the Destination again and returns why the
	// Destination may no longer be pruned, or "" with the fresh Job.
	recheck := func() (db.Job, string) {
		dest, err := r.db.GetStorageDestination(destID)
		if err != nil {
			return db.Job{}, gone
		}
		if dest.Type != probed.Type || dest.Config != probed.Config || dest.IsReadOnlyLegacy() {
			return db.Job{}, "the Destination changed while retention checked it"
		}
		job, err := r.db.GetJobContext(ctx, jobID)
		if err != nil {
			return db.Job{}, "the Job could not be read again"
		}
		if isCurrentDestination(job, currentDestIDs, destID) {
			return db.Job{}, "the Destination was attached to this Job again"
		}
		return job, ""
	}

	job, reason := recheck()
	if reason != "" {
		skip(name, reason)
		return
	}
	if !staleRetentionApplies(job) {
		return
	}
	expired, err := r.staleExpiredRestorePoints(ctx, job, destID)
	if err != nil {
		log.Printf("runner: stale-destination retention for job %d dest %d: %v", jobID, destID, err)
		return
	}
	if len(expired) == 0 {
		return
	}

	first := true
	res := r.deleteRestorePointsHeld(ctx, probed, jobID, "stale-destination retention", expired, heldDeleteOptions{
		keepRecordOnFileError: true,
		proceed: func() bool {
			if first {
				first = false
				return true
			}
			_, reason = recheck()
			return reason == ""
		},
	})
	if res.stopped {
		skip(name, reason)
	}
	if res.kept > 0 {
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Retention kept %d Restore Point(s) on %s because their files could not be deleted; a later run tries again", res.kept, name),
			map[string]any{"storage_dest_id": destID, "kept": res.kept})
	}
	if res.deleted > 0 {
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Retention pruned %d Restore Point(s) from %s, which is no longer one of this Job's Destinations", res.deleted, name),
			map[string]any{"storage_dest_id": destID, "deleted": res.deleted})
	}
}

// staleExpiredRestorePoints returns the Job's points on destID that its
// retention policy expires. Counting per Destination must never delete the
// only copy of a point the Job still needs, so points the policy keeps
// across all of the Job's Restore Points, and the Job's newest point, are
// kept wherever they are.
func (r *Runner) staleExpiredRestorePoints(ctx context.Context, job db.Job, destID int64) ([]db.RestorePoint, error) {
	ltr := ltrPolicyFromJob(job)
	protect := func(points []db.RestorePoint) map[int64]struct{} {
		if ltr.IsActive() {
			return ltrProtectedRestorePointIDs(points, ltr, time.Local)
		}
		return protectedRestorePointIDs(points, job.RetentionCount, job.RetentionDays, time.Now())
	}

	all, err := r.db.ListRestorePointsContext(ctx, job.ID)
	if err != nil {
		return nil, fmt.Errorf("list restore points: %w", err)
	}
	all = sortRestorePointsNewest(all)
	jobKeeps := protect(all)
	if len(all) > 0 {
		jobKeeps[all[0].ID] = struct{}{}
	}

	points, err := r.db.ListRestorePointsForDest(ctx, job.ID, destID)
	if err != nil {
		return nil, fmt.Errorf("list restore points on destination: %w", err)
	}
	protected := protect(points)
	for id := range jobKeeps {
		protected[id] = struct{}{}
	}
	return expiredRestorePoints(points, protected), nil
}
