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

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
)

type stubContainerLister struct {
	containers []migration.ContainerInfo
}

func (s stubContainerLister) ListContainers(_ context.Context) ([]migration.ContainerInfo, error) {
	return s.containers, nil
}

func newMappingTestRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *db.DB, *int) {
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
	})
	r.Route("/api/v1/jobs", func(r chi.Router) {
		r.Put("/{id}", jobH.Update)
	})
	return r, database, &hookCalls
}

func TestMigrationMappingHandler_ReconstructReviewConflictsAndScheduleLock(t *testing.T) {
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
		"snapshotMode":          "yes",
		"containerOrder":        []string{"mosquitto", "missing-svc"},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	r, database, hookCalls := newMappingTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{{Name: "mosquitto", ID: "cid-1", Image: "mosquitto", State: "running"}},
		}),
	)

	// 1. Discover session.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}

	// 2. Create colliding existing Job to test 409 Conflict response shape.
	existingDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Existing Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "existing-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateJob(db.Job{
		Name:          "AppData Backup",
		StorageDestID: existingDestID,
	}); err != nil {
		t.Fatal(err)
	}

	reconstructURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on job name conflict, got %d body=%s", w.Code, w.Body.String())
	}
	var conflictBody struct {
		Error     string                          `json:"error"`
		Conflicts []migration.ReconstructConflict `json:"conflicts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &conflictBody); err != nil || len(conflictBody.Conflicts) == 0 {
		t.Fatalf("expected structured conflicts payload, got %s", w.Body.String())
	}

	// 3. Reconstruct with resolved name and dedicated destination path.
	reqBody, _ := json.Marshal(migration.ReconstructRequest{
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
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewReader(reqBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("reconstruct: got %d body=%s", w.Code, w.Body.String())
	}
	var recon migration.ReconstructResult
	if err := json.Unmarshal(w.Body.Bytes(), &recon); err != nil {
		t.Fatal(err)
	}
	if len(recon.Schedules) != 1 || recon.Schedules[0].ProductionJobID == 0 {
		t.Fatalf("unexpected reconstruct result: %+v", recon)
	}
	if len(recon.Session.Reviews) != 2 { // snapshots + stale_container_missing-svc
		t.Fatalf("expected 2 reviews, got %d: %+v", len(recon.Session.Reviews), recon.Session.Reviews)
	}

	// 4. Schedule-lock enforcement via PUT /api/v1/jobs/{id} -> 409 Conflict!
	prodJob, err := database.GetJob(recon.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatal(err)
	}
	prodJob.Enabled = true
	jobBody, _ := json.Marshal(prodJob)
	jobURL := fmt.Sprintf("/api/v1/jobs/%d", prodJob.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(jobBody)))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when enabling schedule-locked job via PUT, got %d body=%s", w.Code, w.Body.String())
	}

	// Editing while disabled succeeds and keeps schedule_locked=true.
	prodJob.Enabled = false
	prodJob.ScheduleLocked = false
	jobBody, _ = json.Marshal(prodJob)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(jobBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK editing disabled locked job, got %d body=%s", w.Code, w.Body.String())
	}
	var updatedJob db.Job
	if err := json.Unmarshal(w.Body.Bytes(), &updatedJob); err != nil || !updatedJob.ScheduleLocked {
		t.Fatalf("expected schedule_locked preserved, got %s", w.Body.String())
	}

	// 5. Resolve all reviews via POST /sessions/{id}/reviews/{reviewId}.
	for _, rev := range recon.Session.Reviews {
		revURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/%d", sess.ID, rev.ID)
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, revURL, bytes.NewBufferString(`{"resolution":"accepted"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("resolve review %d: got %d body=%s", rev.ID, w.Code, w.Body.String())
		}
	}

	// Session should now be ready_for_backup.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d", sess.ID), nil))
	var finalSess migration.SessionView
	_ = json.Unmarshal(w.Body.Bytes(), &finalSess)
	if finalSess.Status != migration.SessionStatusReadyForBackup {
		t.Fatalf("expected ready_for_backup, got %q", finalSess.Status)
	}
	if *hookCalls < 4 {
		t.Fatalf("expected configChangeHook called on mutations, got %d", *hookCalls)
	}

	// 6. Error status coverage (bad JSON, bad IDs, 404, 400).
	cases := []struct {
		url  string
		body string
		want int
	}{
		{"/api/v1/migrations/appdata/sessions/abc/reconstruct", `{}`, http.StatusBadRequest},
		{reconstructURL, `{bad`, http.StatusBadRequest},
		{"/api/v1/migrations/appdata/sessions/99999/reconstruct", `{}`, http.StatusNotFound},
		{"/api/v1/migrations/appdata/sessions/abc/reviews/1", `{"resolution":"accepted"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/abc", sess.ID), `{"resolution":"accepted"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/1", sess.ID), `{bad`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/%d", sess.ID, recon.Session.Reviews[0].ID), `{"resolution":"invalid"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reviews/99999", sess.ID), `{"resolution":"accepted"}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.url, bytes.NewBufferString(tc.body)))
		if w.Code != tc.want {
			t.Errorf("POST %s body=%s: got %d, want %d (resp=%s)", tc.url, tc.body, w.Code, tc.want, w.Body.String())
		}
	}
}
