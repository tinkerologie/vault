package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
)

func checklistFromSummary(t *testing.T, h *HealthHandler) map[string]any {
	t.Helper()
	cl, ok := healthSummary(t, h)["setup_checklist"].(map[string]any)
	if !ok {
		t.Fatal("health summary has no setup_checklist object")
	}
	return cl
}

func checklistStepStates(t *testing.T, cl map[string]any) map[string]bool {
	t.Helper()
	steps, _ := cl["steps"].([]any)
	out := map[string]bool{}
	for _, s := range steps {
		step := s.(map[string]any)
		out[step["id"].(string)] = step["complete"].(bool)
	}
	return out
}

func TestHealthSummarySetupChecklistTransitions(t *testing.T) {
	d := newTestDB(t)
	h := NewHealthHandler(d)

	cl := checklistFromSummary(t, h)
	if cl["total_steps"] != float64(5) || cl["collapsed"] != false || cl["completed_at"] != nil {
		t.Fatalf("fresh checklist = %v", cl)
	}
	if got := checklistStepStates(t, cl); len(got) != 5 || got["first_clean_backup"] || got["offsite_copy"] || got["alerts"] || !got["recovery_key"] || got["dr_kit"] {
		t.Fatalf("fresh steps = %v", got)
	}

	// Step 1: a finished, successful Backup Run with a Restore Point.
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: `{"path":"/tmp"}`})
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
	// Step 2: an acknowledged external offsite copy.
	if err := d.SetSetting(health.OffsiteAcknowledgedSetting, "true"); err != nil {
		t.Fatal(err)
	}
	// Step 3: an enabled Global Dead Man's Switch.
	if _, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/p"}`}); err != nil {
		t.Fatal(err)
	}
	if got := checklistStepStates(t, checklistFromSummary(t, h)); !got["first_clean_backup"] || !got["offsite_copy"] || !got["alerts"] || got["dr_kit"] {
		t.Fatalf("after steps 1-3 = %v", got)
	}

	// Step 5: a Disaster Recovery Kit export.
	if err := d.SetSetting(db.DRKitExportedAtSetting, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	cl = checklistFromSummary(t, h)
	if cl["all_complete"] != true || cl["collapsed"] != true || cl["completed_steps"] != float64(5) || cl["completed_at"] == nil {
		t.Fatalf("complete checklist = %v", cl)
	}

	// A regression leaves it collapsed.
	if err := d.SetSetting(health.OffsiteAcknowledgedSetting, "false"); err != nil {
		t.Fatal(err)
	}
	cl = checklistFromSummary(t, h)
	if cl["all_complete"] != false || cl["collapsed"] != true || checklistStepStates(t, cl)["offsite_copy"] {
		t.Fatalf("regressed checklist = %v", cl)
	}
}

func TestSettingsSetupChecklistDismissal(t *testing.T) {
	d := newTestDB(t)
	sh := NewSettingsHandler(d, nil)
	hh := NewHealthHandler(d)
	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		sh.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(body)))
		return w
	}

	if w := put(`{"setup_checklist_dismissed":" True "}`); w.Code != http.StatusOK {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body.String())
	}
	if v, _ := d.GetSetting(health.SetupChecklistDismissedSetting, ""); v != "true" {
		t.Fatalf("stored = %q, want canonical true", v)
	}
	if cl := checklistFromSummary(t, hh); cl["dismissed"] != true || cl["collapsed"] != true {
		t.Fatalf("dismissed checklist = %v", cl)
	}

	if w := put(`{"setup_checklist_dismissed":"maybe"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid value: %d, want 400", w.Code)
	}
	if w := put(`{"setup_checklist_dismissed":"false"}`); w.Code != http.StatusOK {
		t.Fatalf("show again: %d", w.Code)
	}
	if cl := checklistFromSummary(t, hh); cl["dismissed"] != false || cl["collapsed"] != false {
		t.Fatalf("shown checklist = %v", cl)
	}
}

func TestSettingsSetupChecklistCompletionIsProtected(t *testing.T) {
	d := newTestDB(t)
	h := NewSettingsHandler(d, nil)
	w := httptest.NewRecorder()
	h.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(`{"setup_checklist_completed_at":"2026-01-01T00:00:00Z"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if v, _ := d.GetSetting(health.SetupChecklistCompletedSetting, ""); v != "" {
		t.Fatalf("protected setting written: %q", v)
	}
}

// The offsite step follows the Destination each Restore Point is stored on
// (#838): a fan-out copy on the offsite Secondary completes it.
func TestHealthSummarySetupChecklistOffsiteStepFanOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		onOffsite bool
	}{
		{"offsite Secondary copy", true},
		{"local Primary copy only", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDB(t)
			fanOutBackup(t, d, tc.onOffsite)
			if got := checklistStepStates(t, checklistFromSummary(t, NewHealthHandler(d))); got["offsite_copy"] != tc.onOffsite {
				t.Fatalf("offsite_copy step = %v, want %v", got["offsite_copy"], tc.onOffsite)
			}
		})
	}
}
