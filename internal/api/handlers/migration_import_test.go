package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/runner"
)

func newTestMigrationImportRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *db.DB, *int) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	run := runner.New(database, nil, nil)
	intake := jobintake.New(database, run, nil, nil, nil)
	jobH := NewJobHandler(database, run, nil, intake)
	recH := NewRecoveryHandler(database, "", nil)

	svc := migration.NewService(database, opts...)
	migHandler := NewMigrationHandler(svc)
	hookCalls := 0
	migHandler.SetConfigChangeHook(func() { hookCalls++ })

	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Post("/sessions/discover", migHandler.Discover)
		r.Post("/sessions/{id}/import", migHandler.ImportSets)
	})
	r.Route("/api/v1/jobs", func(r chi.Router) {
		r.Put("/{id}", jobH.Update)
		r.Delete("/{id}", jobH.Delete)
		r.Post("/{id}/run", jobH.RunNow)
		r.Get("/{id}/retention-preview", jobH.RetentionPreview)
		r.Delete("/{id}/restore-points/{rpid}", jobH.DeleteRestorePoint)
	})
	r.Get("/api/v1/recovery/plan", recH.GetPlan)
	return r, database, &hookCalls
}

func TestMigrationImportHandler_ImportConflictAndGuards(t *testing.T) {
	cfgPath, _ := makeHandlerFixture(t)
	r, database, hookCalls := newTestMigrationImportRouter(t, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	// 1. Discover session.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d, body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("unmarshal discover: %v", err)
	}
	setID := sess.Sets[0].ID

	// 2. Invalid JSON & empty set_ids -> 400 Bad Request; unknown session -> 404 Not Found.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID), bytes.NewBufferString(`{bad`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON: expected 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID), bytes.NewBufferString(`{"set_ids":[]}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty set_ids: expected 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/99999/import", bytes.NewBufferString(fmt.Sprintf(`{"set_ids":[%d]}`, setID))))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown session: expected 404, got %d", w.Code)
	}

	// 3. Create colliding existing Job -> POST /import returns 409 Conflict with conflicts list.
	if _, err := database.CreateJob(db.Job{
		Name:            "AppData Backup (Imported)",
		BackupTypeChain: "full",
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID), bytes.NewBufferString(fmt.Sprintf(`{"set_ids":[%d]}`, setID))))
	if w.Code != http.StatusConflict {
		t.Fatalf("conflict import: expected 409, got %d body=%s", w.Code, w.Body.String())
	}
	var conflictRes migration.ImportResult
	if err := json.Unmarshal(w.Body.Bytes(), &conflictRes); err != nil || len(conflictRes.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict in 409 payload, got %+v err=%v", conflictRes, err)
	}

	// 4. Confirm conflict -> 200 OK, configChangeHook fired, legacy job & RP created.
	hooksBefore := *hookCalls
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID), bytes.NewBufferString(fmt.Sprintf(`{"set_ids":[%d],"confirm_conflicts":true}`, setID))))
	if w.Code != http.StatusOK {
		t.Fatalf("confirmed import: expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	if *hookCalls != hooksBefore+1 {
		t.Fatalf("expected configChangeHook called once on import")
	}
	var importRes migration.ImportResult
	if err := json.Unmarshal(w.Body.Bytes(), &importRes); err != nil {
		t.Fatalf("unmarshal import result: %v", err)
	}
	legacyJobID := importRes.ImportedRestorePoints[0].LegacyJobID
	rpID := importRes.ImportedRestorePoints[0].RestorePointID

	// 5. HTTP Guard checks on the created Legacy History Job & Legacy Restore Point:
	// 5a. RunNow -> 400 Bad Request
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/run", legacyJobID), nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("RunNow on legacy job: expected 400, got %d body=%s", w.Code, w.Body.String())
	}

	// 5b. Update enabling legacy job -> 400 Bad Request
	legacyJob, _ := database.GetJob(legacyJobID)
	legacyJob.Enabled = true
	bodyBytes, _ := json.Marshal(legacyJob)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/jobs/%d", legacyJobID), bytes.NewReader(bodyBytes)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Update enabling legacy job: expected 400, got %d body=%s", w.Code, w.Body.String())
	}

	// 5c. DeleteRestorePoint on legacy RP -> 409 Conflict
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/jobs/%d/restore-points/%d", legacyJobID, rpID), nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("DeleteRestorePoint on legacy RP: expected 409, got %d body=%s", w.Code, w.Body.String())
	}

	// 5d. RetentionPreview on legacy job -> 200 OK with legacy_exempt=true, would_delete=[]
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d/retention-preview?keep_latest=0", legacyJobID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("RetentionPreview on legacy job: expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var preview map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
		t.Fatalf("unmarshal retention preview: %v", err)
	}
	if preview["legacy_exempt"] != true || preview["policy_active"] != false {
		t.Fatalf("expected legacy_exempt=true and policy_active=false, got %+v", preview)
	}
	if wd, ok := preview["would_delete"].([]any); !ok || len(wd) != 0 {
		t.Fatalf("expected would_delete=[], got %+v", preview["would_delete"])
	}

	// 5e. Delete legacy history job (with or without deleteFiles=true) -> 409 Conflict
	for _, query := range []string{"", "?deleteFiles=true"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/jobs/%d%s", legacyJobID, query), nil))
		if w.Code != http.StatusConflict {
			t.Fatalf("Delete legacy job%s: expected 409, got %d body=%s", query, w.Code, w.Body.String())
		}
	}

	// 5f. Recovery plan excludes legacy history job from protected/pending counts.
	_, _ = database.AddJobItem(db.JobItem{JobID: legacyJobID, ItemType: "container", ItemName: "mosquitto", ItemID: "mosquitto"})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/recovery/plan", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /recovery/plan: expected 200, got %d", w.Code)
	}
	var plan map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &plan); err != nil {
		t.Fatalf("unmarshal recovery plan: %v", err)
	}
	if summary, ok := plan["summary"].(map[string]any); ok {
		if total, _ := summary["total_items"].(float64); total != 0 {
			t.Fatalf("expected recovery plan total_items=0 (legacy excluded), got %v", total)
		}
	}
}
