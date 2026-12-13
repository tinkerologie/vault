package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestStorageDestinationIsOffsiteDefaultsByBackend(t *testing.T) {
	cases := []struct {
		typ      string
		override *bool
		want     bool
	}{
		{"local", nil, false},
		{"s3", nil, true},
		{"sftp", nil, true},
		{"webdav", nil, true},
		{"smb", nil, true},
		{"nfs", nil, true},
		{"unknown", nil, false},
		{"local", boolPtr(true), true},
		{"smb", boolPtr(false), false},
	}
	for _, tc := range cases {
		got := StorageDestination{Type: tc.typ, CountsAsOffsite: tc.override}.IsOffsite()
		if got != tc.want {
			t.Errorf("IsOffsite(type=%q, override=%v) = %v, want %v", tc.typ, tc.override, got, tc.want)
		}
	}
}

func TestStorageDestinationCountsAsOffsiteRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{Name: "usb", Type: "local", Config: "{}", CountsAsOffsite: boolPtr(true)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CountsAsOffsite == nil || !*got.CountsAsOffsite {
		t.Fatalf("CountsAsOffsite after create = %v, want true", got.CountsAsOffsite)
	}

	// Clearing the override returns the destination to its backend default.
	got.CountsAsOffsite = nil
	if err := d.UpdateStorageDestination(got); err != nil {
		t.Fatalf("update: %v", err)
	}
	byName, err := d.GetStorageDestinationByName(context.Background(), "usb")
	if err != nil {
		t.Fatalf("get by name: %v", err)
	}
	if byName.CountsAsOffsite != nil {
		t.Fatalf("CountsAsOffsite after clearing = %v, want nil", *byName.CountsAsOffsite)
	}

	byName.CountsAsOffsite = boolPtr(false)
	if err := d.UpdateStorageDestination(byName); err != nil {
		t.Fatalf("update: %v", err)
	}
	list, err := d.ListStorageDestinations()
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].CountsAsOffsite == nil || *list[0].CountsAsOffsite {
		t.Fatalf("CountsAsOffsite in list = %v, want false", list[0].CountsAsOffsite)
	}
}

// An upgraded database gains the column with NULL, so existing destinations
// keep their backend default.
func TestCountsAsOffsiteMigrationOnUpgradedDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO storage_destinations (name, type, config) VALUES ('nas', 'smb', '{}')`); err != nil {
		t.Fatal(err)
	}
	// Simulate a database from before the column existed.
	if _, err := d.Exec(`ALTER TABLE storage_destinations DROP COLUMN counts_as_offsite`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d.Close()
	var v sql.NullBool
	if err := d.QueryRow(`SELECT counts_as_offsite FROM storage_destinations WHERE name = 'nas'`).Scan(&v); err != nil {
		t.Fatalf("select: %v", err)
	}
	if v.Valid {
		t.Fatalf("counts_as_offsite on upgraded row = %v, want NULL", v.Bool)
	}
	dest, err := d.GetStorageDestinationByName(context.Background(), "nas")
	if err != nil {
		t.Fatal(err)
	}
	if !dest.IsOffsite() {
		t.Fatal("upgraded smb destination should default to offsite")
	}
}

func TestCountRetainedRestorePointsByDestination(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()
	local, _ := d.CreateStorageDestination(StorageDestination{Name: "local", Type: "local", Config: "{}"})
	remote, _ := d.CreateStorageDestination(StorageDestination{Name: "s3", Type: "s3", Config: "{}"})

	addRPs := func(job Job, n int, rp RestorePoint) {
		t.Helper()
		jobID, err := d.CreateJob(job)
		if err != nil {
			t.Fatalf("create job %s: %v", job.Name, err)
		}
		if job.SourceID != 0 {
			// Replication writes source_id after the job row exists.
			if _, err := d.Exec(`UPDATE jobs SET source_id = ? WHERE id = ?`, job.SourceID, jobID); err != nil {
				t.Fatal(err)
			}
		}
		runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "success", BackupType: "full"})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			rp.JobID, rp.JobRunID, rp.BackupType, rp.StoragePath = jobID, runID, "full", "/x"
			if rp.LegacySetID != 0 {
				rp.LegacySetID = int64(1000 + i)
			}
			if _, err := d.CreateRestorePoint(rp); err != nil {
				t.Fatalf("create rp: %v", err)
			}
		}
	}

	addRPs(Job{Name: "native-local", StorageDestID: local}, 2, RestorePoint{})
	addRPs(Job{Name: "native-remote", StorageDestID: remote}, 1, RestorePoint{})
	// Imported history never counts as current protection (ADR 0011).
	addRPs(Job{Name: "imported", StorageDestID: remote, JobKind: JobKindLegacyHistory}, 3, RestorePoint{})
	addRPs(Job{Name: "legacy-rp", StorageDestID: remote}, 2, RestorePoint{LegacySource: "appdata_backup", LegacySetID: 1})
	// Replicated jobs hold another server's backups.
	addRPs(Job{Name: "replicated", StorageDestID: remote, SourceID: 7}, 4, RestorePoint{})

	got, err := d.CountRetainedRestorePointsByDestination(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if len(got) != 2 || got[local] != 2 || got[remote] != 1 {
		t.Fatalf("counts = %v, want {%d:2, %d:1}", got, local, remote)
	}
}

func TestCountRetainedRestorePointsByDestinationReportsQueryErrors(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CountRetainedRestorePointsByDestination(context.Background()); err == nil {
		t.Fatal("expected an error when restore points cannot be read")
	}
}
