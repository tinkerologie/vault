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
		r.Get("/sessions", migHandler.ListSessions)
		r.Get("/sessions/{id}", migHandler.GetSession)
		r.Post("/sessions/{id}/import", migHandler.ImportSets)
		r.Post("/sessions/{id}/reconstruct", migHandler.Reconstruct)
		r.Post("/sessions/{id}/reviews/{reviewId}", migHandler.ResolveReview)
	})
	r.Route("/api/v1/jobs", func(r chi.Router) {
		r.Get("/", jobH.List)
		r.Post("/", jobH.Create)
		r.Get("/{id}", jobH.Get)
		r.Put("/{id}", jobH.Update)
		r.Delete("/{id}", jobH.Delete)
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
	conflictReqBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:     "main",
				DestinationPath: filepath.Join(root, "vault-conflict-test"),
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewReader(conflictReqBody)))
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

	// 4. Newly migrated job starts disabled and unlocked, and can be enabled via PUT /api/v1/jobs/{id} -> 200 OK (#807).
	prodJob, err := database.GetJob(recon.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatal(err)
	}
	if prodJob.Enabled || prodJob.ScheduleLocked {
		t.Fatalf("expected newly migrated job disabled and unlocked, got Enabled=%v ScheduleLocked=%v", prodJob.Enabled, prodJob.ScheduleLocked)
	}
	prodJob.Enabled = true
	jobBody, _ := json.Marshal(prodJob)
	jobURL := fmt.Sprintf("/api/v1/jobs/%d", prodJob.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(jobBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when enabling unlocked migrated job via PUT, got %d body=%s", w.Code, w.Body.String())
	}
	var updatedJob db.Job
	if err := json.Unmarshal(w.Body.Bytes(), &updatedJob); err != nil || !updatedJob.Enabled || updatedJob.ScheduleLocked {
		t.Fatalf("expected enabled and unlocked job, got %s", w.Body.String())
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

func TestMigrationMappingHandler_ReconstructModesAndNonBlockingNotes(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "appdata-backups")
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
		"preRunScript":          "/boot/scripts/pre.sh",
		"containerOrder":        []string{"mosquitto", "sonarr", "missing-svc"},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	r, database, _ := newMappingTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{
				{Name: "mosquitto", ID: "cid-1", Image: "mosquitto", State: "running"},
				{Name: "sonarr", ID: "cid-2", Image: "sonarr", State: "running"},
			},
		}),
	)

	// Discover session and verify GET returns non-blocking notes and missing_containers.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if len(sess.Schedules) != 1 || len(sess.Schedules[0].MissingContainers) != 1 || sess.Schedules[0].MissingContainers[0] != "missing-svc" {
		t.Fatalf("expected missing_containers=[missing-svc] on schedule, got %+v", sess.Schedules)
	}
	if len(sess.Schedules[0].Notes) == 0 {
		t.Fatalf("expected non-blocking translation notes on schedule, got %+v", sess.Schedules)
	}

	reconstructURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID)

	// 1. Skip mode returns 200 OK without creating Jobs.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewBufferString(`{"schedules":[{"schedule_key":"main","mode":"skip"}]}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("skip reconstruct: got %d body=%s", w.Code, w.Body.String())
	}

	// 2. append_existing with invalid / missing target returns 400 / 404.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewBufferString(`{"schedules":[{"schedule_key":"main","mode":"append_existing","target_job_id":0}]}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for target_job_id=0, got %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewBufferString(`{"schedules":[{"schedule_key":"main","mode":"append_existing","target_job_id":99999}]}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing target job, got %d body=%s", w.Code, w.Body.String())
	}

	// 3. append_existing onto a valid writable Vault Job appends only missing live items.
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Main Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "vault-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetJob, _, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:          "Existing Vault Job",
		Enabled:       true,
		Schedule:      "0 2 * * *",
		StorageDestID: destID,
		JobKind:       db.JobKindStandard,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "mosquitto", ItemID: "cid-1", SortOrder: 0},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	body := fmt.Sprintf(`{"schedules":[{"schedule_key":"main","mode":"append_existing","target_job_id":%d,"include_missing_containers":false}]}`, targetJob.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewBufferString(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("append_existing: got %d body=%s", w.Code, w.Body.String())
	}
	var res migration.ReconstructResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Schedules) != 1 || res.Schedules[0].Mode != migration.ReconstructModeAppendExisting || res.Schedules[0].AddedItemCount != 1 || res.Schedules[0].SkippedDuplicateCount != 1 {
		t.Fatalf("unexpected append_existing result: %+v", res.Schedules)
	}
}

