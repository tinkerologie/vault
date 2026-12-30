package runner

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
)

// Retention on Destinations that still hold a Job's Restore Points but are no
// longer one of its targets: a former Primary or a detached Secondary (#857).

type staleDestFixture struct {
	r      *Runner
	d      *db.DB
	destA  db.StorageDestination
	destB  db.StorageDestination
	dirA   string
	jobID  int64
	onA    []db.RestorePoint // oldest first
	srcDir string
}

// newStaleDestFixture creates a Job whose Primary was A, seeds n Restore
// Points (with files) on A one day apart, then moves the Primary to B and
// adds a folder item so a Backup Run on B can complete.
func newStaleDestFixture(t *testing.T, job db.Job, n int) *staleDestFixture {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	f := &staleDestFixture{r: r, d: d}
	f.dirA = filepath.Join(t.TempDir(), "a")
	f.destA = createLocalDestWithMode(t, d, "stale-a", f.dirA, false)
	f.destB = createLocalDestWithMode(t, d, "stale-b", filepath.Join(t.TempDir(), "b"), false)

	job.Name = "stale-job"
	job.Enabled = true
	job.BackupTypeChain = "full"
	job.Compression = "none"
	job.StorageDestID = f.destA.ID
	jobID, err := d.CreateJob(job)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	f.jobID = jobID
	for i := range n {
		f.onA = append(f.onA, f.seedPoint(t, f.destA.ID, f.dirA, time.Duration(n-i)*24*time.Hour))
	}

	stored, err := d.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	stored.StorageDestID = f.destB.ID
	if err := d.UpdateJob(stored); err != nil {
		t.Fatalf("UpdateJob (move Primary to B): %v", err)
	}
	f.srcDir = makeTestFolderSource(t, map[string]string{"a.txt": "v1"})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: f.srcDir, Settings: `{"path":"` + f.srcDir + `"}`,
	}); err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}
	return f
}

// seedPoint records a full Restore Point on destID, ago in the past, with a
// payload file under root.
func (f *staleDestFixture) seedPoint(t *testing.T, destID int64, root string, ago time.Duration) db.RestorePoint {
	t.Helper()
	return f.seedChainPoint(t, destID, root, ago, 0)
}

// seedChainPoint is seedPoint for an incremental whose parent is parentID,
// or a full point when parentID is 0.
func (f *staleDestFixture) seedChainPoint(t *testing.T, destID int64, root string, ago time.Duration, parentID int64) db.RestorePoint {
	t.Helper()
	backupType := "full"
	if parentID > 0 {
		backupType = "incremental"
	}
	rel := "stale-job/seed_" + strings.ReplaceAll(time.Now().Add(-ago).UTC().Format("2006-01-02_150405.000000000"), ".", "_")
	rpID := createRestorePointWithAge(t, f.d, f.jobID, backupType, rel, parentID, ago)
	if _, err := f.d.Exec(`UPDATE restore_points SET storage_dest_id = ? WHERE id = ?`, destID, rpID); err != nil {
		t.Fatalf("set storage_dest_id: %v", err)
	}
	dir := filepath.Join(root, rel)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.tar"), []byte("payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rp, err := f.d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	return rp
}

func (f *staleDestFixture) pointIDsOn(t *testing.T, destID int64) []int64 {
	t.Helper()
	rps, err := f.d.ListRestorePointsForDest(t.Context(), f.jobID, destID)
	if err != nil {
		t.Fatalf("ListRestorePointsForDest(%d): %v", destID, err)
	}
	ids := make([]int64, 0, len(rps))
	for _, rp := range rps {
		ids = append(ids, rp.ID)
	}
	return ids
}

func (f *staleDestFixture) lastRun(t *testing.T) db.JobRun {
	t.Helper()
	runs, err := f.d.GetJobRuns(f.jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetJobRuns = %+v, %v; want one run", runs, err)
	}
	return runs[0]
}

