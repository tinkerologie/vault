package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/config"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/fsstat"
)

func newHybridTestSettingsHandler(t *testing.T) (*SettingsHandler, *db.SnapshotManager, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "working", "vault.db")
	if err := os.MkdirAll(filepath.Dir(dbFile), 0o755); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(dbFile)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	snapPath := filepath.Join(dir, "pool", ".vault", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")
	cfgPath := filepath.Join(dir, "boot", "vault.cfg")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	sm := db.NewSnapshotManager(database, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)

	h := NewSettingsHandler(database, make([]byte, 32))
	h.SetSnapshotManager(sm)
	h.SetCfgPath(cfgPath)
	return h, sm, cfgPath, snapPath, usbPath
}

func TestGetDatabaseInfo_USBBackupEnabledDefaultAndDisabled(t *testing.T) {
	t.Parallel()

	// Legacy USB mode defaults to true.
	hLegacy := newTestSettingsHandler(t)
	w := httptest.NewRecorder()
	hLegacy.GetDatabaseInfo(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/database", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("legacy status = %d", w.Code)
	}
	var legacyResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &legacyResp); err != nil {
		t.Fatal(err)
	}
	if legacyResp["usb_backup_enabled"] != true {
		t.Fatalf("legacy usb_backup_enabled = %v, want true", legacyResp["usb_backup_enabled"])
	}

	// Hybrid mode reflects SnapshotManager state.
	h, sm, _, _, _ := newHybridTestSettingsHandler(t)
	w = httptest.NewRecorder()
	h.GetDatabaseInfo(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/database", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("hybrid status = %d", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["usb_backup_enabled"] != true {
		t.Fatalf("hybrid usb_backup_enabled = %v, want true", resp["usb_backup_enabled"])
	}

	_ = sm.SetUSBBackupEnabled(false)
	w = httptest.NewRecorder()
	h.GetDatabaseInfo(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/database", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["usb_backup_enabled"] != false {
		t.Fatalf("disabled hybrid usb_backup_enabled = %v, want false", resp["usb_backup_enabled"])
	}
}

func TestUpdate_RejectsProtectedUSBBackupEnabled(t *testing.T) {
	t.Parallel()
	h := newTestSettingsHandler(t)
	w := httptest.NewRecorder()
	h.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(`{"usb_backup_enabled":"false"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestSetDatabaseSettings_ValidationAndNoSideEffects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		hybrid bool
		body   string
	}{
		{name: "empty object", hybrid: true, body: `{}`},
		{name: "null toggle", hybrid: true, body: `{"usb_backup_enabled":null}`},
		{name: "string toggle", hybrid: true, body: `{"usb_backup_enabled":"false"}`},
		{name: "numeric toggle", hybrid: true, body: `{"usb_backup_enabled":0}`},
		{name: "null snapshot_path", hybrid: true, body: `{"snapshot_path":null}`},
		{name: "toggle outside hybrid mode", hybrid: false, body: `{"usb_backup_enabled":false}`},
		{name: "invalid snapshot_path with valid toggle", hybrid: true, body: `{"snapshot_path":"/etc/passwd","usb_backup_enabled":false}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var h *SettingsHandler
			var cfgPath string
			var sm *db.SnapshotManager
			if tc.hybrid {
				h, sm, cfgPath, _, _ = newHybridTestSettingsHandler(t)
			} else {
				h = newTestSettingsHandler(t)
				cfgPath = filepath.Join(t.TempDir(), "vault.cfg")
				h.SetCfgPath(cfgPath)
			}

			w := httptest.NewRecorder()
			h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(tc.body)))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
				t.Errorf("vault.cfg should not be created on rejected request")
			}
			if v, _ := h.db.GetSetting("usb_backup_enabled", ""); v != "" {
				t.Errorf("sqlite usb_backup_enabled = %q, want empty", v)
			}
			if sm != nil && !sm.USBBackupEnabled() {
				t.Errorf("SnapshotManager USBBackupEnabled changed on rejected request")
			}
		})
	}
}

