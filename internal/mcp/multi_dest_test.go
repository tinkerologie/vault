package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
)

func TestMCPSecondaryDestinationsAndDeleteStorage(t *testing.T) {
	session, database := setupTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	primID, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "mcp-prim", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	secID, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "mcp-sec", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	sec2ID, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "mcp-sec-2", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create job with secondary_destinations via MCP.
	createdRaw := callTool(t, session, ctx, "create_job", map[string]any{
		"name":            "mcp-multi",
		"schedule":        "0 3 * * *",
		"storage_dest_id": primID,
		"secondary_destinations": []map[string]any{
			{"storage_dest_id": secID, "inherit_retention": false, "retention_count": 2},
		},
		"items": []map[string]any{},
	})
	var created map[string]any
	if err := json.Unmarshal([]byte(createdRaw), &created); err != nil {
		t.Fatalf("unmarshal create_job response %q: %v", createdRaw, err)
	}
	jobID := int64(created["id"].(float64))

	got, err := database.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.SecondaryDestinations) != 1 || got.SecondaryDestinations[0].StorageDestID != secID || got.SecondaryDestinations[0].RetentionCount != 2 {
		t.Fatalf("MCP create_job secondary destinations = %+v", got.SecondaryDestinations)
	}

	// Update job omitting secondary_destinations preserves existing.
	callTool(t, session, ctx, "update_job", map[string]any{
		"id":          jobID,
		"description": "kept secondaries",
	})
	if j, _ := database.GetJob(jobID); len(j.SecondaryDestinations) != 1 {
		t.Fatalf("update_job omitting secondary_destinations lost them: %+v", j.SecondaryDestinations)
	}

	// Update job replacing secondary_destinations.
	callTool(t, session, ctx, "update_job", map[string]any{
		"id": jobID,
		"secondary_destinations": []map[string]any{
			{"storage_dest_id": secID, "inherit_retention": true},
			{"storage_dest_id": sec2ID, "inherit_retention": false, "keep_daily": 7},
		},
	})
	if j, _ := database.GetJob(jobID); len(j.SecondaryDestinations) != 2 || j.SecondaryDestinations[1].KeepDaily != 7 {
		t.Fatalf("update_job replacing secondary_destinations failed: %+v", j.SecondaryDestinations)
	}

	// delete_storage on secondary-only destination detaches without disabling job.
	delRaw := callTool(t, session, ctx, "delete_storage", map[string]any{"id": secID})
	var delRes map[string]any
	if err := json.Unmarshal([]byte(delRaw), &delRes); err != nil {
		t.Fatalf("unmarshal delete_storage response %q: %v", delRaw, err)
	}
	if delRes["detached_jobs"] != float64(1) {
		t.Fatalf("expected detached_jobs=1, got %+v", delRes)
	}
	if j, _ := database.GetJob(jobID); !j.Enabled || len(j.SecondaryDestinations) != 1 || j.SecondaryDestinations[0].StorageDestID != sec2ID {
		t.Fatalf("job after MCP secondary delete: enabled=%v sec=%+v", j.Enabled, j.SecondaryDestinations)
	}

	// Update job with explicit empty list clears remaining secondaries.
	callTool(t, session, ctx, "update_job", map[string]any{
		"id":                     jobID,
		"secondary_destinations": []map[string]any{},
	})
	if j, _ := database.GetJob(jobID); len(j.SecondaryDestinations) != 0 {
		t.Fatalf("expected empty secondaries after explicit [], got %+v", j.SecondaryDestinations)
	}

	// delete_storage on primary destination still refuses!
	errRes := callToolRaw(t, session, ctx, "delete_storage", map[string]any{"id": primID})
	if !errRes.IsError {
		t.Fatalf("expected delete_storage on primary destination to fail, got %+v", errRes)
	}

	// delete_storage refuses a Destination no Job targets while it still
	// holds Restore Points (#857).
	runID, err := database.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: sec2ID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
	if res := callToolRaw(t, session, ctx, "delete_storage", map[string]any{"id": sec2ID}); !res.IsError {
		t.Fatalf("expected delete_storage on a Destination holding Restore Points to fail, got %+v", res)
	}
	if _, err := database.GetStorageDestination(sec2ID); err != nil {
		t.Fatalf("refused delete removed the destination: %v", err)
	}
}

func TestMCPDeleteStorageReportsRestorePointCountError(t *testing.T) {
	session, database := setupTest(t)
	ctx := context.Background()
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "unused", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if res := callToolRaw(t, session, ctx, "delete_storage", map[string]any{"id": destID}); !res.IsError {
		t.Fatalf("expected delete_storage to fail when Restore Points cannot be counted, got %+v", res)
	}
}

// delete_storage refuses a Destination that a Backup Run, import or sync
// holds (ADR 0006), so nothing records a Restore Point on it as it goes away
// (#857, Greptile review of #962).
func TestMCPDeleteStorageRefusesHeldDestination(t *testing.T) {
	session, database := setupTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "mcp-held", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	release := maintlock.HoldDestination(database, id)
	res := callToolRaw(t, session, ctx, "delete_storage", map[string]any{"id": id})
	release()
	if !res.IsError {
		t.Fatalf("delete_storage on a held Destination succeeded: %+v", res)
	}
	if _, err := database.GetStorageDestination(id); err != nil {
		t.Fatalf("held Destination was deleted: %v", err)
	}
	// Once released, the delete goes through.
	callTool(t, session, ctx, "delete_storage", map[string]any{"id": id})
	if _, err := database.GetStorageDestination(id); err == nil {
		t.Fatal("Destination still exists after the hold was released")
	}
}
