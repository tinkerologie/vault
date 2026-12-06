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

type stubInPlaceLifecycle struct {
	running map[string]bool
	stopped []string
	started []string
}

func (s *stubInPlaceLifecycle) IsRunning(_ context.Context, name string) (bool, bool, error) {
	r, ok := s.running[name]
	return r, ok, nil
}

func (s *stubInPlaceLifecycle) Stop(_ context.Context, name string) error {
	s.stopped = append(s.stopped, name)
	s.running[name] = false
	return nil
}

func (s *stubInPlaceLifecycle) Start(_ context.Context, name string) error {
	s.started = append(s.started, name)
	s.running[name] = true
	return nil
}

func newTestMigrationInPlaceRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *int) {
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
		r.Post("/sessions/{id}/artifacts/{artifactId}/inplace-plan", h.BuildInPlacePlan)
		r.Post("/sessions/{id}/artifacts/{artifactId}/inplace-approve", h.ApproveInPlacePlan)
		r.Post("/sessions/{id}/artifacts/{artifactId}/inplace-restore", h.ExecuteInPlaceRestore)
	})
	return r, &hookCalls
}

func TestMigrationInPlaceHandler(t *testing.T) {
	root := t.TempDir()
	hostRoot := filepath.Join(root, "host")
	backupDir := filepath.Join(root, "backups")
	setDir := filepath.Join(backupDir, "ab_20261206_153052")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hostRoot, "mnt/user/appdata/mosquitto"), 0o755); err != nil {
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
	unsafeTar := writeTarGzBytes(t, map[string]string{
		"/etc/passwd": "nope",
	})
	if err := os.WriteFile(filepath.Join(setDir, "unsafe.tar.gz"), unsafeTar, 0o644); err != nil {
		t.Fatal(err)
	}

	lc := &stubInPlaceLifecycle{running: map[string]bool{"mosquitto": true}}
	r, hookCalls := newTestMigrationInPlaceRouter(
		t,
		migration.WithContainerLifecycle(lc),
		migration.WithInPlaceHostRoot(hostRoot),
	)

	post := func(url, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// Discover session.
	discBody, _ := json.Marshal(migration.DiscoverRequest{Mode: "manual", SourcePath: backupDir})
	w := post("/api/v1/migrations/appdata/sessions/discover", string(discBody))
	if w.Code != http.StatusOK {
		t.Fatalf("discover status=%d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}

	var mosqID, vmID, unsafeID int64
	for _, a := range sess.Sets[0].Artifacts {
		switch a.ArtifactName {
		case "mosquitto.tar.gz":
			mosqID = a.ID
		case "vm_meta.tgz":
			vmID = a.ID
		case "unsafe.tar.gz":
			unsafeID = a.ID
		}
	}

	// 1. Plan -> 200 OK.
	planURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/inplace-plan", sess.ID, mosqID)
	approveURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/inplace-approve", sess.ID, mosqID)
	execURL := fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/inplace-restore", sess.ID, mosqID)

	w = post(planURL, "")
	if w.Code != http.StatusOK {
		t.Fatalf("inplace-plan status=%d body=%s", w.Code, w.Body.String())
	}
	var plan migration.InPlacePlan
	if err := json.Unmarshal(w.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.PlanHash == "" || len(plan.ContainersToStop) != 1 {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	// 2. Approve with confirmed=false -> 400.
	w = post(approveURL, fmt.Sprintf(`{"plan_hash":%q,"confirmed":false}`, plan.PlanHash))
	if w.Code != http.StatusBadRequest {
		t.Errorf("unconfirmed approve status=%d, want 400", w.Code)
	}

	// 3. Approve with wrong plan_hash -> 409.
	w = post(approveURL, `{"plan_hash":"stale-hash","confirmed":true}`)
	if w.Code != http.StatusConflict {
		t.Errorf("mismatched hash approve status=%d, want 409", w.Code)
	}

	// 4. Approve with matching plan_hash -> 200.
	w = post(approveURL, fmt.Sprintf(`{"plan_hash":%q,"confirmed":true,"approved_by":"admin"}`, plan.PlanHash))
	if w.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", w.Code, w.Body.String())
	}
	var appr migration.InPlaceApprovalResult
	if err := json.Unmarshal(w.Body.Bytes(), &appr); err != nil {
		t.Fatal(err)
	}

	// 5. Execute -> 200.
	w = post(execURL, fmt.Sprintf(`{"approval_id":%d,"plan_hash":%q}`, appr.ApprovalID, appr.PlanHash))
	if w.Code != http.StatusOK {
		t.Fatalf("execute status=%d body=%s", w.Code, w.Body.String())
	}
	var res migration.InPlaceRestoreResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "completed" || res.FilesRestored != 1 {
		t.Fatalf("unexpected restore result: %+v", res)
	}
	if *hookCalls < 3 {
		t.Errorf("expected configChangeHook called on discover, approve, execute; got %d", *hookCalls)
	}

	// 6. Replay execution -> 409 Conflict.
	w = post(execURL, fmt.Sprintf(`{"approval_id":%d}`, appr.ApprovalID))
	if w.Code != http.StatusConflict {
		t.Errorf("replay status=%d, want 409; body=%s", w.Code, w.Body.String())
	}

	// 7. VM metadata -> 422 Unprocessable Entity.
	w = post(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/inplace-plan", sess.ID, vmID), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("vm_meta inplace-plan status=%d, want 422; body=%s", w.Code, w.Body.String())
	}

	// 8. Unsafe target (/etc/passwd) -> 422 Unprocessable Entity.
	w = post(fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/%d/inplace-plan", sess.ID, unsafeID), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("unsafe inplace-plan status=%d, want 422; body=%s", w.Code, w.Body.String())
	}

	// 9. Bad IDs, bad JSON, missing resources.
	badCases := []struct {
		url  string
		body string
		want int
	}{
		{"/api/v1/migrations/appdata/sessions/abc/artifacts/1/inplace-plan", "", http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/abc/inplace-plan", sess.ID), "", http.StatusBadRequest},
		{"/api/v1/migrations/appdata/sessions/abc/artifacts/1/inplace-approve", `{}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/abc/inplace-approve", sess.ID), `{}`, http.StatusBadRequest},
		{approveURL, `{bad`, http.StatusBadRequest},
		{"/api/v1/migrations/appdata/sessions/abc/artifacts/1/inplace-restore", `{}`, http.StatusBadRequest},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/artifacts/abc/inplace-restore", sess.ID), `{}`, http.StatusBadRequest},
		{execURL, `{bad`, http.StatusBadRequest},
		{execURL, `{"approval_id":0}`, http.StatusBadRequest},
		{execURL, `{"approval_id":99999}`, http.StatusNotFound},
		{fmt.Sprintf("/api/v1/migrations/appdata/sessions/99999/artifacts/%d/inplace-plan", mosqID), "", http.StatusNotFound},
	}
	for _, tc := range badCases {
		w := post(tc.url, tc.body)
		if w.Code != tc.want {
			t.Errorf("POST %s body=%s -> status=%d, want %d (resp=%s)", tc.url, tc.body, w.Code, tc.want, w.Body.String())
		}
	}
}
