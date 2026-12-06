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

func newTestMigrationRestoreRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *migration.Service, *int) {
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
		r.Post("/sessions/discover", h.Discover)
		r.Post("/sessions/{id}/import", h.ImportSets)
		r.Post("/sessions/{id}/artifacts/{artifactId}/restore", h.RestoreArtifact)
	})
	return r, svc, &hookCalls
}

func TestMigrationRestoreHandler(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "backups")
	setDir := filepath.Join(backupDir, "ab_20261206_153052")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goodTar := writeTarGzBytes(t, map[string]string{
		"/mnt/user/appdata/mosquitto/mosquitto.conf": "listener 1883\n",
	})
	if err := os.WriteFile(filepath.Join(setDir, "mosquitto.tar.gz"), goodTar, 0o644); err != nil {
		t.Fatal(err)
	}
	vmTar := writeTarGzBytes(t, map[string]string{
		"etc/libvirt/qemu/ubuntu.xml": "<domain/>",
	})
	if err := os.WriteFile(filepath.Join(setDir, "vm_meta.tgz"), vmTar, 0o644); err != nil {
		t.Fatal(err)
	}
	hostileTar := writeTarGzBytes(t, map[string]string{
		"../evil.txt": "nope",
	})
	if err := os.WriteFile(filepath.Join(setDir, "hostile.tar.gz"), hostileTar, 0o644); err != nil {
		t.Fatal(err)
	}

	r, _, hookCalls := newTestMigrationRestoreRouter(t)

	// 1. Discover session.
	discBody, _ := json.Marshal(migration.DiscoverRequest{Mode: "manual", SourcePath: backupDir})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewReader(discBody))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("discover status=%d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}

	var mosqID, vmID, hostileID, logID int64
	for _, a := range sess.Sets[0].Artifacts {
		switch a.ArtifactName {
		case "mosquitto.tar.gz":
			mosqID = a.ID
		case "vm_meta.tgz":
			vmID = a.ID
		case "hostile.tar.gz":
			hostileID = a.ID
		case "backup.log":
			logID = a.ID
		}
	}

	postRestore := func(url, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 2. Successful container archive restore to alternate destination.
	destDir := filepath.Join(t.TempDir(), "restore-mosq")
	body, _ := json.Marshal(migration.RestoreArtifactRequest{DestinationPath: destDir})
	w = postRestore(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, mosqID), string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("restore mosquitto status=%d body=%s", w.Code, w.Body.String())
	}
	var res migration.RestoreArtifactResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal restore result: %v", err)
	}
	if res.FilesRestored != 1 || res.ExportOnly || res.ArtifactType != migration.ArtifactTypeContainerArchive {
		t.Errorf("unexpected restore result: %+v", res)
	}
	if *hookCalls < 2 {
		t.Errorf("expected configChangeHook called on restore, got %d", *hookCalls)
	}

	// 3. Collision without overwrite -> 409 Conflict.
	w = postRestore(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, mosqID), string(body))
	if w.Code != http.StatusConflict {
		t.Errorf("collision status=%d, want 409; body=%s", w.Code, w.Body.String())
	}

	// 4. VM metadata export-only -> 200 OK with export_only=true.
	vmDest := filepath.Join(t.TempDir(), "restore-vm")
	vmBody, _ := json.Marshal(migration.RestoreArtifactRequest{DestinationPath: vmDest})
	w = postRestore(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, vmID), string(vmBody))
	if w.Code != http.StatusOK {
		t.Fatalf("restore vm_meta status=%d body=%s", w.Code, w.Body.String())
	}
	var vmRes migration.RestoreArtifactResult
	_ = json.Unmarshal(w.Body.Bytes(), &vmRes)
	if !vmRes.ExportOnly {
		t.Errorf("expected vm_meta ExportOnly=true")
	}

	// 5. Unsupported artifact (backup.log) -> 422 Unprocessable Entity.
	w = postRestore(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, logID), string(vmBody))
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("unsupported artifact status=%d, want 422; body=%s", w.Code, w.Body.String())
	}

	// 6. Hostile archive -> 422 Unprocessable Entity.
	w = postRestore(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, hostileID), string(vmBody))
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("hostile archive status=%d, want 422; body=%s", w.Code, w.Body.String())
	}

	// 7. Invalid inputs -> 400 Bad Request, not found -> 404 Not Found.
	badCases := []struct {
		url  string
		body string
		want int
	}{
		{"/api/v1/migrations/appdata/sessions/abc/artifacts/1/restore", `{"destination_path":"/tmp/x"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/abc/restore", sess.ID), `{"destination_path":"/tmp/x"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, mosqID), `{bad`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/restore", sess.ID, mosqID), `{"destination_path":"/etc/bad"}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/9999/artifacts/%d/restore", mosqID), string(vmBody), http.StatusNotFound},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/9999/restore", sess.ID), string(vmBody), http.StatusNotFound},
	}
	for _, tc := range badCases {
		w := postRestore(tc.url, tc.body)
		if w.Code != tc.want {
			t.Errorf("POST %s body=%s -> status=%d, want %d (resp=%s)", tc.url, tc.body, w.Code, tc.want, w.Body.String())
		}
	}
}
