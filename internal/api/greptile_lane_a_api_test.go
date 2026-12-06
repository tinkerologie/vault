package api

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

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
)

// Issue #6: Remote API-key callers cannot overwrite live DockerMan templates via
// the alternate-location restore endpoint.
func TestMigrationAPI_AlternateRestoreRejectsLiveDockerManTemplate(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	srcRoot := filepath.Join(tmp, "legacy")
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "my-plex.xml"), []byte("<Container/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Configure a remote API key so we test an actual remote API-key caller.
	apiKey := setTestAPIKey(t, database)

	srv := NewServer(database, ServerConfig{})
	sess, err := srv.migrationService.Discover(context.Background(), migration.DiscoverRequest{
		Mode:       "manual",
		SourcePath: srcRoot,
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	artID := sess.Sets[0].Artifacts[0].ID

	body, _ := json.Marshal(map[string]any{
		"destination_path": "/boot/config/plugins/dockerMan/templates-user",
		"overwrite":        true,
	})
	req := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, artID),
		bytes.NewReader(body),
	)
	req.RemoteAddr = "203.0.113.10:54321"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", apiKey)
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for live DockerMan template target, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Issue #7: Long-running migration routes extend the HTTP write deadline to 10 minutes.
func TestMigrationAPI_LongRoutesExtendWriteDeadline(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	apiKey := setTestAPIKey(t, database)
	srv := NewServer(database, ServerConfig{})

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/refresh", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/verify", `{}`},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/999/artifacts/1/contents", ``},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/artifacts/1/restore", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/artifacts/1/inplace-plan", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/artifacts/1/inplace-restore", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/999/import", `{}`},
		{http.MethodPost, "/api/v1/migrations/appdata/repair/apply", `{}`},
	}

	for _, tc := range routes {
		rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Host = "127.0.0.1:24085"
		req.Header.Set("X-API-Key", apiKey)
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		srv.router.ServeHTTP(rec, req)
		if rec.write.IsZero() {
			t.Errorf("%s %s did not extend write deadline", tc.method, tc.path)
			continue
		}
		if rec.write.Sub(before) < 9*time.Minute {
			t.Errorf("%s %s extended deadline by only %v, want ~10m", tc.method, tc.path, rec.write.Sub(before))
		}
	}
}

// Issue #18: Server shutdown cancels and waits for migration background work.
func TestServerShutdown_CancelsAndWaitsForMigrationBackgroundWork(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	srcRoot := filepath.Join(tmp, "legacy")
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "my-plex.xml"), []byte("<Container/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(database, ServerConfig{Addr: "127.0.0.1:0"})
	sess, err := srv.migrationService.Discover(context.Background(), migration.DiscoverRequest{
		Mode:       "manual",
		SourcePath: srcRoot,
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, err := srv.migrationService.VerifySession(context.Background(), sess.ID, migration.VerifyRequest{
		Background: true,
		Force:      true,
	}); err != nil {
		t.Fatalf("VerifySession: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.StartWithContext(runCtx)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Server.StartWithContext did not shut down cleanly")
	}
}
