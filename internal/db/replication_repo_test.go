package db

import (
	"errors"
	"testing"
)

func TestReplicationSourceCRUD(t *testing.T) {
	database := setupTestDB(t)

	// Create a storage destination for the replication source to target.
	destID, err := database.CreateStorageDestination(StorageDestination{
		Name:   "repl-target",
		Type:   "local",
		Config: `{"path":"/tmp/repl"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination() error = %v", err)
	}

	src := ReplicationSource{
		Name:          "prod-server",
		URL:           "http://192.168.1.10:24085",
		StorageDestID: destID,
		Schedule:      "0 */6 * * *",
		Enabled:       true,
	}

	// Create
	id, err := database.CreateReplicationSource(src)
	if err != nil {
		t.Fatalf("CreateReplicationSource() error = %v", err)
	}
	if id == 0 {
		t.Fatal("expected non-zero ID")
	}

	// Get
	got, err := database.GetReplicationSource(id)
	if err != nil {
		t.Fatalf("GetReplicationSource() error = %v", err)
	}
	if got.Name != "prod-server" {
		t.Errorf("Name = %q, want %q", got.Name, "prod-server")
	}
	if got.URL != "http://192.168.1.10:24085" {
		t.Errorf("URL = %q, want %q", got.URL, "http://192.168.1.10:24085")
	}
	if got.StorageDestID != destID {
		t.Errorf("StorageDestID = %d, want %d", got.StorageDestID, destID)
	}
	if got.Schedule != "0 */6 * * *" {
		t.Errorf("Schedule = %q, want %q", got.Schedule, "0 */6 * * *")
	}
	if !got.Enabled {
		t.Error("Enabled = false, want true")
	}

	// List
	sources, err := database.ListReplicationSources()
	if err != nil {
		t.Fatalf("ListReplicationSources() error = %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("len(sources) = %d, want 1", len(sources))
	}

	// getSource re-reads the row and fails the test on error, so a query
	// failure can't be masked by assertions passing against a zero-value struct.
	getSource := func(t *testing.T) ReplicationSource {
		t.Helper()
		src, err := database.GetReplicationSource(id)
		if err != nil {
			t.Fatalf("GetReplicationSource() error = %v", err)
		}
		return src
	}

	// Update
	got.Name = "prod-server-v2"
	got.Schedule = "0 */12 * * *"
	if err := database.UpdateReplicationSource(got); err != nil {
		t.Fatalf("UpdateReplicationSource() error = %v", err)
	}
	updated := getSource(t)
	if updated.Name != "prod-server-v2" {
		t.Errorf("Name after update = %q, want %q", updated.Name, "prod-server-v2")
	}

	// Update sync status
	if err := database.UpdateReplicationSyncStatus(id, "success", ""); err != nil {
		t.Fatalf("UpdateReplicationSyncStatus() error = %v", err)
	}
	synced := getSource(t)
	if synced.LastSyncStatus != "success" {
		t.Errorf("LastSyncStatus = %q, want %q", synced.LastSyncStatus, "success")
	}
	if synced.LastSyncAt == nil {
		t.Error("LastSyncAt should not be nil after sync")
	}

	// #287: a completed sync persists per-item counters, resets them on the
	// next running/failed state, and only advances last_sync_success_at on a
	// full success. Grouped in a subtest since it exercises the sync-summary
	// state transitions rather than plain CRUD.
	t.Run("last-sync summary persistence", func(t *testing.T) {
		if err := database.UpdateReplicationSyncResult(id, "success", "", 3, 0, 12, 1024); err != nil {
			t.Fatalf("UpdateReplicationSyncResult() error = %v", err)
		}
		withCounts := getSource(t)
		if withCounts.LastSyncJobsSynced != 3 || withCounts.LastSyncJobsFailed != 0 || withCounts.LastSyncRestorePoints != 12 || withCounts.LastSyncBytes != 1024 {
			t.Errorf("counters = %d/%d/%d/%d, want 3/0/12/1024",
				withCounts.LastSyncJobsSynced, withCounts.LastSyncJobsFailed, withCounts.LastSyncRestorePoints, withCounts.LastSyncBytes)
		}
		if withCounts.LastSyncSuccessAt == nil {
			t.Fatal("LastSyncSuccessAt should be set after a successful sync")
		}

		// A subsequent running status resets the counters but preserves the
		// last successful timestamp.
		successBeforeRunning := *withCounts.LastSyncSuccessAt
		if err := database.UpdateReplicationSyncStatus(id, "running", ""); err != nil {
			t.Fatalf("UpdateReplicationSyncStatus(running) error = %v", err)
		}
		running := getSource(t)
		if running.LastSyncJobsSynced != 0 || running.LastSyncRestorePoints != 0 || running.LastSyncBytes != 0 {
			t.Errorf("counters after running = %d/%d/%d, want all 0",
				running.LastSyncJobsSynced, running.LastSyncRestorePoints, running.LastSyncBytes)
		}
		if running.LastSyncSuccessAt == nil || !running.LastSyncSuccessAt.Equal(successBeforeRunning) {
			t.Error("LastSyncSuccessAt should survive a later running state unchanged")
		}

		// A failed completion records its failure count but does not advance
		// last_sync_success_at.
		prevSuccess := *running.LastSyncSuccessAt
		if err := database.UpdateReplicationSyncResult(id, "failed", "boom", 0, 2, 0, 0); err != nil {
			t.Fatalf("UpdateReplicationSyncResult(failed) error = %v", err)
		}
		failed := getSource(t)
		if failed.LastSyncJobsFailed != 2 {
			t.Errorf("LastSyncJobsFailed = %d, want 2", failed.LastSyncJobsFailed)
		}
		if failed.LastSyncSuccessAt == nil || !failed.LastSyncSuccessAt.Equal(prevSuccess) {
			t.Errorf("LastSyncSuccessAt should not change on a failed sync")
		}
	})

	// Delete
	if err := database.DeleteReplicationSource(id); err != nil {
		t.Fatalf("DeleteReplicationSource() error = %v", err)
	}
	_, err = database.GetReplicationSource(id)
	if err != ErrNotFound {
		t.Errorf("GetReplicationSource after delete: got err=%v, want ErrNotFound", err)
	}
}

func TestReplicationSourceTypeAndConfig(t *testing.T) {
	database := setupTestDB(t)

	// Create a replication target with config.
	src := ReplicationSource{
		Name:    "remote-backup",
		Type:    "remote_vault",
		URL:     "http://10.0.0.2:24085",
		Config:  `{"api_key":"secret123"}`,
		Enabled: true,
	}

	id, err := database.CreateReplicationSource(src)
	if err != nil {
		t.Fatalf("CreateReplicationSource() error = %v", err)
	}

	got, err := database.GetReplicationSource(id)
	if err != nil {
		t.Fatalf("GetReplicationSource() error = %v", err)
	}
	if got.Type != "remote_vault" {
		t.Errorf("Type = %q, want %q", got.Type, "remote_vault")
	}
	if got.Config != `{"api_key":"secret123"}` {
		t.Errorf("Config = %q, want json", got.Config)
	}

	// Verify defaults for existing remote_vault records (no type set).
	rvSrc := ReplicationSource{
		Name:    "remote-vault",
		URL:     "http://10.0.0.1:24085",
		Enabled: true,
	}
	rvID, err := database.CreateReplicationSource(rvSrc)
	if err != nil {
		t.Fatalf("CreateReplicationSource() error = %v", err)
	}
	rvGot, err := database.GetReplicationSource(rvID)
	if err != nil {
		t.Fatalf("GetReplicationSource() error = %v", err)
	}
	if rvGot.Type != "remote_vault" {
		t.Errorf("default Type = %q, want %q", rvGot.Type, "remote_vault")
	}
	if rvGot.Config != "{}" {
		t.Errorf("default Config = %q, want %q", rvGot.Config, "{}")
	}

	// List and verify types.
	all, err := database.ListReplicationSources()
	if err != nil {
		t.Fatalf("ListReplicationSources() error = %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("len(sources) = %d, want 2", len(all))
	}

	// Update type/config.
	got.Config = `{"refresh_token":"new","folder_id":"xyz"}`
	if err := database.UpdateReplicationSource(got); err != nil {
		t.Fatalf("UpdateReplicationSource() error = %v", err)
	}
	updated, _ := database.GetReplicationSource(id)
	if updated.Config != `{"refresh_token":"new","folder_id":"xyz"}` {
		t.Errorf("Config after update = %q", updated.Config)
	}
}

func TestReplicatedJobs(t *testing.T) {
	database := setupTestDB(t)

	// Create storage destination.
	destID, err := database.CreateStorageDestination(StorageDestination{
		Name:   "repl-storage",
		Type:   "local",
		Config: `{"path":"/tmp/repl"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination() error = %v", err)
	}

	// Create replication source.
	srcID, err := database.CreateReplicationSource(ReplicationSource{
		Name:          "remote-vault",
		URL:           "http://10.0.0.1:24085",
		StorageDestID: destID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateReplicationSource() error = %v", err)
	}

	// Create a replicated job.
	jobID, err := database.CreateReplicatedJob(Job{
		Name:            "[remote-vault] Web Server",
		Description:     "Replicated from remote-vault",
		Enabled:         false,
		BackupTypeChain: "full",
		Compression:     "zstd",
		Encryption:      "none",
		ContainerMode:   "one_by_one",
		VMMode:          "snapshot",
		NotifyOn:        "failure",
		StorageDestID:   destID,
		SourceID:        srcID,
	})
	if err != nil {
		t.Fatalf("CreateReplicatedJob() error = %v", err)
	}

	// List replicated jobs for this source.
	jobs, err := database.ListReplicatedJobs(srcID)
	if err != nil {
		t.Fatalf("ListReplicatedJobs() error = %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("len(jobs) = %d, want 1", len(jobs))
	}
	if jobs[0].SourceID != srcID {
		t.Errorf("SourceID = %d, want %d", jobs[0].SourceID, srcID)
	}
	if jobs[0].ID != jobID {
		t.Errorf("ID = %d, want %d", jobs[0].ID, jobID)
	}

	// Verify GetJob also returns source_id.
	got, err := database.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if got.SourceID != srcID {
		t.Errorf("GetJob().SourceID = %d, want %d", got.SourceID, srcID)
	}

	// Its Jobs go with the source, and a sync that still runs cannot add one.
	if err := database.DeleteReplicationSource(srcID); err != nil {
		t.Fatalf("DeleteReplicationSource() error = %v", err)
	}
	if _, err := database.CreateReplicatedJob(Job{Name: "late", SourceID: srcID}); !errors.Is(err, ErrNotFound) {
		t.Errorf("CreateReplicatedJob() after the delete = %v, want ErrNotFound", err)
	}
	remaining, _ := database.ListReplicatedJobs(srcID)
	if len(remaining) != 0 {
		t.Errorf("len(remaining) = %d after delete, want 0", len(remaining))
	}
}
