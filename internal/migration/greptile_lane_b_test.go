package migration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
)

// Issue 8 + Issue 15/22: Calling ReconstructProductionJobs twice with the same
// destination_name reuses/updates the schedule's own linked destination and
// invokes schedReload when an existing Production Job is updated/relocked.
func TestReconstructProductionJobs_RepeatWithSameDestinationNameAndReloadsScheduler(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mainBackup := filepath.Join(root, "legacy-main")
	if err := os.MkdirAll(mainBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     mainBackup,
		"backupMethod":    "oneAfterTheOther",
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	})
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	reloads := 0
	svc := migration.NewService(
		database,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(fakeContainerLister{
			containers: []migration.ContainerInfo{{ID: "c1", Name: "plex", Image: "plex:latest", State: "running"}},
		}),
		migration.WithScheduleReloader(func() error {
			reloads++
			return nil
		}),
	)

	sess, err := svc.Discover(ctx, migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	prodPath1 := filepath.Join(root, "vault-prod-1")
	prodPath2 := filepath.Join(root, "vault-prod-2")

	res1, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Vault Prod Dest",
			DestinationPath:   prodPath1,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(1): %v", err)
	}
	if reloads != 1 {
		t.Fatalf("expected 1 scheduler reload on initial creation, got %d", reloads)
	}
	destID1 := res1.Schedules[0].ProductionDestID
	jobID1 := res1.Schedules[0].ProductionJobID

	// Call ReconstructProductionJobs a second time with the SAME destination_name
	// and a new destination_path -> must reuse & update existing destination,
	// update/relock the job, and invoke schedReload!
	res2, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Vault Prod Dest",
			DestinationPath:   prodPath2,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(2): %v", err)
	}
	if res2.Schedules[0].ProductionDestID != destID1 {
		t.Fatalf("expected reused destID %d, got %d", destID1, res2.Schedules[0].ProductionDestID)
	}
	if res2.Schedules[0].ProductionJobID != jobID1 {
		t.Fatalf("expected updated jobID %d, got %d", jobID1, res2.Schedules[0].ProductionJobID)
	}
	if reloads != 2 {
		t.Fatalf("expected schedReload called again on update/relock (total 2), got %d", reloads)
	}
	dest, err := database.GetStorageDestination(destID1)
	if err != nil {
		t.Fatalf("GetStorageDestination: %v", err)
	}
	var destCfg map[string]string
	if err := json.Unmarshal([]byte(dest.Config), &destCfg); err != nil {
		t.Fatalf("unmarshal dest config: %v", err)
	}
	if destCfg["path"] != prodPath2 {
		t.Fatalf("expected updated destination path %q, got %q", prodPath2, destCfg["path"])
	}
}

// Issue 11: Symlink pointing to the legacy AppData Backup source must be rejected
// for both new destinations and existing destinations.
func TestReconstructProductionJobs_RejectsSymlinkAliasToLegacySource(t *testing.T) {
	ctx := context.Background()
	database, svc, sess, root := setupSessionFromConfig(t, map[string]any{
		"settingsVersion": 3,
		"backupMethod":    "oneAfterTheOther",
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	}, fakeContainerLister{
		containers: []migration.ContainerInfo{{ID: "c1", Name: "plex", Image: "plex:latest", State: "running"}},
	})

	legacyDir := filepath.Join(root, "legacy-main")
	symlinkAlias := filepath.Join(root, "vault-symlink-alias")
	if err := os.Symlink(legacyDir, symlinkAlias); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}

	// 1. New destination pointing through symlink alias (or a child under it) must be rejected.
	_, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "Prod Symlink New",
			DestinationName:   "Dest Symlink New",
			DestinationPath:   filepath.Join(symlinkAlias, "sub"),
		}},
	})
	var conflictErr *migration.ConflictError
	if !errors.As(err, &conflictErr) || len(conflictErr.Conflicts) == 0 {
		t.Fatalf("expected ConflictError for symlinked new destination path, got %v", err)
	}

	// 2. Existing Vault destination whose path is a symlink to the legacy source must also be rejected.
	cfgBytes, _ := json.Marshal(map[string]string{"path": symlinkAlias})
	existingDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Existing Symlink Dest",
		Type:   "local",
		Config: string(cfgBytes),
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	_, err = svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "Prod Symlink Existing",
			DestinationID:     existingDestID,
		}},
	})
	if !errors.As(err, &conflictErr) || len(conflictErr.Conflicts) == 0 {
		t.Fatalf("expected ConflictError for symlinked existing destination, got %v", err)
	}
}

// Issue 17 (Backend): Verifying a completed session must preserve status="completed"
// and cutover_confirmed_at.
func TestVerifySession_PreservesCompletedSessionState(t *testing.T) {
	ctx := context.Background()
	database, svc, sess, _ := setupSessionFromConfig(t, map[string]any{
		"settingsVersion": 3,
		"backupMethod":    "oneAfterTheOther",
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	}, nil)

	dbSess, err := database.GetMigrationSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	completedAt := time.Date(2026, 4, 15, 10, 30, 0, 0, time.UTC)
	dbSess.Status = migration.SessionStatusCompleted
	dbSess.CutoverConfirmedAt = &completedAt
	dbSess.NeedsAttention = false
	if err := database.UpdateMigrationSession(ctx, dbSess); err != nil {
		t.Fatal(err)
	}

	res, err := svc.VerifySession(ctx, sess.ID, migration.VerifyRequest{Force: false})
	if err != nil {
		t.Fatalf("VerifySession: %v", err)
	}
	if res.Session.Status != migration.SessionStatusCompleted {
		t.Fatalf("expected completed status preserved after VerifySession, got %q", res.Session.Status)
	}
	if res.Session.CutoverConfirmedAt == nil {
		t.Fatal("expected cutover_confirmed_at preserved after VerifySession")
	}
}
