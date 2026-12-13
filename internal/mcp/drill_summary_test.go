package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/db"
)

// seedDrilledItem records a DB-backed Backup Item and a passed Restore
// Drill of it.
func seedDrilledItem(t *testing.T, d *db.DB, at time.Time) {
	t.Helper()
	ctx := context.Background()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "dbs", StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success"})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex"}); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordDBDumpSample(db.DBDumpSample{JobID: jobID, RunID: runID, ItemName: "plex", Kind: "sqlite", UncompressedBytes: 10}); err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: jobID, Trigger: db.DrillTriggerScheduled, Status: db.DrillStatusRunning, StartedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, db.RestoreDrillItem{DrillRunID: id, ItemName: "plex", DBEngine: "sqlite", Status: db.DrillItemPassed}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, id, db.DrillStatusPassed, "1 of 1 passed", db.RestoreDrillCounts{Total: 1, Passed: 1}, at, time.Second); err != nil {
		t.Fatal(err)
	}
}

// get_health_summary and GET /health/summary report the same drill counts
// and Setup Readiness Checklist step 6 (#795).
func TestMCPHealthSummaryDrillParity(t *testing.T) {
	session, d := setupTest(t)
	at := time.Date(2026, 12, 12, 5, 0, 0, 0, time.UTC)
	seedDrilledItem(t, d, at)

	overMCP := healthSummaryOverMCP(t, func() string {
		return callTool(t, session, context.Background(), "get_health_summary", map[string]any{})
	})
	w := httptest.NewRecorder()
	handlers.NewHealthHandler(d).Summary(w, httptest.NewRequest(http.MethodGet, "/api/v1/health/summary", nil))
	var overREST map[string]any
	if err := json.NewDecoder(w.Body).Decode(&overREST); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"drills_passing", "drills_failing", "last_drill_at"} {
		if overMCP[key] != overREST[key] {
			t.Errorf("%s: MCP %v, REST %v", key, overMCP[key], overREST[key])
		}
	}
	if overMCP["drills_passing"] != float64(1) || overMCP["drills_failing"] != float64(0) || overMCP["last_drill_at"] != "2026-12-12T05:00:00Z" {
		t.Fatalf("drill fields = %v %v %v", overMCP["drills_passing"], overMCP["drills_failing"], overMCP["last_drill_at"])
	}
	cl := overMCP["setup_checklist"].(map[string]any)
	steps := cl["steps"].([]any)
	last := steps[len(steps)-1].(map[string]any)
	if len(steps) != 6 || last["id"] != "first_restore_drill" || last["complete"] != true {
		t.Fatalf("steps = %v", steps)
	}
}

// update_job sets, keeps and clears drill_schedule, and rejects a bad cron.
func TestMCPUpdateJobDrillSchedule(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name": "S-drill", "type": "local", "config": `{"path":"/tmp/drill-test"}`,
	})
	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name": "drills", "schedule": "", "storage_dest_id": jsonField[float64](t, storage, "id"),
		"items": []map[string]any{{"item_type": "container", "item_name": "x", "item_id": "1"}},
	})
	jobID := int64(jsonField[float64](t, created, "id"))

	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "drill_schedule": "0 5 * * 0"})
	if job, _ := database.GetJob(jobID); job.DrillSchedule != "0 5 * * 0" {
		t.Fatalf("set: %q", job.DrillSchedule)
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "name": "renamed"})
	if job, _ := database.GetJob(jobID); job.DrillSchedule != "0 5 * * 0" {
		t.Fatalf("kept: %q", job.DrillSchedule)
	}
	if r := callToolRaw(t, session, ctx, "update_job", map[string]any{"id": jobID, "drill_schedule": "weekly-ish"}); !r.IsError {
		t.Fatal("accepted an invalid drill schedule")
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "drill_schedule": ""})
	if job, _ := database.GetJob(jobID); job.DrillSchedule != "" {
		t.Fatalf("cleared: %q", job.DrillSchedule)
	}
}
