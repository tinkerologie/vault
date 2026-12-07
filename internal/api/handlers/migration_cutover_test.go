package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
)

func TestMigrationCompleteHandler(t *testing.T) {
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	tmp := t.TempDir()
	backupDir := filepath.Join(tmp, "backups")
	if err := os.MkdirAll(filepath.Join(backupDir, "ab_20261206_153052"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	cfgBody := `{"settingsVersion":3,"destination":"` + filepath.ToSlash(backupDir) + `"}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(
		database,
		migration.WithPluginCandidates([]migration.PluginCandidate{{
			SourceKind: migration.SourceKindAppdataBackup,
			ConfigPath: cfgPath,
		}}),
	)
	migHandler := NewMigrationHandler(svc)
	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Post("/sessions/discover", migHandler.Discover)
		r.Post("/sessions/{id}/complete", migHandler.CompleteSession)
	})

	// 1. Invalid session ID -> 400.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/abc/complete", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id complete: want 400, got %d", w.Code)
	}

	// 2. Invalid JSON body -> 400.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/1/complete", bytes.NewBufferString(`{bad`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid json complete: want 400, got %d", w.Code)
	}

	// 3. Missing session -> 404.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/9999/complete", bytes.NewBufferString(`{}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing session complete: want 404, got %d", w.Code)
	}

	// 4. Discover a session and complete it immediately without any validation/cutover gates -> 200 OK.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}

	completeURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/complete", sess.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, bytes.NewBufferString(`{"confirmed":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("complete: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	var res migration.CompleteSessionResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal complete result: %v", err)
	}
	if res.Session.Status != migration.SessionStatusCompleted || res.CutoverConfirmedAt == nil || res.AlreadyCompleted {
		t.Fatalf("unexpected complete result: %+v", res)
	}

	// 5. Idempotent re-complete -> 200 OK with already_completed=true.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, completeURL, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("second complete: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	var res2 migration.CompleteSessionResult
	if err := json.Unmarshal(w.Body.Bytes(), &res2); err != nil {
		t.Fatalf("unmarshal second complete result: %v", err)
	}
	if !res2.AlreadyCompleted || res2.Session.Status != migration.SessionStatusCompleted {
		t.Fatalf("expected idempotent completion, got %+v", res2)
	}
}
