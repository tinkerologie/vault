package db

import (
	"path/filepath"
	"testing"
)

// TestContainerOrderColumnsUpgrade proves the #798 columns land on an
// upgraded database with existing rows keeping their behaviour: custom
// (sort_order) container order, no autostart delays and the daemon stop
// timeout.
func TestContainerOrderColumnsUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Simulate a pre-#798 database: drop the new columns, then seed a row.
	for _, col := range []string{"container_order", "respect_autostart_delays", "default_stop_timeout_seconds"} {
		if _, err := d.Exec("ALTER TABLE jobs DROP COLUMN " + col); err != nil {
			t.Fatalf("dropping %s: %v", col, err)
		}
	}
	if _, err := d.Exec("INSERT INTO jobs (name, backup_type_chain) VALUES ('old', 'full')"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	for pass := range 2 { // second open proves idempotence
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		jobs, err := d2.ListJobs()
		if err != nil || len(jobs) != 1 {
			t.Fatalf("ListJobs: %v %v", jobs, err)
		}
		j := jobs[0]
		if j.ContainerOrder != ContainerOrderCustom {
			t.Errorf("pass %d: container_order = %q, want custom", pass, j.ContainerOrder)
		}
		if j.RespectAutostartDelays == nil || *j.RespectAutostartDelays {
			t.Errorf("pass %d: respect_autostart_delays = %v, want false", pass, j.RespectAutostartDelays)
		}
		if j.DefaultStopTimeout() != 0 {
			t.Errorf("pass %d: default_stop_timeout_seconds = %d, want 0", pass, j.DefaultStopTimeout())
		}
		_ = d2.Close()
	}
}

// TestContainerOrderFieldsRoundTrip covers a fresh database: the fields
// persist through create and update, and an empty order is stored as custom.
func TestContainerOrderFieldsRoundTrip(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	yes := true
	timeout := 45
	id, err := d.CreateJob(Job{Name: "a", BackupTypeChain: "full", ContainerOrder: ContainerOrderUnraid,
		RespectAutostartDelays: &yes, DefaultStopTimeoutSeconds: &timeout})
	if err != nil {
		t.Fatal(err)
	}
	j, err := d.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if j.ContainerOrder != ContainerOrderUnraid || !j.AutostartDelaysEnabled() || j.DefaultStopTimeout() != 45 {
		t.Fatalf("got %+v", j)
	}
	j.ContainerOrder = ""
	j.RespectAutostartDelays = nil
	zero := 0
	j.DefaultStopTimeoutSeconds = &zero
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	j, _ = d.GetJob(id)
	if j.ContainerOrder != ContainerOrderCustom || j.AutostartDelaysEnabled() || j.DefaultStopTimeout() != 0 {
		t.Fatalf("after update got order=%q delays=%v timeout=%d", j.ContainerOrder, j.AutostartDelaysEnabled(), j.DefaultStopTimeout())
	}
}