func TestSetDatabaseSettings_ToggleDisableAndEnableLifecycle(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, snapPath, usbPath := newHybridTestSettingsHandler(t)

	// Seed an initial pool snapshot, USB shadow, and custom snapshot override.
	customDir, err := os.MkdirTemp("/tmp", "vault-734-snap-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(customDir) })
	customSnap := filepath.Join(customDir, "vault.db")
	if err := h.db.SetSetting("snapshot_path_override", customSnap); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteCfgValue(cfgPath, "SNAPSHOT_PATH", customSnap); err != nil {
		t.Fatal(err)
	}
	if err := sm.SaveSnapshotAndUSBBackup(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(usbPath+".tmp", []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = snapPath

	configChanged := 0
	h.SetConfigChangeHook(func() { configChanged++ })

	// 1. Disable USB backup (omitting snapshot_path must preserve SNAPSHOT_PATH).
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("disable status = %d, body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["usb_backup_enabled"] != false {
		t.Fatalf("usb_backup_enabled = %v, want false", resp["usb_backup_enabled"])
	}
	if resp["snapshot_path_override"] != customSnap {
		t.Fatalf("snapshot_path_override = %v, want %q preserved", resp["snapshot_path_override"], customSnap)
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "false" {
		t.Fatalf("cfg USB_BACKUP_ENABLED = %q, want false", got)
	}
	if got := config.ReadCfgValue(cfgPath, "SNAPSHOT_PATH", ""); got != customSnap {
		t.Fatalf("cfg SNAPSHOT_PATH = %q, want %q preserved", got, customSnap)
	}
	if got, _ := h.db.GetSetting("usb_backup_enabled", ""); got != "false" {
		t.Fatalf("db usb_backup_enabled = %q, want false", got)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Errorf("usb shadow still exists after disable")
	}
	if _, err := os.Stat(usbPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("usb shadow .tmp still exists after disable")
	}

	// 2. Re-enable USB backup: immediately writes a fresh shadow copy.
	w = httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("enable status = %d, body=%s", w.Code, w.Body.String())
	}
	resp = nil
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["usb_backup_enabled"] != true {
		t.Fatalf("usb_backup_enabled = %v, want true", resp["usb_backup_enabled"])
	}
	if _, hasWarn := resp["usb_backup_warning"]; hasWarn {
		t.Fatalf("unexpected warning on clean enable: %v", resp["usb_backup_warning"])
	}
	if _, err := os.Stat(usbPath); err != nil {
		t.Errorf("fresh USB shadow not written on re-enable: %v", err)
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Fatalf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}
	if configChanged != 2 {
		t.Errorf("configChangeHook calls = %d, want 2", configChanged)
	}
}

func TestSetDatabaseSettings_EnableWarningOnPreflightSkip(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, _, usbPath := newHybridTestSettingsHandler(t)
	_ = sm.SetUSBBackupEnabled(false)
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		return fsstat.FilesystemInfo{FreeBytes: 1024, IsFAT: true, FSType: "vfat/msdos"}, nil
	})

	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["usb_backup_enabled"] != true {
		t.Fatalf("usb_backup_enabled = %v, want true", resp["usb_backup_enabled"])
	}
	warn, _ := resp["usb_backup_warning"].(string)
	if warn == "" {
		t.Fatal("expected usb_backup_warning when immediate shadow refresh is skipped")
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Fatalf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Errorf("skipped shadow write created %s", usbPath)
	}
}

func TestSetDatabaseSettings_CfgFailureAndSQLiteRollback(t *testing.T) {
	t.Parallel()

	t.Run("cfg write failure makes no SQLite or runtime change", func(t *testing.T) {
		t.Parallel()
		h, sm, _, _, usbPath := newHybridTestSettingsHandler(t)
		if err := sm.FlushToUSB(); err != nil {
			t.Fatal(err)
		}
		// Point cfgPath inside a file so WriteCfgValue fails.
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.SetCfgPath(filepath.Join(blocker, "vault.cfg"))

		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
		}
		if !sm.USBBackupEnabled() {
			t.Error("SnapshotManager USBBackupEnabled changed despite cfg error")
		}
		if _, err := os.Stat(usbPath); err != nil {
			t.Errorf("USB shadow removed despite cfg error: %v", err)
		}
		if v, _ := h.db.GetSetting("usb_backup_enabled", ""); v != "" {
			t.Errorf("SQLite setting written despite cfg error: %q", v)
		}
	})

	t.Run("sqlite write failure rolls back vault.cfg", func(t *testing.T) {
		t.Parallel()
		h, sm, cfgPath, _, _ := newHybridTestSettingsHandler(t)
		origCfg := "PORT=24085\nUSB_BACKUP_ENABLED=true\n"
		if err := os.WriteFile(cfgPath, []byte(origCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		failSettingKey458(t, h.db, "usb_backup_enabled")

		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
		}
		gotCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotCfg, []byte(origCfg)) {
			t.Fatalf("vault.cfg not rolled back: got %q, want %q", string(gotCfg), origCfg)
		}
		if !sm.USBBackupEnabled() {
			t.Error("SnapshotManager changed despite SQLite rollback")
		}
	})

	t.Run("sqlite write failure removes newly created vault.cfg on rollback", func(t *testing.T) {
		t.Parallel()
		h, sm, cfgPath, _, _ := newHybridTestSettingsHandler(t)
		// cfgPath does not exist initially.
		failSettingKey458(t, h.db, "usb_backup_enabled")

		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
		}
		if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
			t.Fatalf("newly created vault.cfg should be removed on rollback, err=%v", err)
		}
		if !sm.USBBackupEnabled() {
			t.Error("SnapshotManager changed despite SQLite rollback")
		}
	})
}

