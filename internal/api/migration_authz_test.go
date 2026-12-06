package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/migration"
)

func TestMigrationRoutesAuthzReplicaAndAssistantKey(t *testing.T) {
	database := testDB(t)
	tmp := t.TempDir()
	backupDir := filepath.Join(tmp, "backups")
	if err := os.MkdirAll(filepath.Join(backupDir, "ab_20261206_153052"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Replica mode returns 403 for all migration endpoints (GET and POST).
	replicaSrv := NewServer(database, ServerConfig{
		Addr:     ":0",
		ReadOnly: true,
	})
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/migrations/appdata/detect"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/discover"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/verify"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/artifacts/1/contents"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/refresh"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/cancel"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/verify"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/artifacts/1/contents"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-plan"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-approve"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-restore"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/cutover"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/complete"},
	} {
		req := asLocal(httptest.NewRequest(tc.method, tc.path, nil))
		w := serve(replicaSrv, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("replica %s %s = %d, want 403", tc.method, tc.path, w.Code)
		}
	}

	// 2. Primary daemon allows local callers and denies Assistant Keys with 403.
	setTestAPIKey(t, database)
	primarySrv := NewServer(database, ServerConfig{
		Addr:          ":0",
		CredentialDir: t.TempDir(),
		MigrationOptions: []migration.Option{
			migration.WithPluginCandidates(nil),
		},
	})

	// Create an Assistant Key matching vault_ak_<43 chars> (52 chars total).
	rawAssistantKey := "vault_ak_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	sum := sha256.Sum256([]byte(rawAssistantKey))
	digest := hex.EncodeToString(sum[:])
	if _, err := database.CreateAssistantKey(context.Background(), "test-assistant", digest); err != nil {
		t.Fatalf("CreateAssistantKey: %v", err)
	}

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/migrations/appdata/detect"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/discover"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/verify"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/artifacts/1/contents"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-plan"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-approve"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-restore"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/cutover"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/complete"},
	} {
		req := boundaryRequest(tc.method, tc.path, remotePeer, lanHost, map[string]string{
			"X-API-Key": rawAssistantKey,
		})
		w := serve(primarySrv, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("assistant key %s %s = %d, want 403 (body=%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// Local caller succeeds on detect and manual discover.
	w := serve(primarySrv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/detect", nil)))
	if w.Code != http.StatusOK {
		t.Fatalf("local GET /detect = %d, want 200", w.Code)
	}

	body := bytes.NewBufferString(`{"mode":"manual","source_path":"` + filepath.ToSlash(backupDir) + `"}`)
	w = serve(primarySrv, asLocal(httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", body)))
	if w.Code != http.StatusOK {
		t.Fatalf("local POST /sessions/discover = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}
