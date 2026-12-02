package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/config"
)

func TestSetSnapshotPath_FailedApplyDoesNotPersistBootCfgOrOverride(t *testing.T) {
	t.Parallel()
	h, d := settingsHandler458(t, nil)
	dir, err := os.MkdirTemp("/tmp", "vault-snap-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	cfgPath := filepath.Join(dir, "vault.cfg")
	prevSnap := filepath.Join(dir, "old", "vault.db")
	newDir := filepath.Join(dir, "new")
	if err := os.MkdirAll(filepath.Dir(prevSnap), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("snapshot_path_override", prevSnap); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteCfgValue(cfgPath, "SNAPSHOT_PATH", prevSnap); err != nil {
		t.Fatal(err)
	}

	h.SetCfgPathForTest(cfgPath)
	h.SetSnapshotManager(&snapMgr458{err: errors.New("disk full")})

	body := `{"snapshot_path":"` + filepath.Join(newDir, "vault.db") + `"}`
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(body)))
	wantStatus458(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), "could not be written to the new location") {
		t.Fatalf("expected migration warning, got: %s", w.Body.String())
	}

	if got, _ := d.GetSetting("snapshot_path_override", ""); got != prevSnap {
		t.Errorf("snapshot_path_override = %q, want %q (must roll back on apply failure)", got, prevSnap)
	}
	if got := config.ReadCfgValue(cfgPath, "SNAPSHOT_PATH", ""); got != prevSnap {
		t.Errorf("vault.cfg SNAPSHOT_PATH = %q, want %q (must not persist failed path)", got, prevSnap)
	}
}
