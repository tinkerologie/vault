package runner

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestNativeRunnerRefusesLegacyAppdataRestorePoints(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	r := New(database, nil, nil)
	legacyRP := db.RestorePoint{
		ID:           42,
		JobID:        7,
		BackupType:   "full",
		StoragePath:  "ab_20261206_153052/mosquitto.tar.gz",
		LegacySource: "appdata.backup",
		LegacySetID:  1,
	}
	dest := filepath.Join(t.TempDir(), "out")

	if err := r.RestoreItem(legacyRP, "mosquitto", "container", dest, ""); !errors.Is(err, ErrLegacyRestoreUnsupported) {
		t.Fatalf("RestoreItem(legacyRP) err = %v, want ErrLegacyRestoreUnsupported", err)
	}

	if err := r.StartRestoreItem(context.Background(), legacyRP, "mosquitto", "container", dest, ""); !errors.Is(err, ErrLegacyRestoreUnsupported) {
		t.Fatalf("StartRestoreItem(legacyRP) err = %v, want ErrLegacyRestoreUnsupported", err)
	}

	if err := r.restoreSinglePoint(context.Background(), legacyRP, "mosquitto", "container", dest, "", nil, false, restoreProgressReporter{}); !errors.Is(err, ErrLegacyRestoreUnsupported) {
		t.Fatalf("restoreSinglePoint(legacyRP) err = %v, want ErrLegacyRestoreUnsupported", err)
	}

	// Unrepaired old-importer AppData Backup restore points must also be refused (#765).
	unrepairedByPath := db.RestorePoint{
		ID:          43,
		JobID:       8,
		BackupType:  "full",
		StoragePath: "ab_20260304_040001/plex.tar.gz",
	}
	if err := r.RestoreItem(unrepairedByPath, "plex", "container", dest, ""); !errors.Is(err, ErrLegacyRestoreUnsupported) {
		t.Fatalf("RestoreItem(unrepairedByPath) err = %v, want ErrLegacyRestoreUnsupported", err)
	}
	unrepairedByMeta := db.RestorePoint{
		ID:          44,
		JobID:       8,
		BackupType:  "full",
		StoragePath: "custom/archive.tar.gz",
		Metadata:    `{"source":"appdata.backup"}`,
	}
	if err := r.restoreSinglePoint(context.Background(), unrepairedByMeta, "plex", "container", dest, "", nil, false, restoreProgressReporter{}); !errors.Is(err, ErrLegacyRestoreUnsupported) {
		t.Fatalf("restoreSinglePoint(unrepairedByMeta) err = %v, want ErrLegacyRestoreUnsupported", err)
	}
}
