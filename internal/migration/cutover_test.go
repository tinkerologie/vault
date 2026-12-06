package migration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type cutoverContainerLister struct {
	containers []ContainerInfo
}

func (l cutoverContainerLister) ListContainers(_ context.Context) ([]ContainerInfo, error) {
	return l.containers, nil
}

func writeCutoverTarGz(t *testing.T, dst string, files map[string]string) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
}

type cutoverTestFixture struct {
	svc        *Service
	database   *db.DB
	root       string
	cfgPath    string
	cfgOrig    []byte
	backupDir  string
	archivePth string
	archiveOrg []byte
	session    SessionView
	prodJobID  int64
	fixedNow   time.Time
}

func setupCutoverFixture(t *testing.T, withLegacySet bool) *cutoverTestFixture {
	t.Helper()
	root := t.TempDir()
	backupDir := filepath.Join(root, "legacy-backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var archivePath string
	var archiveOrig []byte
	if withLegacySet {
		setDir := filepath.Join(backupDir, "ab_20260401_030000")
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatal(err)
		}
		archivePath = filepath.Join(setDir, "mosquitto.tar.gz")
		writeCutoverTarGz(t, archivePath, map[string]string{
			"mnt/user/appdata/mosquitto/mosquitto.conf": "listener 1883\n",
		})
		var err error
		archiveOrig, err = os.ReadFile(archivePath)
		if err != nil {
			t.Fatal(err)
		}
	}

	cfg := map[string]any{
		"settingsVersion":       3,
		"destination":           backupDir,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   3,
		"backupFrequencyMinute": 0,
		"compression":           "yesMulticore",
		"containerOrder":        []string{"mosquitto"},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	fixedNow := time.Date(2026, 4, 15, 10, 30, 0, 0, time.UTC)
	svc := NewService(
		database,
		WithPluginCandidates([]PluginCandidate{
			{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		WithContainerLister(cutoverContainerLister{
			containers: []ContainerInfo{
				{Name: "mosquitto", ID: "cid-1", Image: "eclipse-mosquitto:2", State: "running"},
			},
		}),
		WithInPlaceClock(func() time.Time { return fixedNow }),
	)

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	recon, err := svc.ReconstructProductionJobs(ctx, sess.ID, ReconstructRequest{
		Schedules: []ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Production",
				DestinationName:   "Vault Production Dest",
				DestinationPath:   filepath.Join(root, "vault-prod"),
			},
		},
	})
	if err != nil {
		t.Fatalf("Reconstruct: %v", err)
	}

	return &cutoverTestFixture{
		svc:        svc,
		database:   database,
		root:       root,
		cfgPath:    cfgPath,
		cfgOrig:    cfgBytes,
		backupDir:  backupDir,
		archivePth: archivePath,
		archiveOrg: archiveOrig,
		session:    recon.Session,
		prodJobID:  recon.Schedules[0].ProductionJobID,
		fixedNow:   fixedNow,
	}
}

func (f *cutoverTestFixture) completeAllReviews(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sess, err := f.svc.GetSession(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	for _, r := range sess.Reviews {
		if r.Resolution == "" || r.Resolution == ReviewResolutionPending {
			if _, err := f.svc.ResolveReview(ctx, f.session.ID, r.ID, ResolveReviewRequest{Resolution: ReviewResolutionAccepted}); err != nil {
				t.Fatalf("ResolveReview %d: %v", r.ID, err)
			}
		}
	}
}

func (f *cutoverTestFixture) recordFreshVerifiedBackup(t *testing.T) int64 {
	t.Helper()
	started := time.Now().UTC().Add(2 * time.Second)
	completed := started.Add(10 * time.Second)
	runID, err := f.database.CreateJobRun(db.JobRun{
		JobID:       f.prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "backup",
		ItemsTotal:  1,
		ItemsDone:   1,
		ItemsFailed: 0,
		StartedAt:   started,
		CompletedAt: &completed,
	})
	if err != nil {
		t.Fatalf("CreateJobRun backup: %v", err)
	}
	rpMeta, _ := json.Marshal(map[string]any{
		"item_sizes": map[string]int64{
			"mosquitto": 2048,
		},
	})
	rpID, err := f.database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       f.prodJobID,
		BackupType:  "full",
		StoragePath: "appdata-production/rp-1",
		Metadata:    string(rpMeta),
		SizeBytes:   2048,
		CreatedAt:   completed,
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	vrID, err := f.database.CreateVerifyRun(rpID, "deep")
	if err != nil {
		t.Fatalf("CreateVerifyRun: %v", err)
	}
	if err := f.database.FinishVerifyRun(vrID, "passed", ""); err != nil {
		t.Fatalf("FinishVerifyRun: %v", err)
	}
	return runID
}

func (f *cutoverTestFixture) attachDrillRunEvidence(t *testing.T, restoreRunID, backupRunID int64, dest string, items []string) {
	t.Helper()
	ctx := context.Background()
	rps, err := f.database.ListRestorePointsContext(ctx, f.prodJobID)
	if err != nil {
		t.Fatalf("ListRestorePointsContext: %v", err)
	}
	var rpID int64
	for _, rp := range rps {
		if rp.JobRunID == backupRunID {
			rpID = rp.ID
			break
		}
	}
	details, _ := json.Marshal(map[string]any{
		"restore_point_id":    rpID,
		"restore_destination": dest,
		"isolated_drill":      true,
		"items_list":          items,
	})
	if _, err := f.database.AppendRunLog(ctx, db.RunLogEntry{
		RunID:   restoreRunID,
		Level:   "info",
		Message: "Run details",
		Data:    string(details),
	}); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
	results := make([]map[string]any, 0, len(items))
	for _, it := range items {
		results = append(results, map[string]any{"name": it, "type": "container", "status": "ok"})
	}
	logBytes, _ := json.Marshal(results)
	if _, err := f.database.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(logBytes), restoreRunID); err != nil {
		t.Fatalf("update restore run log: %v", err)
	}
}

func (f *cutoverTestFixture) recordPassedRestoreDrill(t *testing.T, backupRunID int64) {
	t.Helper()
	ctx := context.Background()
	started := time.Now().UTC().Add(20 * time.Second)
	completed := started.Add(5 * time.Second)
	restoreRunID, err := f.database.CreateJobRun(db.JobRun{
		JobID:       f.prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "restore",
		ItemsTotal:  1,
		ItemsDone:   1,
		ItemsFailed: 0,
		StartedAt:   started,
		CompletedAt: &completed,
	})
	if err != nil {
		t.Fatalf("CreateJobRun restore: %v", err)
	}
	f.attachDrillRunEvidence(t, restoreRunID, backupRunID, filepath.Join(f.root, "isolated-drill"), []string{"mosquitto"})
	checklist := DefaultAppHealthChecklist()
	for i := range checklist {
		checklist[i].Checked = true
	}
	confirm := true
	_, err = f.svc.ValidateSchedule(ctx, f.session.ID, "main", ValidateScheduleRequest{
		BackupRunID:  &backupRunID,
		RestoreRunID: &restoreRunID,
		AutomatedChecks: &AutomatedDrillChecks{
			IsolatedDestination:   filepath.Join(f.root, "isolated-drill"),
			ArchiveReadable:       true,
			PathsVerified:         true,
			FilesExtracted:        true,
			ContainerStarted:      false,
			ContainerStartSkipped: true,
			ContainerStartReason:  "verified config and DB files in isolated directory",
		},
		AppHealthChecklist: checklist,
		ConfirmAppHealth:   &confirm,
	})
	if err != nil {
		t.Fatalf("ValidateSchedule: %v", err)
	}
}

func (f *cutoverTestFixture) importLegacySets(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sess, err := f.svc.GetSession(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	setIDs := make([]int64, 0, len(sess.Sets))
	for _, st := range sess.Sets {
		setIDs = append(setIDs, st.ID)
	}
	res, err := f.svc.ImportSets(ctx, f.session.ID, ImportRequest{SetIDs: setIDs})
	if err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	if res.ImportedSets == 0 {
		t.Fatalf("expected imported sets > 0, got %+v", res)
	}
}

func gateByKey(t *testing.T, gates []CutoverGate, key string) CutoverGate {
	t.Helper()
	for _, g := range gates {
		if g.Key == key {
			return g
		}
	}
	t.Fatalf("gate %q not found in %+v", key, gates)
	return CutoverGate{}
}

func TestCutover_RefusesEachMissingGateThenCompletesIdempotently(t *testing.T) {
	f := setupCutoverFixture(t, true)
	ctx := context.Background()

	// Step 1: Initially, settings reviews, fresh backups, restore drills, and legacy import are all unmet.
	summary, err := f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary initial: %v", err)
	}
	if summary.ReadyForCutover {
		t.Fatalf("expected ReadyForCutover=false initially")
	}
	if summary.Completed {
		t.Fatalf("expected Completed=false initially")
	}
	if len(summary.ManualChecklist) != 3 {
		t.Fatalf("expected 3 manual checklist items, got %d", len(summary.ManualChecklist))
	}
	for _, item := range summary.ManualChecklist {
		if !item.ManualOnly {
			t.Errorf("checklist item %q must have ManualOnly=true", item.Key)
		}
	}
	if !strings.Contains(summary.ManualOnlyNotice, "NONE") {
		t.Errorf("expected explicit manual-only notice, got %q", summary.ManualOnlyNotice)
	}

	if gateByKey(t, summary.Gates, "fresh_verified_backups").Passed {
		t.Errorf("fresh_verified_backups should fail initially")
	}
	if gateByKey(t, summary.Gates, "restore_drills").Passed {
		t.Errorf("restore_drills should fail initially")
	}
	if gateByKey(t, summary.Gates, "legacy_restore_capability").Passed {
		t.Errorf("legacy_restore_capability should fail before importing available sets")
	}
	if !gateByKey(t, summary.Gates, "previous_import_repair").Passed {
		t.Errorf("previous_import_repair should pass when no old imports exist")
	}

	// Attempting CompleteSession before ready -> CutoverBlockedError.
	_, err = f.svc.CompleteSession(ctx, f.session.ID, CompleteSessionRequest{Confirmed: true})
	var blocked *CutoverBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("expected CutoverBlockedError, got %v", err)
	}
	if len(blocked.UnmetGates) == 0 || !errors.Is(err, ErrCutoverBlocked) {
		t.Fatalf("expected non-empty unmet gates and ErrCutoverBlocked unwrap, got %+v", blocked)
	}

	// Step 2: Complete reviews, fresh verified backup, restore drill, and legacy import.
	f.completeAllReviews(t)
	backupRunID := f.recordFreshVerifiedBackup(t)

	// Still blocked by restore drill + legacy import.
	summary, err = f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary after backup: %v", err)
	}
	if !gateByKey(t, summary.Gates, "settings_reviews").Passed {
		t.Errorf("settings_reviews should pass")
	}
	if !gateByKey(t, summary.Gates, "fresh_verified_backups").Passed {
		t.Errorf("fresh_verified_backups should pass")
	}
	if gateByKey(t, summary.Gates, "restore_drills").Passed {
		t.Errorf("restore_drills should still fail")
	}

	f.recordPassedRestoreDrill(t, backupRunID)
	// Still blocked by legacy import.
	summary, err = f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary after drill: %v", err)
	}
	if !gateByKey(t, summary.Gates, "restore_drills").Passed {
		t.Errorf("restore_drills should pass")
	}
	if gateByKey(t, summary.Gates, "legacy_restore_capability").Passed {
		t.Errorf("legacy_restore_capability should still fail before import")
	}

	f.importLegacySets(t)

	// Step 3: Inject an eligible previous import from the old importer -> blocks cutover!
	oldDestID, err := f.database.CreateStorageDestination(db.StorageDestination{
		Name:   "Old Local Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.ToSlash(f.backupDir) + `"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination old: %v", err)
	}
	oldJobID, err := f.database.CreateJob(db.Job{
		Name:          "old-mosquitto-import",
		StorageDestID: oldDestID,
		Enabled:       false,
	})
	if err != nil {
		t.Fatalf("CreateJob old: %v", err)
	}
	oldRunID, err := f.database.CreateImportedJobRun(db.JobRun{
		JobID:      oldJobID,
		Status:     db.JobRunStatusImported,
		BackupType: "full",
		RunType:    "backup",
		ItemsTotal: 1,
		ItemsDone:  1,
		SizeBytes:  1024,
		StartedAt:  time.Now().UTC(),
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CreateImportedJobRun: %v", err)
	}
	if _, err := f.database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    oldRunID,
		JobID:       oldJobID,
		BackupType:  "full",
		StoragePath: "ab_20260401_030000/mosquitto.tar.gz",
		Metadata:    `{"imported":true,"source":"appdata.backup"}`,
		SizeBytes:   1024,
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateRestorePoint old: %v", err)
	}

	summary, err = f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary with pending repair: %v", err)
	}
	if summary.ReadyForCutover {
		t.Fatalf("expected ReadyForCutover=false while eligible previous import exists")
	}
	if gateByKey(t, summary.Gates, "previous_import_repair").Passed {
		t.Errorf("previous_import_repair should fail while eligible old import exists")
	}
	if summary.PendingRepairCount != 1 {
		t.Errorf("expected PendingRepairCount=1, got %d", summary.PendingRepairCount)
	}

	// Repair the old import -> now all 5 gates pass!
	if _, err := f.svc.ApplyPreviousImportRepair(ctx, RepairApplyRequest{ConfirmConflicts: true}); err != nil {
		t.Fatalf("ApplyPreviousImportRepair: %v", err)
	}

	summary, err = f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary ready: %v", err)
	}
	if !summary.ReadyForCutover {
		t.Fatalf("expected ReadyForCutover=true, unmet=%v", summary.UnmetGates)
	}
	if summary.Status != SessionStatusReadyForCutover {
		t.Errorf("expected status %q, got %q", SessionStatusReadyForCutover, summary.Status)
	}

	// Step 4: Confirmed=false must refuse and leave session uncompleted.
	if _, err := f.svc.CompleteSession(ctx, f.session.ID, CompleteSessionRequest{Confirmed: false}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when confirmed=false, got %v", err)
	}
	// Refreshing before confirmation preserves existing uncompleted state.
	refreshed, err := f.svc.RefreshSession(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("RefreshSession before completion: %v", err)
	}
	if refreshed.Status == SessionStatusCompleted || refreshed.CutoverConfirmedAt != nil {
		t.Fatalf("refresh before confirmation must not mark session completed: status=%q confirmed=%v", refreshed.Status, refreshed.CutoverConfirmedAt)
	}

	// Step 5: Explicit confirmation marks session Completed!
	res, err := f.svc.CompleteSession(ctx, f.session.ID, CompleteSessionRequest{Confirmed: true})
	if err != nil {
		t.Fatalf("CompleteSession: %v", err)
	}
	if res.AlreadyCompleted {
		t.Errorf("first completion should have AlreadyCompleted=false")
	}
	if res.Session.Status != SessionStatusCompleted || res.CutoverConfirmedAt == nil {
		t.Fatalf("expected completed session with timestamp, got status=%q ts=%v", res.Session.Status, res.CutoverConfirmedAt)
	}
	if !res.Cutover.Completed || res.Cutover.Status != SessionStatusCompleted {
		t.Fatalf("expected cutover summary completed, got %+v", res.Cutover)
	}

	// Step 6: Idempotent repeat call preserves original timestamp.
	res2, err := f.svc.CompleteSession(ctx, f.session.ID, CompleteSessionRequest{Confirmed: true})
	if err != nil {
		t.Fatalf("CompleteSession repeat: %v", err)
	}
	if !res2.AlreadyCompleted {
		t.Errorf("second completion should report AlreadyCompleted=true")
	}
	if !res2.CutoverConfirmedAt.Equal(*res.CutoverConfirmedAt) {
		t.Errorf("expected unchanged timestamp, got %v vs %v", res2.CutoverConfirmedAt, res.CutoverConfirmedAt)
	}

	// Refresh after completion preserves completed status.
	refreshedAfter, err := f.svc.RefreshSession(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("RefreshSession after completion: %v", err)
	}
	if refreshedAfter.Status != SessionStatusCompleted || refreshedAfter.CutoverConfirmedAt == nil {
		t.Fatalf("expected completed status preserved after refresh, got status=%q", refreshedAfter.Status)
	}

	// Step 7: Verify ZERO mutation of AppData Backup config.json or legacy archive!
	cfgAfter, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatalf("read config.json after cutover: %v", err)
	}
	if !bytes.Equal(cfgAfter, f.cfgOrig) {
		t.Fatalf("AppData Backup config.json was modified during cutover!")
	}
	archiveAfter, err := os.ReadFile(f.archivePth)
	if err != nil {
		t.Fatalf("read legacy archive after cutover: %v", err)
	}
	if !bytes.Equal(archiveAfter, f.archiveOrg) {
		t.Fatalf("legacy archive was modified during cutover!")
	}
}

