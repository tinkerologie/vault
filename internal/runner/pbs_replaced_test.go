package runner

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// Somebody who can write to the datastore put another snapshot of the same size
// in the place of an unencrypted one (#1093).
func TestPBSReplacedSnapshotIsRefused(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.write("docs/first.txt", "good content")
	f.run()
	f.write("docs/first.txt", "evil content")
	f.run()
	points := f.points() // the newest first
	good, _, _ := points[1].PBSSnapshot()
	evil, _, _ := points[0].PBSSnapshot()
	if good.Items[0].Size != evil.Items[0].Size || good.Items[0].Checksum == evil.Items[0].Checksum || good.Items[0].Checksum == "" {
		t.Fatalf("the test needs two archives of one size: %+v and %+v", good.Items, evil.Items)
	}
	if !f.r.restorePointVouched(points[1], "docs") {
		t.Error("the backup of this server is not trusted")
	}
	replaced := points[1]
	replaced.Metadata = strings.ReplaceAll(points[0].Metadata, evil.Items[0].Checksum, good.Items[0].Checksum)

	it, err := openPBSItem(t.Context(), f.dest, replaced, "docs", "folder")
	if err == nil {
		it.close()
		t.Fatal("the replaced snapshot was opened")
	}
	mustContain(t, err.Error(), "not the one that Vault recorded")
	checks, _ := f.r.checkPBSPoint(t.Context(), f.dest, db.Job{}, replaced, PreflightRestoreOptions{})
	if len(checks) != 2 || checks[1].Status != "fail" {
		t.Errorf("checks = %+v", checks)
	}

	unknown := points[1]
	unknown.Metadata = strings.ReplaceAll(points[1].Metadata, good.Items[0].Checksum, "")
	if f.r.restorePointVouched(unknown, "docs") {
		t.Error("a snapshot without a recorded checksum is trusted")
	}
	if it, err = openPBSItem(t.Context(), f.dest, unknown, "docs", "folder"); err != nil {
		t.Fatal(err)
	}
	it.close()
}

// A Job is deleted while its run delivers, or between the commit and the record.
func TestPBSJobDeletedDuringItsRun(t *testing.T) {
	for name, tc := range map[string]struct {
		during             string
		byVault, withFiles bool
		left               int
	}{
		"before the commit":                  {during: "dynamic_close", byVault: true, withFiles: true},
		"before the commit, managed by PBS":  {during: "dynamic_close"},
		"before the record":                  {during: "finish", byVault: true, withFiles: true},
		"before the record, keeps the files": {during: "finish", byVault: true, left: 1},
		"before the record, managed by PBS":  {during: "finish", withFiles: true, left: 1},
	} {
		t.Run(name, func(t *testing.T) {
			srv := pbstest.New(t)
			f := newPBSFixture(t, srv, "docs")
			if tc.byVault {
				f.managedByVault()
			}
			deleted := false
			srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
				if filepath.Base(r.URL.Path) == tc.during && !deleted {
					deleted = true
					f.r.SetJobFilesDeleted(f.jobID, tc.withFiles)
					if err := f.d.DeleteJob(f.jobID); err != nil {
						t.Error(err)
					}
				}
				return false
			})
			f.r.RunJob(f.jobID)
			f.r.WaitForBackgroundWork()
			srv.SetHook(nil)
			if snapshots, _ := f.group(); !deleted || len(snapshots) != tc.left {
				t.Errorf("deleted = %v, snapshots = %+v, want %d", deleted, snapshots, tc.left)
			}
		})
	}
}

// Meanwhile, an import made a Restore Point of the snapshot that has no record.
func TestPBSUnrecordedSnapshotThatWasImportedStays(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.managedByVault()
	f.run()
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	unrecorded := f.points()[0]
	imported := unrecorded
	imported.JobID = f.id(f.d.CreateJob(db.Job{Name: "Imported", StorageDestID: f.dest.ID}))
	imported.JobRunID = f.id(f.d.CreateJobRun(db.JobRun{JobID: imported.JobID, Status: "completed"}))
	importedID := f.id(f.d.CreateRestorePoint(imported))
	f.r.SetJobFilesDeleted(f.jobID, true)
	if err := f.d.DeleteJob(f.jobID); err != nil {
		t.Fatal(err)
	}
	unrecorded.ID = 0
	drop := func() {
		t.Helper()
		if !f.r.dropUnrecordedSnapshot(job, f.dest, unrecorded) {
			t.Error("no cleanup was started")
		}
		f.r.WaitForBackgroundWork()
	}
	if drop(); !f.exists(f.snapshot(unrecorded)) {
		t.Error("the snapshot of an imported Restore Point was deleted")
	}
	if err := f.d.DeleteRestorePoint(importedID); err != nil {
		t.Fatal(err)
	}
	if drop(); f.exists(f.snapshot(unrecorded)) {
		t.Error("the snapshot is still there")
	}
}

// Vault stops while a run holds the Destination of a deleted Job. The cleanup
// waits for the run, but not for anybody else.
func TestPBSCleanupWaitsForTheRunWhileVaultStops(t *testing.T) {
	for name, running := range map[string]bool{"a run holds it": true, "another holder": false} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbsServer(t), "docs")
			f.managedByVault()
			f.run()
			points := f.points()
			if err := f.d.DeleteJob(f.jobID); err != nil {
				t.Fatal(err)
			}
			release := maintlock.HoldDestination(f.d, f.dest.ID)
			if running && !f.r.tryMarkStart() {
				t.Fatal("the run was refused")
			}
			drained := make(chan error, 1)
			go func() { drained <- f.r.Drain(t.Context()) }()
			for !f.r.IsDraining() {
				time.Sleep(time.Millisecond)
			}
			f.r.ForgetJobSnapshotsAsync(f.jobID, "My documents", f.dest, points)
			if running {
				time.Sleep(300 * time.Millisecond) // more than one try
				release()
				f.r.markFinish()
			}
			f.r.WaitForBackgroundWork()
			if !running {
				release()
			}
			if err := <-drained; err != nil {
				t.Error(err)
			}
			if exists := f.exists(f.snapshot(points[0])); exists == running {
				t.Errorf("the snapshot exists = %v", exists)
			}
		})
	}
}