func (f *staleDestFixture) runLogContains(t *testing.T, runID int64, want string) bool {
	t.Helper()
	entries, err := f.d.ListRunLogEntries(t.Context(), runID, 0, 500)
	if err != nil {
		t.Fatalf("ListRunLogEntries: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Message, want) {
			return true
		}
	}
	return false
}

func assertPointIDs(t *testing.T, label string, got []int64, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: Restore Points = %v, want %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: Restore Points = %v, want %v", label, got, want)
		}
	}
}

func TestStaleDestinationRetentionPrunesFormerPrimaryAfterSuccessfulRun(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 2}, 4)

	f.r.RunJobManual(f.jobID)

	run := f.lastRun(t)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed (log=%s)", run.Status, run.Log)
	}
	// A keeps its 2 newest points; the 2 oldest are gone from DB and storage.
	assertPointIDs(t, "former Primary A", f.pointIDsOn(t, f.destA.ID), f.onA[3].ID, f.onA[2].ID)
	for _, rp := range f.onA[:2] {
		if _, err := os.Stat(filepath.Join(f.dirA, rp.StoragePath)); !os.IsNotExist(err) {
			t.Fatalf("pruned point %d still on A's storage: stat err = %v", rp.ID, err)
		}
	}
	for _, rp := range f.onA[2:] {
		if _, err := os.Stat(filepath.Join(f.dirA, rp.StoragePath, "data.tar")); err != nil {
			t.Fatalf("kept point %d missing from A's storage: %v", rp.ID, err)
		}
	}
	// B holds just this run's point.
	if got := f.pointIDsOn(t, f.destB.ID); len(got) != 1 {
		t.Fatalf("B Restore Points = %v, want this run's one point", got)
	}
	if !f.runLogContains(t, run.ID, `"stale-a"`) {
		t.Fatalf("run log has no line naming the pruned former Destination")
	}
}

