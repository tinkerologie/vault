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
	"github.com/tinkerologie/vault/internal/migration"
)

func newCutoverTestRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *db.DB, *int) {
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

	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Post("/sessions/discover", migHandler.Discover)
		r.Get("/sessions/{id}", migHandler.GetSession)
		r.Post("/sessions/{id}/reconstruct", migHandler.Reconstruct)
		r.Post("/sessions/{id}/reviews/{reviewId}", migHandler.ResolveReview)
		r.Post("/sessions/{id}/schedules/{scheduleKey}/validate", migHandler.ValidateSchedule)
		r.Get("/sessions/{id}/cutover", migHandler.GetCutover)
		r.Post("/sessions/{id}/complete", migHandler.CompleteSession)
	})
	return r, database, &hookCalls
}

func TestMigrationCutoverHandler_GetAndCompleteFlow(t *testing.T) {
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

	r, database, hookCalls := newCutoverTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{{Name: "mosquitto", ID: "cid-1", Image: "mosquitto", State: "running"}},
		}),
	)

	// Invalid IDs & malformed JSON.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions/abc/cutover", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id cutover: want 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/abc/complete", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id complete: want 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions/9999/cutover", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing session cutover: want 404, got %d", w.Code)
	}

	// Discover + Reconstruct.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: %d %s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	_ = json.Unmarshal(w.Body.Bytes(), &sess)

	cutoverURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/cutover", sess.ID)
	completeURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/complete", sess.ID)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, bytes.NewBufferString(`{not-json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed json complete: want 400, got %d", w.Code)
	}

	// Reconstruct Production Job.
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

	// GET cutover before validation -> 200 with ready_for_cutover=false and unmet_gates.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, cutoverURL, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cutover get: %d %s", w.Code, w.Body.String())
	}
	var summary migration.CutoverSummary
	_ = json.Unmarshal(w.Body.Bytes(), &summary)
	if summary.ReadyForCutover || len(summary.UnmetGates) == 0 {
		t.Fatalf("expected unmet gates before validation, got %+v", summary)
	}

	// POST complete before ready -> 409 Conflict with unmet_gates.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, bytes.NewBufferString(`{"confirmed":true}`)))
	if w.Code != http.StatusConflict {
		t.Fatalf("complete before ready: want 409, got %d %s", w.Code, w.Body.String())
	}
	var conflictBody map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &conflictBody)
	if _, ok := conflictBody["unmet_gates"]; !ok {
		t.Fatalf("expected unmet_gates in 409 body, got %v", conflictBody)
	}

	// Satisfy reviews, backup, verification, and restore drill.
	for _, rev := range recon.Session.Reviews {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/%d", sess.ID, rev.ID), bytes.NewBufferString(`{"resolution":"accepted"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("resolve review: %d %s", w.Code, w.Body.String())
		}
	}

	started := time.Now().UTC().Add(2 * time.Second)
	completed := started.Add(5 * time.Second)
	backupRunID, err := database.CreateJobRun(db.JobRun{
		JobID:       prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "backup",
		ItemsTotal:  1,
		ItemsDone:   1,
		StartedAt:   started,
		CompletedAt: &completed,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    backupRunID,
		JobID:       prodJobID,
		BackupType:  "full",
		StoragePath: "appdata-production/rp-1",
		Metadata:    `{"item_sizes":{"mosquitto":1024}}`,
		SizeBytes:   1024,
		CreatedAt:   completed,
	})
	if err != nil {
		t.Fatal(err)
	}
	vrID, err := database.CreateVerifyRun(rpID, "deep")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.FinishVerifyRun(vrID, "passed", ""); err != nil {
		t.Fatal(err)
	}
	restoreStart := completed.Add(5 * time.Second)
	restoreEnd := restoreStart.Add(3 * time.Second)
	restoreLog, _ := json.Marshal([]map[string]any{{"name": "mosquitto", "type": "container", "status": "ok"}})
	restoreRunID, err := database.CreateJobRun(db.JobRun{
		JobID:       prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "restore",
		ItemsTotal:  1,
		ItemsDone:   1,
		StartedAt:   restoreStart,
		CompletedAt: &restoreEnd,
		Log:         string(restoreLog),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(restoreLog), restoreRunID)
	drillDetails, _ := json.Marshal(map[string]any{
		"restore_point_id":    rpID,
		"restore_destination": filepath.Join(root, "isolated-drill"),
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
	valBody, _ := json.Marshal(migration.ValidateScheduleRequest{
		BackupRunID:  &backupRunID,
		RestoreRunID: &restoreRunID,
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: filepath.Join(root, "isolated-drill"),
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: checklist,
		ConfirmAppHealth:   &confirm,
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/schedules/main/validate", sess.ID), bytes.NewReader(valBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("validate: %d %s", w.Code, w.Body.String())
	}

	// POST complete with confirmed=false -> 400 Bad Request.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, bytes.NewBufferString(`{"confirmed":false}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("complete confirmed=false: want 400, got %d %s", w.Code, w.Body.String())
	}

	// POST complete with confirmed=true -> 200 OK & configChangeHook invoked.
	hooksBefore := *hookCalls
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, bytes.NewBufferString(`{"confirmed":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("complete confirmed=true: want 200, got %d %s", w.Code, w.Body.String())
	}
	var completeRes migration.CompleteSessionResult
	_ = json.Unmarshal(w.Body.Bytes(), &completeRes)
	if completeRes.Session.Status != migration.SessionStatusCompleted || completeRes.CutoverConfirmedAt == nil {
		t.Fatalf("expected completed session, got %+v", completeRes)
	}
	if *hookCalls <= hooksBefore {
		t.Errorf("expected configChangeHook to be invoked on completion")
	}
}
