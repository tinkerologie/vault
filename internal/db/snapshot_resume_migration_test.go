package db

import (
	"path/filepath"
	"testing"
)

// TestSnapshotResumeColumnUpgrade proves the #799 column lands on an
// upgraded database with existing Jobs keeping Snapshot-and-Resume off.
func TestSnapshotResumeColumnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := d.Exec("ALTER TABLE jobs DROP COLUMN snapshot_resume"); err != nil {
		t.Fatalf("dropping column: %v", err)
	}
	if _, err := d.Exec("INSERT INTO jobs (name, backup_type_chain) VALUES ('old', 'full')"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 { // the second open proves the migration is idempotent
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		jobs, err := d2.ListJobs()
		if err != nil || len(jobs) != 1 {
			t.Fatalf("ListJobs: %v %v", jobs, err)
		}
		if j := jobs[0]; j.SnapshotResume == nil || j.SnapshotResumeEnabled() {
			t.Errorf("pass %d: snapshot_resume = %v, want false", pass, j.SnapshotResume)
		}
		_ = d2.Close()
	}
}

// TestSnapshotResumeRoundTrip covers a fresh database: the toggle persists
// through create and update.
func TestSnapshotResumeRoundTrip(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	on := true
	id, err := d.CreateJob(Job{Name: "a", BackupTypeChain: "full", SnapshotResume: &on})
	if err != nil {
		t.Fatal(err)
	}
	j, _ := d.GetJob(id)
	if !j.SnapshotResumeEnabled() {
		t.Fatal("snapshot_resume not stored on create")
	}
	j.SnapshotResume = nil // nil is off at the database layer
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if j, _ = d.GetJob(id); j.SnapshotResumeEnabled() {
		t.Fatal("snapshot_resume still on after update")
	}
}
