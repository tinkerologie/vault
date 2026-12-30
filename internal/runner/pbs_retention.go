package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// Restore Points and their snapshots on a PBS Destination (#1128). A snapshot
// can disappear without Vault, through a prune job or a person, so Vault looks
// after each Backup Run and with each health check. It deletes a snapshot only
// through the record of a Restore Point that names it.

// pbsLookTimeout bounds one look at one Destination. With the test and the space
// check, "Check now" stays below handlers.StorageHealthCheckWriteTimeout. A
// variable for the tests.
var pbsLookTimeout = 25 * time.Second

// pbsCleanupWait is how long the cleanup of a deleted Job waits for another
// operation to release the Destination. A variable for the tests.
var pbsCleanupWait = 30 * time.Minute

// Why a snapshot cannot be found now. The operator reads these texts.
const (
	pbsGroupMissing = "Proxmox Backup Server shows no backup of this Job. They were all deleted there, or the login changed or lost its rights, or the Destination now names another server, datastore or namespace."
	pbsNeverSeen    = "Proxmox Backup Server has other backups of this Job but not this one, and Vault never saw it on the server and datastore that the Destination names now."
)

// ErrRestorePointBusy refuses to delete a Restore Point while something uses it.
var ErrRestorePointBusy = errors.New("the Restore Point is in use")

// pbsLook is what one look at a Backup Group showed.
type pbsLook struct {
	dest      db.StorageDestination // as it was when Vault asked
	location  string                // the server and datastore that answered
	known     map[int64]bool        // the Restore Points recorded before Vault asked
	snapshots []pbs.SnapshotInfo
	err       error
}

// pbsFinding is what a look means for one Restore Point.
type pbsFinding int

const (
	pbsUndecided   pbsFinding = iota // change nothing
	pbsPresent                       // the snapshot exists
	pbsUnavailable                   // keep the record, and say that the snapshot was not found
	pbsPruned                        // the snapshot is gone for good: remove the record
)

// judgePBSPoint decides what a look means for rp. current is the Destination as
// it is after the look. It is the only place that allows a record to be removed
// because of what PBS shows.
//
// An empty answer proves nothing: PBS gives the same one for a group that was
// deleted and for a token that lost its rights. So a record is removed only when
// PBS lists another finished snapshot of the same group, on the server and
// datastore where this one was seen before.
func judgePBSPoint(look pbsLook, current db.StorageDestination, rp db.RestorePoint) (pbsFinding, string) {
	record, found, err := rp.PBSSnapshot()
	switch {
	case look.err != nil || !found || err != nil,
		!look.known[rp.ID], // its snapshot can be newer than the answer
		current.ID != look.dest.ID || current.Type != look.dest.Type || current.Config != look.dest.Config:
		return pbsUndecided, ""
	}
	want, others := pbsRef(record), false
	for _, s := range look.snapshots {
		switch {
		case s.Ref == want:
			return pbsPresent, ""
		case s.Ref.Group == want.Group && s.Finished():
			others = true
		}
	}
	switch {
	case !others:
		return pbsUnavailable, pbsGroupMissing
	case rp.PBSSeenOn != look.location:
		return pbsUnavailable, pbsNeverSeen
	}
	return pbsPruned, ""
}

func pbsRef(s db.PBSSnapshot) pbs.Ref {
	return pbs.Ref{Group: pbs.Group{Namespace: s.Namespace, Type: s.BackupType, ID: s.BackupID}, Time: s.BackupTime}
}

// checkPBSPointsOfJob looks for the snapshots of all Restore Points that a Job
// has on PBS Destinations, former ones too, after a Backup Run.
func (r *Runner) checkPBSPointsOfJob(ctx context.Context, jobID, runID int64) {
	destIDs, err := r.db.ListRestorePointDestIDsForJob(ctx, jobID)
	if err != nil {
		log.Printf("runner: checking the restore points of job %d: %v", jobID, err)
		return
	}
	for _, destID := range destIDs {
		if dest, err := r.db.GetStorageDestination(destID); err == nil && isPBS(dest) && !r.breaker.IsOpen(dest) {
			r.checkPBSPoints(ctx, destID, []int64{jobID}, runID)
		}
	}
}

