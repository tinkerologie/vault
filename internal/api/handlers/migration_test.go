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
	"github.com/tinkerologie/vault/internal/migration"
)

func newTestMigrationRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *int) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	svc := migration.NewService(database, opts...)
	h := NewMigrationHandler(svc)
	hookCalls := 0
	h.SetConfigChangeHook(func() { hookCalls++ })

	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Get("/detect", h.Detect)
		r.Get("/sessions", h.ListSessions)
		r.Post("/sessions/discover", h.Discover)
		r.Get("/sessions/{id}", h.GetSession)
		r.Post("/sessions/{id}/refresh", h.RefreshSession)
		r.Post("/sessions/{id}/cancel", h.CancelOperation)
	})
	return r, &hookCalls
}

func makeHandlerFixture(t *testing.T) (configPath, backupDir string) {
	t.Helper()
	root := t.TempDir()
	backupDir = filepath.Join(root, "backups")
	setDir := filepath.Join(backupDir, "ab_20261206_153052")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mosquitto.tar.gz"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"settingsVersion": 3,
		"destination":     backupDir,
		"compression":     "yes",
	}
	cfgBytes, _ := json.Marshal(cfg)
	configPath = filepath.Join(root, "config.json")
	if err := os.WriteFile(configPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return configPath, backupDir
}

func TestMigrationHandlerEndpoints(t *testing.T) {
	cfgPath, backupDir := makeHandlerFixture(t)
	r, hookCalls := newTestMigrationRouter(t, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	// 1. GET /detect
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/detect", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /detect: got %d, body=%s", w.Code, w.Body.String())
	}
	var det migration.DetectResult
	if err := json.Unmarshal(w.Body.Bytes(), &det); err != nil || !det.Detected {
		t.Fatalf("expected detected=true, got %+v err=%v", det, err)
	}

	// 2. POST /sessions/discover (auto)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /sessions/discover: got %d, body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil || sess.ID == 0 || len(sess.Sets) != 1 {
		t.Fatalf("unexpected discover response: %+v err=%v", sess, err)
	}
	if *hookCalls != 1 {
		t.Fatalf("expected configChangeHook called once, got %d", *hookCalls)
	}

	// 3. GET /sessions
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/sessions", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /sessions: got %d", w.Code)
	}

	// 4. GET /sessions/{id}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d", sess.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /sessions/{id}: got %d", w.Code)
	}

	// 5. POST /sessions/{id}/refresh
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/refresh", sess.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /sessions/{id}/refresh: got %d", w.Code)
	}
	if *hookCalls != 2 {
		t.Fatalf("expected configChangeHook called twice, got %d", *hookCalls)
	}

	// 6. POST /sessions/{id}/cancel
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/cancel", sess.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /sessions/{id}/cancel: got %d", w.Code)
	}

	// Error cases: invalid JSON, invalid IDs, 404, manual invalid input, cancelled ctx.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{bad`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"manual","source_path":"relative"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for relative source_path, got %d", w.Code)
	}

	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/abc", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/99999", http.StatusNotFound},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/abc/refresh", http.StatusBadRequest},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/99999/refresh", http.StatusNotFound},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/abc/cancel", http.StatusBadRequest},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/99999/cancel", http.StatusNotFound},
	} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}

	// Manual valid source_path discover.
	body, _ := json.Marshal(migration.DiscoverRequest{Mode: "manual", SourcePath: backupDir})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("manual discover: got %d body=%s", w.Code, w.Body.String())
	}

	// Cancelled request maps to 409 Conflict.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/detect", nil).WithContext(cancelCtx)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("cancelled detect: got %d, want 409", w.Code)
	}
}