func TestCutover_ZeroLegacySetsSatisfiesLegacyGate(t *testing.T) {
	f := setupCutoverFixture(t, false)
	ctx := context.Background()

	f.completeAllReviews(t)
	backupRunID := f.recordFreshVerifiedBackup(t)
	f.recordPassedRestoreDrill(t, backupRunID)

	summary, err := f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary: %v", err)
	}
	if !summary.ReadyForCutover {
		t.Fatalf("expected ReadyForCutover=true with zero legacy sets, unmet=%v", summary.UnmetGates)
	}
	if !gateByKey(t, summary.Gates, "legacy_restore_capability").Passed {
		t.Errorf("legacy_restore_capability should pass when zero legacy sets were discovered")
	}
}

func TestCutover_EdgeCasesAndErrors(t *testing.T) {
	f := setupCutoverFixture(t, true)
	ctx := context.Background()

	// Not found session.
	if _, err := f.svc.GetCutoverSummary(ctx, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := f.svc.CompleteSession(ctx, 999999, CompleteSessionRequest{Confirmed: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on complete, got %v", err)
	}

	// Cancelled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.svc.GetCutoverSummary(cctx, f.session.ID); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}
	if _, err := f.svc.CompleteSession(cctx, f.session.ID, CompleteSessionRequest{Confirmed: true}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled on complete, got %v", err)
	}

	// Unavailable legacy source blocks legacy_restore_capability gate.
	if err := os.RemoveAll(f.backupDir); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RefreshSession(ctx, f.session.ID); err != nil {
		t.Fatalf("RefreshSession after source removal: %v", err)
	}
	summary, err := f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary unavailable: %v", err)
	}
	legGate := gateByKey(t, summary.Gates, "legacy_restore_capability")
	if legGate.Passed || !strings.Contains(legGate.Reason, "unavailable") {
		t.Fatalf("expected legacy gate failure mentioning unavailable, got %+v", legGate)
	}

	// CutoverBlockedError.Error() formatting for empty and non-empty gates.
	if got := (&CutoverBlockedError{}).Error(); got != ErrCutoverBlocked.Error() {
		t.Errorf("empty CutoverBlockedError.Error() = %q, want %q", got, ErrCutoverBlocked.Error())
	}
	if got := (&CutoverBlockedError{UnmetGates: []string{"missing drill"}}).Error(); !strings.Contains(got, "missing drill") {
		t.Errorf("non-empty CutoverBlockedError.Error() = %q", got)
	}

	// Session with zero schedules and session with unreconstructed schedule.
	emptySess, err := f.database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/empty-cutover-test",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	emptySummary, err := f.svc.GetCutoverSummary(ctx, emptySess.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary empty: %v", err)
	}
	if emptySummary.ReadyForCutover || len(emptySummary.UnmetGates) < 3 {
		t.Fatalf("expected unmet gates for empty session, got %+v", emptySummary)
	}

	if _, err := f.database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   emptySess.ID,
		ScheduleKey: "main",
		SourceRoot:  "/mnt/user/backups/appdata",
		Label:       "Main",
	}); err != nil {
		t.Fatal(err)
	}
	unreconSummary, err := f.svc.GetCutoverSummary(ctx, emptySess.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary unreconstructed: %v", err)
	}
	if unreconSummary.ReadyForCutover || len(unreconSummary.UnmetGates) < 3 {
		t.Fatalf("expected unmet gates for unreconstructed schedule, got %+v", unreconSummary)
	}
}

