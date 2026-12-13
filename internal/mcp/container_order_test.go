package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// TestMCPContainerOrderFields pins the #798 fields on create_job (defaults)
// and update_job (optional overrides; omitted fields keep their value).
func TestMCPContainerOrderFields(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name": "S-order", "type": "local", "config": `{"path":"/tmp/order-test"}`,
	})
	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name": "order", "schedule": "", "storage_dest_id": jsonField[float64](t, storage, "id"),
		"items": []map[string]any{{"item_type": "container", "item_name": "x", "item_id": "1"}},
	})
	jobID := int64(jsonField[float64](t, created, "id"))
	job, _ := database.GetJob(jobID)
	if job.ContainerOrder != db.ContainerOrderUnraid || !job.AutostartDelaysEnabled() {
		t.Fatalf("create_job defaults: order=%q delays=%v", job.ContainerOrder, job.AutostartDelaysEnabled())
	}

	callTool(t, session, ctx, "update_job", map[string]any{
		"id": jobID, "container_order": "custom", "respect_autostart_delays": false, "default_stop_timeout_seconds": 90,
	})
	job, _ = database.GetJob(jobID)
	if job.ContainerOrder != db.ContainerOrderCustom || job.AutostartDelaysEnabled() || job.DefaultStopTimeout() != 90 {
		t.Fatalf("update_job: %+v", job)
	}

	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "name": "renamed"})
	job, _ = database.GetJob(jobID)
	if job.ContainerOrder != db.ContainerOrderCustom || job.DefaultStopTimeout() != 90 {
		t.Fatalf("omitted fields changed: %+v", job)
	}

	if r := callToolRaw(t, session, ctx, "update_job", map[string]any{"id": jobID, "default_stop_timeout_seconds": 601}); !r.IsError {
		t.Fatal("update_job accepted a stop timeout above 600 s")
	}

	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "snapshot_resume": true})
	if job, _ = database.GetJob(jobID); !job.SnapshotResumeEnabled() {
		t.Fatal("update_job did not turn Snapshot-and-Resume on")
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "name": "renamed again"})
	if job, _ = database.GetJob(jobID); !job.SnapshotResumeEnabled() {
		t.Fatal("omitting snapshot_resume switched it off")
	}
}
