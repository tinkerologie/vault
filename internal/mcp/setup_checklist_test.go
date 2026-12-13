package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
)

func completeChecklist(t *testing.T, d *db.DB) {
	t.Helper()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "s3", Type: "s3", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "job", Enabled: true, StorageDestID: destID, Schedule: "@daily"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateJobRun(db.JobRun{ID: runID, Status: "success"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateNotificationChannel(db.NotificationChannel{Name: "ntfy", Type: "ntfy", Enabled: true, Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting(db.DRKitExportedAtSetting, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

func TestMCPHealthSummarySetupChecklist(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	get := func() map[string]any {
		got := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
		cl, ok := got["setup_checklist"].(map[string]any)
		if !ok {
			t.Fatalf("setup_checklist missing: %v", got)
		}
		return cl
	}

	cl := get()
	steps, _ := cl["steps"].([]any)
	if len(steps) != 5 || cl["collapsed"] != false || cl["completed_steps"] != float64(1) {
		t.Fatalf("fresh checklist = %v", cl)
	}
	if first := steps[0].(map[string]any); first["id"] != "first_clean_backup" || first["href"] != "/jobs" {
		t.Fatalf("first step = %v", first)
	}

	completeChecklist(t, d)
	cl = get()
	if cl["all_complete"] != true || cl["collapsed"] != true || cl["completed_at"] == nil {
		t.Fatalf("complete checklist = %v", cl)
	}
	if v, _ := d.GetSetting(health.SetupChecklistCompletedSetting, ""); v == "" {
		t.Fatal("completion was not persisted")
	}
}

func TestMCPHealthSummaryReadOnlyDoesNotPersistChecklist(t *testing.T) {
	session, d := setupReadOnlyTest(t)
	ctx := context.Background()
	completeChecklist(t, d)
	got := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
	cl, _ := got["setup_checklist"].(map[string]any)
	if cl["all_complete"] != true || cl["completed_at"] != nil {
		t.Fatalf("replica checklist = %v", cl)
	}
	if v, _ := d.GetSetting(health.SetupChecklistCompletedSetting, ""); v != "" {
		t.Fatalf("replica persisted completion: %q", v)
	}
}