// checkPBSPointsOn is checkPBSPointsOfJob for all Jobs on one Destination.
func (r *Runner) checkPBSPointsOn(ctx context.Context, destID int64) {
	jobs, err := r.db.ListJobsWithRestorePointsOn(ctx, destID)
	if err != nil {
		log.Printf("runner: checking the restore points on destination %d: %v", destID, err)
		return
	}
	r.checkPBSPoints(ctx, destID, jobs, 0)
}

// checkPBSPoints compares the Restore Points of Jobs on one PBS Destination with
// the snapshots on the server. It holds the Destination's maintenance lock, and
// leaves everything to the next check when another operation holds it.
func (r *Runner) checkPBSPoints(ctx context.Context, destID int64, jobIDs []int64, runID int64) {
	release, claimed := maintlock.TryExclusiveDestination(r.db, destID)
	if !claimed {
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, pbsLookTimeout)
	defer cancel()

	dest, err := r.db.GetStorageDestination(destID)
	if err != nil || !isPBS(dest) || dest.IsReadOnlyLegacy() {
		return
	}
	server, err := openPBS(dest, destsupport.Restore)
	if err != nil {
		log.Printf("runner: checking the restore points on destination %d (%q): %v", dest.ID, dest.Name, err)
		return
	}
	defer func() { _ = server.Close() }()
	for _, jobID := range jobIDs {
		if r.restoring(jobID) {
			continue
		}
		if err := r.checkPBSPointsHeld(ctx, server, dest, jobID, runID); err != nil {
			text := redactStorageError(server.Explain(err).Error())
			log.Printf("runner: checking the restore points of job %d on destination %d (%q): %s", jobID, dest.ID, dest.Name, text)
			if runID > 0 {
				r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Vault could not check which Restore Points still exist on %q, so it changed none: %s", dest.Name, text),
					map[string]any{"storage_dest_id": dest.ID})
			}
			return // the server will not answer for the next Job either
		}
	}
}

// restoring reports whether a restore of the Job runs now.
func (r *Runner) restoring(jobID int64) bool {
	st := r.Status()
	return st.Active && st.RunType == "restore" && st.JobID == jobID
}

func (r *Runner) checkPBSPointsHeld(ctx context.Context, server *pbsdest.Destination, dest db.StorageDestination, jobID, runID int64) error {
	points, err := r.db.ListRestorePointsForDest(ctx, jobID, dest.ID) // before the server is asked
	if err != nil {
		return err
	}
	known, groups := map[int64]bool{}, map[pbs.Group][]db.RestorePoint{}
	for _, rp := range points {
		known[rp.ID] = true
		if snap, found, err := rp.PBSSnapshot(); found && err == nil {
			group := pbsRef(snap).Group
			groups[group] = append(groups[group], rp)
		}
	}
	var pruned, lost int
	var newlyLost bool
	var reason string
	for group, points := range groups {
		look := pbsLook{dest: dest, location: server.Location(), known: known}
		look.snapshots, look.err = server.Client.ListSnapshots(ctx, group)
		if look.err != nil {
			err = look.err
			continue
		}
		current, readErr := r.db.GetStorageDestination(dest.ID)
		if readErr != nil {
			return readErr
		}
		for _, rp := range points {
			finding, why := judgePBSPoint(look, current, rp)
			seenOn := rp.PBSSeenOn
			switch finding {
			case pbsUndecided:
				continue
			case pbsPruned:
				if err := r.db.DeleteRestorePoint(rp.ID); err != nil {
					return fmt.Errorf("deleting the record of restore point %d: %w", rp.ID, err)
				}
				log.Printf("runner: restore point %d of job %d removed: its snapshot no longer exists on destination %d (%q)", rp.ID, jobID, dest.ID, dest.Name)
				pruned++
				continue
			case pbsPresent:
				seenOn = look.location
			case pbsUnavailable:
				lost++
				reason = why
				if rp.Available() {
					newlyLost = true
				}
			}
			if why != rp.UnavailableReason || seenOn != rp.PBSSeenOn {
				if err := r.db.SetPBSAvailability(ctx, rp.ID, why, seenOn); err != nil {
					return err
				}
			}
		}
	}

	details := map[string]any{"storage_dest_id": dest.ID, "job_id": jobID, "removed": pruned, "unavailable": lost}
	if pruned > 0 {
		text := fmt.Sprintf("%s from the list: the snapshot no longer exists on %q", countPoints(pruned, "removed"), dest.Name)
		if runID > 0 {
			r.runLog(runID, runLogLevelInfo, text, details)
		}
		r.logActivity("info", "system", fmt.Sprintf("%s: %s", r.jobLabel(jobID), text), structuredDetails(details))
	}
	if lost > 0 {
		text := fmt.Sprintf("%s: the snapshot was not found on %q. %s", countPoints(lost, "unavailable"), dest.Name, reason)
		if runID > 0 {
			r.runLog(runID, runLogLevelWarn, text, details)
		}
		if newlyLost { // once, not after every check
			r.logActivity("warn", "system", fmt.Sprintf("%s: %s", r.jobLabel(jobID), text), structuredDetails(details))
		}
	}
	return err
}