func TestStaleDestinationRetentionSkipsUnusableDestination(t *testing.T) {
	cases := []struct {
		name    string
		spoil   func(t *testing.T, f *staleDestFixture)
		wantLog string
	}{
		{
			name: "deleted",
			spoil: func(t *testing.T, f *staleDestFixture) {
				if _, err := f.d.DeleteStorageDestination(f.destA.ID); err != nil {
					t.Fatalf("DeleteStorageDestination: %v", err)
				}
			},
			wantLog: "no longer exists",
		},
		{
			name: "read-only",
			spoil: func(t *testing.T, f *staleDestFixture) {
				if _, err := f.d.Exec(`UPDATE storage_destinations SET read_only = 1 WHERE id = ?`, f.destA.ID); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "read-only",
		},
		{
			name: "unhealthy",
			spoil: func(t *testing.T, f *staleDestFixture) {
				if _, err := f.d.Exec(`UPDATE storage_destinations SET last_health_check_status = 'failed' WHERE id = ?`, f.destA.ID); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "unhealthy",
		},
		{
			name: "unreachable",
			spoil: func(t *testing.T, f *staleDestFixture) {
				// A regular file where A's root directory should be.
				notDir := filepath.Join(t.TempDir(), "not-a-dir")
				if err := os.WriteFile(notDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := f.d.Exec(`UPDATE storage_destinations SET config = ? WHERE id = ?`, `{"path":"`+notDir+`"}`, f.destA.ID); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "unreachable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
			tc.spoil(t, f)

			f.r.RunJobManual(f.jobID)

			run := f.lastRun(t)
			if run.Status != "completed" {
				t.Fatalf("run status = %q, want completed: a skipped stale Destination must not fail the run (log=%s)", run.Status, run.Log)
			}
			assertPointIDs(t, "skipped Destination A", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
			if !f.runLogContains(t, run.ID, "Retention skipped") || !f.runLogContains(t, run.ID, tc.wantLog) {
				t.Fatalf("run log has no skip line mentioning %q", tc.wantLog)
			}
		})
	}
}

func TestStaleDestinationRetentionPrunesDetachedSecondary(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := t.Context()
	prim := createLocalDestWithMode(t, d, "keep-prim", filepath.Join(t.TempDir(), "p"), false)
	secDir := filepath.Join(t.TempDir(), "s")
	sec := createLocalDestWithMode(t, d, "detached-sec", secDir, false)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "v1"})
	jobID, err := d.CreateJob(db.Job{Name: "stale-job", Enabled: true, BackupTypeChain: "full",
		Compression: "none", RetentionCount: 2, StorageDestID: prim.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir,
		Settings: `{"path":"` + srcDir + `"}`}); err != nil {
		t.Fatal(err)
	}
	f := &staleDestFixture{r: r, d: d, jobID: jobID}
	for range 3 {
		r.RunJobManual(jobID)
	}
	onSec := f.pointIDsOn(t, sec.ID)
	if len(onSec) != 2 {
		t.Fatalf("Secondary holds %v before detaching, want 2 points under keep-2", onSec)
	}
	// Seed an older point on the Secondary, then detach it and drop the
	// policy to keep 1: the detached Secondary keeps only its newest point.
	older := f.seedPoint(t, sec.ID, secDir, 10*24*time.Hour)
	if err := d.SetJobDestinations(ctx, jobID, nil); err != nil {
		t.Fatal(err)
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.RetentionCount = 1
	if err := d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}

	r.RunJobManual(jobID)

	if run := f.lastRun(t); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	assertPointIDs(t, "detached Secondary", f.pointIDsOn(t, sec.ID), onSec[0])
	if _, err := os.Stat(filepath.Join(secDir, older.StoragePath)); !os.IsNotExist(err) {
		t.Fatalf("pruned point still on the detached Secondary's storage: stat err = %v", err)
	}
	if got := f.pointIDsOn(t, prim.ID); len(got) != 1 {
		t.Fatalf("Primary Restore Points = %v, want 1 under keep-1", got)
	}
}

func TestStaleDestinationRetentionKeepsDrillHeldPoint(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
	_, release, err := f.r.HoldDestinationForDrill(t.Context(), f.onA[0])
	if err != nil {
		t.Fatalf("HoldDestinationForDrill: %v", err)
	}

	f.r.RunJobManual(f.jobID)
	release()

	run := f.lastRun(t)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	assertPointIDs(t, "drill-held Destination A", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	if _, err := os.Stat(filepath.Join(f.dirA, f.onA[0].StoragePath, "data.tar")); err != nil {
		t.Fatalf("drilled point's storage was deleted: %v", err)
	}
	if !f.runLogContains(t, run.ID, "Retention deferred") {
		t.Fatalf("run log has no deferral line")
	}
}

// TestStaleDestinationRetentionKeepsJobsNewestPoint: counting per Destination
// never deletes the Job's only remaining newest point, even when the policy
// alone (keep 1 day) would expire every point on the stale Destination.
func TestStaleDestinationRetentionKeepsJobsNewestPoint(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionDays: 1}, 3)

	f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID})

	assertPointIDs(t, "stale Destination A holding the Job's newest point", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID)
}

func TestStaleDestinationRetentionAppliesLongTermPolicy(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{KeepLatest: 2}, 4)

	f.r.RunJobManual(f.jobID)

	if run := f.lastRun(t); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	assertPointIDs(t, "former Primary A under keep-latest 2", f.pointIDsOn(t, f.destA.ID), f.onA[3].ID, f.onA[2].ID)
}

func TestStaleDestinationRetentionNoOpCases(t *testing.T) {
	t.Run("no retention policy", func(t *testing.T) {
		f := newStaleDestFixture(t, db.Job{}, 3)
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID})
		assertPointIDs(t, "A without a policy", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	})
	t.Run("Destination is current again", func(t *testing.T) {
		f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID, f.destA.ID})
		assertPointIDs(t, "A as a run target", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	})
	t.Run("legacy history Job", func(t *testing.T) {
		f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
		if _, err := f.d.Exec(`UPDATE jobs SET job_kind = 'legacy_history' WHERE id = ?`, f.jobID); err != nil {
			t.Fatal(err)
		}
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID})
		assertPointIDs(t, "legacy history Job on A", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	})
	t.Run("missing Job", func(t *testing.T) {
		f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID+100, 0, nil)
		assertPointIDs(t, "A untouched", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	})
}