func TestMigrationMappingHandler_ConvertedJobIsStandardWithFullCRUDAndReadOnlyDestGuard(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "legacy-backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"settingsVersion":       3,
		"destination":           backupDir,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   4,
		"backupFrequencyMinute": 15,
		"compression":           "yesMulticore",
		"containerOrder":        []string{"plex"},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	r, database, _ := newMappingTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", Image: "plex", State: "running"}},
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

	// 2. Reconstruct into a new Vault Job.
	reconstructURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID)
	reqBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Native",
				DestinationName:   "Vault Array",
				DestinationPath:   filepath.Join(root, "vault-array"),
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
	jobID := recon.Schedules[0].ProductionJobID

	// 3. GET /api/v1/jobs/{id} reports standard kind, disabled, unlocked.
	jobURL := fmt.Sprintf("/api/v1/jobs/%d", jobID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, jobURL, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET job: got %d body=%s", w.Code, w.Body.String())
	}
	var getResp struct {
		Job   db.Job       `json:"job"`
		Items []db.JobItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if getResp.Job.JobKind != db.JobKindStandard {
		t.Fatalf("converted job_kind = %q, want %q", getResp.Job.JobKind, db.JobKindStandard)
	}
	if getResp.Job.Enabled || getResp.Job.ScheduleLocked {
		t.Fatalf("converted job should start disabled and unlocked, got enabled=%v locked=%v", getResp.Job.Enabled, getResp.Job.ScheduleLocked)
	}

	// 4. Reject assigning a standard Job to a read-only legacy Destination (POST & PUT).
	roDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Imported AppData Source",
		Type:            "local",
		Config:          `{"path":"` + backupDir + `"}`,
		ReadOnly:        true,
		MigrationSource: migration.SourceKindAppdataBackup,
	})
	if err != nil {
		t.Fatal(err)
	}
	badCreateBody := fmt.Sprintf(`{"name":"Bad Job","storage_dest_id":%d,"backup_type_chain":"full","compression":"zstd","encryption":"none","container_mode":"one_by_one","vm_mode":"snapshot","notify_on":"failure"}`, roDestID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/jobs", bytes.NewBufferString(badCreateBody)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST standard job with read-only legacy dest: got %d, want 400 body=%s", w.Code, w.Body.String())
	}
	badUpdate := getResp.Job
	badUpdate.StorageDestID = roDestID
	badUpdateBytes, _ := json.Marshal(badUpdate)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(badUpdateBytes)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PUT standard job with read-only legacy dest: got %d, want 400 body=%s", w.Code, w.Body.String())
	}

	// 5. Full standard Job CRUD: edit name/schedule/enable, duplicate via POST, and delete.
	edited := getResp.Job
	edited.Name = "AppData Native Renamed"
	edited.Schedule = "30 2 * * *"
	edited.Enabled = true
	editedBytes, _ := json.Marshal(edited)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, jobURL, bytes.NewReader(editedBytes)))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT edit converted job: got %d body=%s", w.Code, w.Body.String())
	}
	var updated db.Job
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.JobKind != db.JobKindStandard || !updated.Enabled || updated.Schedule != "30 2 * * *" || updated.Name != "AppData Native Renamed" {
		t.Fatalf("unexpected updated job: %+v", updated)
	}

	dup := updated
	dup.ID = 0
	dup.Name = "AppData Native Copy"
	dupBytes, _ := json.Marshal(dup)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/jobs", bytes.NewReader(dupBytes)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST duplicate converted job: got %d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, jobURL, nil))
	if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
		t.Fatalf("DELETE converted job: got %d body=%s", w.Code, w.Body.String())
	}
}