func countPoints(n int, what string) string {
	return fmt.Sprintf("%d Restore Point%s %s", n, plural(n), what)
}

func (r *Runner) jobLabel(jobID int64) string {
	if job, err := r.db.GetJob(jobID); err == nil {
		return job.Name
	}
	return fmt.Sprintf("Job #%d", jobID)
}

// forgetPBSPointHeld deletes the snapshot that the record of rp names, and only
// that one. deleted is false without an error when another Restore Point can need
// the snapshot, so it stays. The caller holds the Destination's maintenance lock.
func (r *Runner) forgetPBSPointHeld(ctx context.Context, server *pbsdest.Destination, dest db.StorageDestination, rp db.RestorePoint) (deleted bool, err error) {
	snap, found, err := rp.PBSSnapshot()
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("restore point %d names no snapshot", rp.ID)
	}
	naming, err := r.db.ListPBSRestorePointsNaming(ctx, snap)
	if err != nil {
		return false, err
	}
	for _, other := range naming {
		if other.ID == rp.ID {
			continue
		}
		otherDest, err := r.db.GetStorageDestination(other.StorageDestID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("reading the destination of restore point %d: %w", other.ID, err)
		}
		// Two backups made here never share a snapshot: a run with two PBS
		// Destinations can make two with one name, on two servers. An imported
		// point can name any snapshot, so only another datastore rules it out.
		same := pbsdest.SameStore
		if rp.ImportedFromPBS() || other.ImportedFromPBS() {
			same = pbsdest.CanBeSameStore
		}
		if isPBS(otherDest) && same(dest.Config, otherDest.Config) {
			log.Printf("runner: the snapshot %s stays: restore point %d can need it too", pbsRef(snap), other.ID)
			return false, nil
		}
	}
	if err := server.Client.Forget(ctx, pbsRef(snap)); err != nil {
		return false, server.Explain(err)
	}
	log.Printf("runner: snapshot %s deleted on destination %d (%q)", pbsRef(snap), dest.ID, dest.Name)
	return true, nil
}

// forgetExpiredHeld is deleteRestorePointsHeld for a PBS Destination. A record
// goes only after its snapshot. When the snapshot is not there, the next look
// decides what that means.
func (r *Runner) forgetExpiredHeld(ctx context.Context, dest db.StorageDestination, label string, expired []db.RestorePoint, opts heldDeleteOptions) (res heldDeleteResult) {
	server, err := openPBS(dest, destsupport.DeleteBackups)
	if err != nil {
		return heldDeleteResult{kept: len(expired), err: err}
	}
	defer func() { _ = server.Close() }()
	for _, listed := range expired {
		if ctx.Err() != nil {
			return res
		}
		// The operator can hand the retention to PBS at any time.
		current, err := r.db.GetStorageDestination(dest.ID)
		if err != nil || !deststore.AppliesRetention(current) || current.Config != dest.Config || opts.proceed != nil && !opts.proceed() {
			res.stopped = true
			return res
		}
		rp, err := r.db.GetRestorePointContext(ctx, listed.ID)
		if errors.Is(err, db.ErrNotFound) || err == nil && rp.ImportedFromPBS() {
			continue // package retention exempts an imported one: this is a second check
		}
		if err == nil {
			_, err = r.forgetPBSPointHeld(ctx, server, dest, rp)
		}
		if err == nil {
			err = r.db.DeleteRestorePoint(rp.ID)
		}
		switch {
		case err == nil:
			res.deleted++
		case errors.Is(err, pbs.ErrProtected):
			res.protected++
		default:
			log.Printf("runner: %s keeps restore point %d: %s", label, listed.ID, redactStorageError(err.Error()))
			res.kept++
			res.err = err
		}
	}
	return res
}

