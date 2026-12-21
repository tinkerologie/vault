//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestStaleDestinationRetentionSkippedWhenRunCancelled(t *testing.T) {
	script, started, release := d458GatedPreScript(t)
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1, PreScript: script}, 3)

	d458RunGated(t, f.r, f.jobID, started, release, func() {
		if err := f.r.CancelJob(f.jobID); err != nil {
			t.Errorf("CancelJob: %v", err)
		}
	})

	if run := f.lastRun(t); run.Status != "cancelled" {
		t.Fatalf("run status = %q, want cancelled (log=%s)", run.Status, run.Log)
	}
	assertPointIDs(t, "former Primary A after a cancelled run", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
}

func TestStaleDestinationRetentionSkippedWhenRunFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode-0 directory, so the capture would not fail")
	}
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
	// An unreadable source fails the capture, so the run fails after the
	// item loop and still reaches the finalise step.
	if err := os.Chmod(f.srcDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.srcDir, 0o750) })

	f.r.RunJobManual(f.jobID)

	if run := f.lastRun(t); run.Status != "failed" {
		t.Fatalf("run status = %q, want failed (log=%s)", run.Status, run.Log)
	}
	assertPointIDs(t, "former Primary A after a failed run", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
}

// TestStaleDestinationRetentionKeepsRecordWhenFilesCannotBeDeleted: a stale
// Destination that is reachable but refuses deletes keeps the Restore Point
// record, so the files stay findable and a later sweep retries them.
func TestStaleDestinationRetentionKeepsRecordWhenFilesCannotBeDeleted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
	locked := filepath.Join(f.dirA, f.onA[0].StoragePath)
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })

	f.r.RunJobManual(f.jobID)

	run := f.lastRun(t)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	// onA[1] is pruned; onA[0]'s files could not be deleted, so its record stays.
	assertPointIDs(t, "A with an undeletable point", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[0].ID)
	if _, err := os.Stat(filepath.Join(locked, "data.tar")); err != nil {
		t.Fatalf("undeletable point's file: %v", err)
	}
	if !f.runLogContains(t, run.ID, "could not be deleted") {
		t.Fatal("run log has no warning about the kept point")
	}
}