// TestStaleDestinationRetentionKeepsChainParents: a kept incremental on the
// stale Destination keeps its full parent, even outside the count, while an
// unrelated expired full is removed.
func TestStaleDestinationRetentionKeepsChainParents(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 0)
	expired := f.seedPoint(t, f.destA.ID, f.dirA, 5*24*time.Hour)
	parent := f.seedPoint(t, f.destA.ID, f.dirA, 3*24*time.Hour)
	child := f.seedChainPoint(t, f.destA.ID, f.dirA, 1*24*time.Hour, parent.ID)

	f.r.RunJobManual(f.jobID)

	if run := f.lastRun(t); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	assertPointIDs(t, "stale Destination A with a chain", f.pointIDsOn(t, f.destA.ID), child.ID, parent.ID)
	for _, rp := range []db.RestorePoint{child, parent} {
		if _, err := os.Stat(filepath.Join(f.dirA, rp.StoragePath, "data.tar")); err != nil {
			t.Fatalf("kept chain point %d missing from A's storage: %v", rp.ID, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.dirA, expired.StoragePath)); !os.IsNotExist(err) {
		t.Fatalf("expired full %d still on A's storage: stat err = %v", expired.ID, err)
	}
}

// TestStaleDestinationRetentionRechecksUnderLock: the sweep picks stale
// Destinations before probing them, so a change made during the probe must
// be seen again once the Destination's lock is held, and nothing is pruned.
func TestStaleDestinationRetentionRechecksUnderLock(t *testing.T) {
	cases := []struct {
		name    string
		change  func(t *testing.T, f *staleDestFixture)
		wantLog string
	}{
		{
			name: "reattached as a Secondary",
			change: func(t *testing.T, f *staleDestFixture) {
				if err := f.d.SetJobDestinations(t.Context(), f.jobID, []db.JobDestination{
					{StorageDestID: f.destA.ID, InheritRetention: false, RetentionCount: 10},
				}); err != nil {
					t.Fatalf("SetJobDestinations: %v", err)
				}
			},
			wantLog: "attached to this Job again",
		},
		{
			name: "deleted keeping its files",
			change: func(t *testing.T, f *staleDestFixture) {
				if _, err := f.d.DeleteStorageDestination(f.destA.ID); err != nil {
					t.Fatalf("DeleteStorageDestination: %v", err)
				}
			},
			wantLog: "no longer exists",
		},
		{
			name: "Job deleted",
			change: func(t *testing.T, f *staleDestFixture) {
				if _, err := f.d.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
					t.Fatal(err)
				}
				if _, err := f.d.Exec(`DELETE FROM jobs WHERE id = ?`, f.jobID); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "could not be read again",
		},
		{
			name: "storage settings changed",
			change: func(t *testing.T, f *staleDestFixture) {
				moved := filepath.Join(t.TempDir(), "moved")
				if err := os.MkdirAll(moved, 0o750); err != nil {
					t.Fatal(err)
				}
				if _, err := f.d.Exec(`UPDATE storage_destinations SET config = ? WHERE id = ?`, `{"path":"`+moved+`"}`, f.destA.ID); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "changed while",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
			probe := probeStaleDestination
			t.Cleanup(func() { probeStaleDestination = probe })
			probeStaleDestination = func(ctx context.Context, dest db.StorageDestination, launch func(func())) error {
				err := probe(ctx, dest, launch)
				tc.change(t, f)
				return err
			}

			f.r.RunJobManual(f.jobID)

			run := f.lastRun(t)
			if run.Status != "completed" {
				t.Fatalf("run status = %q, want completed", run.Status)
			}
			assertPointIDs(t, "A changed during the probe", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
			for _, rp := range f.onA {
				if _, err := os.Stat(filepath.Join(f.dirA, rp.StoragePath, "data.tar")); err != nil {
					t.Fatalf("point %d's files were removed: %v", rp.ID, err)
				}
			}
			if !f.runLogContains(t, run.ID, tc.wantLog) {
				t.Fatalf("run log has no skip line mentioning %q", tc.wantLog)
			}
		})
	}
}

// TestStaleDestinationRetentionUsesPolicyReadUnderLock: a longer policy saved
// during the probe is the one applied.
func TestStaleDestinationRetentionUsesPolicyReadUnderLock(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
	probe := probeStaleDestination
	t.Cleanup(func() { probeStaleDestination = probe })
	probeStaleDestination = func(ctx context.Context, dest db.StorageDestination, launch func(func())) error {
		if _, err := f.d.Exec(`UPDATE jobs SET retention_count = 2 WHERE id = ?`, f.jobID); err != nil {
			t.Fatal(err)
		}
		return probe(ctx, dest, launch)
	}

	f.r.RunJobManual(f.jobID)

	assertPointIDs(t, "A under the policy saved during the probe", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID)
}

// TestStaleDestinationRetentionPolicyLoosenedUnderLock: a policy removed or
// widened during the probe prunes nothing.
func TestStaleDestinationRetentionPolicyLoosenedUnderLock(t *testing.T) {
	for name, update := range map[string]string{
		"policy removed": `UPDATE jobs SET retention_count = 0 WHERE id = ?`,
		"policy widened": `UPDATE jobs SET retention_count = 10 WHERE id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
			probe := probeStaleDestination
			t.Cleanup(func() { probeStaleDestination = probe })
			probeStaleDestination = func(ctx context.Context, dest db.StorageDestination, launch func(func())) error {
				if _, err := f.d.Exec(update, f.jobID); err != nil {
					t.Fatal(err)
				}
				return probe(ctx, dest, launch)
			}

			f.r.RunJobManual(f.jobID)

			assertPointIDs(t, name, f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
		})
	}
}

func TestDeleteRestorePointsHeldKeepsRecordsWithoutAdapter(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 2)
	broken := f.destA
	broken.Type = "no-such-backend"

	res := f.r.deleteRestorePointsHeld(t.Context(), broken, f.jobID, "test", f.onA, heldDeleteOptions{keepRecordOnFileError: true})

	if res.kept != 2 || res.deleted != 0 {
		t.Fatalf("result = %+v, want 2 kept and none deleted", res)
	}
	assertPointIDs(t, "A without an adapter", f.pointIDsOn(t, f.destA.ID), f.onA[1].ID, f.onA[0].ID)
}

func TestDeleteRestorePointsHeldStopsWhenProceedRefuses(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 2)
	calls := 0

	res := f.r.deleteRestorePointsHeld(t.Context(), f.destA, f.jobID, "test", f.onA, heldDeleteOptions{
		proceed: func() bool { calls++; return calls == 1 },
	})

	if !res.stopped || res.deleted != 1 {
		t.Fatalf("result = %+v, want stopped after 1 deleted", res)
	}
	assertPointIDs(t, "A after a stopped sweep", f.pointIDsOn(t, f.destA.ID), f.onA[1].ID)
}

// Points on a Destination no sweep deletes from stay, so the sweep of another
// Destination leaves their ancestors, files included (#1079).
func TestRetentionKeepsAncestorsOfPointsOnReadOnlyDestination(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 0)
	dirB := t.TempDir()
	full := f.seedPoint(t, f.destB.ID, dirB, 5*24*time.Hour)
	expired := f.seedPoint(t, f.destB.ID, dirB, 4*24*time.Hour)
	f.seedChainPoint(t, f.destA.ID, f.dirA, 3*24*time.Hour, full.ID)
	f.seedPoint(t, f.destA.ID, f.dirA, 2*24*time.Hour)
	newest := f.seedPoint(t, f.destB.ID, dirB, 24*time.Hour)
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		readOnly bool
		left     []int64
	}{
		{true, []int64{newest.ID, full.ID}},
		{false, []int64{newest.ID}},
	} {
		if _, err := f.d.Exec(`UPDATE storage_destinations SET read_only = ? WHERE id = ?`, want.readOnly, f.destA.ID); err != nil {
			t.Fatal(err)
		}
		// Once A can be swept, its points go first and the ancestor after them.
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID})
		f.r.enforceRetention(t.Context(), f.destB, job, 0)
		if got := f.pointIDsOn(t, f.destB.ID); !slices.Equal(got, want.left) {
			t.Errorf("points left = %v, want %v (full %d, expired %d)", got, want.left, full.ID, expired.ID)
		}
	}
}

// A former Destination that does not answer keeps its points, so the sweep of
// the Primary leaves what they need. It goes once they are gone (#1079).
func TestRetentionWaitsForPointsOnSkippedDestination(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{KeepLatest: 1}, 0)
	dirB := t.TempDir()
	const day = 24 * time.Hour
	full1 := f.seedPoint(t, f.destB.ID, dirB, 4*day)
	f.seedChainPoint(t, f.destA.ID, f.dirA, 3*day, full1.ID)
	full3 := f.seedPoint(t, f.destA.ID, f.dirA, 2*day)
	full4 := f.seedPoint(t, f.destB.ID, dirB, day)
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	sweep := func() {
		t.Helper()
		f.r.enforceRetention(t.Context(), f.destB, job, 0)
		f.r.enforceStaleDestinationRetention(t.Context(), f.jobID, 0, []int64{f.destB.ID})
	}

	away := f.dirA + "-away"
	if err := os.Rename(f.dirA, away); err != nil {
		t.Fatal(err)
	}
	sweep()
	assertPointIDs(t, "Primary while the former Destination is away", f.pointIDsOn(t, f.destB.ID), full4.ID, full1.ID)

	if err := os.Rename(away, f.dirA); err != nil {
		t.Fatal(err)
	}
	sweep()
	assertPointIDs(t, "former Destination once it is back", f.pointIDsOn(t, f.destA.ID), full3.ID)
	sweep()
	assertPointIDs(t, "Primary after the next sweep", f.pointIDsOn(t, f.destB.ID), full4.ID)
}

// The Restore Point list marks what the sweep keeps for others, also for points
// on a Destination that no sweep deletes from (#1079).
func TestRetainedForChainAgreesWithTheSweep(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 0)
	dirB := t.TempDir()
	const day = 24 * time.Hour
	full := f.seedPoint(t, f.destB.ID, dirB, 5*day)
	f.seedChainPoint(t, f.destA.ID, f.dirA, 3*day, full.ID)
	f.seedPoint(t, f.destA.ID, f.dirA, 2*day)
	f.seedPoint(t, f.destB.ID, dirB, day)
	if _, err := f.d.Exec(`UPDATE storage_destinations SET read_only = 1 WHERE id = ?`, f.destA.ID); err != nil {
		t.Fatal(err)
	}
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	points, err := f.d.ListRestorePoints(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	annotated, err := AnnotateRestorePoints(t.Context(), f.d, job, points)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range annotated {
		if want := a.ID == full.ID; a.RetentionPreserved != want || (want && a.RetentionPreservedFor != 1) {
			t.Errorf("point %d is marked retained: %v, for %d; want %v", a.ID, a.RetentionPreserved, a.RetentionPreservedFor, want)
		}
	}
}

// Points are judged only once the Destination is claimed, because the holder may
// still add or delete some.
func TestRetentionEvaluatesUnderTheClaim(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 2)
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	release, claimed := maintlock.TryExclusiveDestination(f.d, f.destA.ID)
	if !claimed {
		t.Fatal("could not claim the Destination")
	}
	f.r.enforceRetention(t.Context(), f.destA, job, 0)
	release()
	if out := logs.String(); !strings.Contains(out, "deferring retention sweep") || strings.Contains(out, "keeping ") {
		t.Errorf("a held Destination was evaluated:\n%s", out)
	}
}
