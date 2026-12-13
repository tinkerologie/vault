package mcpserver

import (
	"context"
	"testing"
	"time"
)

// TestMCPAutoUpdateContainers pins update_job's auto_update_containers
// (#801): off on create, set when sent, kept when omitted.
func TestMCPAutoUpdateContainers(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name": "S-upd", "type": "local", "config": `{"path":"/tmp/upd-test"}`,
	})
	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name": "upd", "schedule": "", "storage_dest_id": jsonField[float64](t, storage, "id"),
		"items": []map[string]any{{"item_type": "container", "item_name": "x", "item_id": "1"}},
	})
	jobID := int64(jsonField[float64](t, created, "id"))
	if job, _ := database.GetJob(jobID); job.AutoUpdateContainersEnabled() {
		t.Fatal("create_job turned auto-update on")
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "auto_update_containers": true})
	if job, _ := database.GetJob(jobID); !job.AutoUpdateContainersEnabled() {
		t.Fatal("update_job did not turn auto-update on")
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "name": "renamed"})
	if job, _ := database.GetJob(jobID); !job.AutoUpdateContainersEnabled() {
		t.Fatal("omitting auto_update_containers switched it off")
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "auto_update_observe_seconds": 90})
	if job, _ := database.GetJob(jobID); job.AutoUpdateObserveSeconds != 90 {
		t.Fatalf("observe = %d, want 90", job.AutoUpdateObserveSeconds)
	}
}
