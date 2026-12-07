package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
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
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/complete"},
	} {
		req := asLocal(httptest.NewRequest(tc.method, tc.path, nil))
		w := serve(replicaSrv, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("replica %s %s = %d, want 403", tc.method, tc.path, w.Code)
		}
	}

	// 2. Primary daemon allows local callers and denies Assistant Keys with 403.
	apiKey := setTestAPIKey(t, database)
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

	// 3. Remote API key caller is refused 403 on LocalOnly inplace-approve.
	remoteApproveReq := boundaryRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/1/artifacts/1/inplace-approve", remotePeer, lanHost, map[string]string{
		"X-API-Key": apiKey,
	})
	wRemote := serve(primarySrv, remoteApproveReq)
	if wRemote.Code != http.StatusForbidden {
		t.Errorf("remote API key POST /inplace-approve = %d, want 403 (body=%s)", wRemote.Code, wRemote.Body.String())
	}

	// Local caller succeeds on detect and manual discover.
	w := serve(primarySrv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/migrations/appdata/detect", nil)))
	if w.Code != http.StatusOK {
		t.Fatalf("local GET /detect = %d, want 200", w.Code)
	}

	// Retired Validate, Unlock, and Cutover routes return 404 (#807).
	for _, retired := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/schedules/main/validate"},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/1/schedules/main/unlock"},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/1/cutover"},
	} {
		wRetired := serve(primarySrv, asLocal(httptest.NewRequest(retired.method, retired.path, nil)))
		if wRetired.Code != http.StatusNotFound {
			t.Errorf("retired route %s %s = %d, want 404", retired.method, retired.path, wRetired.Code)
		}
	}

	body := bytes.NewBufferString(`{"mode":"manual","source_path":"` + filepath.ToSlash(backupDir) + `"}`)
	w = serve(primarySrv, asLocal(httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", body)))
	if w.Code != http.StatusOK {
		t.Fatalf("local POST /sessions/discover = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}

func TestLegacyHistoryJobAndReadOnlyStorageMutationGuards(t *testing.T) {
	database := testDB(t)
	srv := NewServer(database, ServerConfig{
		Addr:          ":0",
		CredentialDir: t.TempDir(),
		MigrationOptions: []migration.Option{
			migration.WithPluginCandidates(nil),
		},
	})

	destDir := t.TempDir()
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Legacy AppData ReadOnly",
		Type:            "local",
		Config:          fmt.Sprintf(`{"path":%q}`, destDir),
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	legacyJobID, err := database.CreateJob(db.Job{
		Name:          "AppData Backup (Legacy)",
		StorageDestID: destID,
		Enabled:       false,
		JobKind:       db.JobKindLegacyHistory,
	})
	if err != nil {
		t.Fatalf("CreateJob legacy: %v", err)
	}

	// 1. DELETE /api/v1/jobs/{id} refuses deleting a Legacy History Job (with or without deleteFiles).
	for _, query := range []string{"", "?deleteFiles=true"} {
		req := asLocal(httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/jobs/%d%s", legacyJobID, query), nil))
		w := serve(srv, req)
		if w.Code != http.StatusConflict {
			t.Errorf("DELETE /api/v1/jobs/%d%s = %d, want 409 (body=%s)", legacyJobID, query, w.Code, w.Body.String())
		}
	}
	if _, err := database.GetJob(legacyJobID); err != nil {
		t.Fatalf("expected legacy history job to still exist after refused delete: %v", err)
	}

	// 2. PUT /api/v1/storage/{id} refuses mutating a read-only legacy destination.
	putBody := bytes.NewBufferString(`{"name":"Renamed","backup_database_enabled":true}`)
	putReq := asLocal(httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/storage/%d", destID), putBody))
	wPut := serve(srv, putReq)
	if wPut.Code != http.StatusConflict {
		t.Errorf("PUT /api/v1/storage/%d = %d, want 409 (body=%s)", destID, wPut.Code, wPut.Body.String())
	}

	// 3. DELETE /api/v1/storage/{id} refuses deleting a read-only legacy destination even with force=true&deleteFiles=true.
	for _, query := range []string{"", "?force=true", "?force=true&deleteFiles=true"} {
		delReq := asLocal(httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/storage/%d%s", destID, query), nil))
		wDel := serve(srv, delReq)
		if wDel.Code != http.StatusConflict {
			t.Errorf("DELETE /api/v1/storage/%d%s = %d, want 409 (body=%s)", destID, query, wDel.Code, wDel.Body.String())
		}
	}
	if _, err := database.GetStorageDestination(destID); err != nil {
		t.Fatalf("expected read-only legacy destination to still exist after refused delete: %v", err)
	}
}