// reportPBSSweep tells the run log what a sweep of a PBS Destination did.
func (r *Runner) reportPBSSweep(runID int64, dest db.StorageDestination, res heldDeleteResult) {
	details := map[string]any{"storage_dest_id": dest.ID, "deleted": res.deleted, "protected": res.protected, "kept": res.kept}
	if res.deleted > 0 {
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Retention deleted %d Restore Point%s from %q", res.deleted, plural(res.deleted), dest.Name), details)
	}
	r.reportProtected(runID, dest, res)
	if res.kept > 0 {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Retention could not delete %d Restore Point%s from %q; a later run tries again: %s",
			res.kept, plural(res.kept), dest.Name, redactStorageError(res.err.Error())), details)
	}
	if res.stopped {
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Retention stopped on %q, because the Destination was changed", dest.Name), details)
	}
}

// reportProtected is not a warning: the operator chose to keep these.
func (r *Runner) reportProtected(runID int64, dest db.StorageDestination, res heldDeleteResult) {
	if res.protected > 0 {
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Retention kept %d expired Restore Point%s on %q, because the snapshot is protected in Proxmox Backup Server",
			res.protected, plural(res.protected), dest.Name), map[string]any{"storage_dest_id": dest.ID, "protected": res.protected})
	}
}

// DeletePBSRestorePoint deletes a Restore Point on a PBS Destination for an
// operator. When Vault manages the retention there, it deletes the snapshot
// first, and keeps the record when that fails. Otherwise it deletes only the
// record. The error matches ErrRestorePointBusy or pbs.ErrProtected, or is
// what the server answered. Its text is safe to show.
func (r *Runner) DeletePBSRestorePoint(ctx context.Context, destID int64, rp db.RestorePoint) (snapshotDeleted bool, err error) {
	if r.restoring(rp.JobID) {
		return false, fmt.Errorf("%w: a restore of this Job runs now", ErrRestorePointBusy)
	}
	release, claimed := maintlock.TryExclusiveDestination(r.db, destID)
	if !claimed {
		return false, fmt.Errorf("%w: another operation uses the Destination. Try again later", ErrRestorePointBusy)
	}
	defer release()
	dest, err := r.db.GetStorageDestination(destID)
	if err != nil {
		return false, fmt.Errorf("reading the destination: %w", err)
	}
	// A record that cannot be read names nothing that could be deleted.
	_, named, recordErr := rp.PBSSnapshot()
	if deststore.AppliesRetention(dest) && named && recordErr == nil {
		server, err := openPBS(dest, destsupport.DeleteBackups)
		if err != nil {
			return false, err
		}
		defer func() { _ = server.Close() }()
		snapshotDeleted, err = r.forgetPBSPointHeld(ctx, server, dest, rp)
		if err != nil && !errors.Is(err, pbs.ErrSnapshotMissing) {
			return false, err
		}
	}
	return snapshotDeleted, r.db.DeleteRestorePoint(rp.ID)
}

