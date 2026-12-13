package db

import (
	"path/filepath"
	"testing"
)

// TestVMShutdownColumnsUpgrade proves an upgraded database keeps every
// existing Job on the built-in 5-minute timeout with a forced power-off
// (#836), and that the migration is idempotent.
func TestVMShutdownColumnsUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, col := range []string{"vm_shutdown_timeout_seconds", "vm_shutdown_failure_policy"} {
		if _, err := d.Exec("ALTER TABLE jobs DROP COLUMN " + col); err != nil {
			t.Fatalf("dropping %s: %v", col, err)
		}
	}
	if _, err := d.Exec("INSERT INTO jobs (name, backup_type_chain, vm_mode) VALUES ('old', 'full', 'cold')"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		jobs, err := d2.ListJobs()
		if err != nil || len(jobs) != 1 {
			t.Fatalf("ListJobs: %v %v", jobs, err)
		}
		if j := jobs[0]; j.VMShutdownTimeoutSeconds != 300 || j.VMShutdownFailurePolicy != VMShutdownPolicyForce {
			t.Errorf("pass %d: timeout=%d policy=%q, want 300 force", pass, j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy)
		}
		_ = d2.Close()
	}
}

// TestVMShutdownFieldsRoundTrip covers a fresh database: the fields persist
// through create and update, and empty values store the defaults.
func TestVMShutdownFieldsRoundTrip(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id, err := d.CreateJob(Job{Name: "a", BackupTypeChain: "full", VMShutdownTimeoutSeconds: 900, VMShutdownFailurePolicy: VMShutdownPolicyAbort})
	if err != nil {
		t.Fatal(err)
	}
	j, err := d.GetJob(id)
	if err != nil || j.VMShutdownTimeoutSeconds != 900 || j.VMShutdownFailurePolicy != VMShutdownPolicyAbort {
		t.Fatalf("got %+v, %v", j, err)
	}
	j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy = 0, ""
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if j, _ = d.GetJob(id); j.VMShutdownTimeoutSeconds != DefaultVMShutdownTimeoutSeconds || j.VMShutdownFailurePolicy != VMShutdownPolicyForce {
		t.Fatalf("after update: timeout=%d policy=%q", j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy)
	}
}
