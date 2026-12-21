package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
)

// create_storage and update_storage set the on-demand health check setting
// (#961); an update that omits it keeps it, and turning it on clears the
// failed status the periodic check left behind.
func TestMCPStorageHealthCheckOnDemand(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	if r := callToolRaw(t, session, ctx, "create_storage", map[string]any{"name": "rtc-nas", "type": "local", "config": string(cfg), "health_check_on_demand": true}); r.IsError {
		t.Fatalf("create: %+v", r.Content)
	}
	dest, err := d.GetStorageDestinationByName(ctx, "rtc-nas")
	if err != nil || !dest.HealthCheckOnDemand {
		t.Fatalf("created on-demand = %v (err %v)", dest.HealthCheckOnDemand, err)
	}

	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "health_check_on_demand": false}); r.IsError {
		t.Fatalf("update off: %+v", r.Content)
	}
	if dest, _ = d.GetStorageDestination(dest.ID); dest.HealthCheckOnDemand {
		t.Fatal("update_storage did not turn the setting off")
	}
	if err := d.UpdateStorageDestinationHealth(dest.ID, "failed", "no route to host"); err != nil {
		t.Fatal(err)
	}

	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "health_check_on_demand": true}); r.IsError {
		t.Fatalf("update on: %+v", r.Content)
	}
	if dest, _ = d.GetStorageDestination(dest.ID); !dest.HealthCheckOnDemand || dest.LastHealthCheckStatus != "" {
		t.Fatalf("after turning on: on-demand=%v status=%q", dest.HealthCheckOnDemand, dest.LastHealthCheckStatus)
	}

	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "name": "rtc-nas-2"}); r.IsError {
		t.Fatalf("rename: %+v", r.Content)
	}
	if dest, _ = d.GetStorageDestination(dest.ID); !dest.HealthCheckOnDemand {
		t.Fatal("an update that omits health_check_on_demand changed it")
	}
}