func TestMigrationMappingHandler_NativeGroupsFlashIncludeFilesAndChecklistSelection(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	r, database, _ := newMappingTestRouter(t, migration.WithContainerLister(stubContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "c-plex", Image: "plexinc/pms-docker", State: "running"},
			{Name: "jellyfin", ID: "c-jellyfin", Image: "jellyfin/jellyfin", State: "running"},
			{Name: "sonarr", ID: "c-sonarr", Image: "lscr.io/linuxserver/sonarr", State: "running"},
			{Name: "radarr", ID: "c-radarr", Image: "lscr.io/linuxserver/radarr", State: "running"},
		},
	}))

	backupDir := filepath.Join(tmp, "appdata-backups")
	if err := os.MkdirAll(filepath.Join(backupDir, "ab_20260401_030000"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "ab_20260401_030000", "plex.tar.gz"), []byte("archive"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := map[string]any{
		"settingsVersion": 3,
		"destination":     backupDir,
		"backupFrequency": "daily",
		"frequencyHour":   2,
		"frequencyMinute": 30,
		"compression":     "yesMulticore",
		"flashBackup":     "yes",
		"backupVMMeta":    "yes",
		"includeFiles": []string{
			"/mnt/user/custom-configs",
			"/mnt/user/docs",
			"/etc/shadow",                      // invalid protected system path -> advisory note
			filepath.Join(backupDir, "nested"), // overlaps legacy backup folder -> advisory note
			"/mnt/user/docs/sub",               // overlaps /mnt/user/docs -> advisory note
		},
		"containerOrder": []string{"__grp__media", "sonarr", "radarr"},
		"containerSettings": map[string]any{
			"plex":       map[string]any{"skip": "no", "group": "media"},
			"jellyfin":   map[string]any{"skip": "no", "group": "media"},
			"sonarr":     map[string]any{"skip": "no"},
			"radarr":     map[string]any{"skip": "no"},
			"retired-db": map[string]any{"skip": "no", "group": "databases"},
		},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Discover session (config + ab_* set) — DO NOT call /import (zero ab_* sets selected).
	discBody, _ := json.Marshal(migration.DiscoverRequest{Mode: "manual", ConfigPath: cfgPath})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewReader(discBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if len(sess.Schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(sess.Schedules))
	}

	// Verify PreviewItems expose containers (with group & stale), Flash Drive Backup, and valid includeFiles.
	previewByKey := make(map[string]migration.PreviewItem, len(sess.Schedules[0].PreviewItems))
	for _, it := range sess.Schedules[0].PreviewItems {
		previewByKey[it.Key] = it
	}
	if got, ok := previewByKey["container:plex"]; !ok || got.Group != "media" || got.Stale || !got.PreChecked {
		t.Fatalf("unexpected plex preview item: %+v (ok=%v)", got, ok)
	}
	if got, ok := previewByKey["container:retired-db"]; !ok || got.Group != "databases" || !got.Stale || got.PreChecked {
		t.Fatalf("unexpected retired-db preview item: %+v (ok=%v)", got, ok)
	}
	if got, ok := previewByKey["flash:/boot"]; !ok || got.ItemType != "folder" || got.ItemName != "Flash Drive" || got.Preset != "flash" || !got.PreChecked {
		t.Fatalf("unexpected flash preview item: %+v (ok=%v)", got, ok)
	}
	if got, ok := previewByKey["folder:/mnt/user/custom-configs"]; !ok || got.ItemType != "folder" || got.Path != "/mnt/user/custom-configs" || !got.PreChecked {
		t.Fatalf("unexpected custom-configs preview item: %+v (ok=%v)", got, ok)
	}
	if _, bad := previewByKey["folder:/etc/shadow"]; bad {
		t.Fatalf("protected path /etc/shadow must not be in preview_items")
	}
	if _, bad := previewByKey["folder:/mnt/user/docs/sub"]; bad {
		t.Fatalf("overlapping path /mnt/user/docs/sub must not be in preview_items")
	}

	// Verify non-blocking advisory notes include skipped invalid/overlapping includeFiles and VM metadata.
	hasInvalidIncludeNote := false
	hasVMMetaNote := false
	for _, n := range sess.Schedules[0].Notes {
		if n.Key == "skipped_include_paths" {
			hasInvalidIncludeNote = true
		}
		if n.Key == "extra_backup_targets" {
			hasVMMetaNote = true
		}
	}
	if !hasInvalidIncludeNote || !hasVMMetaNote {
		t.Fatalf("expected skipped_include_paths and extra_backup_targets notes, got: %+v", sess.Schedules[0].Notes)
	}

	// 2. Create a writable Vault Destination and verify reconstruct with explicit SelectedItemKeys.
	writableDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Vault Primary",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, filepath.Join(tmp, "vault-primary")),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Select plex (media group), jellyfin (media group), sonarr, Flash Drive Backup, and /mnt/user/custom-configs.
	// Deliberately omit radarr, retired-db, and /mnt/user/docs.
	selectedKeys := []string{
		"container:plex",
		"container:jellyfin",
		"container:sonarr",
		"flash:/boot",
		"folder:/mnt/user/custom-configs",
	}
	reconBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Native Converted Job",
				DestinationID:     writableDestID,
				SelectedItemKeys:  &selectedKeys,
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(reconBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("reconstruct: got %d body=%s", w.Code, w.Body.String())
	}
	var reconRes migration.ReconstructResult
	if err := json.Unmarshal(w.Body.Bytes(), &reconRes); err != nil {
		t.Fatal(err)
	}
	jobID := reconRes.Schedules[0].ProductionJobID

	// 3. Verify persisted Job Items on the standard Job.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", jobID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get job: got %d body=%s", w.Code, w.Body.String())
	}
	var jobResp struct {
		Job   db.Job       `json:"job"`
		Items []db.JobItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jobResp); err != nil {
		t.Fatal(err)
	}
	if jobResp.Job.JobKind != db.JobKindStandard || jobResp.Job.Enabled || jobResp.Job.ScheduleLocked {
		t.Fatalf("unexpected job metadata: %+v", jobResp.Job)
	}
	if len(jobResp.Items) != 5 {
		t.Fatalf("expected exactly 5 selected items, got %d: %+v", len(jobResp.Items), jobResp.Items)
	}

	// Verify __grp__media ordering: jellyfin & plex appear before sonarr, and carry settings.group = "media".
	if jobResp.Items[0].ItemName != "jellyfin" || jobResp.Items[1].ItemName != "plex" || jobResp.Items[2].ItemName != "sonarr" {
		t.Fatalf("expected media group containers first then sonarr, got order: %s, %s, %s",
			jobResp.Items[0].ItemName, jobResp.Items[1].ItemName, jobResp.Items[2].ItemName)
	}
	for _, idx := range []int{0, 1} {
		var settings map[string]any
		if err := json.Unmarshal([]byte(jobResp.Items[idx].Settings), &settings); err != nil {
			t.Fatal(err)
		}
		if settings["group"] != "media" {
			t.Fatalf("expected item %q to have settings.group=media, got %+v", jobResp.Items[idx].ItemName, settings)
		}
	}

	// Verify Flash Drive Backup item.
	flashItem := jobResp.Items[3]
	var flashSettings map[string]any
	_ = json.Unmarshal([]byte(flashItem.Settings), &flashSettings)
	if flashItem.ItemType != "folder" || flashItem.ItemName != "Flash Drive" || flashSettings["path"] != "/boot" || flashSettings["preset"] != "flash" {
		t.Fatalf("unexpected Flash Drive item: %+v settings=%+v", flashItem, flashSettings)
	}

	// Verify custom folder item.
	folderItem := jobResp.Items[4]
	var folderSettings map[string]any
	_ = json.Unmarshal([]byte(folderItem.Settings), &folderSettings)
	if folderItem.ItemType != "folder" || folderItem.ItemName != "custom-configs" || folderSettings["path"] != "/mnt/user/custom-configs" {
		t.Fatalf("unexpected extra folder item: %+v settings=%+v", folderItem, folderSettings)
	}

	// 4. Verify zero-set migration created NO legacy_history Job and NO read-only legacy Destination.
	allJobs, err := database.ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range allJobs {
		if j.IsLegacyHistory() {
			t.Fatalf("zero-set migration must not create a legacy_history Job, found: %+v", j)
		}
	}
	allDests, err := database.ListStorageDestinations()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range allDests {
		if d.IsReadOnlyLegacy() {
			t.Fatalf("zero-set migration must not create a read-only legacy Destination, found: %+v", d)
		}
	}

	// 5. Reject empty selected_item_keys (400 Bad Request).
	emptyKeys := []string{}
	emptyBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Empty Selection Job",
				DestinationID:     writableDestID,
				SelectedItemKeys:  &emptyKeys,
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(emptyBody)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty selected_item_keys: got %d, want 400 body=%s", w.Code, w.Body.String())
	}

	// 6. Reject local Destination overlapping the legacy AppData Backup folder (409 Conflict).
	overlapDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Overlapping Dest",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, filepath.Join(backupDir, "sub")),
	})
	if err != nil {
		t.Fatal(err)
	}
	overlapBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Overlap Job",
				DestinationID:     overlapDestID,
				SelectedItemKeys:  &selectedKeys,
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(overlapBody)))
	if w.Code != http.StatusConflict {
		t.Fatalf("overlapping destination: got %d, want 409 body=%s", w.Code, w.Body.String())
	}

	// 7. Append to existing Vault Job with explicit SelectedItemKeys (including a stale container),
	// verifying target Job's Destination, schedule, and retention stay unchanged.
	existingJob, _, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:            "Existing Target Job",
		Enabled:         true,
		Schedule:        "0 5 * * *",
		BackupTypeChain: "full",
		RetentionCount:  7,
		RetentionDays:   21,
		Compression:     "zstd",
		Encryption:      "none",
		ContainerMode:   "one_by_one",
		VMMode:          "snapshot",
		NotifyOn:        "failure",
		StorageDestID:   writableDestID,
		JobKind:         db.JobKindStandard,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "plex", ItemID: "c-plex", Settings: `{}`, SortOrder: 0},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	appendKeys := []string{"container:plex", "container:retired-db", "folder:/mnt/user/docs"}
	appendBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:      "main",
				Mode:             migration.ReconstructModeAppendExisting,
				TargetJobID:      existingJob.ID,
				SelectedItemKeys: &appendKeys,
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(appendBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("append_existing: got %d body=%s", w.Code, w.Body.String())
	}
	var appendRes migration.ReconstructResult
	if err := json.Unmarshal(w.Body.Bytes(), &appendRes); err != nil {
		t.Fatal(err)
	}
	if appendRes.Schedules[0].AddedItemCount != 2 || appendRes.Schedules[0].SkippedDuplicateCount != 1 {
		t.Fatalf("expected 2 added and 1 skipped duplicate, got %+v", appendRes.Schedules[0])
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", existingJob.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get appended job: got %d body=%s", w.Code, w.Body.String())
	}
	var appendedJobResp struct {
		Job   db.Job       `json:"job"`
		Items []db.JobItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &appendedJobResp); err != nil {
		t.Fatal(err)
	}
	if appendedJobResp.Job.Schedule != "0 5 * * *" || appendedJobResp.Job.RetentionCount != 7 || appendedJobResp.Job.RetentionDays != 21 || appendedJobResp.Job.StorageDestID != writableDestID {
		t.Fatalf("append_existing altered target job metadata: %+v", appendedJobResp.Job)
	}
	if len(appendedJobResp.Items) != 3 {
		t.Fatalf("expected 3 items on appended job, got %d: %+v", len(appendedJobResp.Items), appendedJobResp.Items)
	}
	// Verify retired-db was stamped with MissingSince and group=databases.
	var staleFound, docsFound bool
	for _, it := range appendedJobResp.Items {
		if it.ItemName == "retired-db" {
			staleFound = true
			if it.MissingSince == nil {
				t.Fatalf("expected retired-db to have MissingSince stamped")
			}
			var s map[string]any
			_ = json.Unmarshal([]byte(it.Settings), &s)
			if s["group"] != "databases" {
				t.Fatalf("expected retired-db group=databases, got %+v", s)
			}
		}
		if it.ItemType == "folder" && it.ItemName == "docs" {
			docsFound = true
		}
	}
	if !staleFound || !docsFound {
		t.Fatalf("expected retired-db and docs on appended job, got %+v", appendedJobResp.Items)
	}
}

