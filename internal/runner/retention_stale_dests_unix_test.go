//go:build unix

package runner

import (
	"os"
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
