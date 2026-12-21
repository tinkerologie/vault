package health

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func openOffsiteDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// backUpTo records n Restore Points for a new Job on destination destID.
func backUpTo(t *testing.T, d *db.DB, name string, destID int64, n int) {
	t.Helper()
	jobID, err := d.CreateJob(db.Job{Name: name, Enabled: true, StorageDestID: destID, Schedule: "@daily"})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
			t.Fatal(err)
		}
	}
}

// backUpFanOut records Restore Points for a new fan-out Job (ADR 0014) whose
// Primary is primary and whose one Secondary is secondary: onPrimary copies on
// the Primary and onSecondary copies on the Secondary. It returns the Job id.
func backUpFanOut(t *testing.T, d *db.DB, name string, primary, secondary int64, onPrimary, onSecondary int) int64 {
	t.Helper()
	jobID, err := d.CreateJob(db.Job{Name: name, Enabled: true, StorageDestID: primary, Schedule: "@daily"})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: secondary, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	for dest, n := range map[int64]int{primary: onPrimary, secondary: onSecondary} {
		for i := 0; i < n; i++ {
			if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: dest, BackupType: "full", StoragePath: "/x"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return jobID
}

func newDest(t *testing.T, d *db.DB, name, typ string, override *bool) int64 {
	t.Helper()
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: typ, Config: "{}", CountsAsOffsite: override})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

func TestEvaluateOffsite(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		setup       func(t *testing.T, d *db.DB)
		readOnly    bool
		wantWarning bool
		wantMet     bool
		wantRP      int
		wantOffRP   int
	}{
		{
			name:  "fresh install with no backups never warns",
			setup: func(t *testing.T, d *db.DB) { newDest(t, d, "local", "local", nil) },
		},
		{
			name: "local-only backups warn",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 3)
			},
			wantWarning: true, wantRP: 3,
		},
		{
			name: "an empty remote destination does not satisfy the check",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 1)
				newDest(t, d, "s3", "s3", nil)
			},
			wantWarning: true, wantRP: 1,
		},
		{
			name: "a retained restore point on a remote destination satisfies it",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 2)
				backUpTo(t, d, "b", newDest(t, d, "sftp", "sftp", nil), 1)
			},
			wantMet: true, wantRP: 3, wantOffRP: 1,
		},
		{
			name: "a LAN NAS demoted to not offsite does not count",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "nas", "smb", no()), 2)
			},
			wantWarning: true, wantRP: 2,
		},
		{
			name: "a removable local drive promoted to offsite counts",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "usb", "local", yes()), 1)
			},
			wantMet: true, wantRP: 1, wantOffRP: 1,
		},
		{
			name: "acknowledged external copy clears the warning",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 1)
				if err := d.SetSetting(OffsiteAcknowledgedSetting, "true"); err != nil {
					t.Fatal(err)
				}
			},
			wantMet: true, wantRP: 1,
		},
		{
			name: "withdrawn acknowledgement warns again",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 1)
				if err := d.SetSetting(OffsiteAcknowledgedSetting, "false"); err != nil {
					t.Fatal(err)
				}
			},
			wantWarning: true, wantRP: 1,
		},
		{
			name: "fan-out: a copy on the offsite Secondary satisfies it",
			setup: func(t *testing.T, d *db.DB) {
				backUpFanOut(t, d, "a", newDest(t, d, "local", "local", nil), newDest(t, d, "s3", "s3", nil), 1, 1)
			},
			wantMet: true, wantRP: 2, wantOffRP: 1,
		},
		{
			name: "fan-out: only local copies retained still warns",
			setup: func(t *testing.T, d *db.DB) {
				backUpFanOut(t, d, "a", newDest(t, d, "local", "local", nil), newDest(t, d, "s3", "s3", nil), 2, 0)
			},
			wantWarning: true, wantRP: 2,
		},
		{
			name: "moving the Primary to an empty offsite Destination still warns",
			setup: func(t *testing.T, d *db.DB) {
				local := newDest(t, d, "local", "local", nil)
				backUpTo(t, d, "a", local, 2)
				job, err := d.GetJobByName("a")
				if err != nil {
					t.Fatal(err)
				}
				job.StorageDestID = newDest(t, d, "b2", "s3", nil)
				if err := d.UpdateJob(job); err != nil {
					t.Fatal(err)
				}
			},
			wantWarning: true, wantRP: 2,
		},
		{
			name: "a read-only replica never warns",
			setup: func(t *testing.T, d *db.DB) {
				backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 1)
			},
			readOnly: true, wantRP: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := openOffsiteDB(t)
			tc.setup(t, d)
			got, err := EvaluateOffsite(ctx, d, tc.readOnly)
			if err != nil {
				t.Fatalf("EvaluateOffsite: %v", err)
			}
			if got.NoOffsiteCopy != tc.wantWarning {
				t.Errorf("NoOffsiteCopy = %v, want %v", got.NoOffsiteCopy, tc.wantWarning)
			}
			if got.Met() != tc.wantMet {
				t.Errorf("Met() = %v, want %v", got.Met(), tc.wantMet)
			}
			if got.RetainedRestorePoints != tc.wantRP || got.OffsiteRestorePoints != tc.wantOffRP {
				t.Errorf("restore points = %d/%d offsite, want %d/%d", got.RetainedRestorePoints, got.OffsiteRestorePoints, tc.wantRP, tc.wantOffRP)
			}
			if got.ReadOnly != tc.readOnly {
				t.Errorf("ReadOnly = %v, want %v", got.ReadOnly, tc.readOnly)
			}
		})
	}
}