func TestCutoverBlockedWhenAppHealthNotConfirmed(t *testing.T) {
	f := setupCutoverFixture(t, false)
	ctx := context.Background()

	f.completeAllReviews(t)
	backupRunID := f.recordFreshVerifiedBackup(t)

	// Record a passing isolated restore drill with all automated checks passing,
	// but WITHOUT confirming the application-health checklist.
	started := time.Now().UTC().Add(20 * time.Second)
	completed := started.Add(5 * time.Second)
	restoreRunID, err := f.database.CreateJobRun(db.JobRun{
		JobID:       f.prodJobID,
		Status:      "success",
		BackupType:  "full",
		RunType:     "restore",
		ItemsTotal:  1,
		ItemsDone:   1,
		ItemsFailed: 0,
		StartedAt:   started,
		CompletedAt: &completed,
	})
	if err != nil {
		t.Fatalf("CreateJobRun restore: %v", err)
	}
	f.attachDrillRunEvidence(t, restoreRunID, backupRunID, "/mnt/user/restore-drill/mosquitto", []string{"mosquitto"})

	confirmFalse := false
	if _, err := f.svc.ValidateSchedule(ctx, f.session.ID, "main", ValidateScheduleRequest{
		BackupRunID:  &backupRunID,
		RestoreRunID: &restoreRunID,
		AutomatedChecks: &AutomatedDrillChecks{
			IsolatedDestination: "/mnt/user/restore-drill/mosquitto",
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		ConfirmAppHealth: &confirmFalse,
	}); err != nil {
		t.Fatalf("ValidateSchedule: %v", err)
	}

	summary, err := f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary: %v", err)
	}
	if summary.ReadyForCutover {
		t.Fatalf("expected ReadyForCutover=false when app_health_confirmed is not confirmed, got true")
	}

	drillGate := gateByKey(t, summary.Gates, "restore_drills")
	if drillGate.Passed {
		t.Fatalf("expected restore_drills gate to fail when app_health_confirmed is unmet")
	}
	if !strings.Contains(drillGate.Reason, "application-health") {
		t.Fatalf("expected restore_drills reason to mention application-health confirmation, got %q", drillGate.Reason)
	}
	if len(summary.UnmetGates) == 0 || !strings.Contains(strings.Join(summary.UnmetGates, " | "), "application-health") {
		t.Fatalf("expected unmet_gates to include application-health failure, got %v", summary.UnmetGates)
	}

	_, err = f.svc.CompleteSession(ctx, f.session.ID, CompleteSessionRequest{Confirmed: true})
	if !errors.Is(err, ErrCutoverBlocked) {
		t.Fatalf("expected CompleteSession to fail with ErrCutoverBlocked, got %v", err)
	}
}