func TestSetDatabaseSettings_DisableWarningAndEnableFailedWarning(t *testing.T) {
	t.Parallel()

	t.Run("disable warning when shadow removal fails", func(t *testing.T) {
		t.Parallel()
		h, _, _, _, usbPath := newHybridTestSettingsHandler(t)
		// Create a non-empty directory at usbPath so root.Remove fails.
		if err := os.MkdirAll(filepath.Join(usbPath, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if warn, _ := resp["usb_backup_warning"].(string); !strings.Contains(warn, "removing existing shadow files failed") {
			t.Fatalf("usb_backup_warning = %q, want removal failure warning", warn)
		}
	})

	t.Run("enable warning when shadow write fails", func(t *testing.T) {
		t.Parallel()
		h, sm, _, _, _ := newHybridTestSettingsHandler(t)
		_ = sm.SetUSBBackupEnabled(false)
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		sm.ConfigureUSBBackup(filepath.Join(blocker, "vault.db.backup"), false)

		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":true}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if warn, _ := resp["usb_backup_warning"].(string); !strings.Contains(warn, "immediate shadow refresh failed") {
			t.Fatalf("usb_backup_warning = %q, want immediate shadow refresh failure warning", warn)
		}
	})

	t.Run("combined path and disable", func(t *testing.T) {
		t.Parallel()
		h, sm, cfgPath, _, usbPath := newHybridTestSettingsHandler(t)
		if err := sm.FlushToUSB(); err != nil {
			t.Fatal(err)
		}
		newDir, err := os.MkdirTemp("/tmp", "vault-734-comb-dis-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(newDir) })
		newSnap := filepath.Join(newDir, "vault.db")
		body, _ := json.Marshal(map[string]any{
			"snapshot_path":      newSnap,
			"usb_backup_enabled": false,
		})
		w := httptest.NewRecorder()
		h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		if sm.USBBackupEnabled() {
			t.Error("expected USBBackupEnabled=false")
		}
		if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
			t.Errorf("USB shadow still exists after combined disable")
		}
		if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "false" {
			t.Errorf("cfg USB_BACKUP_ENABLED = %q, want false", got)
		}
		h.SetCfgPath("")
	})
}

func TestSetDatabaseSettings_CombinedPathAndToggle(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, _, usbPath := newHybridTestSettingsHandler(t)
	_ = sm.SetUSBBackupEnabled(false)

	newDir, err := os.MkdirTemp("/tmp", "vault-734-combined-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })
	newSnap := filepath.Join(newDir, "vault.db")

	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      newSnap,
		"usb_backup_enabled": true,
	})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if sm.SnapshotPath() != newSnap {
		t.Errorf("SnapshotPath = %q, want %q", sm.SnapshotPath(), newSnap)
	}
	if !sm.USBBackupEnabled() {
		t.Error("USBBackupEnabled = false, want true")
	}
	if _, err := os.Stat(newSnap); err != nil {
		t.Errorf("new snapshot missing: %v", err)
	}
	if _, err := os.Stat(usbPath); err != nil {
		t.Errorf("USB shadow missing after combined enable: %v", err)
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Errorf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}
	if got := config.ReadCfgValue(cfgPath, "SNAPSHOT_PATH", ""); got != newSnap {
		t.Errorf("cfg SNAPSHOT_PATH = %q, want %q", got, newSnap)
	}

	// Verify only a single rotated copy was created (no redundant second SaveSnapshot).
	rotatedEntries, err := os.ReadDir(filepath.Join(newDir, "rotated"))
	if err != nil {
		t.Fatalf("readdir rotated: %v", err)
	}
	if len(rotatedEntries) != 1 {
		t.Errorf("rotated entry count = %d, want 1 (redundant SaveSnapshot ran?)", len(rotatedEntries))
	}

	// Verify the USB shadow reflects the new snapshot_path_override.
	usbCheckDB, err := db.OpenWithoutDedup(usbPath)
	if err != nil {
		t.Fatalf("open usb shadow: %v", err)
	}
	defer usbCheckDB.Close()
	if got, _ := usbCheckDB.GetSetting("snapshot_path_override", ""); got != newSnap {
		t.Errorf("usb shadow snapshot_path_override = %q, want %q", got, newSnap)
	}

	// Ensure unused errors import check is avoided if needed.
	_ = errors.New
}

