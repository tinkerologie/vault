package handlers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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

func newTestMigrationVerifyRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *migration.Service, *int) {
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
		r.Get("/sessions/{id}", h.GetSession)
		r.Post("/sessions/{id}/verify", h.VerifySession)
		r.Post("/sessions/{id}/cancel", h.CancelOperation)
		r.Get("/sessions/{id}/artifacts/{artifactId}/contents", h.BrowseArtifactContents)
	})
	return r, svc, &hookCalls
}

func writeTarGzBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gw.Close()
	return buf.Bytes()
}

func TestMigrationVerifyAndBrowseHandlers(t *testing.T) {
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
		"/mnt/user/appdata/mosquitto/data.db":        "db\n",
	})
	if err := os.WriteFile(filepath.Join(setDir, "mosquitto.tar.gz"), goodTar, 0o644); err != nil {
		t.Fatal(err)
	}
	hostileTar := writeTarGzBytes(t, map[string]string{
		"../evil.txt": "nope",
	})
	if err := os.WriteFile(filepath.Join(setDir, "hostile.tar.gz"), hostileTar, 0o644); err != nil {
		t.Fatal(err)
	}

	r, svc, hookCalls := newTestMigrationVerifyRouter(t)

	// 1. Discover session.
	discBody, _ := json.Marshal(migration.DiscoverRequest{Mode: "manual", SourcePath: backupDir})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewReader(discBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}

	byName := make(map[string]migration.ArtifactView)
	for _, a := range sess.Sets[0].Artifacts {
		byName[a.ArtifactName] = a
	}

	// 2. POST /sessions/{id}/verify (sync)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/verify", sess.ID), bytes.NewBufferString(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("sync verify: got %d body=%s", w.Code, w.Body.String())
	}
	var vRes migration.VerifyResult
	if err := json.Unmarshal(w.Body.Bytes(), &vRes); err != nil || vRes.Status != "completed" {
		t.Fatalf("unexpected verify result: %+v err=%v", vRes, err)
	}
	if *hookCalls < 2 {
		t.Fatalf("expected configChangeHook called for verify, got %d", *hookCalls)
	}

	// 3. POST /sessions/{id}/verify (background -> 202 Accepted)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/verify", sess.ID), bytes.NewBufferString(`{"background":true,"force":true}`)))
	if w.Code != http.StatusAccepted {
		t.Fatalf("background verify: got %d, want 202 body=%s", w.Code, w.Body.String())
	}
	svc.WaitBackground()

	// 4. GET /sessions/{id}/artifacts/{artifactId}/contents (good archive + pagination + prefix)
	mosqID := byName["mosquitto.tar.gz"].ID
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/contents?limit=1&offset=0&prefix=mnt/user/appdata/mosquitto", sess.ID, mosqID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("browse good: got %d body=%s", w.Code, w.Body.String())
	}
	var bRes migration.BrowseResult
	if err := json.Unmarshal(w.Body.Bytes(), &bRes); err != nil {
		t.Fatalf("unmarshal browse: %v", err)
	}
	if bRes.TotalEntries != 2 || len(bRes.Entries) != 1 || !bRes.Truncated {
		t.Fatalf("unexpected browse pagination: %+v", bRes)
	}

	// 5. Hostile archive returns 422 Unprocessable Entity.
	hostileID := byName["hostile.tar.gz"].ID
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/contents", sess.ID, hostileID), nil))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("browse hostile: got %d, want 422 body=%s", w.Code, w.Body.String())
	}

	// 6. Non-archive artifact returns 400 Bad Request.
	logID := byName["backup.log"].ID
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/contents", sess.ID, logID), nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("browse non-archive: got %d, want 400", w.Code)
	}

	// 7. Validation & error cases.
	for _, tc := range []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/abc/verify", "", http.StatusBadRequest},
		{http.MethodPost, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/verify", sess.ID), "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/v1/migrations/appdata/sessions/99999/verify", "{}", http.StatusNotFound},
		{http.MethodGet, "/api/v1/migrations/appdata/sessions/abc/artifacts/1/contents", "", http.StatusBadRequest},
		{http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/abc/contents", sess.ID), "", http.StatusBadRequest},
		{http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/contents?limit=-1", sess.ID, mosqID), "", http.StatusBadRequest},
		{http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/contents?offset=abc", sess.ID, mosqID), "", http.StatusBadRequest},
		{http.MethodGet, fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/99999/contents", sess.ID), "", http.StatusNotFound},
	} {
		w = httptest.NewRecorder()
		var bodyReader *bytes.Buffer
		if tc.body != "" {
			bodyReader = bytes.NewBufferString(tc.body)
		} else {
			bodyReader = bytes.NewBuffer(nil)
		}
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, bodyReader))
		if w.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d (body=%s)", tc.method, tc.path, w.Code, tc.want, w.Body.String())
		}
	}
}
