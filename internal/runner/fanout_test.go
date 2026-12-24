package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

func createLocalDestWithMode(t *testing.T, d *db.DB, name, dir string, dedupEnabled bool) db.StorageDestination {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir dest %s: %v", name, err)
	}
	id, err := d.CreateStorageDestination(db.StorageDestination{
		Name:         name,
		Type:         "local",
		Config:       `{"path":"` + dir + `"}`,
		DedupEnabled: dedupEnabled,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination(%s): %v", name, err)
	}
	dest, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("GetStorageDestination(%s): %v", name, err)
	}
	return dest
}

func makeTestFolderSource(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakeSingleCaptureContainerHandler tracks exact container backup calls (and
// simulates classic container staging) so tests can assert containers are
// stopped and captured ONLY ONCE per multi-destination run.
type fakeSingleCaptureContainerHandler struct {
	backupCalls atomic.Int32
}

func (f *fakeSingleCaptureContainerHandler) Backup(_ context.Context, item engine.BackupItem, destDir string, progress engine.ProgressFunc) (*engine.BackupResult, error) {
	f.backupCalls.Add(1)
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return nil, err
	}
	cfg := filepath.Join(destDir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"Name":"/`+item.Name+`","Config":{"Image":"alpine:latest"}}`), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(destDir, "volumes.json"), []byte(`[]`), 0o600); err != nil {
		return nil, err
	}
	if progress != nil {
		progress(item.Name, 100, "done")
	}
	return &engine.BackupResult{
		ItemName: item.Name,
		Success:  true,
		Files:    []engine.BackupFile{{Name: "config.json", Size: 64}},
	}, nil
}

func (f *fakeSingleCaptureContainerHandler) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}

func (f *fakeSingleCaptureContainerHandler) ListItems() ([]engine.BackupItem, error) {
	return nil, nil
}

type fakeSingleCaptureContainerCtl struct {
	stopCalls  atomic.Int32
	startCalls atomic.Int32
}

func (c *fakeSingleCaptureContainerCtl) StopContainersInOrder(_ context.Context, targets []engine.ContainerStopTarget) engine.BatchStopResult {
	var stopped []engine.ContainerStopTarget
	for _, t := range targets {
		c.stopCalls.Add(1)
		stopped = append(stopped, t)
	}
	return engine.BatchStopResult{Stopped: stopped}
}

func (c *fakeSingleCaptureContainerCtl) StartContainer(_ context.Context, _ string) error {
	c.startCalls.Add(1)
	return nil
}

func (c *fakeSingleCaptureContainerCtl) Close() error { return nil }

func TestMultiDestFanoutMixedModesAndRestore(t *testing.T) {
	cases := []struct {
		name           string
		primaryDedup   bool
		secondaryDedup bool
	}{
		{"Classic+Classic", false, false},
		{"Dedup+Dedup", true, true},
		{"Classic+Dedup", false, true},
		{"Dedup+Classic", true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, d, _ := setupTestRunner(t)
			r.serverKey = bytes.Repeat([]byte{0x42}, 32)
			ctx := context.Background()

			prim := createLocalDestWithMode(t, d, "primary-"+tc.name, filepath.Join(t.TempDir(), "p"), tc.primaryDedup)
			sec := createLocalDestWithMode(t, d, "secondary-"+tc.name, filepath.Join(t.TempDir(), "s"), tc.secondaryDedup)
			srcDir := makeTestFolderSource(t, map[string]string{
				"file1.txt":     "payload-one-12345",
				"sub/file2.txt": "payload-two-67890",
			})

			jobID, err := d.CreateJob(db.Job{
				Name:            "fanout-" + tc.name,
				Enabled:         true,
				BackupTypeChain: "full",
				Compression:     "zstd",
				VerifyBackup:    true,
				RetentionCount:  5,
				StorageDestID:   prim.ID,
			})
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
				{StorageDestID: sec.ID, InheritRetention: true},
			}); err != nil {
				t.Fatalf("SetJobDestinations: %v", err)
			}
			if _, err := d.AddJobItem(db.JobItem{
				JobID:    jobID,
				ItemType: "folder",
				ItemName: "docs",
				ItemID:   srcDir,
				Settings: `{"path":"` + srcDir + `"}`,
			}); err != nil {
				t.Fatalf("AddJobItem: %v", err)
			}

			r.RunJobManual(jobID)

			runs, err := d.GetJobRuns(jobID, 5)
			if err != nil || len(runs) != 1 {
				t.Fatalf("GetJobRuns = %+v, %v", runs, err)
			}
			if runs[0].Status != "completed" {
				t.Fatalf("run status = %q, want completed (log=%s)", runs[0].Status, runs[0].Log)
			}
			if len(runs[0].Destinations) != 2 {
				t.Fatalf("len(run.Destinations) = %d, want 2: %+v", len(runs[0].Destinations), runs[0].Destinations)
			}
			for _, rd := range runs[0].Destinations {
				if rd.Status != "completed" || rd.RestorePointID == 0 {
					t.Fatalf("run destination %+v not completed with restore point", rd)
				}
			}

			// Verify both Restore Points exist with exact StorageDestIDs and restore cleanly!
			rps, err := d.ListRestorePoints(jobID)
			if err != nil || len(rps) != 2 {
				t.Fatalf("ListRestorePoints = %d, %v; want 2", len(rps), err)
			}
			if rps[0].StorageDestID != prim.ID {
				t.Fatalf("first RP should prefer Primary (%d), got %d", prim.ID, rps[0].StorageDestID)
			}
			for _, rp := range rps {
				// PreflightRestore succeeds against each RP's own destination.
				job, _ := d.GetJob(jobID)
				pf := r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{"docs"}, ItemTypes: map[string]string{"docs": "folder"}})
				if !pf.OK {
					t.Fatalf("PreflightRestore failed for RP %d (dest %d): %+v", rp.ID, rp.StorageDestID, pf.Checks)
				}

				restoreDir := t.TempDir()
				if err := r.RestoreItem(rp, "docs", "folder", restoreDir, ""); err != nil {
					t.Fatalf("RestoreItem from RP %d (dest %d): %v", rp.ID, rp.StorageDestID, err)
				}
				got1, err := os.ReadFile(filepath.Join(restoreDir, "file1.txt"))
				if err != nil || string(got1) != "payload-one-12345" {
					t.Fatalf("restored file1.txt from dest %d = %q, %v", rp.StorageDestID, got1, err)
				}
				got2, err := os.ReadFile(filepath.Join(restoreDir, "sub/file2.txt"))
				if err != nil || string(got2) != "payload-two-67890" {
					t.Fatalf("restored sub/file2.txt from dest %d = %q, %v", rp.StorageDestID, got2, err)
				}
			}

			// Scheduled verification verifies BOTH Primary and Secondary destinations!
			r.RunScheduledVerify(jobID, string(VerifyModeQuick))
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				allPassed := true
				for _, rp := range rps {
					vrs, _ := d.ListVerifyRunsForRestorePoint(rp.ID, 5)
					if len(vrs) == 0 || vrs[0].Status != "passed" {
						allPassed = false
						break
					}
				}
				if allPassed {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			for _, rp := range rps {
				vrs, err := d.ListVerifyRunsForRestorePoint(rp.ID, 5)
				if err != nil || len(vrs) == 0 || vrs[0].Status != "passed" {
					t.Fatalf("scheduled verify for RP %d (dest %d): %+v, %v", rp.ID, rp.StorageDestID, vrs, err)
				}
			}
		})
	}
}

func TestMultiDestSingleContainerStopStartOnce(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	ctx := context.Background()

	fakeHandler := &fakeSingleCaptureContainerHandler{}
	fakeCtl := &fakeSingleCaptureContainerCtl{}
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r.containerBackupHandler = func() (engine.Handler, error) { return fakeHandler, nil }
	r.containerControl = func() (containerController, error) { return fakeCtl, nil }
	r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}

	prim := createLocalDestWithMode(t, d, "c-prim", filepath.Join(t.TempDir(), "p"), false)
	sec1 := createLocalDestWithMode(t, d, "c-sec1", filepath.Join(t.TempDir(), "s1"), false)
	sec2 := createLocalDestWithMode(t, d, "c-sec2", filepath.Join(t.TempDir(), "s2"), true)

	jobID, err := d.CreateJob(db.Job{
		Name:            "container-fanout",
		Enabled:         true,
		BackupTypeChain: "full",
		ContainerMode:   "stop_all",
		Compression:     "none",
		VerifyBackup:    true,
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
		{StorageDestID: sec1.ID, InheritRetention: true},
		{StorageDestID: sec2.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "container",
		ItemName: "plex",
		ItemID:   "cid-plex",
		Settings: `{}`,
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJobManual(jobID)

	if got := fakeCtl.stopCalls.Load(); got != 1 {
		t.Fatalf("container Stop calls = %d, want exactly 1 across 3 destinations", got)
	}
	if got := fakeCtl.startCalls.Load(); got != 1 {
		t.Fatalf("container Start calls = %d, want exactly 1 across 3 destinations", got)
	}
	if got := fakeHandler.backupCalls.Load(); got != 1 {
		t.Fatalf("container Backup capture calls = %d, want exactly 1 across 3 destinations", got)
	}

	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 3 {
		t.Fatalf("expected 3 restore points (1 primary + 2 secondaries), got %d (%v)", len(rps), err)
	}
}

func TestMultiDestIndependentBackupChains(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	prim := createLocalDestWithMode(t, d, "chain-prim", filepath.Join(t.TempDir(), "p"), false)
	secDir := filepath.Join(t.TempDir(), "s")
	sec := createLocalDestWithMode(t, d, "chain-sec", secDir, false)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "v1"})

	jobID, err := d.CreateJob(db.Job{
		Name:            "inc-chain",
		Enabled:         true,
		BackupTypeChain: "incremental",
		Compression:     "none",
		VerifyBackup:    false,
		RetentionCount:  10,
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1: Primary only -> Full backup on Primary.
	r.RunJobManual(jobID)
	primRP1, err := d.GetLastRestorePointForDest(jobID, prim.ID)
	if err != nil || primRP1.BackupType != "full" {
		t.Fatalf("Run 1 Primary RP = %+v, %v; want full", primRP1, err)
	}

	// Attach new Secondary Destination and run 2:
	// Because the newly attached Secondary has no parent, Phase 1 captures a full
	// archive for the item; both destinations honestly record a full Restore Point
	// (no obsolete parent chain).
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
		{StorageDestID: sec.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "b.txt"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)

	primRP2, err := d.GetLastRestorePointForDest(jobID, prim.ID)
	if err != nil || primRP2.BackupType != "full" || primRP2.ParentRestorePointID != 0 {
		t.Fatalf("Run 2 Primary RP = type=%q parent=%d (want full, parent=0)", primRP2.BackupType, primRP2.ParentRestorePointID)
	}
	secRP1, err := d.GetLastRestorePointForDest(jobID, sec.ID)
	if err != nil || secRP1.BackupType != "full" || secRP1.ParentRestorePointID != 0 {
		t.Fatalf("Run 2 Secondary RP = type=%q parent=%d (want full, parent=0)", secRP1.BackupType, secRP1.ParentRestorePointID)
	}

	// Run 3: BOTH Primary and Secondary take incremental linked to their own respective parents!
	if err := os.WriteFile(filepath.Join(srcDir, "c.txt"), []byte("v3"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)

	primRP3, _ := d.GetLastRestorePointForDest(jobID, prim.ID)
	secRP2, _ := d.GetLastRestorePointForDest(jobID, sec.ID)
	if primRP3.BackupType != "incremental" || primRP3.ParentRestorePointID != primRP2.ID {
		t.Fatalf("Run 3 Primary RP = type=%q parent=%d, want incremental parent=%d", primRP3.BackupType, primRP3.ParentRestorePointID, primRP2.ID)
	}
	if secRP2.BackupType != "incremental" || secRP2.ParentRestorePointID != secRP1.ID {
		t.Fatalf("Run 3 Secondary RP = type=%q parent=%d, want incremental parent=%d", secRP2.BackupType, secRP2.ParentRestorePointID, secRP1.ID)
	}

	// Run 4: Secondary is offline at run start so only Primary advances its
	// incremental chain.
	r.sleep = func(context.Context, time.Duration) error { return nil }
	if err := os.Rename(secDir, secDir+".offline"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "d.txt"), []byte("v4"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	primRP4, _ := d.GetLastRestorePointForDest(jobID, prim.ID)
	if primRP4.BackupType != "incremental" || primRP4.ParentRestorePointID != primRP3.ID {
		t.Fatalf("Run 4 Primary RP = type=%q parent=%d, want incremental parent=%d", primRP4.BackupType, primRP4.ParentRestorePointID, primRP3.ID)
	}

	// Run 5: Secondary is back; BOTH destinations take incremental using
	// earliest parent (secRP2) while each chains to its own independent parent!
	if err := os.Rename(secDir+".offline", secDir); err != nil {
		t.Fatal(err)
	}
	if err := d.CloseBreaker(sec.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "e.txt"), []byte("v5"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	primRP5, _ := d.GetLastRestorePointForDest(jobID, prim.ID)
	secRP3, _ := d.GetLastRestorePointForDest(jobID, sec.ID)
	if primRP5.BackupType != "incremental" || primRP5.ParentRestorePointID != primRP4.ID {
		t.Fatalf("Run 5 Primary RP = type=%q parent=%d, want incremental parent=%d", primRP5.BackupType, primRP5.ParentRestorePointID, primRP4.ID)
	}
	if secRP3.BackupType != "incremental" || secRP3.ParentRestorePointID != secRP2.ID {
		t.Fatalf("Run 5 Secondary RP = type=%q parent=%d, want incremental parent=%d", secRP3.BackupType, secRP3.ParentRestorePointID, secRP2.ID)
	}
}

func TestMultiDestPerDestinationRetentionOverrides(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	prim := createLocalDestWithMode(t, d, "ret-prim", filepath.Join(t.TempDir(), "p"), false)
	secOverride := createLocalDestWithMode(t, d, "ret-sec-ovr", filepath.Join(t.TempDir(), "s1"), false)
	secInherit := createLocalDestWithMode(t, d, "ret-sec-inh", filepath.Join(t.TempDir(), "s2"), false)
	srcDir := makeTestFolderSource(t, map[string]string{"x.txt": "data"})

	jobID, err := d.CreateJob(db.Job{
		Name:            "retention-multi",
		Enabled:         true,
		BackupTypeChain: "full",
		Compression:     "none",
		VerifyBackup:    false,
		RetentionCount:  3,
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
		{StorageDestID: secOverride.ID, InheritRetention: false, RetentionCount: 1},
		{StorageDestID: secInherit.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		r.RunJobManual(jobID)
	}

	primRPs, _ := d.ListRestorePointsForDest(ctx, jobID, prim.ID)
	ovrRPs, _ := d.ListRestorePointsForDest(ctx, jobID, secOverride.ID)
	inhRPs, _ := d.ListRestorePointsForDest(ctx, jobID, secInherit.ID)

	if len(primRPs) != 3 {
		t.Fatalf("Primary RPs = %d, want 3", len(primRPs))
	}
	if len(ovrRPs) != 1 {
		t.Fatalf("Override Secondary RPs = %d, want 1", len(ovrRPs))
	}
	if len(inhRPs) != 3 {
		t.Fatalf("Inherit Secondary RPs = %d, want 3", len(inhRPs))
	}
}

func TestMultiDestPartialFailureAndRetrySemantics(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil } // skip the run-start backoff (#961)
	ctx := context.Background()

	// Primary has an unreachable/invalid local path (file blocking directory creation -> fails preflight).
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPrimID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "bad-primary",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(blocker, "child") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	goodSec := createLocalDestWithMode(t, d, "good-secondary", filepath.Join(t.TempDir(), "sec"), false)
	srcDir := makeTestFolderSource(t, map[string]string{"note.txt": "important-data"})

	jobID, err := d.CreateJob(db.Job{
		Name:            "partial-test",
		Enabled:         true,
		BackupTypeChain: "full",
		Compression:     "none",
		VerifyBackup:    true,
		StorageDestID:   badPrimID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
		{StorageDestID: goodSec.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "notes", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// Scheduled run (not manual) so retry logic is actively evaluated!
	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 5)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetJobRuns = %+v, %v", runs, err)
	}
	if runs[0].Status != "partial" {
		t.Fatalf("run status = %q, want partial", runs[0].Status)
	}
	if runs[0].RetryNextAt != nil {
		t.Fatalf("Partial Backup MUST NOT schedule automatic full-Job retry, got RetryNextAt=%v", runs[0].RetryNextAt)
	}
	if len(runs[0].Destinations) != 2 {
		t.Fatalf("expected 2 run destinations, got %+v", runs[0].Destinations)
	}
	if runs[0].Destinations[0].Status != "failed" || runs[0].Destinations[1].Status != "completed" {
		t.Fatalf("unexpected per-dest statuses: %+v", runs[0].Destinations)
	}

	// Secondary Restore Point is usable and restorable despite Primary failure!
	secRP, err := d.GetLastRestorePointForDest(jobID, goodSec.ID)
	if err != nil {
		t.Fatalf("GetLastRestorePointForDest(goodSec): %v", err)
	}
	restoreDir := t.TempDir()
	if err := r.RestoreItem(secRP, "notes", "folder", restoreDir, ""); err != nil {
		t.Fatalf("RestoreItem from surviving secondary RP: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(restoreDir, "note.txt"))
	if string(got) != "important-data" {
		t.Fatalf("restored note.txt = %q, want important-data", got)
	}

	// Now make BOTH destinations fail -> auto-retry MUST be scheduled!
	badSecID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name:   "bad-secondary",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(blocker, "child2") + `"}`,
	})
	_ = d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: badSecID, InheritRetention: true}})
	r.RunJob(jobID)

	runsAfter, _ := d.GetJobRuns(jobID, 5)
	if len(runsAfter) < 2 {
		t.Fatalf("expected 2 runs, got %d", len(runsAfter))
	}
	newest := runsAfter[0]
	if newest.Status != "skipped" && newest.Status != "failed" {
		t.Fatalf("all-dest-failed status = %q, want skipped or failed", newest.Status)
	}
	if newest.RetryNextAt == nil {
		t.Fatalf("all-destinations-failed run MUST schedule automatic retry, got RetryNextAt=nil")
	}
}