func TestMigrationMappingHandler_FolderOnlyInferenceAndConvertPreviouslyImportedHistory(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "legacy-folder-only")
	setDir := filepath.Join(backupDir, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plex.tar.zst", "sonarr.tar.gz", "retired-app.tar.gz"} {
		if err := os.WriteFile(filepath.Join(setDir, name), []byte("archive-bytes-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	r, database, _ := newMappingTestRouter(
		t,
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{
				{Name: "plex", ID: "cid-plex", Image: "plexinc/pms-docker", State: "running"},
				{Name: "sonarr", ID: "cid-sonarr", Image: "lscr.io/linuxserver/sonarr", State: "running"},
				{Name: "unrelated-db", ID: "cid-unrelated", Image: "postgres:16", State: "running"},
			},
		}),
	)

	// 1. Folder-only discovery (no config.json).
	discBody, _ := json.Marshal(migration.DiscoverRequest{
		Mode:       "manual",
		SourcePath: backupDir,
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewReader(discBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover folder-only: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if sess.ConfigPath != "" {
		t.Fatalf("expected empty config_path for folder-only session, got %q", sess.ConfigPath)
	}
	if len(sess.Schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(sess.Schedules))
	}
	sc := sess.Schedules[0]
	if len(sc.PreviewItems) != 3 {
		t.Fatalf("expected 3 inferred preview_items (plex, retired-app, sonarr), got %d: %+v", len(sc.PreviewItems), sc.PreviewItems)
	}
	byKey := make(map[string]migration.PreviewItem, len(sc.PreviewItems))
	for _, pi := range sc.PreviewItems {
		byKey[pi.Key] = pi
	}
	if _, hasUnrelated := byKey["container:unrelated-db"]; hasUnrelated {
		t.Fatalf("did not expect unrelated live container in folder-only inferred items")
	}
	if plex := byKey["container:plex"]; plex.Stale || !plex.PreChecked {
		t.Fatalf("expected live plex to be pre_checked=true, stale=false, got %+v", plex)
	}
	if sonarr := byKey["container:sonarr"]; sonarr.Stale || !sonarr.PreChecked {
		t.Fatalf("expected live sonarr to be pre_checked=true, stale=false, got %+v", sonarr)
	}
	if retired := byKey["container:retired-app"]; !retired.Stale || retired.PreChecked {
		t.Fatalf("expected missing retired-app to be stale=true, pre_checked=false, got %+v", retired)
	}
	if len(sc.MissingContainers) != 1 || sc.MissingContainers[0] != "retired-app" {
		t.Fatalf("expected missing_containers=[retired-app], got %+v", sc.MissingContainers)
	}

	// 2. Import history first (simulating previously imported history without a Vault Job).
	importBody, _ := json.Marshal(migration.ImportRequest{
		SetIDs: []int64{sess.Sets[0].ID},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID), bytes.NewReader(importBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("import history: got %d body=%s", w.Code, w.Body.String())
	}
	var importRes migration.ImportResult
	if err := json.Unmarshal(w.Body.Bytes(), &importRes); err != nil {
		t.Fatal(err)
	}
	if len(importRes.ImportedRestorePoints) != 1 {
		t.Fatalf("expected 1 imported restore point, got %+v", importRes.ImportedRestorePoints)
	}
	legacyJobID := importRes.ImportedRestorePoints[0].LegacyJobID
	rpBefore, err := database.ListRestorePoints(legacyJobID)
	if err != nil || len(rpBefore) != 1 {
		t.Fatalf("ListRestorePoints before convert: err=%v len=%d", err, len(rpBefore))
	}

	// 3. ListSessions reports has_imported_history=true, has_linked_vault_job=false.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list sessions: got %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Sessions []migration.SessionListItem `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 1 || !listResp.Sessions[0].HasImportedHistory || listResp.Sessions[0].HasLinkedVaultJob {
		t.Fatalf("expected has_imported_history=true, has_linked_vault_job=false before convert; got %+v", listResp.Sessions)
	}

	// 4. Convert previously imported history into a standard Vault Job on an explicit writable Destination.
	writableDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Vault Writable Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "vault-writable") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	selectedKeys := []string{"container:plex", "container:retired-app"}
	reconBody, _ := json.Marshal(migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Converted Folder Job",
				DestinationID:     writableDestID,
				SelectedItemKeys:  &selectedKeys,
			},
		},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID), bytes.NewReader(reconBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("reconstruct folder-only: got %d body=%s", w.Code, w.Body.String())
	}
	var reconRes migration.ReconstructResult
	if err := json.Unmarshal(w.Body.Bytes(), &reconRes); err != nil {
		t.Fatal(err)
	}
	prodJobID := reconRes.Schedules[0].ProductionJobID
	if prodJobID == 0 || prodJobID == legacyJobID {
		t.Fatalf("expected distinct production_job_id, got prod=%d legacy=%d", prodJobID, legacyJobID)
	}

	// Verify created Job is standard, disabled, unlocked, and has exact checked items (plex live + retired-app stale).
	prodJob, err := database.GetJob(prodJobID)
	if err != nil {
		t.Fatal(err)
	}
	if prodJob.JobKind != db.JobKindStandard || prodJob.Enabled || prodJob.ScheduleLocked || prodJob.StorageDestID != writableDestID {
		t.Fatalf("unexpected converted job state: %+v", prodJob)
	}
	prodItems, err := database.GetJobItems(prodJobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prodItems) != 2 {
		t.Fatalf("expected 2 selected items (plex, retired-app), got %d: %+v", len(prodItems), prodItems)
	}
	var gotPlex, gotRetired bool
	for _, it := range prodItems {
		switch it.ItemName {
		case "plex":
			gotPlex = true
			if it.ItemID != "cid-plex" || it.MissingSince != nil {
				t.Fatalf("expected live plex item, got %+v", it)
			}
		case "retired-app":
			gotRetired = true
			if it.MissingSince == nil {
				t.Fatalf("expected retired-app to be marked stale (MissingSince != nil), got %+v", it)
			}
		}
	}
	if !gotPlex || !gotRetired {
		t.Fatalf("expected plex and retired-app items, got %+v", prodItems)
	}

	// 5. Existing imported Restore Points must remain completely unmodified.
	rpAfter, err := database.ListRestorePoints(legacyJobID)
	if err != nil || len(rpAfter) != 1 {
		t.Fatalf("ListRestorePoints after convert: err=%v len=%d", err, len(rpAfter))
	}
	if rpAfter[0].ID != rpBefore[0].ID || rpAfter[0].Metadata != rpBefore[0].Metadata || rpAfter[0].StoragePath != rpBefore[0].StoragePath {
		t.Fatalf("imported restore point was modified during conversion: before=%+v after=%+v", rpBefore[0], rpAfter[0])
	}

	// 6. ListSessions now reports has_imported_history=true, has_linked_vault_job=true.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list sessions after convert: got %d body=%s", w.Code, w.Body.String())
	}
	listResp.Sessions = nil
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 1 || !listResp.Sessions[0].HasImportedHistory || !listResp.Sessions[0].HasLinkedVaultJob {
		t.Fatalf("expected has_imported_history=true, has_linked_vault_job=true after convert; got %+v", listResp.Sessions)
	}

	// 7. Deleting the converted standard Vault Job re-enables conversion (production_job_id=0, has_linked_vault_job=false).
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/jobs/%d", prodJobID), nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete converted job: got %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d", sess.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get session after job delete: got %d body=%s", w.Code, w.Body.String())
	}
	var refreshedSess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &refreshedSess); err != nil {
		t.Fatal(err)
	}
	if refreshedSess.Schedules[0].ProductionJobID != 0 {
		t.Fatalf("expected production_job_id=0 after deleting converted job, got %d", refreshedSess.Schedules[0].ProductionJobID)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions", nil))
	listResp.Sessions = nil
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 1 || !listResp.Sessions[0].HasImportedHistory || listResp.Sessions[0].HasLinkedVaultJob {
		t.Fatalf("expected has_linked_vault_job=false after deleting converted job, got %+v", listResp.Sessions)
	}
}

func TestMigrationMappingHandler_RejectsMissingDestinationSelection(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "legacy-backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     backupDir,
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	})
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	r, database, _ := newMappingTestRouter(
		t,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(stubContainerLister{
			containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-1", Image: "plex", State: "running"}},
		}),
	)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}

	reconstructURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/reconstruct", sess.ID)
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty body", body: `{}`},
		{name: "create_new without destination", body: `{"schedules":[{"schedule_key":"main","mode":"create_new","production_job_name":"No Dest Job"}]}`},
		{name: "negative destination_id", body: `{"schedules":[{"schedule_key":"main","mode":"create_new","production_job_name":"Neg Dest Job","destination_id":-5}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, reconstructURL, bytes.NewBufferString(tc.body)))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 Bad Request for %s, got %d body=%s", tc.name, w.Code, w.Body.String())
			}
		})
	}

	dests, err := database.ListStorageDestinations()
	if err != nil {
		t.Fatalf("ListStorageDestinations: %v", err)
	}
	if len(dests) != 0 {
		t.Fatalf("expected 0 destinations created on rejected requests, got %d: %+v", len(dests), dests)
	}
	jobs, err := database.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected 0 jobs created on rejected requests, got %d: %+v", len(jobs), jobs)
	}
}
