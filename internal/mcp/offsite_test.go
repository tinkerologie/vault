package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func seedLocalOnlyBackup(t *testing.T, d *db.DB) {
	t.Helper()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "job", Enabled: true, StorageDestID: destID, Schedule: "@daily"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
}

func healthSummaryOverMCP(t *testing.T, call func() string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(call()), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func TestMCPHealthSummaryNoOffsiteCopy(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	seedLocalOnlyBackup(t, d)
	got := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
	if got["no_offsite_copy"] != true {
		t.Fatalf("no_offsite_copy = %v, want true", got["no_offsite_copy"])
	}
	offsite, _ := got["offsite_copy"].(map[string]any)
	if offsite["retained_restore_points"] != float64(1) || offsite["read_only"] != false {
		t.Fatalf("offsite_copy = %v", offsite)
	}
}

func TestMCPHealthSummaryReadOnlyNeverWarnsOffsite(t *testing.T) {
	session, d := setupReadOnlyTest(t)
	ctx := context.Background()
	seedLocalOnlyBackup(t, d)
	got := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
	if got["no_offsite_copy"] != false {
		t.Fatalf("replica no_offsite_copy = %v, want false", got["no_offsite_copy"])
	}
}

func TestMCPStorageOffsiteOverride(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	dir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": dir})
	if r := callToolRaw(t, session, ctx, "create_storage", map[string]any{"name": "usb", "type": "local", "config": string(cfg), "counts_as_offsite": true}); r.IsError {
		t.Fatalf("create: %+v", r.Content)
	}
	dest, err := d.GetStorageDestinationByName(ctx, "usb")
	if err != nil || dest.CountsAsOffsite == nil || !*dest.CountsAsOffsite {
		t.Fatalf("created override = %v (err %v)", dest.CountsAsOffsite, err)
	}
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "counts_as_offsite": false}); r.IsError {
		t.Fatalf("update: %+v", r.Content)
	}
	dest, _ = d.GetStorageDestination(dest.ID)
	if dest.CountsAsOffsite == nil || *dest.CountsAsOffsite {
		t.Fatalf("updated override = %v, want false", dest.CountsAsOffsite)
	}
	// Leaving the field out keeps the override.
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "name": "usb2"}); r.IsError {
		t.Fatalf("rename: %+v", r.Content)
	}
	dest, _ = d.GetStorageDestination(dest.ID)
	if dest.CountsAsOffsite == nil || *dest.CountsAsOffsite {
		t.Fatalf("override after rename = %v, want false", dest.CountsAsOffsite)
	}
}
