package db

import (
	"path/filepath"
	"testing"
)

// TestAutoUpdateContainersColumnUpgrade proves the #801 column lands on an
// upgraded database with existing Jobs keeping auto-update off.
func TestAutoUpdateContainersColumnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := d.Exec("ALTER TABLE jobs DROP COLUMN auto_update_containers"); err != nil {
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
		if j := jobs[0]; j.AutoUpdateContainers == nil || j.AutoUpdateContainersEnabled() {
			t.Errorf("pass %d: auto_update_containers = %v, want false", pass, j.AutoUpdateContainers)
		}
		_ = d2.Close()
	}
}

// TestAutoUpdateContainersRoundTrip covers a fresh database.
func TestAutoUpdateContainersRoundTrip(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	on := true
	id, err := d.CreateJob(Job{Name: "a", BackupTypeChain: "full", AutoUpdateContainers: &on})
	if err != nil {
		t.Fatal(err)
	}
	j, _ := d.GetJob(id)
	if !j.AutoUpdateContainersEnabled() {
		t.Fatal("auto_update_containers not stored on create")
	}
	j.AutoUpdateContainers = nil // nil is off at the database layer
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if j, _ = d.GetJob(id); j.AutoUpdateContainersEnabled() {
		t.Fatal("auto_update_containers still on after update")
	}
}
