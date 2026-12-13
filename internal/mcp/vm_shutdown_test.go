package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// TestMCPVMShutdownFields pins the #836 fields: create_job defaults, and
// update_job overrides with omitted fields keeping their value.
func TestMCPVMShutdownFields(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name": "S-vm", "type": "local", "config": `{"path":"/tmp/vm-shutdown-test"}`,
	})
	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name": "vms", "schedule": "", "storage_dest_id": jsonField[float64](t, storage, "id"),
		"items": []map[string]any{{"item_type": "vm", "item_name": "win11", "item_id": "win11"}},
	})
	jobID := int64(jsonField[float64](t, created, "id"))
	job, _ := database.GetJob(jobID)
	if job.VMShutdownTimeoutSeconds != 300 || job.VMShutdownFailurePolicy != db.VMShutdownPolicyForce {
		t.Fatalf("create_job defaults: %d %q", job.VMShutdownTimeoutSeconds, job.VMShutdownFailurePolicy)
	}

	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "vm_shutdown_timeout_seconds": 120, "vm_shutdown_failure_policy": "abort"})
	job, _ = database.GetJob(jobID)
	if job.VMShutdownTimeoutSeconds != 120 || job.VMShutdownFailurePolicy != db.VMShutdownPolicyAbort {
		t.Fatalf("update_job: %d %q", job.VMShutdownTimeoutSeconds, job.VMShutdownFailurePolicy)
	}

	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "name": "renamed"})
	job, _ = database.GetJob(jobID)
	if job.VMShutdownTimeoutSeconds != 120 || job.VMShutdownFailurePolicy != db.VMShutdownPolicyAbort {
		t.Fatalf("omitted fields changed: %d %q", job.VMShutdownTimeoutSeconds, job.VMShutdownFailurePolicy)
	}

	for _, bad := range []map[string]any{
		{"id": jobID, "vm_shutdown_timeout_seconds": 0},
		{"id": jobID, "vm_shutdown_timeout_seconds": 3601},
		{"id": jobID, "vm_shutdown_failure_policy": "reboot"},
	} {
		if r := callToolRaw(t, session, ctx, "update_job", bad); !r.IsError {
			t.Fatalf("update_job accepted %v", bad)
		}
	}
}
