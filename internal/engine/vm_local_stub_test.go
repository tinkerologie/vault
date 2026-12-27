//go:build !linux

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// The connection counts are tested on Linux, in vm_connections_linux_test.go.
// These tests cover what every platform shares: a VM call that fails after the
// connection is made reports its error, and nothing counts as listed.

func TestLocalVMsReportErrorsBehindTheConnection(t *testing.T) {
	engine.ReachStubVMs(t)
	ctx, vms, item := context.Background(), engine.LocalVMs{}, engine.BackupItem{Name: "vm1", Type: "vm"}

	if items, err := vms.ListItems(); err == nil || len(items) != 0 {
		t.Errorf("ListItems = %v, %v", items, err)
	}
	if res, err := vms.Backup(ctx, item, t.TempDir(), nil); err == nil || res != nil {
		t.Errorf("Backup = %v, %v", res, err)
	}
	if err := vms.Restore(ctx, item, t.TempDir(), nil); err == nil {
		t.Error("Restore reported success")
	}
	if _, _, err := vms.ReviewVMRestore(ctx, engine.VMRestoreReviewInput{}); !errors.Is(err, engine.ErrVMRestoreHostUnavailable) {
		t.Errorf("ReviewVMRestore = %v", err)
	}
	if sample := vms.ProbeActivity(ctx, "vm1"); sample != (engine.ActivitySample{}) {
		t.Errorf("ProbeActivity = %+v", sample)
	}
	if engine.GatherInventory().VMsAvailable {
		t.Error("the inventory counts VMs as listed after a failed list")
	}
}

func TestReviewVMRestoreWithoutLibvirtReportsTheHostUnavailable(t *testing.T) {
	if _, _, err := (engine.LocalVMs{}).ReviewVMRestore(context.Background(), engine.VMRestoreReviewInput{}); !errors.Is(err, engine.ErrVMRestoreHostUnavailable) {
		t.Fatalf("ReviewVMRestore = %v", err)
	}
}

func TestDiagnosticsReportAFailedVMList(t *testing.T) {
	engine.ReachStubVMs(t)
	database := openTestDB(t)
	bundle, err := diagnostics.NewCollector(database, func() diagnostics.RunnerStatus { return diagnostics.RunnerStatus{} }, "test", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if got := bundle.Connectivity.Libvirt; !got.Available || got.Error == "" || got.VMCount != 0 {
		t.Fatalf("libvirt = %+v, want available with the list error", got)
	}
}

func TestRetentionRemovesARestorePointWithAVMCheckpoint(t *testing.T) {
	engine.ReachStubVMs(t)
	database := openTestDB(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "dest", Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := database.CreateJob(db.Job{Name: "files", Enabled: true, StorageDestID: destID, BackupTypeChain: "full",
		RetentionCount: 1, Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]string{"path": source})
	if _, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "files", ItemID: source, Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	runID, err := database.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	oldID, err := database.CreateRestorePoint(db.RestorePoint{JobID: jobID, JobRunID: runID, BackupType: "full",
		StoragePath: "files/old", Metadata: `{"vm_checkpoints":{"vm1":"vault-run-1"}}`})
	if err != nil {
		t.Fatal(err)
	}

	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	runner.New(database, hub, nil).RunJob(jobID)
	points, err := database.ListRestorePoints(jobID)
	if err != nil || len(points) != 1 || points[0].ID == oldID {
		t.Fatalf("restore points = %+v, %v; want only the new one", points, err)
	}
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}