func TestSetDatabaseSettings_CombinedPathAndEnableRollbackOnApplyError(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, snapPath, usbPath := newHybridTestSettingsHandler(t)
	_ = sm.SetUSBBackupEnabled(false)

	const prevOverride = ""
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatalf("initial SaveSnapshot: %v", err)
	}

	// Force SetSnapshotPathContext to fail during online backup while passing
	// handler pre-checks: badDir exists, but badSnap+".tmp" is a non-empty dir.
	badDir, err := os.MkdirTemp("/tmp", "vault-734-fail-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(badDir) })
	badSnap := filepath.Join(badDir, "vault.db")
	if err := os.MkdirAll(filepath.Join(badSnap+".tmp", "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      badSnap,
		"usb_backup_enabled": true,
	})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["snapshot_path"] != snapPath {
		t.Errorf("resp snapshot_path = %v, want %q", resp["snapshot_path"], snapPath)
	}
	if resp["snapshot_path_override"] != prevOverride {
		t.Errorf("resp snapshot_path_override = %v, want %q", resp["snapshot_path_override"], prevOverride)
	}
	if resp["usb_backup_enabled"] != true {
		t.Errorf("resp usb_backup_enabled = %v, want true", resp["usb_backup_enabled"])
	}
	mig, _ := resp["migration"].(map[string]any)
	if mig == nil || !strings.Contains(mig["warning"].(string), "could not be written") {
		t.Errorf("expected migration warning, got %v", resp["migration"])
	}

	if got, _ := h.db.GetSetting("snapshot_path_override", ""); got != prevOverride {
		t.Errorf("working DB snapshot_path_override = %q, want %q", got, prevOverride)
	}
	if got := config.ReadCfgValue(cfgPath, "SNAPSHOT_PATH", ""); got == badSnap {
		t.Errorf("cfg SNAPSHOT_PATH = %q, must not persist rejected path", got)
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Errorf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}

	// Neither the old pool snapshot nor the refreshed USB shadow may contain the rejected override.
	for _, artifact := range []struct {
		name string
		path string
	}{
		{name: "old pool snapshot", path: snapPath},
		{name: "refreshed USB shadow", path: usbPath},
	} {
		checkDB, openErr := db.OpenWithoutDedup(artifact.path)
		if openErr != nil {
			t.Fatalf("open %s (%s): %v", artifact.name, artifact.path, openErr)
		}
		got, err := checkDB.GetSetting("snapshot_path_override", "")
		_ = checkDB.Close()
		if err != nil {
			t.Fatalf("read %s setting: %v", artifact.name, err)
		}
		if got != prevOverride {
			t.Errorf("%s snapshot_path_override = %q, want %q (rejected override leaked)", artifact.name, got, prevOverride)
		}
	}
}

