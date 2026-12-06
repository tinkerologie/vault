package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
)

func newValidationTestRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *db.DB, *int) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	svc := migration.NewService(database, opts...)
	migHandler := NewMigrationHandler(svc)
	hookCalls := 0
	migHandler.SetConfigChangeHook(func() { hookCalls++ })

	intake := jobintake.New(database, nil, nil, nil, nil)
	jobH := NewJobHandler(database, nil, nil, intake)

	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Post("/sessions/discover", migHandler.Discover)
		r.Get("/sessions/{id}", migHandler.GetSession)
		r.Post("/sessions/{id}/reconstruct", migHandler.Reconstruct)
		r.Post("/sessions/{id}/reviews/{reviewId}", migHandler.ResolveReview)
		r.Post("/sessions/{id}/schedules/{scheduleKey}/validate", migHandler.ValidateSchedule)
		r.Post("/sessions/{id}/schedules/{scheduleKey}/unlock", migHandler.UnlockSchedule)
	})
	r.Route("/api/v1/jobs", func(r chi.Router) {
		r.Put("/{id}", jobH.Update)
	})
	return r, database, &hookCalls
}

func TestMigrationValidationHandler_ValidateUnlockAndJobEditFlow(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "legacy-backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"settingsVersion":       3,
		"destination":           backupDir,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   3,
		"backupFrequencyMinute": 0,
		"compression":           "yesMulticore",
		"containerOrder":        []string{"mosquitto"},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	reloaded := 0
	r, database, hookCalls := newValidationTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{{Name: "mosquitto", ID: "cid-1", Image: "mosquitto", State: "running"}},
		}),
		migration.WithScheduleReloader(func() error {
			reloaded++
			return nil
		}),
	)

	// 1. Discover & Reconstruct.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: %d %s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	_ = json.Unmarshal(w.Body.Bytes(), &sess)

	reconBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Production",
				DestinationName:   "Vault Production Dest",
				DestinationPath:   filepath.Join(root, "vault-prod"),
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(reconBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("reconstruct: %d %s", w.Code, w.Body.String())
	}
	var recon migration.ReconstructResult
	_ = json.Unmarshal(w.Body.Bytes(), &recon)
	prodJobID := recon.Schedules[0].ProductionJobID

	validateURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/schedules/main/validate", sess.ID)
	unlockURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/schedules/main/unlock", sess.ID)

	// 2. Attempting unlock before validation -> 409 Conflict with structured unmet_gates.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, unlockURL, bytes.NewBufferString(`{"enable_schedule":true}`)))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 before validation, got %d %s", w.Code, w.Body.String())
	}
	var blockedBody struct {
		Error       string                     `json:"error"`
		ScheduleKey string                     `json:"schedule_key"`
		UnmetGates  []migration.ValidationGate `json:"unmet_gates"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &blockedBody); err != nil || len(blockedBody.UnmetGates) == 0 {
		t.Fatalf("expected structured unmet_gates payload, got %s", w.Body.String())
	}

	// Ordinary PUT /api/v1/jobs/{id} with enabled=true is also refused (409).
	prodJob, err := database.GetJob(prodJobID)
	if err != nil {
		t.Fatal(err)
	}
	prodJob.Enabled = true
	jobBody, _ := json.Marshal(prodJob)
	jobURL := fmt.Sprintf("/api/v1/jobs/%d", prodJobID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(jobBody)))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on PUT /jobs/{id} while locked, got %d %s", w.Code, w.Body.String())
	}

	// 3. Record fresh verified backup + isolated restore drill + app-health confirmation.
	now := time.Now().UTC().Add(5 * time.Second)
	completed := now.Add(2 * time.Second)
	backupRunID, err := database.CreateJobRun(db.JobRun{
		JobID:       prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "backup",
		StartedAt:   now,
		CompletedAt: &completed,
		ItemsTotal:  1,
		ItemsDone:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ? WHERE id = ?`, now, completed, backupRunID)
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    backupRunID,
		JobID:       prodJobID,
		BackupType:  "full",
		StoragePath: "AppData_Production/2026-12-06_03-00-00",
		Metadata:    `{"item_sizes":{"mosquitto":512},"verified":true}`,
		SizeBytes:   512,
	})
	if err != nil || rpID == 0 {
		t.Fatalf("CreateRestorePoint: %v", err)
	}

	restoreStart := now.Add(5 * time.Second)
	restoreEnd := restoreStart.Add(2 * time.Second)
	restoreLog, _ := json.Marshal([]map[string]any{{"name": "mosquitto", "type": "container", "status": "ok"}})
	restoreRunID, err := database.CreateJobRun(db.JobRun{
		JobID:       prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "restore",
		StartedAt:   restoreStart,
		CompletedAt: &restoreEnd,
		ItemsTotal:  1,
		ItemsDone:   1,
		Log:         string(restoreLog),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ?, log = ? WHERE id = ?`, restoreStart, restoreEnd, string(restoreLog), restoreRunID)
	drillDetails, _ := json.Marshal(map[string]any{
		"restore_point_id":    rpID,
		"restore_destination": filepath.Join(root, "restore-drill"),
		"isolated_drill":      true,
		"items_list":          []string{"mosquitto"},
	})
	_, _ = database.AppendRunLog(context.Background(), db.RunLogEntry{
		RunID:   restoreRunID,
		Level:   "info",
		Message: "Run details",
		Data:    string(drillDetails),
	})

	checklist := migration.DefaultAppHealthChecklist()
	for i := range checklist {
		checklist[i].Checked = true
	}
	confirm := true
	valPayload, _ := json.Marshal(migration.ValidateScheduleRequest{
		BackupRunID:  &backupRunID,
		RestoreRunID: &restoreRunID,
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: filepath.Join(root, "restore-drill"),
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: checklist,
		ConfirmAppHealth:   &confirm,
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, validateURL, bytes.NewReader(valPayload)))
	if w.Code != http.StatusOK {
		t.Fatalf("validate: got %d %s", w.Code, w.Body.String())
	}
	var valRes migration.ValidateScheduleResult
	if err := json.Unmarshal(w.Body.Bytes(), &valRes); err != nil {
		t.Fatal(err)
	}
	if !valRes.Validation.CanUnlock {
		t.Fatalf("expected CanUnlock=true, unmet=%+v", valRes.Validation.UnmetGates)
	}

	// 4. Unlock (without enabling yet) so we can verify ordinary PUT /api/v1/jobs/{id} now succeeds!
	reloadedBefore := reloaded
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, unlockURL, bytes.NewBufferString(`{"enable_schedule":false}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unlock: got %d %s", w.Code, w.Body.String())
	}
	var unlockRes migration.UnlockScheduleResult
	if err := json.Unmarshal(w.Body.Bytes(), &unlockRes); err != nil {
		t.Fatal(err)
	}
	if unlockRes.ScheduleLocked || unlockRes.ScheduleEnabled {
		t.Fatalf("expected locked=false enabled=false, got %+v", unlockRes)
	}
	if reloaded != reloadedBefore+1 {
		t.Fatalf("expected schedReload called once on unlock, before=%d after=%d", reloadedBefore, reloaded)
	}

	// 5. Ordinary PUT /api/v1/jobs/{id} can now enable the unlocked Production Job!
	prodJob, _ = database.GetJob(prodJobID)
	prodJob.Enabled = true
	jobBody, _ = json.Marshal(prodJob)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(jobBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK enabling unlocked job via PUT, got %d %s", w.Code, w.Body.String())
	}
	if *hookCalls < 4 {
		t.Fatalf("expected configChangeHook called on mutations, got %d", *hookCalls)
	}

	// 6. Error status coverage (bad IDs, bad JSON, 404).
	cases := []struct {
		url  string
		body string
		want int
	}{
		{"/api/v1/migrations/appdata/sessions/abc/schedules/main/validate", `{}`, http.StatusBadRequest},
		{validateURL, `{bad`, http.StatusBadRequest},
		{"/api/v1/migrations/appdata/sessions/99999/schedules/main/validate", `{}`, http.StatusNotFound},
		{"/api/v1/migrations/appdata/sessions/abc/schedules/main/unlock", `{}`, http.StatusBadRequest},
		{unlockURL, `{bad`, http.StatusBadRequest},
		{"/api/v1/migrations/appdata/sessions/99999/schedules/main/unlock", `{}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.url, bytes.NewBufferString(tc.body)))
		if w.Code != tc.want {
			t.Errorf("POST %s body=%s: got %d, want %d (resp=%s)", tc.url, tc.body, w.Code, tc.want, w.Body.String())
		}
	}
}
