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

// seedFanOutBackup records one Restore Point for a Job fanning out from a
// local Primary to an s3 Secondary (ADR 0014), on the Secondary when onOffsite.
func seedFanOutBackup(t *testing.T, d *db.DB, onOffsite bool) {
	t.Helper()
	local, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := d.CreateStorageDestination(db.StorageDestination{Name: "s3", Type: "s3", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "job", Enabled: true, StorageDestID: local, Schedule: "@daily"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: remote, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	dest := local
	if onOffsite {
		dest = remote
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: dest, BackupType: "full", StoragePath: "/x"}); err != nil {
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

func TestMCPHealthSummaryNoOffsiteCopyFanOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		onOffsite bool
	}{
		{"offsite Secondary copy satisfies the check", true},
		{"local copy only warns", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, d := setupTest(t)
			seedFanOutBackup(t, d, tc.onOffsite)
			got := healthSummaryOverMCP(t, func() string {
				return callTool(t, session, context.Background(), "get_health_summary", map[string]any{})
			})
			if got["no_offsite_copy"] != !tc.onOffsite {
				t.Fatalf("no_offsite_copy = %v, want %v", got["no_offsite_copy"], !tc.onOffsite)
			}
		})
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

	// Passing reset_counts_as_offsite=false leaves the override unchanged.
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "reset_counts_as_offsite": false}); r.IsError {
		t.Fatalf("reset=false: %+v", r.Content)
	}
	dest, _ = d.GetStorageDestination(dest.ID)
	if dest.CountsAsOffsite == nil || *dest.CountsAsOffsite {
		t.Fatalf("override after reset=false = %v, want false", dest.CountsAsOffsite)
	}

	// Passing both counts_as_offsite and reset_counts_as_offsite=true is rejected.
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{
		"id":                      dest.ID,
		"counts_as_offsite":       true,
		"reset_counts_as_offsite": true,
	}); !r.IsError {
		t.Fatalf("expected error when both counts_as_offsite and reset_counts_as_offsite are set, got %+v", r.Content)
	}
	dest, _ = d.GetStorageDestination(dest.ID)
	if dest.CountsAsOffsite == nil || *dest.CountsAsOffsite {
		t.Fatalf("override after rejected conflict = %v, want false", dest.CountsAsOffsite)
	}

	// Set override to true and add a Restore Point so health evaluation sees it as offsite.
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "counts_as_offsite": true}); r.IsError {
		t.Fatalf("set true: %+v", r.Content)
	}
	jobID, err := d.CreateJob(db.Job{Name: "usb-job", Enabled: true, StorageDestID: dest.ID, Schedule: "@daily"})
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
	beforeReset := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
	if beforeReset["no_offsite_copy"] != false {
		t.Fatalf("no_offsite_copy with local promoted to offsite = %v, want false", beforeReset["no_offsite_copy"])
	}

	// Resetting counts_as_offsite clears the override back to the backend default.
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": dest.ID, "reset_counts_as_offsite": true}); r.IsError {
		t.Fatalf("reset: %+v", r.Content)
	}
	dest, _ = d.GetStorageDestination(dest.ID)
	if dest.CountsAsOffsite != nil {
		t.Fatalf("override after reset = %v, want nil", *dest.CountsAsOffsite)
	}

	// MCP storage read reports explicit counts_as_offsite: null.
	getRaw := callTool(t, session, ctx, "get_storage", map[string]any{"id": dest.ID})
	var gotStorage map[string]any
	if err := json.Unmarshal([]byte(getRaw), &gotStorage); err != nil {
		t.Fatalf("decode get_storage: %v", err)
	}
	val, exists := gotStorage["counts_as_offsite"]
	if !exists || val != nil {
		t.Fatalf("get_storage counts_as_offsite = (%v, exists=%v), want (nil, true)", val, exists)
	}

	// Health summary falls back to local backend default (not offsite -> warning active).
	afterReset := healthSummaryOverMCP(t, func() string { return callTool(t, session, ctx, "get_health_summary", map[string]any{}) })
	if afterReset["no_offsite_copy"] != true {
		t.Fatalf("no_offsite_copy after reset to local default = %v, want true", afterReset["no_offsite_copy"])
	}
}
