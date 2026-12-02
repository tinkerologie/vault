package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/config"
	"github.com/tinkerologie/vault/internal/db"
)

func TestDaemon_HybridUSBBackupDisabledInCfg_HonoredAndReconciled(t *testing.T) {
	e := newDaemonEnv458(t)
	pool := e.mountPool(t, "cache", true)

	// Seed a pool snapshot whose SQLite setting still says usb_backup_enabled="true"
	// (e.g. restored from an older snapshot), while vault.cfg says false.
	snapPath := filepath.Join(pool, ".vault", "vault.db")
	if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	seedDB, err := db.Open(filepath.Join(e.dir, "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := seedDB.SetSetting("usb_backup_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	if err := seedDB.SetSetting("log_level", "warn"); err != nil {
		t.Fatal(err)
	}
	sm := db.NewSnapshotManager(seedDB, snapPath, snapPath)
	auth, err := loadSnapshotAuth(e.dbPath, filepath.Join(filepath.Dir(e.dbPath), "vault.cfg"))
	if err != nil {
		t.Fatal(err)
	}
	sm.SetSnapshotAuth(auth)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	_ = seedDB.Close()

	// Write vault.cfg with USB_BACKUP_ENABLED=false and leave a stale shadow + .migrated.
	cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
	if err := config.WriteCfgValue(cfgPath, config.USBBackupEnabledCfgKey, "false"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.usbBackup, []byte("stale-shadow"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.usbBackup+".tmp", []byte("stale-tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrated := e.dbPath + ".migrated"
	if err := os.WriteFile(migrated, []byte("old-migrated"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	// Stale shadow + .tmp retired, .migrated cleaned, no new USB shadow written.
	for _, p := range []string{e.usbBackup, e.usbBackup + ".tmp", migrated} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists after disabled Hybrid boot (err=%v)", p, err)
		}
	}

	// Restored working DB and pool snapshot reconciled to usb_backup_enabled="false".
	if got := readSetting458(t, snapPath, "usb_backup_enabled"); got != "false" {
		t.Errorf("snapshot usb_backup_enabled = %q, want false", got)
	}
}

func TestDaemon_HybridStartup_DoesNotRestoreFromDisabledUSBShadow(t *testing.T) {
	e := newDaemonEnv458(t)
	e.mountPool(t, "cache", true)

	// No pool snapshot exists, only a leftover vault.db.backup on USB while
	// USB_BACKUP_ENABLED=false.
	seedDB458(t, e.usbBackup, map[string]string{"log_level": "error"})
	cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
	if err := config.WriteCfgValue(cfgPath, config.USBBackupEnabledCfgKey, "false"); err != nil {
		t.Fatal(err)
	}

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	workingDB := filepath.Join(hybridWorkingDir, "vault.db")
	if got := readSetting458(t, workingDB, "log_level"); got == "error" {
		t.Errorf("disabled USB shadow was used as recovery source")
	}
}

func TestDaemon_NoPool_DisabledUSBShadowIgnoredAndLiveDBKept(t *testing.T) {
	e := newDaemonEnv458(t)
	seedDB458(t, e.dbPath, map[string]string{"log_level": "info"})
	seedDB458(t, e.usbBackup, map[string]string{"log_level": "error"})
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(e.dbPath, old, old); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
	if err := config.WriteCfgValue(cfgPath, config.USBBackupEnabledCfgKey, "false"); err != nil {
		t.Fatal(err)
	}

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if got := readSetting458(t, e.dbPath, "log_level"); got != "info" {
		t.Errorf("live DB log_level = %q, want info (disabled USB shadow must not overwrite live DB)", got)
	}
}

func TestDaemon_HybridStartup_CleansMigratedOnlyAfterVerifiedPersistence(t *testing.T) {
	e := newDaemonEnv458(t)
	pool := e.mountPool(t, "cache", true)

	// Seed valid pool snapshot.
	snapPath := filepath.Join(pool, ".vault", "vault.db")
	if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	seedDB458(t, snapPath, map[string]string{"log_level": "info"})

	bootDir := filepath.Dir(e.dbPath)
	migratedFiles := []string{
		e.dbPath + ".migrated",
		e.dbPath + ".migrated.auth",
		e.dbPath + ".migrated-wal",
		e.dbPath + ".migrated-shm",
		e.dbPath + ".migrated-journal",
		e.dbPath + ".migrated.tmp",
		e.dbPath + ".migrated.auth.tmp",
	}
	for _, f := range migratedFiles {
		if err := os.WriteFile(f, []byte("retired"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := filepath.Join(bootDir, "vault.key.bak")
	if err := os.WriteFile(unrelated, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	for _, f := range migratedFiles {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("migrated artifact %s was not cleaned up (err=%v)", f, err)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated file %s was removed: %v", unrelated, err)
	}
}

func TestDaemon_HybridStartup_PreservesMigratedOnFreshBoot(t *testing.T) {
	e := newDaemonEnv458(t)
	e.mountPool(t, "cache", true)

	// No valid snapshot or backup anywhere -> fresh boot.
	migrated := e.dbPath + ".migrated"
	if err := os.WriteFile(migrated, []byte("preserve-on-fresh"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if _, err := os.Stat(migrated); err != nil {
		t.Errorf("fresh startup removed %s: %v", migrated, err)
	}
}

func TestDaemon_HybridStartup_PreservesMigratedWhenEnabledShadowFails(t *testing.T) {
	e := newDaemonEnv458(t)
	pool := e.mountPool(t, "cache", true)

	snapPath := filepath.Join(pool, ".vault", "vault.db")
	if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	seedDB458(t, snapPath, map[string]string{"log_level": "info"})

	migrated := e.dbPath + ".migrated"
	if err := os.WriteFile(migrated, []byte("preserve-when-shadow-fails"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(e.dir, "shadow-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	daemonUSBBackupPath = filepath.Join(blocker, "vault.db.backup")

	if err := e.run(t); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if _, err := os.Stat(migrated); err != nil {
		t.Errorf("startup removed %s despite enabled shadow failure: %v", migrated, err)
	}
}

func TestCleanupMigratedUSBArtifactsAndReconcile_EdgeCases(t *testing.T) {
	reconcileUSBBackupSetting(nil, true)

	cleanupMigratedUSBArtifacts("")
	cleanupMigratedUSBArtifacts("/bad/../vault.db")
	cleanupMigratedUSBArtifacts(filepath.Join(t.TempDir(), "missing", "vault.db"))

	// Non-empty directory at vault.db.migrated logs warning without panicking.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "vault.db")
	if err := os.MkdirAll(filepath.Join(dbPath+".migrated", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupMigratedUSBArtifacts(dbPath)
	if _, err := os.Stat(dbPath + ".migrated"); err != nil {
		t.Fatalf("expected non-empty directory to remain: %v", err)
	}
}