// ForgetJobSnapshotsAsync deletes the snapshots of a Job that was deleted with
// its backups. points are its Restore Points on dest, whose records are gone.
// Like CleanupJobStorageAsync, it reports the end as a WebSocket event. It never
// deletes the group, which can hold snapshots that Vault has no record of.
func (r *Runner) ForgetJobSnapshotsAsync(jobID int64, jobName string, dest db.StorageDestination, points []db.RestorePoint) {
	done := r.trackCleanup(jobID, jobName)
	r.backgroundWork.Go(func() {
		defer done()
		failed := func(err error) {
			text := redactStorageError(err.Error())
			log.Printf("runner: async cleanup for job %d (%q) failed: %s", jobID, jobName, text)
			r.logActivity("error", "system", fmt.Sprintf("Not all backups of the deleted job %q were deleted from %q. Delete the rest in Proxmox Backup Server.", jobName, dest.Name), text)
			r.broadcast(map[string]any{"type": "job_cleanup_failed", "job_id": jobID, "job_name": jobName, "error": text})
		}
		// As in CleanupJobStorageAsync: only this message tells what was left.
		defer reportCrash(failed)
		res, err := r.forgetJobSnapshots(dest, points)
		if err != nil {
			failed(err)
			return
		}
		log.Printf("runner: async cleanup for job %d (%q) complete: %+v", jobID, jobName, res)
		details := structuredDetails(map[string]any{"job_id": jobID, "storage_dest_id": dest.ID, "deleted": res.deleted, "protected": res.protected, "shared": res.shared, "not_found": res.notFound})
		if res.shared > 0 {
			r.logActivity("info", "system", fmt.Sprintf("%d snapshot%s of the deleted job %q stay on %q, because a Restore Point of another Job or Destination names the same snapshot",
				res.shared, plural(res.shared), jobName, dest.Name), details)
		}
		if res.protected > 0 {
			r.logActivity("info", "system", fmt.Sprintf("%d snapshot%s of the deleted job %q stay on %q, because they are protected in Proxmox Backup Server",
				res.protected, plural(res.protected), jobName, dest.Name), details)
		}
		if res.notFound > 0 {
			r.logActivity("warn", "system", fmt.Sprintf("%d snapshot%s of the deleted job %q were not found on %q, so Vault did not delete them. If the Destination named another server, datastore or namespace before, or its login lost rights, look for them in Proxmox Backup Server.",
				res.notFound, plural(res.notFound), jobName, dest.Name), details)
		}
		r.broadcast(map[string]any{
			"type": "job_cleanup_complete", "job_id": jobID, "job_name": jobName,
			"kept": res.protected + res.shared, "not_found": res.notFound,
		})
	})
}

// reportCrash turns a panic into an error for failed. Defer it.
func reportCrash(failed func(error)) {
	if rec := recover(); rec != nil {
		failed(fmt.Errorf("the cleanup crashed: %v", rec))
	}
}

// forgottenSnapshots counts what became of the snapshots of a deleted Job.
type forgottenSnapshots struct {
	deleted   int
	protected int // kept, because the operator protected them in PBS
	shared    int // kept, because another Restore Point can need them
	notFound  int // not there, and nothing shows that they were deleted there
}

func (r *Runner) forgetJobSnapshots(dest db.StorageDestination, points []db.RestorePoint) (res forgottenSnapshots, err error) {
	release, err := r.waitExclusive(dest.ID)
	if err != nil {
		return res, err
	}
	defer release()
	if current, err := r.db.GetStorageDestination(dest.ID); err != nil || !deststore.AppliesRetention(current) || current.Config != dest.Config {
		return res, errors.New("the Destination was changed or deleted meanwhile")
	}
	server, err := openPBS(dest, destsupport.DeleteBackups)
	if err != nil {
		return res, err
	}
	defer func() { _ = server.Close() }()
	problems := map[string]int{}
	for _, rp := range points {
		deleted, err := r.forgetPBSPointHeld(context.Background(), server, dest, rp)
		switch {
		case deleted:
			res.deleted++
		case err == nil:
			res.shared++
		case errors.Is(err, pbs.ErrProtected):
			res.protected++
		case errors.Is(err, pbs.ErrSnapshotMissing):
			if !rp.Available() || rp.PBSSeenOn != server.Location() {
				res.notFound++
			}
		default:
			problems[err.Error()]++
		}
	}
	var errs []error
	for _, text := range slices.Sorted(maps.Keys(problems)) {
		errs = append(errs, fmt.Errorf("%d of %d snapshots: %s", problems[text], len(points), text))
	}
	if len(errs) > 0 && res.protected > 0 {
		errs = append(errs, fmt.Errorf("%d of %d snapshots are protected in Proxmox Backup Server", res.protected, len(points)))
	}
	return res, errors.Join(errs...)
}

// waitExclusive claims a Destination for deletion, after the operations that
// use it now. While Vault stops, it waits only for the runs that Drain also waits
// for: the run that asked for the deletion can still hold the Destination.
func (r *Runner) waitExclusive(destID int64) (release func(), err error) {
	for deadline := time.Now().Add(pbsCleanupWait); ; time.Sleep(200 * time.Millisecond) {
		stopped := r.drained() // before the try: a run frees its Destinations first
		if release, ok := maintlock.TryExclusiveDestination(r.db, destID); ok {
			return release, nil
		}
		if stopped {
			return nil, errors.New("vault stopped before another operation released the Destination")
		}
		if time.Now().After(deadline) {
			return nil, errors.New("another operation did not release the Destination in time")
		}
	}
}