func TestSetDatabaseSettings_PropagatesCanceledContext(t *testing.T) {
	t.Parallel()
	h, sm, _, _, usbPath := newHybridTestSettingsHandler(t)
	_ = sm.SetUSBBackupEnabled(false)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":true}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if warn, _ := resp["usb_backup_warning"].(string); !strings.Contains(warn, context.Canceled.Error()) {
		t.Errorf("usb_backup_warning = %q, want context canceled error", warn)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Errorf("USB shadow should not be written on canceled context")
	}
}

func TestSetDatabaseSettings_VaultCfgWriteFailurePreservesOldRecoveryCopies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldDir, err := os.MkdirTemp("/tmp", "vault-cfg-fail-old-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(oldDir) })
	newDir, err := os.MkdirTemp("/tmp", "vault-cfg-fail-new-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })

	oldSnap := filepath.Join(oldDir, "vault.db")
	oldDedup := filepath.Join(oldDir, "dedup.db")
	workingDB := filepath.Join(dir, "working", "vault.db")
	if err := os.MkdirAll(filepath.Dir(workingDB), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenWithOptions(workingDB, db.OpenOptions{DedupPath: oldDedup})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(db.DedupPack{ID: "p-preserve", StorageID: destID, Path: "_vault/packs/p-preserve", SizeBytes: 64, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("snapshot_path_override", oldSnap); err != nil {
		t.Fatal(err)
	}

	sm := db.NewSnapshotManager(d, oldSnap, oldSnap)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	rotatedBefore, err := os.ReadDir(filepath.Join(oldDir, "rotated"))
	if err != nil || len(rotatedBefore) == 0 {
		t.Fatalf("expected rotated snapshot copy before test (len=%d, err=%v)", len(rotatedBefore), err)
	}

	// Point cfgPath to an existing directory so config.WriteCfgValue always fails
	// (including when running as root).
	unwritableCfg := filepath.Join(dir, "cfg-is-a-dir")
	if err := os.MkdirAll(unwritableCfg, 0o755); err != nil {
		t.Fatal(err)
	}

	h := NewSettingsHandler(d, make([]byte, 32))
	h.SetSnapshotManager(sm)
	h.SetCfgPath(unwritableCfg)

	newSnap := filepath.Join(newDir, "vault.db")
	body, _ := json.Marshal(map[string]any{"snapshot_path": newSnap})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}

	// Old snapshot, rotated copies, and old dedup.db must remain intact.
	if _, err := os.Stat(oldSnap); err != nil {
		t.Errorf("old snapshot missing after vault.cfg failure: %v", err)
	}
	rotatedAfter, err := os.ReadDir(filepath.Join(oldDir, "rotated"))
	if err != nil || len(rotatedAfter) != len(rotatedBefore) {
		t.Errorf("rotated copies disturbed: got %d, want %d (err=%v)", len(rotatedAfter), len(rotatedBefore), err)
	}
	if _, err := os.Stat(oldDedup); err != nil {
		t.Errorf("old dedup.db missing after vault.cfg failure: %v", err)
	}
	if d.DedupPath() != oldDedup {
		t.Errorf("d.DedupPath() = %q, want %q", d.DedupPath(), oldDedup)
	}
	if has, err := d.HasDedupPacks(t.Context(), destID); err != nil || !has {
		t.Errorf("old dedup.db data lost after rollback: has=%v err=%v", has, err)
	}
	if sm.SnapshotPath() != oldSnap {
		t.Errorf("sm.SnapshotPath() = %q, want %q", sm.SnapshotPath(), oldSnap)
	}
	if got, _ := d.GetSetting("snapshot_path_override", ""); got != oldSnap {
		t.Errorf("snapshot_path_override = %q, want %q", got, oldSnap)
	}

	// Staged new snapshot and dedup.db at the failed destination must be cleaned up.
	if _, err := os.Stat(newSnap); !os.IsNotExist(err) {
		t.Errorf("failed target snapshot %s left behind", newSnap)
	}
	if _, err := os.Stat(filepath.Join(newDir, "dedup.db")); !os.IsNotExist(err) {
		t.Errorf("failed target dedup.db left behind")
	}
}

type commitOverrideSnapshotManager struct {
	*db.SnapshotManager
	onCommit func(func() error) error
}

func (m *commitOverrideSnapshotManager) SetSnapshotPathWithCommitContext(ctx context.Context, newPath string, commitFn func() error) (*db.SnapshotMigration, error) {
	return m.SnapshotManager.SetSnapshotPathWithCommitContext(ctx, newPath, func() error {
		if m.onCommit != nil {
			return m.onCommit(commitFn)
		}
		return commitFn()
	})
}

func TestSetDatabaseSettings_CombinedPathAndDisableRollbackOnCfgFailure(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, snapPath, usbPath := newHybridTestSettingsHandler(t)
	if err := os.WriteFile(cfgPath, []byte("USB_BACKUP_ENABLED=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetSetting("usb_backup_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	if err := sm.FlushToUSB(); err != nil {
		t.Fatal(err)
	}
	usbContentBefore, err := os.ReadFile(usbPath)
	if err != nil {
		t.Fatalf("read initial USB shadow: %v", err)
	}

	h.SetSnapshotManager(&commitOverrideSnapshotManager{
		SnapshotManager: sm,
		onCommit: func(func() error) error {
			return errors.New("simulated SNAPSHOT_PATH write failure")
		},
	})

	newDir, err := os.MkdirTemp("/tmp", "vault-comb-dis-cfgfail-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })
	newSnap := filepath.Join(newDir, "vault.db")

	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      newSnap,
		"usb_backup_enabled": false,
	})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}

	if !sm.USBBackupEnabled() {
		t.Error("USBBackupEnabled() = false, want true after cfg commit failure")
	}
	if sm.SnapshotPath() != snapPath {
		t.Errorf("SnapshotPath() = %q, want %q", sm.SnapshotPath(), snapPath)
	}
	usbContentAfter, err := os.ReadFile(usbPath)
	if err != nil {
		t.Fatalf("existing vault.db.backup deleted despite cfg commit failure: %v", err)
	}
	if !bytes.Equal(usbContentAfter, usbContentBefore) {
		t.Errorf("vault.db.backup modified despite rollback")
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Errorf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}
	if got, _ := h.db.GetSetting("usb_backup_enabled", ""); got != "true" {
		t.Errorf("sqlite usb_backup_enabled = %q, want true", got)
	}
	if _, err := os.Stat(newSnap); !os.IsNotExist(err) {
		t.Errorf("staged snapshot %s left behind after failure", newSnap)
	}
}

func TestSetDatabaseSettings_CombinedPathAndDisableRollbackOnApplyError(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, snapPath, usbPath := newHybridTestSettingsHandler(t)
	if err := os.WriteFile(cfgPath, []byte("USB_BACKUP_ENABLED=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetSetting("usb_backup_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	if err := sm.FlushToUSB(); err != nil {
		t.Fatal(err)
	}

	badDir, err := os.MkdirTemp("/tmp", "vault-comb-dis-applyfail-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(badDir) })
	badSnap := filepath.Join(badDir, "vault.db")
	if err := os.MkdirAll(filepath.Join(badSnap+".tmp", "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      badSnap,
		"usb_backup_enabled": false,
	})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if !sm.USBBackupEnabled() {
		t.Error("USBBackupEnabled() = false, want true when SetSnapshotPath fails")
	}
	if sm.SnapshotPath() != snapPath {
		t.Errorf("SnapshotPath() = %q, want %q", sm.SnapshotPath(), snapPath)
	}
	if _, err := os.Stat(usbPath); err != nil {
		t.Errorf("existing vault.db.backup removed despite SetSnapshotPath failure: %v", err)
	}
	if got := config.ReadCfgValue(cfgPath, config.USBBackupEnabledCfgKey, ""); got != "true" {
		t.Errorf("cfg USB_BACKUP_ENABLED = %q, want true", got)
	}
	if got, _ := h.db.GetSetting("usb_backup_enabled", ""); got != "true" {
		t.Errorf("sqlite usb_backup_enabled = %q, want true", got)
	}
}

func TestSetDatabaseSettings_CombinedPathAndEnableRollbackPolicyOnCfgFailure(t *testing.T) {
	t.Parallel()
	h, sm, cfgPath, _, _ := newHybridTestSettingsHandler(t)
	_ = sm.SetUSBBackupEnabled(false)
	if err := os.WriteFile(cfgPath, []byte("USB_BACKUP_ENABLED=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetSetting("usb_backup_enabled", "false"); err != nil {
		t.Fatal(err)
	}

	h.SetSnapshotManager(&commitOverrideSnapshotManager{
		SnapshotManager: sm,
		onCommit: func(func() error) error {
			return errors.New("simulated SNAPSHOT_PATH write failure")
		},
	})

	newDir, err := os.MkdirTemp("/tmp", "vault-comb-en-cfgfail-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })
	newSnap := filepath.Join(newDir, "vault.db")

	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      newSnap,
		"usb_backup_enabled": true,
	})
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
	if sm.USBBackupEnabled() {
		t.Error("USBBackupEnabled() = true, want false restored by SetUSBBackupPolicy(prevUSBEnabled)")
	}
}

func TestSetDatabaseSettings_ErrorBranchesAndHelpers(t *testing.T) {
	t.Parallel()

	// Invalid JSON type for snapshot_path and invalid location rejected, and lazy databaseMu initialization works.
	h, _, cfgPath, _, _ := newHybridTestSettingsHandler(t)
	h.databaseMu = nil
	wType := httptest.NewRecorder()
	h.SetSnapshotPath(wType, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"snapshot_path":123}`)))
	if wType.Code != http.StatusBadRequest {
		t.Fatalf("non-string snapshot_path status = %d, want 400", wType.Code)
	}
	w := httptest.NewRecorder()
	h.SetSnapshotPath(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"snapshot_path":"/etc/passwd"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid snapshot_path status = %d, want 400", w.Code)
	}
	if h.databaseMu == nil {
		t.Error("expected databaseMu to stay non-nil")
	}

	// snapshot_path_override write error rolls back vault.cfg and usb_backup_enabled.
	origCfg := "USB_BACKUP_ENABLED=true\n"
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetSetting("usb_backup_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	failSettingKey458(t, h.db, "snapshot_path_override")
	newDir, err := os.MkdirTemp("/tmp", "vault-override-fail-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })
	body, _ := json.Marshal(map[string]any{
		"snapshot_path":      filepath.Join(newDir, "vault.db"),
		"usb_backup_enabled": false,
	})
	w2 := httptest.NewRecorder()
	h.SetSnapshotPath(w2, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(body)))
	if w2.Code != http.StatusInternalServerError {
		t.Fatalf("override write error status = %d, want 500", w2.Code)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Errorf("vault.cfg not rolled back on override failure: %q", string(got))
	}
	if got, _ := h.db.GetSetting("usb_backup_enabled", ""); got != "true" {
		t.Errorf("usb_backup_enabled not rolled back on override failure: %q", got)
	}

	// rollbackCfgFile logs cleanly when target is an unwritable non-empty directory.
	dirCfg := filepath.Join(t.TempDir(), "cfg-dir")
	if err := os.MkdirAll(filepath.Join(dirCfg, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	rollbackCfgFile(dirCfg, nil, false)
	rollbackCfgFile(dirCfg, []byte("x=1\n"), true)

	// usbBackupWarningFromFlush default skip message without custom reason.
	if got := usbBackupWarningFromFlush(db.FlushResult{ShadowOutcome: db.USBShadowSkipped}, true); got != "USB Database Shadow enabled, but immediate shadow copy was skipped" {
		t.Errorf("usbBackupWarningFromFlush empty reason = %q", got)
	}

	// Rollback warning paths when SQLite triggers block rollback updates after failure.
	hRB, smRB, cfgRB, _, _ := newHybridTestSettingsHandler(t)
	if err := os.WriteFile(cfgRB, []byte("USB_BACKUP_ENABLED=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hRB.db.SetSetting("usb_backup_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	if err := hRB.db.SetSetting("snapshot_path_override", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := hRB.db.Exec(`
		CREATE TRIGGER block_override_rb BEFORE UPDATE ON settings WHEN NEW.key = 'snapshot_path_override' AND NEW.value = '' BEGIN SELECT RAISE(ABORT, 'rb-override'); END;
		CREATE TRIGGER block_usb_rb BEFORE UPDATE ON settings WHEN NEW.key = 'usb_backup_enabled' AND NEW.value = 'true' BEGIN SELECT RAISE(ABORT, 'rb-usb'); END;
	`); err != nil {
		t.Fatal(err)
	}
	// Trigger cfgPersistErr rollback warnings (lines 398-399, 403-404).
	hRB.SetSnapshotManager(&commitOverrideSnapshotManager{
		SnapshotManager: smRB,
		onCommit: func(func() error) error {
			return errors.New("cfg commit err")
		},
	})
	rbDir, err := os.MkdirTemp("/tmp", "vault-rb-warn-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rbDir) })
	rbBody, _ := json.Marshal(map[string]any{
		"snapshot_path":      filepath.Join(rbDir, "vault.db"),
		"usb_backup_enabled": false,
	})
	wRB1 := httptest.NewRecorder()
	hRB.SetSnapshotPath(wRB1, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(rbBody)))
	if wRB1.Code != http.StatusInternalServerError {
		t.Fatalf("cfgPersistErr status = %d, want 500", wRB1.Code)
	}

	// Trigger applyErr rollback warnings (lines 416, 424-425).
	hRB.SetSnapshotManager(smRB)
	badApplyDir, err := os.MkdirTemp("/tmp", "vault-rb-apply-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(badApplyDir) })
	badApplySnap := filepath.Join(badApplyDir, "vault.db")
	if err := os.MkdirAll(filepath.Join(badApplySnap+".tmp", "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	rbBody2, _ := json.Marshal(map[string]any{
		"snapshot_path":      badApplySnap,
		"usb_backup_enabled": false,
	})
	wRB2 := httptest.NewRecorder()
	hRB.SetSnapshotPath(wRB2, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", bytes.NewReader(rbBody2)))
	if wRB2.Code != http.StatusOK {
		t.Fatalf("applyErr status = %d, want 200", wRB2.Code)
	}

	// WriteCfgValue failure when cfgPath is read-only (0o444).
	if os.Geteuid() != 0 {
		hRO, _, cfgRO, _, _ := newHybridTestSettingsHandler(t)
		if err := os.WriteFile(cfgRO, []byte("USB_BACKUP_ENABLED=true\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(cfgRO, 0o600) }()
		wRO := httptest.NewRecorder()
		hRO.SetSnapshotPath(wRO, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(`{"usb_backup_enabled":false}`)))
		if wRO.Code != http.StatusInternalServerError {
			t.Fatalf("ro cfg file status = %d, want 500", wRO.Code)
		}
	}
}