func TestBuildSummaryCarriesOffsiteState(t *testing.T) {
	ctx := context.Background()
	d := openOffsiteDB(t)
	backUpTo(t, d, "a", newDest(t, d, "local", "local", nil), 1)

	summary, err := BuildSummary(ctx, d, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if summary["no_offsite_copy"] != true {
		t.Fatalf("no_offsite_copy = %v, want true", summary["no_offsite_copy"])
	}
	status, ok := summary["offsite_copy"].(OffsiteStatus)
	if !ok || status.RetainedRestorePoints != 1 || status.Acknowledged {
		t.Fatalf("offsite_copy = %#v", summary["offsite_copy"])
	}

	replica, err := BuildSummary(ctx, d, time.Now(), WithReadOnly(true))
	if err != nil {
		t.Fatal(err)
	}
	if replica["no_offsite_copy"] != false {
		t.Fatalf("replica no_offsite_copy = %v, want false", replica["no_offsite_copy"])
	}
}

func TestEvaluateOffsiteReportsReadErrors(t *testing.T) {
	ctx := context.Background()

	d := openOffsiteDB(t)
	if _, err := d.Exec(`DROP TABLE storage_destinations`); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluateOffsite(ctx, d, false); err == nil {
		t.Fatal("expected an error when destinations cannot be listed")
	}

	d = openOffsiteDB(t)
	if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluateOffsite(ctx, d, false); err == nil {
		t.Fatal("expected an error when restore points cannot be counted")
	}
	// The summary still builds and stays quiet rather than warning falsely.
	summary, err := BuildSummary(ctx, d, time.Now())
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	if summary["no_offsite_copy"] != false {
		t.Fatalf("no_offsite_copy = %v, want false on a read error", summary["no_offsite_copy"])
	}
}

func TestOffsiteAcknowledgedParsesSetting(t *testing.T) {
	d := openOffsiteDB(t)
	for value, want := range map[string]bool{"": false, "true": true, "1": true, "false": false, "maybe": false} {
		if err := d.SetSetting(OffsiteAcknowledgedSetting, value); err != nil {
			t.Fatal(err)
		}
		if got := OffsiteAcknowledged(d); got != want {
			t.Errorf("OffsiteAcknowledged(%q) = %v, want %v", value, got, want)
		}
	}
}
