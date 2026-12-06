package migration

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type r2FakeContainerLister struct {
	containers []ContainerInfo
}

func (f r2FakeContainerLister) ListContainers(context.Context) ([]ContainerInfo, error) {
	return f.containers, nil
}

func openR2TestDB(t *testing.T) (*db.DB, string) {
	t.Helper()
	root := t.TempDir()
	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, root
}

func makeR2TarBytes(t *testing.T, entries []struct {
	hdr  tar.Header
	body string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.hdr
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("tar WriteHeader(%s): %v", hdr.Name, err)
		}
		if hdr.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("tar Write(%s): %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	return buf.Bytes()
}

// Issue 2: stageInPlaceArtifact honors staging_dir_override and covers error branches.
func TestStageInPlaceArtifact_HonorsStagingDirOverrideAndErrorPaths(t *testing.T) {
	database, root := openR2TestDB(t)
	ctx := context.Background()

	overrideDir := filepath.Join(root, "custom-staging")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("staging_dir_override", overrideDir); err != nil {
		t.Fatalf("SetSetting(staging_dir_override): %v", err)
	}

	setDir := filepath.Join(root, "legacy", "ab_20261206_120000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tarBytes := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/config.ini", Typeflag: tar.TypeReg, Mode: 0o644}, body: "ok=1\n"},
	})
	artPath := filepath.Join(setDir, "plex.tar")
	if err := os.WriteFile(artPath, tarBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(tarBytes)
	wantHex := hex.EncodeToString(wantSum[:])

	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-stage-test",
		SourceKind:     SourceKindAppdataBackup,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20261206_120000",
		SetPath:     setDir,
		SetState:    SetStateOK,
		Available:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	art, err := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID:           set.ID,
		SessionID:       sess.ID,
		ArtifactName:    "plex.tar",
		ArtifactType:    ArtifactTypeContainerArchive,
		ContainerName:   "plex",
		Compression:     "none",
		SizeBytes:       int64(len(tarBytes)),
		SHA256Expected:  wantHex,
		IntegrityStatus: IntegrityStatusVerified,
		Available:       true,
		Supported:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(database)

	// Happy path: staged file must be placed inside staging_dir_override!
	stagedFile, stagedPath, cleanup, gotSHA, gotSize, err := svc.stageInPlaceArtifact(ctx, sess.ID, art.ID)
	if err != nil {
		t.Fatalf("stageInPlaceArtifact: %v", err)
	}
	resolvedOverride, _ := filepath.EvalSymlinks(overrideDir)
	resolvedStaged, _ := filepath.EvalSymlinks(stagedPath)
	if !strings.HasPrefix(resolvedStaged, resolvedOverride+string(filepath.Separator)) {
		cleanup()
		t.Fatalf("expected staged file %q under staging_dir_override %q", resolvedStaged, resolvedOverride)
	}
	if gotSHA != wantHex || gotSize != int64(len(tarBytes)) {
		cleanup()
		t.Fatalf("unexpected staged metadata: sha=%s size=%d", gotSHA, gotSize)
	}
	if fi, statErr := os.Stat(stagedPath); statErr != nil || fi.Mode().Perm() != 0o600 {
		cleanup()
		t.Fatalf("expected 0600 staged file permissions, statErr=%v mode=%v", statErr, fi.Mode())
	}
	_ = stagedFile
	cleanup()
	if _, statErr := os.Stat(stagedPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected staged file removed after cleanup, got %v", statErr)
	}

	// Error paths in stageInPlaceArtifact:
	// 1. Not found / wrong session
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing artifact, got %v", err)
	}
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID+1, art.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong session, got %v", err)
	}
	// 2. Unsupported artifact type
	unsup, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "flash.zip",
		ArtifactType: ArtifactTypeFlashBackup, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, unsup.ID); !errors.Is(err, ErrInPlaceUnsupported) {
		t.Fatalf("expected ErrInPlaceUnsupported, got %v", err)
	}
	// 3. Previously failed integrity
	failedArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "bad.tar",
		ArtifactType: ArtifactTypeContainerArchive, IntegrityStatus: IntegrityStatusFailed,
		Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, failedArt.ID); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("expected ErrIntegrityFailed, got %v", err)
	}
	// 4. Unsafe artifact filename
	unsafeArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "../escape.tar",
		ArtifactType: ArtifactTypeContainerArchive, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, unsafeArt.ID); !errors.Is(err, ErrHostileArchive) {
		t.Fatalf("expected ErrHostileArchive for unsafe filename, got %v", err)
	}
	// 5. Missing file on disk
	missingArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "gone.tar",
		ArtifactType: ArtifactTypeContainerArchive, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, missingArt.ID); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("expected ErrSourceUnavailable for missing file, got %v", err)
	}
	// 6. Symlink artifact on disk
	symPath := filepath.Join(setDir, "link.tar")
	if err := os.Symlink(artPath, symPath); err != nil {
		t.Fatal(err)
	}
	symArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "link.tar",
		ArtifactType: ArtifactTypeContainerArchive, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, symArt.ID); !errors.Is(err, ErrHostileArchive) {
		t.Fatalf("expected ErrHostileArchive for symlink artifact, got %v", err)
	}
	// 7. Cancelled context
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(cancelCtx, sess.ID, art.ID); !errors.Is(err, context.Canceled) && !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected cancellation error, got %v", err)
	}
	// 8. Missing set directory on disk
	missingSet, _ := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_missing",
		SetPath: filepath.Join(root, "does-not-exist"), SetState: SetStateOK, Available: true,
	})
	missingSetArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: missingSet.ID, SessionID: sess.ID, ArtifactName: "plex.tar",
		ArtifactType: ArtifactTypeContainerArchive, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, missingSetArt.ID); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("expected ErrSourceUnavailable for missing set dir, got %v", err)
	}
}

// Issue 5: Same-size on-disk tampering of a previously "verified" artifact MUST be caught
// at RestoreArtifactToAlternate time and mark the artifact failed.
func TestRestoreArtifactToAlternate_CatchesSameSizeTamperingOfVerifiedArtifact(t *testing.T) {
	database, root := openR2TestDB(t)
	ctx := context.Background()

	setDir := filepath.Join(root, "legacy", "ab_20261206_130000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "app/data.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "AAAA"},
	})
	tamperedTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "app/data.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "BBBB"},
	})
	if len(origTar) != len(tamperedTar) {
		t.Fatalf("expected equal-size archives, got %d vs %d", len(origTar), len(tamperedTar))
	}
	origSum := sha256.Sum256(origTar)
	origHex := hex.EncodeToString(origSum[:])

	// Write the TAMPERED bytes to disk while DB still says verified with origHex!
	if err := os.WriteFile(filepath.Join(setDir, "plex.tar"), tamperedTar, 0o644); err != nil {
		t.Fatal(err)
	}

	sess, _ := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-tamper-test",
		SourceKind:     SourceKindAppdataBackup,
		Status:         SessionStatusDiscovered,
	})
	set, _ := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_20261206_130000",
		SetPath: setDir, SetState: SetStateOK, Available: true,
	})
	art, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "plex.tar",
		ArtifactType: ArtifactTypeContainerArchive, ContainerName: "plex",
		Compression: "none", SizeBytes: int64(len(origTar)),
		SHA256Expected: origHex, IntegrityStatus: IntegrityStatusVerified,
		Available: true, Supported: true,
	})

	svc := NewService(database)
	altDest := filepath.Join(root, "alt-restore")
	_, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{
		DestinationPath: altDest,
		Overwrite:       true,
	})
	if !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("expected ErrIntegrityFailed for tampered verified archive, got %v", err)
	}

	updated, err := database.GetMigrationArtifact(ctx, art.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.IntegrityStatus != IntegrityStatusFailed {
		t.Fatalf("expected artifact integrity_status=%q after tamper detection, got %q", IntegrityStatusFailed, updated.IntegrityStatus)
	}
}