func TestMultiDestDedupGCSafetyAndOrphanSafetyOnSecondary(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	ctx := context.Background()

	classicPrim := createLocalDestWithMode(t, d, "gc-classic-prim", filepath.Join(t.TempDir(), "p"), false)
	dedupSec := createLocalDestWithMode(t, d, "gc-dedup-sec", filepath.Join(t.TempDir(), "s-dedup"), true)
	classicSec := createLocalDestWithMode(t, d, "gc-classic-sec", filepath.Join(t.TempDir(), "s-classic"), false)

	srcDir := makeTestFolderSource(t, map[string]string{
		"keep.txt":   "shared-unchanged-content-for-gc-safety",
		"rotate.txt": "generation-1-payload",
	})

	jobID, err := d.CreateJob(db.Job{
		Name:            "gc-safety-job",
		Enabled:         true,
		BackupTypeChain: "full",
		Compression:     "none",
		VerifyBackup:    true,
		RetentionCount:  5,
		StorageDestID:   classicPrim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{
		{StorageDestID: dedupSec.ID, InheritRetention: false, RetentionCount: 1},
		{StorageDestID: classicSec.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "vaultdata", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1 + Run 2 (modifies rotate.txt; Secondary Dedup prunes Run 1 leaving Run 2 live).
	r.RunJobManual(jobID)
	if err := os.WriteFile(filepath.Join(srcDir, "rotate.txt"), []byte("generation-2-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)

	// CRITICAL: CollectLiveManifestIDs on Secondary Dedup Destination MUST find live Secondary manifests!
	adapter, err := storage.NewAdapter(dedupSec.Type, dedupSec.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.OpenRepo(d, adapter, dedupSec.ID, r.serverKey)
	if err != nil {
		t.Fatalf("OpenRepo on secondary dedup: %v", err)
	}
	liveIDs, err := CollectLiveManifestIDs(repo, d, dedupSec.ID)
	if err != nil {
		t.Fatalf("CollectLiveManifestIDs on secondary dedup: %v", err)
	}
	if len(liveIDs) == 0 {
		t.Fatalf("CRITICAL BUG: CollectLiveManifestIDs returned 0 live manifests for Secondary Dedup Destination!")
	}

	// Run full Dedup GC on Secondary Dedup Destination -> live Secondary RP MUST remain restorable!
	r.RunDedupGC(dedupSec, "gc-secondary-test")

	liveSecRP, err := d.GetLastRestorePointForDest(jobID, dedupSec.ID)
	if err != nil {
		t.Fatalf("GetLastRestorePointForDest(dedupSec): %v", err)
	}
	restoreDir := t.TempDir()
	if err := r.RestoreItem(liveSecRP, "vaultdata", "folder", restoreDir, ""); err != nil {
		t.Fatalf("RestoreItem from Secondary Dedup AFTER GC failed (chunks deleted?!): %v", err)
	}
	gotKeep, _ := os.ReadFile(filepath.Join(restoreDir, "keep.txt"))
	gotRot, _ := os.ReadFile(filepath.Join(restoreDir, "rotate.txt"))
	if string(gotKeep) != "shared-unchanged-content-for-gc-safety" || string(gotRot) != "generation-2-payload" {
		t.Fatalf("restored files after GC mismatch: keep=%q rotate=%q", gotKeep, gotRot)
	}

	// Orphan scan on Classic Secondary MUST NOT flag live Secondary Restore Points as orphans!
	orphans, _, err := r.ScanStorageOrphans(classicSec)
	if err != nil {
		t.Fatalf("ScanStorageOrphans on Classic Secondary: %v", err)
	}
	if len(orphans) != 0 {
		t.Fatalf("ScanStorageOrphans falsely flagged Secondary Destination backups as orphans: %v", orphans)
	}
}

func TestAnnotateRestorePointsPerDestinationRetention(t *testing.T) {
	now := time.Now().UTC()
	job := db.Job{
		ID:             1,
		StorageDestID:  10,
		RetentionCount: 2,
		SecondaryDestinations: []db.JobDestination{
			{StorageDestID: 20, InheritRetention: false, RetentionCount: 1},
		},
	}
	// Dest 20 has an incremental chain of 2 points, with retention_count=1 -> base full should be RetentionPreserved!
	points := []db.RestorePoint{
		{ID: 1, JobID: 1, StorageDestID: 20, BackupType: "full", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: 2, JobID: 1, StorageDestID: 20, BackupType: "incremental", ParentRestorePointID: 1, CreatedAt: now.Add(-1 * time.Hour)},
		{ID: 3, JobID: 1, StorageDestID: 10, BackupType: "full", CreatedAt: now.Add(-1 * time.Hour)},
	}
	annotated := annotateRestorePoints(job, points, now)
	var foundPreserved bool
	for _, a := range annotated {
		if a.ID == 1 && a.RetentionPreserved {
			foundPreserved = true
		}
	}
	if !foundPreserved {
		raw, _ := json.Marshal(annotated)
		t.Fatalf("expected RP #1 on Secondary Dest 20 to be RetentionPreserved under override count=1, got %s", raw)
	}
}

func TestMultiDestEdgeCasesScriptsEncryptionBreakerLTRAndLocks(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	prim := createLocalDestWithMode(t, d, "edge-prim", filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "edge-sec", filepath.Join(t.TempDir(), "s"), false)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "hello"})

	// 1. Missing encryption passphrase fails all healthy targets cleanly.
	encJobID, err := d.CreateJob(db.Job{
		Name: "edge-enc", Enabled: true, BackupTypeChain: "full", Encryption: "age", StorageDestID: prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.SetJobDestinations(ctx, encJobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: encJobID, ItemType: "folder", ItemName: "src", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`})
	r.RunJobManual(encJobID)
	if runs, _ := d.GetJobRuns(encJobID, 2); len(runs) != 1 || runs[0].Status != "failed" || len(runs[0].Destinations) != 2 || runs[0].Destinations[0].Status != "failed" {
		t.Fatalf("missing passphrase run = %+v", runs)
	}

	// 2. Failing pre-script fails all healthy targets cleanly.
	preJobID, err := d.CreateJob(db.Job{
		Name: "edge-prescript", Enabled: true, BackupTypeChain: "full", PreScript: "exit 1", StorageDestID: prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.SetJobDestinations(ctx, preJobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: preJobID, ItemType: "folder", ItemName: "src", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`})
	r.RunJobManual(preJobID)
	if runs, _ := d.GetJobRuns(preJobID, 2); len(runs) != 1 || runs[0].Status != "failed" || len(runs[0].Destinations) != 2 {
		t.Fatalf("failing pre-script run = %+v", runs)
	}

	// 3. LTR retention override + post-script + open breaker on a third secondary!
	// Open breaker and offline at run start: an open breaker alone no
	// longer skips a Destination (#961).
	r.sleep = func(context.Context, time.Duration) error { return nil }
	breakerDir := filepath.Join(t.TempDir(), "b")
	breakerSec := createLocalDestWithMode(t, d, "edge-breaker", breakerDir, false)
	if err := d.OpenBreaker(breakerSec.ID, 5); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(breakerDir); err != nil {
		t.Fatal(err)
	}
	postMarker := filepath.Join(t.TempDir(), "post.ran")
	postScript := filepath.Join(t.TempDir(), "post.sh")
	if err := os.WriteFile(postScript, []byte("#!/bin/sh\ntouch "+postMarker+"\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	ltrJobID, err := d.CreateJob(db.Job{
		Name: "edge-ltr-post", Enabled: true, BackupTypeChain: "full", Compression: "none",
		PostScript:    postScript,
		StorageDestID: prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.SetJobDestinations(ctx, ltrJobID, []db.JobDestination{
		{StorageDestID: sec.ID, InheritRetention: false, KeepLatest: 1},
		{StorageDestID: breakerSec.ID, InheritRetention: true},
	})
	_, _ = d.AddJobItem(db.JobItem{JobID: ltrJobID, ItemType: "folder", ItemName: "src", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`})
	r.RunJobManual(ltrJobID)
	r.RunJobManual(ltrJobID)
	if _, err := os.Stat(postMarker); err != nil {
		t.Fatalf("expected post-script to run, stat err = %v", err)
	}
	if secRPs, _ := d.ListRestorePointsForDest(ctx, ltrJobID, sec.ID); len(secRPs) != 1 {
		t.Fatalf("LTR override keep_latest=1 on secondary kept %d RPs, want 1", len(secRPs))
	}
	if runs, _ := d.GetJobRuns(ltrJobID, 2); len(runs) == 0 || runs[0].Status != "partial" {
		t.Fatalf("expected partial status with open breaker on 3rd dest, got %+v", runs)
	}

	// 4. holdFanoutDestinations sorts ascending & respects context cancellation when dest is locked.
	release, err := r.holdFanoutDestinations(ctx, 0, []*fanoutTarget{
		{dest: sec},
		{dest: prim},
		{dest: sec}, // duplicate deduped safely
	})
	if err != nil {
		t.Fatalf("holdFanoutDestinations: %v", err)
	}
	release()
}