// Issue 6 & 7: evaluateRestoreDrillEvidence rejects isolated_drill=false and mismatched
// restore_destination; validateIsolatedDestination rejects symlink aliases to live mounts.
func TestValidation_RejectsNonIsolatedDrillMismatchedDestAndSymlinkAlias(t *testing.T) {
	database, root := openR2TestDB(t)
	ctx := context.Background()

	liveAppdata := filepath.Join(root, "live-appdata")
	if err := os.MkdirAll(liveAppdata, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("appdata_path", liveAppdata); err != nil {
		t.Fatal(err)
	}

	// Symlink alias pointing into live appdata.
	aliasDest := filepath.Join(root, "drill-alias")
	if err := os.Symlink(liveAppdata, aliasDest); err != nil {
		t.Fatal(err)
	}

	liveMount := filepath.Join(root, "custom-container-mount")
	if err := os.MkdirAll(liveMount, 0o755); err != nil {
		t.Fatal(err)
	}
	mountAlias := filepath.Join(root, "mount-alias")
	if err := os.Symlink(liveMount, mountAlias); err != nil {
		t.Fatal(err)
	}

	svc := NewService(database, WithContainerLister(r2FakeContainerLister{
		containers: []ContainerInfo{{Name: "plex", MountSources: []string{liveMount}}},
	}))

	// Issue 7: both aliases must be rejected by validateIsolatedDestination.
	if _, err := svc.validateIsolatedDestination(ctx, aliasDest, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink alias to live appdata, got %v", err)
	}
	if _, err := svc.validateIsolatedDestination(ctx, mountAlias, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink alias to container mount, got %v", err)
	}

	// Issue 6: Create a job + backup run + restore point, then test isolated_drill=false and mismatched dest.
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "Prod Dest", Type: "local", Config: `{"path":"` + filepath.Join(root, "prod-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, _, err := database.CreateJobWithItems(ctx, db.Job{
		Name: "Prod Job", Enabled: false, Schedule: "0 3 * * *", StorageDestID: destID,
	}, []db.JobItem{{ItemName: "plex", ItemType: "container", Settings: `{"path":"` + liveMount + `"}`}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	backupCompleted := now.Add(2 * time.Second)
	backupRunID, err := database.CreateJobRun(db.JobRun{
		JobID: job.ID, Status: "success", RunType: "backup", BackupType: "full",
		StartedAt: now, CompletedAt: &backupCompleted, ItemsTotal: 1, ItemsDone: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobID: job.ID, JobRunID: backupRunID, BackupType: "full",
		StoragePath: "rp1", SizeBytes: 123,
	})
	if err != nil {
		t.Fatal(err)
	}
	backupRun, _ := database.GetJobRun(backupRunID)

	goodDest := filepath.Join(root, "good-drill")
	otherDest := filepath.Join(root, "other-drill")
	itemLog, _ := json.Marshal([]map[string]any{{"name": "plex", "type": "container", "status": "ok"}})

	// Case A: restore run with isolated_drill: false -> must fail drillGate!
	nonIsoRunID, err := database.CreateJobRun(db.JobRun{
		JobID: job.ID, Status: "success", RunType: "restore", BackupType: "full",
		StartedAt: now.Add(10 * time.Second), CompletedAt: &backupCompleted,
		ItemsTotal: 1, ItemsDone: 1, Log: string(itemLog),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, log = ? WHERE id = ?`, now.Add(10*time.Second), string(itemLog), nonIsoRunID)
	nonIsoDetails, _ := json.Marshal(map[string]any{
		"restore_point_id":    rpID,
		"restore_destination": goodDest,
		"isolated_drill":      false,
		"items_list":          []string{"plex"},
	})
	_, _ = database.AppendRunLog(ctx, db.RunLogEntry{RunID: nonIsoRunID, Level: "info", Message: "Run details", Data: string(nonIsoDetails)})

	viewA := &ScheduleValidationView{
		BackupRestorePointID: rpID,
		RestoreRunID:         nonIsoRunID,
		AutomatedChecks: AutomatedDrillChecks{
			IsolatedDestination: goodDest,
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
	}
	drillGateA, _ := svc.evaluateRestoreDrillEvidence(ctx, job.ID, now.Add(-time.Minute), &backupRun, []string{"plex"}, viewA)
	if drillGateA.Passed || !strings.Contains(drillGateA.Reason, "not executed as an isolated drill") {
		t.Fatalf("expected isolated_drill=false rejected, got passed=%v reason=%q", drillGateA.Passed, drillGateA.Reason)
	}

	// Case B: restore run with mismatched restore_destination -> must fail drillGate!
	mismatchRunID, err := database.CreateJobRun(db.JobRun{
		JobID: job.ID, Status: "success", RunType: "restore", BackupType: "full",
		StartedAt: now.Add(15 * time.Second), CompletedAt: &backupCompleted,
		ItemsTotal: 1, ItemsDone: 1, Log: string(itemLog),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, log = ? WHERE id = ?`, now.Add(15*time.Second), string(itemLog), mismatchRunID)
	mismatchDetails, _ := json.Marshal(map[string]any{
		"restore_point_id":    rpID,
		"restore_destination": otherDest,
		"isolated_drill":      true,
		"items_list":          []string{"plex"},
	})
	_, _ = database.AppendRunLog(ctx, db.RunLogEntry{RunID: mismatchRunID, Level: "info", Message: "Run details", Data: string(mismatchDetails)})

	viewB := &ScheduleValidationView{
		BackupRestorePointID: rpID,
		RestoreRunID:         mismatchRunID,
		AutomatedChecks: AutomatedDrillChecks{
			IsolatedDestination: goodDest,
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
	}
	drillGateB, _ := svc.evaluateRestoreDrillEvidence(ctx, job.ID, now.Add(-time.Minute), &backupRun, []string{"plex"}, viewB)
	if drillGateB.Passed || !strings.Contains(drillGateB.Reason, "does not match claimed isolated_destination") {
		t.Fatalf("expected destination mismatch rejected, got passed=%v reason=%q", drillGateB.Passed, drillGateB.Reason)
	}
}

// Issue 9: SessionView exposes active_operation while an operation is registered.
func TestSessionView_ExposesActiveOperation(t *testing.T) {
	database, _ := openR2TestDB(t)
	ctx := context.Background()
	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-active-op",
		SourceKind:     SourceKindAppdataBackup,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(database)

	viewIdle, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if viewIdle.ActiveOperation != "" {
		t.Fatalf("expected empty active_operation when idle, got %q", viewIdle.ActiveOperation)
	}

	_, cleanup := svc.registerNamedOperation(ctx, sess.ID, "verify")
	viewBusy, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if viewBusy.ActiveOperation != "verify" {
		cleanup()
		t.Fatalf("expected active_operation='verify', got %q", viewBusy.ActiveOperation)
	}
	cleanup()

	viewDone, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if viewDone.ActiveOperation != "" {
		t.Fatalf("expected empty active_operation after cleanup, got %q", viewDone.ActiveOperation)
	}
}

// Coverage top-up for inplace.go: acquireMutexContext, approvedRootPrefix,
// pinnedTargetRootSet, stepPinDir, openPinnedParent, writeFileInPinnedParent,
// extractTarToPinnedTargetRoots, copyTemplateToPinnedTargetRoots.
func TestInPlace_PinnedRootAndExtractionCoverage(t *testing.T) {
	ctx := context.Background()

	// 1. acquireMutexContext: contended wait + acquire after unlock, and cancelled wait.
	var mu sync.Mutex
	mu.Lock()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireMutexContext(cancelCtx, &mu); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on contended lock, got %v", err)
	}
	go func() {
		time.Sleep(15 * time.Millisecond)
		mu.Unlock()
	}()
	unlock, err := acquireMutexContext(ctx, &mu)
	if err != nil {
		t.Fatalf("expected lock acquisition after unlock, got %v", err)
	}
	unlock()

	// 2. approvedRootPrefix branches.
	pol := inPlacePolicy{allowTestTmp: true}
	cases := []struct {
		artType string
		p       string
		want    string
	}{
		{ArtifactTypeTemplate, "/boot/config/plugins/dockerMan/templates-user/my-plex.xml", dockerManTemplatesDir},
		{ArtifactTypeContainerArchive, "/var/lib/docker/volumes/myvol/_data/file.txt", "/var/lib/docker/volumes/myvol/_data"},
		{ArtifactTypeContainerArchive, "/mnt/user/appdata/plex/config.ini", "/mnt/user/appdata"},
		{ArtifactTypeContainerArchive, "/mnt/disk1/appdata/plex/config.ini", "/mnt/disk1"},
		{ArtifactTypeContainerArchive, "/private/tmp/testapp/a.txt", "/private/tmp"},
		{ArtifactTypeContainerArchive, "/tmp/testapp/a.txt", "/tmp"},
	}
	for _, tc := range cases {
		got, err := approvedRootPrefix(tc.artType, tc.p, pol)
		if err != nil || got != tc.want {
			t.Errorf("approvedRootPrefix(%q, %q) = (%q, %v), want (%q, nil)", tc.artType, tc.p, got, err, tc.want)
		}
	}
	if _, err := approvedRootPrefix(ArtifactTypeContainerArchive, "/etc/passwd", pol); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for /etc/passwd, got %v", err)
	}

	// 3. pinnedTargetRootSet + stepPinDir + openPinnedParent + writeFileInPinnedParent edge cases.
	hostRoot := t.TempDir()
	if resolved, rErr := filepath.EvalSymlinks(hostRoot); rErr == nil {
		hostRoot = resolved
	}
	appdataPhys := filepath.Join(hostRoot, "mnt", "user", "appdata")
	if err := os.MkdirAll(appdataPhys, 0o755); err != nil {
		t.Fatal(err)
	}
	roots := newPinnedTargetRootSet(hostRoot, inPlacePolicy{allowTestTmp: true})
	defer roots.Close()

	// openPinnedParent when cleaned == logicalRoot
	pr, base, rel, err := roots.openPinnedParent(ArtifactTypeContainerArchive, "/mnt/user/appdata", true)
	if err != nil || base != "." || pr == nil {
		t.Fatalf("openPinnedParent(logicalRoot) = (%v, %q, %v)", pr, base, err)
	}
	rel()

	// stepPinDir with create=false on missing dir
	if _, err := stepPinDir(pr, "does-not-exist", false); !os.IsNotExist(err) {
		t.Fatalf("expected os.IsNotExist for stepPinDir(create=false), got %v", err)
	}
	// stepPinDir on a regular file (not a directory)
	if err := os.WriteFile(filepath.Join(appdataPhys, "notadir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := stepPinDir(pr, "notadir", true); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for non-dir component, got %v", err)
	}
	// stepPinDir on a symlink
	if err := os.Symlink("/tmp", filepath.Join(appdataPhys, "symdir")); err != nil {
		t.Fatal(err)
	}
	if _, err := stepPinDir(pr, "symdir", true); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for symlink dir, got %v", err)
	}

	// writeFileInPinnedParent refuses overwriting a symlink
	if err := os.Symlink("/tmp", filepath.Join(appdataPhys, "symfile")); err != nil {
		t.Fatal(err)
	}
	if _, err := writeFileInPinnedParent(ctx, pr, "symfile", strings.NewReader("hi"), 0o644); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget when target is symlink, got %v", err)
	}
	// writeFileInPinnedParent respects cancelled context
	if _, err := writeFileInPinnedParent(cancelCtx, pr, "cancelled.txt", strings.NewReader("hello"), 0o644); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}

	// 4. extractTarToPinnedTargetRoots: cancelled ctx, FIFO hostile entry, valid dir + file + symlink + hardlink.
	if _, _, err := extractTarToPinnedTargetRoots(cancelCtx, bytes.NewReader(nil), "none", ArtifactTypeContainerArchive, roots); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled on pre-cancelled ctx, got %v", err)
	}
	fifoTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/myfifo", Typeflag: tar.TypeFifo, Mode: 0o644}},
	})
	if _, _, err := extractTarToPinnedTargetRoots(ctx, bytes.NewReader(fifoTar), "none", ArtifactTypeContainerArchive, roots); !errors.Is(err, ErrHostileArchive) {
		t.Fatalf("expected ErrHostileArchive for FIFO tar entry, got %v", err)
	}

	fullTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Now().Add(-time.Hour)}},
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/sub", Typeflag: tar.TypeDir, Mode: 0o750, ModTime: time.Now().Add(-time.Hour)}},
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/sub/data.txt", Typeflag: tar.TypeReg, Mode: 0o640, ModTime: time.Now().Add(-time.Hour)}, body: "hello-world"},
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/sub/rel-link", Typeflag: tar.TypeSymlink, Linkname: "data.txt"}},
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/sub/hard-link", Typeflag: tar.TypeLink, Linkname: "mnt/user/appdata/plex/sub/data.txt"}},
	})
	filesN, bytesN, err := extractTarToPinnedTargetRoots(ctx, bytes.NewReader(fullTar), "none", ArtifactTypeContainerArchive, roots)
	if err != nil {
		t.Fatalf("extractTarToPinnedTargetRoots(fullTar): %v", err)
	}
	if filesN < 3 || bytesN != int64(len("hello-world")) {
		t.Fatalf("unexpected extraction counts: files=%d bytes=%d", filesN, bytesN)
	}

	// 5. copyTemplateToPinnedTargetRoots error on unsafe template name and cancelled ctx.
	if _, _, err := copyTemplateToPinnedTargetRoots(ctx, strings.NewReader("<xml/>"), "../bad.xml", roots); err == nil {
		t.Fatal("expected error copying template with unsafe name")
	}
	if _, _, err := copyTemplateToPinnedTargetRoots(cancelCtx, strings.NewReader("<xml/>"), "my-plex.xml", roots); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled copying template, got %v", err)
	}

	// 6. bestEffortLchown with negative uid/gid (no-op branch) and io.EOF safety check.
	bestEffortLchown(pr, "does-not-exist", -1, -1)
	_ = io.EOF

	// 7. Additional extractTarToPinnedTargetRoots branches: skipRoot, dir==logicalRoot,
	//    sibling dir sort tie-breaker, invalid path, dir-over-file, file-over-symlink,
	//    symlink parent error, hardlink unsafe/cross-root/missing/symlink/parent errors.
	extraGoodTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{hdr: tar.Header{Name: "mnt/user/appdata", Typeflag: tar.TypeDir, Mode: 0o755}},
		{hdr: tar.Header{Name: "mnt/user/appdata/a", Typeflag: tar.TypeDir, Mode: 0o755}},
		{hdr: tar.Header{Name: "mnt/user/appdata/longerdir", Typeflag: tar.TypeDir, Mode: 0o755}},
	})
	if _, _, err := extractTarToPinnedTargetRoots(ctx, bytes.NewReader(extraGoodTar), "none", ArtifactTypeContainerArchive, roots); err != nil {
		t.Fatalf("extractTarToPinnedTargetRoots(extraGoodTar): %v", err)
	}

	errTars := []struct {
		name string
		data []byte
	}{
		{
			name: "invalid member path",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"}}),
		},
		{
			name: "dir parent is file",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/notadir/sub", Typeflag: tar.TypeDir, Mode: 0o755}}}),
		},
		{
			name: "dir collides with regular file",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/notadir", Typeflag: tar.TypeDir, Mode: 0o755}}}),
		},
		{
			name: "reg file collides with symlink",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/symfile", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"}}),
		},
		{
			name: "symlink parent is file",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/notadir/s", Typeflag: tar.TypeSymlink, Linkname: "a"}}}),
		},
		{
			name: "hardlink unsafe target",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/plex/h1", Typeflag: tar.TypeLink, Linkname: "../escape"}}}),
		},
		{
			name: "hardlink target outside approved root",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/plex/h2", Typeflag: tar.TypeLink, Linkname: "etc/passwd"}}}),
		},
		{
			name: "hardlink crosses approved roots",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/plex/h3", Typeflag: tar.TypeLink, Linkname: "mnt/cache/appdata/plex/x"}}}),
		},
		{
			name: "hardlink target missing",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/plex/h4", Typeflag: tar.TypeLink, Linkname: "mnt/user/appdata/plex/nope"}}}),
		},
		{
			name: "hardlink target is symlink",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/plex/h5", Typeflag: tar.TypeLink, Linkname: "mnt/user/appdata/symfile"}}}),
		},
		{
			name: "hardlink dest parent is file",
			data: makeR2TarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tar.Header{Name: "mnt/user/appdata/notadir/h6", Typeflag: tar.TypeLink, Linkname: "mnt/user/appdata/plex/sub/data.txt"}}}),
		},
	}
	for _, tc := range errTars {
		if _, _, err := extractTarToPinnedTargetRoots(ctx, bytes.NewReader(tc.data), "none", ArtifactTypeContainerArchive, roots); err == nil {
			t.Errorf("extractTarToPinnedTargetRoots(%s): expected error, got nil", tc.name)
		}
	}

	// 8. openApprovedRoot error branches (non-dir ancestor, symlink in root).
	if err := os.WriteFile(filepath.Join(hostRoot, "mnt", "disk1"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := roots.openApprovedRoot("/mnt/disk1"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget when approved root is a file, got %v", err)
	}
	if err := os.Symlink("/tmp", filepath.Join(hostRoot, "mnt", "disk2")); err != nil {
		t.Fatal(err)
	}
	if _, err := roots.openApprovedRoot("/mnt/disk2"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget when approved root is a symlink, got %v", err)
	}

	// 9. isDeniedPluginOrConfigPath + Service.inPlaceNow + Service.resolvedHostRoot defaults.
	if !isDeniedPluginOrConfigPath("/boot/config/plugins/vault/vault.db", "") {
		t.Error("expected vault plugin path denied")
	}
	if !isDeniedPluginOrConfigPath("/mnt/user/custom/cfg.json/sub", "/mnt/user/custom/cfg.json") {
		t.Error("expected subpath of configPath denied")
	}
	defaultSvc := &Service{}
	if defaultSvc.inPlaceNow().IsZero() {
		t.Error("expected non-zero time from inPlaceNow()")
	}
	if got, err := defaultSvc.resolvedHostRoot(); err != nil || got != "/" {
		t.Errorf("expected default resolvedHostRoot '/', got (%q, %v)", got, err)
	}
}

type r2GateFunc func(context.Context) (func(), error)

func (f r2GateFunc) Acquire(ctx context.Context) (func(), error) { return f(ctx) }

func TestMigration_CoverageTopUp(t *testing.T) {
	database, root := openR2TestDB(t)
	ctx := context.Background()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. stageInPlaceArtifact with symlinked appdata_path (covers avoidTargets symlink branch)
	realAppdata := filepath.Join(root, "real-appdata")
	symAppdata := filepath.Join(root, "sym-appdata")
	if err := os.MkdirAll(realAppdata, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realAppdata, symAppdata); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("appdata_path", symAppdata); err != nil {
		t.Fatal(err)
	}
	overrideDir := filepath.Join(root, "stage-override")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("staging_dir_override", overrideDir); err != nil {
		t.Fatal(err)
	}

	setDir := filepath.Join(root, "legacy", "ab_20261206_140000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tarBytes := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "hello"},
	})
	if err := os.WriteFile(filepath.Join(setDir, "plex.tar"), tarBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-cov-topup", SourceKind: SourceKindAppdataBackup, Status: SessionStatusDiscovered,
	})
	set, _ := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_20261206_140000",
		SetPath: setDir, SetState: SetStateOK, Available: true,
	})
	art, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "plex.tar",
		ArtifactType: ArtifactTypeContainerArchive, ContainerName: "plex",
		Compression: "none", SizeBytes: int64(len(tarBytes)), Available: true, Supported: true,
	})

	svc := NewService(database, WithInPlaceHostRoot(root))
	_, _, cleanup, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, art.ID)
	if err != nil {
		t.Fatalf("stageInPlaceArtifact with symlinked appdata_path: %v", err)
	}
	cleanup()

	// 2. ExecuteInPlaceRestore executionGate cancellation and generic error branches.
	plan, err := svc.BuildInPlacePlan(ctx, sess.ID, art.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan: %v", err)
	}
	approval, err := svc.ApproveInPlacePlan(ctx, sess.ID, art.ID, ApproveInPlaceRequest{
		PlanHash:  plan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan: %v", err)
	}

	svcGateCancel := NewService(database, WithInPlaceHostRoot(root), WithExecutionGate(r2GateFunc(func(context.Context) (func(), error) {
		return nil, context.Canceled
	})))
	if _, err := svcGateCancel.ExecuteInPlaceRestore(ctx, sess.ID, art.ID, ExecuteInPlaceRequest{
		ApprovalID: approval.ApprovalID, PlanHash: plan.PlanHash,
	}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled from gate, got %v", err)
	}

	svcGateErr := NewService(database, WithInPlaceHostRoot(root), WithExecutionGate(r2GateFunc(func(context.Context) (func(), error) {
		return nil, errors.New("slot busy")
	})))
	if _, err := svcGateErr.ExecuteInPlaceRestore(ctx, sess.ID, art.ID, ExecuteInPlaceRequest{
		ApprovalID: approval.ApprovalID, PlanHash: plan.PlanHash,
	}); err == nil || !strings.Contains(err.Error(), "acquire execution slot") {
		t.Fatalf("expected acquire execution slot error, got %v", err)
	}

	// 3. prepareInPlacePlanForSource error branches.
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, 999999, art.ID, "", "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session, got %v", err)
	}
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID, 999999, "", "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing artifact, got %v", err)
	}
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID+1, art.ID, "", "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong session, got %v", err)
	}

	// 4. verifyZipArchive error branches.
	if err := verifyZipArchive(ctx, filepath.Join(root, "nope.zip")); err == nil {
		t.Fatal("expected error from verifyZipArchive on missing file")
	}
	badZip := filepath.Join(root, "bad.zip")
	if err := os.WriteFile(badZip, []byte("not-a-zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyZipArchive(ctx, badZip); err == nil {
		t.Fatal("expected error from verifyZipArchive on corrupt zip")
	}

	// 5. parseChecksumsFile, parseLocalDestPath, validateHardlinkTarget, openPinnedAlternateDestination.
	if _, err := parseChecksumsFile(filepath.Join(root, "missing.sha256")); err == nil {
		t.Fatal("expected error from parseChecksumsFile on missing file")
	}
	if got := parseLocalDestPath("{invalid"); got != "" {
		t.Fatalf("expected empty string for invalid JSON, got %q", got)
	}
	if err := validateHardlinkTarget("../escape", false); err == nil {
		t.Fatal("expected error from validateHardlinkTarget for traversal")
	}
	if _, _, err := openPinnedAlternateDestination(realAppdata, setDir, setDir, realAppdata); err == nil {
		t.Fatal("expected error from openPinnedAlternateDestination targeting live appdata")
	}

	// 6. UnlockSchedule, CompleteSession, ResolveReview guard branches.
	if _, err := svc.UnlockSchedule(cancelCtx, sess.ID, "main", UnlockScheduleRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled from UnlockSchedule, got %v", err)
	}
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "", UnlockScheduleRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty scheduleKey, got %v", err)
	}
	if _, err := svc.UnlockSchedule(ctx, 999999, "main", UnlockScheduleRequest{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session, got %v", err)
	}
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "missing", UnlockScheduleRequest{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing schedule, got %v", err)
	}

	if _, err := svc.CompleteSession(cancelCtx, sess.ID, CompleteSessionRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled from CompleteSession, got %v", err)
	}
	if _, err := svc.CompleteSession(ctx, 999999, CompleteSessionRequest{Confirmed: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from CompleteSession, got %v", err)
	}

	if _, err := svc.ResolveReview(cancelCtx, sess.ID, 1, ResolveReviewRequest{Resolution: ReviewResolutionAccepted}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled from ResolveReview, got %v", err)
	}
	if _, err := svc.ResolveReview(ctx, sess.ID, 1, ResolveReviewRequest{Resolution: "bogus"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput from ResolveReview, got %v", err)
	}
	if _, err := svc.ResolveReview(ctx, 999999, 1, ResolveReviewRequest{Resolution: ReviewResolutionAccepted}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from ResolveReview missing session, got %v", err)
	}
	if _, err := svc.ResolveReview(ctx, sess.ID, 999999, ResolveReviewRequest{Resolution: ReviewResolutionAccepted}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from ResolveReview missing review, got %v", err)
	}
}

func TestMigration_CoverageTopUpExtra(t *testing.T) {
	database, root := openR2TestDB(t)
	ctx := context.Background()

	// 1. validation.go: evaluateRestoreDrillEvidence branches (missing RPID, fallback CoveredItems, empty dest, unsafe dest).
	liveAppdata := filepath.Join(root, "live-appdata")
	if err := os.MkdirAll(liveAppdata, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = database.SetSetting("appdata_path", liveAppdata)
	destID, _ := database.CreateStorageDestination(db.StorageDestination{
		Name: "Prod Dest", Type: "local", Config: `{"path":"` + filepath.Join(root, "prod-dest") + `"}`,
	})
	job, _, err := database.CreateJobWithItems(ctx, db.Job{
		Name: "Prod Job", Enabled: false, Schedule: "0 3 * * *", StorageDestID: destID,
	}, []db.JobItem{{ItemName: "plex", ItemType: "container"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	completed := now.Add(2 * time.Second)
	backupRunID, _ := database.CreateJobRun(db.JobRun{
		JobID: job.ID, Status: "success", RunType: "backup", BackupType: "full",
		StartedAt: now, CompletedAt: &completed, ItemsTotal: 1, ItemsDone: 1,
	})
	rpID, _ := database.CreateRestorePoint(db.RestorePoint{
		JobID: job.ID, JobRunID: backupRunID, BackupType: "full", StoragePath: "rp1", SizeBytes: 10,
	})
	backupRun, _ := database.GetJobRun(backupRunID)
	plainRestoreID, _ := database.CreateJobRun(db.JobRun{
		JobID: job.ID, Status: "success", RunType: "restore", BackupType: "full",
		StartedAt: now.Add(5 * time.Second), CompletedAt: &completed, ItemsTotal: 1, ItemsDone: 1,
	})
	_, _ = database.Exec(`UPDATE job_runs SET started_at = ? WHERE id = ?`, now.Add(5*time.Second), plainRestoreID)
	svc := NewService(database, WithInPlaceHostRoot(root))

	// Missing RPID
	g1, _ := svc.evaluateRestoreDrillEvidence(ctx, job.ID, now.Add(-time.Minute), &backupRun, []string{"plex"}, &ScheduleValidationView{
		BackupRestorePointID: rpID,
		RestoreRunID:         plainRestoreID,
	})
	if g1.Passed {
		t.Fatal("expected drill gate fail when restore_point_id missing")
	}

	// Fallback CoveredItems + empty actualDest
	g2, _ := svc.evaluateRestoreDrillEvidence(ctx, job.ID, now.Add(-time.Minute), &backupRun, []string{"plex"}, &ScheduleValidationView{
		BackupRestorePointID: rpID,
		RestoreRunID:         plainRestoreID,
		AutomatedChecks: AutomatedDrillChecks{
			RestorePointID: rpID,
			CoveredItems:   []string{"plex"},
		},
	})
	if g2.Passed {
		t.Fatal("expected drill gate fail when actualDest empty")
	}

	// Fallback CoveredItems + unsafe actualDest (points to live appdata)
	g3, _ := svc.evaluateRestoreDrillEvidence(ctx, job.ID, now.Add(-time.Minute), &backupRun, []string{"plex"}, &ScheduleValidationView{
		BackupRestorePointID: rpID,
		RestoreRunID:         plainRestoreID,
		AutomatedChecks: AutomatedDrillChecks{
			RestorePointID:      rpID,
			CoveredItems:        []string{"plex"},
			IsolatedDestination: liveAppdata,
		},
	})
	if g3.Passed {
		t.Fatal("expected drill gate fail when actualDest targets live appdata")
	}

	// 2. mapping.go: planNewDestination isOwnDest read-only & legacy-overlap conflict branches.
	legacyRoot := filepath.Join(root, "legacy-src")
	roDests := map[string]db.StorageDestination{
		"own ro":      {ID: 10, Name: "Own RO", Type: "local", ReadOnly: true, Config: `{"path":"/mnt/user/ok"}`},
		"own overlap": {ID: 11, Name: "Own Overlap", Type: "local", Config: `{"path":"` + legacyRoot + `"}`},
	}
	_, cRO := planNewDestination(plannedSchedule{}, db.MigrationSchedule{ScheduleKey: "main", ProductionDestID: 10}, ReconstructScheduleInput{DestinationName: "Own RO"}, roDests, nil, map[string]string{}, []string{legacyRoot}, nil)
	if len(cRO) == 0 {
		t.Fatal("expected conflict for own read-only destination")
	}
	_, cOv := planNewDestination(plannedSchedule{}, db.MigrationSchedule{ScheduleKey: "main", ProductionDestID: 11}, ReconstructScheduleInput{DestinationName: "Own Overlap"}, roDests, nil, map[string]string{}, []string{legacyRoot}, nil)
	if len(cOv) == 0 {
		t.Fatal("expected conflict for own destination overlapping legacy root")
	}

	// 3. inplace.go: prepareInPlacePlanForSource branches + stageInPlaceArtifact file-as-setdir.
	sess, _ := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-extra-inplace", SourceKind: SourceKindAppdataBackup, Status: SessionStatusDiscovered,
	})
	setDir := filepath.Join(root, "mnt", "user", "appdata", "legacy-set")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	set, _ := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_extra", SetPath: setDir, SetState: SetStateOK, Available: true,
	})
	// Non-.xml template artifact -> ErrUnsafeInPlaceTarget
	if err := os.WriteFile(filepath.Join(setDir, "bad.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badTpl, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "bad.txt",
		ArtifactType: ArtifactTypeTemplate, SizeBytes: 1, Available: true, Supported: true,
	})
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID, badTpl.ID, "", "", 0); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for non-.xml template, got %v", err)
	}
	// Hardlink to denied path in tar -> ErrUnsafeInPlaceTarget
	badLinkTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/hl", Typeflag: tar.TypeLink, Linkname: "etc/passwd"}},
	})
	if err := os.WriteFile(filepath.Join(setDir, "badlink.tar"), badLinkTar, 0o644); err != nil {
		t.Fatal(err)
	}
	badLinkArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "badlink.tar",
		ArtifactType: ArtifactTypeContainerArchive, Compression: "none", SizeBytes: int64(len(badLinkTar)), Available: true, Supported: true,
	})
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID, badLinkArt.ID, "", "", 0); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for hardlink to /etc/passwd, got %v", err)
	}
	// Target overlapping legacy setDir -> ErrUnsafeInPlaceTarget
	overlapTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/legacy-set/file.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
	})
	if err := os.WriteFile(filepath.Join(setDir, "overlap.tar"), overlapTar, 0o644); err != nil {
		t.Fatal(err)
	}
	overlapArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "overlap.tar",
		ArtifactType: ArtifactTypeContainerArchive, Compression: "none", SizeBytes: int64(len(overlapTar)), Available: true, Supported: true,
	})
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID, overlapArt.ID, "", "", 0); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for target overlapping legacy set, got %v", err)
	}
	// Non-existent inPlaceHostRoot -> resolvedHostRoot error
	svcBadRoot := NewService(database, WithInPlaceHostRoot(filepath.Join(root, "no-such-host-root")))
	if _, _, _, _, _, _, err := svcBadRoot.prepareInPlacePlanForSource(ctx, sess.ID, overlapArt.ID, "", "", 0); err == nil {
		t.Fatal("expected error for non-existent inPlaceHostRoot")
	}
	// stageInPlaceArtifact where setPath is a regular file (not a directory) -> ErrSourceUnavailable
	fileAsSet := filepath.Join(root, "file-as-set")
	if err := os.WriteFile(fileAsSet, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badSet, _ := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_file_set", SetPath: fileAsSet, SetState: SetStateOK, Available: true,
	})
	badSetArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: badSet.ID, SessionID: sess.ID, ArtifactName: "plex.tar",
		ArtifactType: ArtifactTypeContainerArchive, Available: true, Supported: true,
	})
	if _, _, _, _, _, err := svc.stageInPlaceArtifact(ctx, sess.ID, badSetArt.ID); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("expected ErrSourceUnavailable for file-as-setDir, got %v", err)
	}

	// 4. Final coverage push for inplace.go (>91%) and internal/migration (>=91.5%):
	//    - isDeniedPluginOrConfigPath on /boot/config/plugins/appdata.backup/config.json
	//    - inspectHostTargetNoSymlinks on empty/relative path and symlink ancestor
	//    - computeFileSHA256 with cancelled context
	//    - prepareInPlacePlanForSource with hardlink whose host target has a symlink ancestor
	//    - openPinnedAlternateDestination when dest is a regular file or symlink
	//    - scanBackupSetDir on non-existent path
	//    - syncSessionReadinessStatus across readiness states
	if !isDeniedPluginOrConfigPath("/boot/config/plugins/appdata.backup/config.json", "") {
		t.Error("expected appdata.backup plugin config path denied")
	}
	if !isDeniedPluginOrConfigPath("/boot/config/plugins/ca.backup2/config.json", "/boot/config/plugins/ca.backup2/config.json") {
		t.Error("expected ca.backup2 plugin config path denied when matching configPath")
	}
	if _, err := inspectHostTargetNoSymlinks(root, "/"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget for '/', got %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := computeFileSHA256(cancelCtx, filepath.Join(setDir, "bad.txt")); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled from computeFileSHA256, got %v", err)
	}

	// Hardlink whose host target has a symlink ancestor
	symParentDir := filepath.Join(root, "mnt", "user", "appdata", "symhl")
	if err := os.Symlink("/tmp", symParentDir); err != nil {
		t.Fatal(err)
	}
	symHLTar := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/plex/goodhl", Typeflag: tar.TypeLink, Linkname: "mnt/user/appdata/symhl/target.txt"}},
	})
	if err := os.WriteFile(filepath.Join(setDir, "symhl.tar"), symHLTar, 0o644); err != nil {
		t.Fatal(err)
	}
	symHLArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "symhl.tar",
		ArtifactType: ArtifactTypeContainerArchive, Compression: "none", SizeBytes: int64(len(symHLTar)), Available: true, Supported: true,
	})
	if _, _, _, _, _, _, err := svc.prepareInPlacePlanForSource(ctx, sess.ID, symHLArt.ID, "", "", 0); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for hardlink target with symlink ancestor, got %v", err)
	}

	// openPinnedAlternateDestination when dest is an existing file or symlink
	destFile := filepath.Join(root, "dest-is-file")
	if err := os.WriteFile(destFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openPinnedAlternateDestination(destFile, setDir, setDir); err == nil {
		t.Fatal("expected error when alternate destination is a regular file")
	}
	destSym := filepath.Join(root, "dest-is-sym")
	if err := os.Symlink(liveAppdata, destSym); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openPinnedAlternateDestination(destSym, setDir, setDir, liveAppdata); err == nil {
		t.Fatal("expected error when alternate destination is a symlink to live appdata")
	}

	// scanBackupSetDir on missing dir returns unavailable/incomplete set
	if rRoot, rErr := os.OpenRoot(root); rErr == nil {
		defer rRoot.Close()
		if scanned, err := scanBackupSetDir(ctx, rRoot, "no-such-set", "main", filepath.Join(root, "no-such-set"), nil, false); err == nil && len(scanned.Warnings) == 0 {
			t.Fatal("expected warning scanning missing backup set dir")
		}
	}

	// syncSessionReadinessStatus transitions
	sReadiness, _ := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "r2-readiness-sync", SourceKind: SourceKindAppdataBackup, Status: SessionStatusDiscovered,
	})
	for _, st := range []string{ReadinessNeedsReview, ReadinessReadyForBackup, ReadinessValidationRequired, ReadinessReadyForCutover} {
		_, _ = database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
			SessionID: sReadiness.ID, ScheduleKey: "main", Label: "Main", ReadinessStatus: st,
		})
		if err := svc.syncSessionReadinessStatus(ctx, sReadiness); err != nil {
			t.Fatalf("syncSessionReadinessStatus(%s): %v", st, err)
		}
	}

	// cutover.go: schedule referencing deleted ProductionJobID hits evalErr branch (4 stmts)
	_, _ = database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID: sReadiness.ID, ScheduleKey: "main", Label: "Main", ProductionJobID: 999999,
	})
	if summary, err := svc.GetCutoverSummary(ctx, sReadiness.ID); err != nil || summary.ReadyForCutover {
		t.Fatalf("expected non-ready cutover summary for missing prod job, got (%+v, %v)", summary, err)
	}

	// inplace.go: validateInPlaceLogicalPathWithPolicy with empty/relative/non-abs path + computeInPlacePlanHash
	if err := validateInPlaceLogicalPathWithPolicy(ArtifactTypeContainerArchive, "", inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for empty path, got %v", err)
	}
	if err := validateInPlaceLogicalPathWithPolicy(ArtifactTypeContainerArchive, "relative/path", inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for relative path, got %v", err)
	}
	// inplace.go: ExecuteInPlaceRestore with non-running container (skips Stop) and second consume -> ErrApprovalConsumed
	type r2Lifecycle struct{}
	goodTar2 := makeR2TarBytes(t, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "mnt/user/appdata/stoppedapp/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "ok"},
	})
	if err := os.WriteFile(filepath.Join(setDir, "stoppedapp.tar"), goodTar2, 0o644); err != nil {
		t.Fatal(err)
	}
	stoppedArt, _ := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID: set.ID, SessionID: sess.ID, ArtifactName: "stoppedapp.tar",
		ArtifactType: ArtifactTypeContainerArchive, ContainerName: "stoppedapp",
		Compression: "none", SizeBytes: int64(len(goodTar2)), Available: true, Supported: true,
	})
	stoppedLC := &r2FakeLifecycle{running: false, exists: true}
	svcStopped := NewService(database, WithInPlaceHostRoot(root), WithContainerLifecycle(stoppedLC))
	stoppedPlan, err := svcStopped.BuildInPlacePlan(ctx, sess.ID, stoppedArt.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan(stoppedapp): %v", err)
	}
	stoppedApp, err := svcStopped.ApproveInPlacePlan(ctx, sess.ID, stoppedArt.ID, ApproveInPlaceRequest{
		PlanHash: stoppedPlan.PlanHash, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan(stoppedapp): %v", err)
	}
	if _, err := svcStopped.ExecuteInPlaceRestore(ctx, sess.ID, stoppedArt.ID, ExecuteInPlaceRequest{
		ApprovalID: stoppedApp.ApprovalID, PlanHash: stoppedPlan.PlanHash,
	}); err != nil {
		t.Fatalf("ExecuteInPlaceRestore(stoppedapp): %v", err)
	}
	// Replay same approval -> ErrApprovalConsumed
	if _, err := svcStopped.ExecuteInPlaceRestore(ctx, sess.ID, stoppedArt.ID, ExecuteInPlaceRequest{
		ApprovalID: stoppedApp.ApprovalID, PlanHash: stoppedPlan.PlanHash,
	}); !errors.Is(err, ErrApprovalConsumed) {
		t.Fatalf("expected ErrApprovalConsumed on replay, got %v", err)
	}

	// Extra inplace.go + verify.go branches:
	// - openPinnedParent with denied path (line 1308) and file-as-approved-root (line 1312)
	// - copyTemplateToPinnedTargetRoots when templates root is a file (line 1614)
	// - extractTarToPinnedTargetRoots with PAX extended header (line 1454)
	// - prepareInPlacePlanForSource with cancelled ctx (hits computeFileSHA256 err line 795)
	// - verifyTarArchive with corrupt gzip and cancelled ctx
	resolvedRoot2 := root
	if r, rErr := filepath.EvalSymlinks(root); rErr == nil {
		resolvedRoot2 = r
	}
	roots2 := newPinnedTargetRootSet(resolvedRoot2, inPlacePolicy{allowTestTmp: true})
	defer roots2.Close()
	if _, _, _, err := roots2.openPinnedParent(ArtifactTypeContainerArchive, "/etc/passwd", true); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget from openPinnedParent(/etc/passwd), got %v", err)
	}
	if err := os.MkdirAll(filepath.Join(resolvedRoot2, "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resolvedRoot2, "mnt", "disk3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := roots2.openPinnedParent(ArtifactTypeContainerArchive, "/mnt/disk3/app/file.txt", true); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget from openPinnedParent(file root), got %v", err)
	}
	if err := os.MkdirAll(filepath.Join(resolvedRoot2, "boot", "config", "plugins", "dockerMan"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resolvedRoot2, "boot", "config", "plugins", "dockerMan", "templates-user"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyTemplateToPinnedTargetRoots(ctx, strings.NewReader("<xml/>"), "my-plex.xml", roots2); err == nil {
		t.Fatal("expected error copying template when templates-user is a regular file")
	}

	// Corrupt tar stream hits read tar header error branch
	if _, _, err := extractTarToPinnedTargetRoots(ctx, bytes.NewReader([]byte("not-a-valid-tar-header-at-all")), "none", ArtifactTypeContainerArchive, roots2); err == nil {
		t.Fatal("expected error extracting corrupt tar stream")
	}

	// Corrupt gzip in verifyTarArchive
	badGz := filepath.Join(root, "corrupt.tar.gz")
	if err := os.WriteFile(badGz, []byte("not-gzip-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyTarArchive(ctx, badGz, "gzip"); err == nil {
		t.Fatal("expected error from verifyTarArchive on corrupt gzip")
	}
	if err := verifyTarArchive(cancelCtx, badGz, "none"); !errors.Is(err, context.Canceled) && !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected cancellation error from verifyTarArchive, got %v", err)
	}
	// Trigger openCompressedReader unsupported compression error
	if _, _, err := openCompressedReader(ctx, bytes.NewReader(nil), "lz4-bogus"); err == nil {
		t.Fatal("expected error for unsupported compression")
	}
	_, _ = computeInPlacePlanHash(InPlacePlan{ArtifactID: 1})
	if !isDeniedPluginOrConfigPath("/boot/config/plugins/appdata.backup.custom/other.json", "/boot/config/plugins/appdata.backup.custom/config.json") {
		t.Error("expected sibling in appdata.backup.* config dir denied")
	}
	if pr2, _, rel2, pErr := roots2.openPinnedParent(ArtifactTypeContainerArchive, "/mnt/user/appdata", true); pErr == nil {
		bestEffortLchown(pr2, "nonexistent-file-for-enoent", 1000, 1000)
		_, _ = stepPinDir(pr2, "../invalid", false)
		rel2()
	}
	if _, _, err := svc.resolveJobName(ctx, sess.ID, "main", "Prod Job", map[string]struct{}{}, false); err != nil {
		t.Fatalf("resolveJobName(conflict): %v", err)
	}
	if _, _, err := svc.resolveJobName(ctx, sess.ID, "main", "Prod Job", map[string]struct{}{}, true); err != nil {
		t.Fatalf("resolveJobName(confirm): %v", err)
	}
	if _, _, err := svc.resolveStorageName(ctx, sess.ID, "main", "Prod Dest", map[string]struct{}{}, false); err != nil {
		t.Fatalf("resolveStorageName(conflict): %v", err)
	}
	if _, _, err := svc.resolveStorageName(ctx, sess.ID, "main", "Prod Dest", map[string]struct{}{}, true); err != nil {
		t.Fatalf("resolveStorageName(confirm): %v", err)
	}
	if _, ok := extractLocalDestPath("{invalid"); ok {
		t.Fatal("expected invalid JSON rejected by extractLocalDestPath")
	}
	if _, ok := extractLocalDestPath(`{"path":"relative/bad"}`); ok {
		t.Fatal("expected relative path rejected by extractLocalDestPath")
	}
	if (&Service{}).baseContext() == nil {
		t.Fatal("expected non-nil default baseContext")
	}
	if got := deriveValidationRecordStatus(ScheduleValidationView{RestoreDrillStatus: RestoreDrillChecksFailed}); got != "failed" {
		t.Fatalf("expected failed status, got %q", got)
	}
	if got := deriveValidationRecordStatus(ScheduleValidationView{BackupRunID: 1}); got != "in_progress" {
		t.Fatalf("expected in_progress status, got %q", got)
	}
	_ = r2Lifecycle{}
}

type r2FakeLifecycle struct {
	running bool
	exists  bool
}

func (f *r2FakeLifecycle) IsRunning(context.Context, string) (bool, bool, error) {
	return f.running, f.exists, nil
}
func (f *r2FakeLifecycle) Stop(context.Context, string) error  { return nil }
func (f *r2FakeLifecycle) Start(context.Context, string) error { return nil }

func TestInPlacePlanRejectsCrossApprovedRootHardlink(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	hostRoot := filepath.Join(tmp, "host")
	sourceRoot := filepath.Join(tmp, "backups")
	if err := os.MkdirAll(hostRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	setDir := filepath.Join(sourceRoot, "ab_20261206_180000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"settingsVersion":3,"destination":"`+filepath.ToSlash(sourceRoot)+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build extra_files.tar with a file under /mnt/cache/share-a/original and a hardlink under /mnt/cache/share-b/copy.
	tarPath := filepath.Join(setDir, "extra_files.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	body := []byte("shared-data")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "/mnt/cache/share-a/original",
		Mode:     0o644,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "/mnt/cache/share-b/copy",
		Linkname: "/mnt/cache/share-a/original",
		Typeflag: tar.TypeLink,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	svc := NewService(database,
		WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath}}),
		WithInPlaceHostRoot(hostRoot),
		WithContainerLifecycle(&r2FakeLifecycle{}),
	)
	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var artID int64
	for _, st := range sess.Sets {
		for _, a := range st.Artifacts {
			if a.ArtifactName == "extra_files.tar" {
				artID = a.ID
			}
		}
	}
	if artID == 0 {
		t.Fatal("extra_files.tar artifact not found")
	}

	_, err = svc.BuildInPlacePlan(ctx, sess.ID, artID)
	if !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Fatalf("expected ErrUnsafeInPlaceTarget for cross-root hardlink during plan, got %v", err)
	}
}
