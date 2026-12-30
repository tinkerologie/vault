package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/ws"
)

// TestFanoutFlashScopeChangedOnSecondaryForcesFullCapture verifies Fix 1:
// flashScopeChanged is checked across ALL healthy targets, not just earliestTarget.
func TestFanoutFlashScopeChangedOnSecondaryForcesFullCapture(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	now := time.Now().UTC()

	// Primary (earliest) has matching "config" scope; Secondary (newer) has "full" scope.
	primMeta, _ := json.Marshal(map[string]any{
		"item_types": map[string]string{"Unraid Flash": "folder"},
		"flash_items": map[string]flash.Options{
			"Unraid Flash": {Scope: flash.ScopeConfig},
		},
	})
	secMeta, _ := json.Marshal(map[string]any{
		"item_types": map[string]string{"Unraid Flash": "folder"},
		"flash_items": map[string]flash.Options{
			"Unraid Flash": {Scope: flash.ScopeFull},
		},
	})

	tPrim := &fanoutTarget{
		dest: db.StorageDestination{ID: 1, Name: "prim", Type: "local"},
		bt: backupTypeResult{
			BackupType: "incremental",
			ParentRP:   &db.RestorePoint{ID: 10, CreatedAt: now.Add(-2 * time.Hour), Metadata: string(primMeta)},
		},
	}
	tSec := &fanoutTarget{
		dest: db.StorageDestination{ID: 2, Name: "sec", Type: "local"},
		bt: backupTypeResult{
			BackupType: "incremental",
			ParentRP:   &db.RestorePoint{ID: 11, CreatedAt: now.Add(-1 * time.Hour), Metadata: string(secMeta)},
		},
	}

	item := db.JobItem{
		ItemType: "folder",
		ItemName: "Unraid Flash",
		ItemID:   "/boot",
		Settings: `{"path":"/boot","preset":"flash","flash_scope":"config"}`,
	}
	var settings map[string]any
	_ = json.Unmarshal([]byte(item.Settings), &settings)
	bi := engine.BackupItem{Name: item.ItemName, Type: item.ItemType, Settings: map[string]any{}}
	flashRuns := map[string]flash.Options{}

	(&fanoutRun{r: r, job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{tPrim, tSec}, flashRuns: flashRuns}).configureBackupItem(&bi, item, item.ItemID, settings)
	if _, hasChangedSince := bi.Settings["changed_since"]; hasChangedSince {
		t.Fatalf("expected changed_since to be omitted when Secondary flash scope changed, got %v", bi.Settings["changed_since"])
	}
	if !capturedItemIsFull(item.ItemType, bi.Settings) {
		t.Fatalf("expected capturedItemIsFull=true when Secondary flash scope changed")
	}
}

// TestFanoutDedupMissingParentManifestGuardsIncremental verifies Fix 1 and Fix 4:
//   - selectFanoutEarliestParent forces full capture if any healthy Dedup target
//     lacks a valid manifest ID for the item.
//   - deliverStagedItemDedup refuses to write a truncated manifest if changed_since
//     is set and the parent manifest is missing or fails to load.
func TestFanoutDedupMissingParentManifestGuardsIncremental(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	now := time.Now().UTC()
	ctx := context.Background()

	dedupDest := createLocalDestWithMode(t, d, "dedup-guard", filepath.Join(t.TempDir(), "d"), true)
	classicDest := createLocalDestWithMode(t, d, "classic-guard", filepath.Join(t.TempDir(), "c"), false)

	validHex := hex.EncodeToString(bytes.Repeat([]byte{0xab}, 32))
	metaNoManifest, _ := json.Marshal(map[string]any{"item_types": map[string]string{"docs": "folder"}})
	metaWithManifest, _ := json.Marshal(map[string]any{
		"item_types":     map[string]string{"docs": "folder"},
		"item_manifests": map[string]string{"docs": validHex},
	})

	item := db.JobItem{ItemName: "docs", ItemType: "folder"}

	// Case A: Healthy Dedup target has ParentRP without a manifest ID -> needFullCapture=true!
	tClassic := &fanoutTarget{
		dest: classicDest,
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 1, CreatedAt: now.Add(-2 * time.Hour), Metadata: string(metaNoManifest)}},
	}
	tDedupNoManifest := &fanoutTarget{
		dest: dedupDest,
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 2, CreatedAt: now.Add(-1 * time.Hour), Metadata: string(metaNoManifest)}},
	}
	if earliest, needFull := selectFanoutEarliestParent([]*fanoutTarget{tClassic, tDedupNoManifest}, item); !needFull || earliest != nil {
		t.Fatalf("expected needFull=true when Dedup target lacks manifest ID, got earliest=%v needFull=%v", earliest, needFull)
	}
	// Empty healthy slice also returns needFull=true.
	if _, needFull := selectFanoutEarliestParent(nil, item); !needFull {
		t.Fatalf("expected needFull=true for empty healthy list")
	}

	// Case B: Dedup target IS earliest (even with valid manifest ID):
	// configureBackupItem deletes changed_since (full capture), and probeParent returns nil (Fix 4).
	tDedupEarliest := &fanoutTarget{
		dest: dedupDest,
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 3, CreatedAt: now.Add(-3 * time.Hour), Metadata: string(metaWithManifest)}},
	}
	earliest, needFull := selectFanoutEarliestParent([]*fanoutTarget{tClassic, tDedupEarliest}, item)
	if needFull || earliest != tDedupEarliest {
		t.Fatalf("expected tDedupEarliest, got earliest=%v needFull=%v", earliest, needFull)
	}
	bi := engine.BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{tClassic, tDedupEarliest}, globalExcludes: []string{"/cache"}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&bi, item, "/tmp", map[string]any{"path": "/tmp", "exclude_paths": []any{"*.tmp"}})
	if _, hasCS := bi.Settings["changed_since"]; hasCS {
		t.Fatalf("expected changed_since deleted when earliest target is Dedup")
	}
	if !capturedItemIsFull("folder", bi.Settings) {
		t.Fatalf("expected capturedItemIsFull=true when earliest target is Dedup")
	}

	// Case C: deliverStagedItemDedup with changed_since set and missing parent manifest MUST error!
	srcDir := makeTestFolderSource(t, map[string]string{"f.txt": "payload"})
	stageDir := t.TempDir()
	fh := &engine.FolderHandler{}
	if _, err := fh.Backup(ctx, engine.BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": srcDir}, Compression: "none"}, stageDir, func(string, int, string) {}); err != nil {
		t.Fatal(err)
	}

	incEntry := capturedItemEntry{
		engineItem: engine.BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"changed_since": now.Add(-time.Hour).Format(time.RFC3339)}},
		dbItem:     item,
		tmpDir:     stageDir,
	}
	// C1: ParentRP has no manifest ID -> explicit error.
	if _, _, _, _, err := r.deliverStagedItemDedup(ctx, 1, incEntry, tDedupNoManifest, false); err == nil || !strings.Contains(err.Error(), "requires parent manifest") {
		t.Fatalf("expected explicit error when incremental dedup has no parent manifest, got %v", err)
	}
	// C2: ParentRP points to a manifest ID that does not exist in repo -> explicit load error.
	if _, _, _, _, err := r.deliverStagedItemDedup(ctx, 1, incEntry, tDedupEarliest, false); err == nil || !strings.Contains(err.Error(), "load parent manifest") {
		t.Fatalf("expected explicit load error when parent manifest is missing from repo, got %v", err)
	}
	// C3: Adapter error (bad dest type) returns adapter error.
	badDestTarget := &fanoutTarget{dest: db.StorageDestination{ID: 99, Name: "bad", Type: "unknown-driver", Config: "{}"}}
	if _, _, _, _, err := r.deliverStagedItemDedup(ctx, 1, incEntry, badDestTarget, false); err == nil || !strings.Contains(err.Error(), "adapter:") {
		t.Fatalf("expected adapter error, got %v", err)
	}
	// C4: Corrupt staging dir triggers chunk staged item error.
	fullEntryBadStage := capturedItemEntry{
		engineItem: engine.BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{}},
		dbItem:     item,
		tmpDir:     t.TempDir(), // no data.tar
	}
	if _, _, _, _, err := r.deliverStagedItemDedup(ctx, 1, fullEntryBadStage, tDedupNoManifest, false); err == nil || !strings.Contains(err.Error(), "chunk staged item") {
		t.Fatalf("expected chunk staged item error, got %v", err)
	}
}

// TestFanoutVMAndZFSDivergedAndSharedChains verifies Fix 2:
//   - VM & ZFS allow incremental only when ALL healthy targets share the EXACT
//     same non-empty parent_checkpoint / parent_snapshot.
//   - Diverged (or missing) checkpoints/snapshots force needFullCapture=true and
//     record RestorePoints with BackupType="full" and ParentRestorePointID=0.
func TestFanoutVMAndZFSDivergedAndSharedChains(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	now := time.Now().UTC()
	ctx := context.Background()

	metaVM := func(cp string) string {
		m := map[string]any{"item_types": map[string]string{"win11": "vm"}}
		if cp != "" {
			m["vm_checkpoints"] = map[string]string{"win11": cp}
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	metaZFS := func(snap string) string {
		m := map[string]any{"item_types": map[string]string{"tank/data": "zfs"}}
		if snap != "" {
			m["zfs_snapshots"] = map[string]string{"tank/data": snap}
		}
		b, _ := json.Marshal(m)
		return string(b)
	}

	vmItem := db.JobItem{ItemType: "vm", ItemName: "win11", ItemID: "vm-uuid-1", Settings: `{}`}
	zfsItem := db.JobItem{ItemType: "zfs", ItemName: "tank/data", ItemID: "tank/data", Settings: `{"dataset":"tank/data"}`}

	// 1. VM shared checkpoint -> incremental with parent_checkpoint.
	t1 := &fanoutTarget{dest: db.StorageDestination{ID: 1}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 1, CreatedAt: now.Add(-2 * time.Hour), Metadata: metaVM("cp-100")}}}
	t2 := &fanoutTarget{dest: db.StorageDestination{ID: 2}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 2, CreatedAt: now.Add(-1 * time.Hour), Metadata: metaVM("cp-100")}}}
	biVM := engine.BackupItem{Name: "win11", Type: "vm", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1, VMMode: "snapshot"}, runID: 1, healthy: []*fanoutTarget{t1, t2}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&biVM, vmItem, "vm-uuid-1", map[string]any{})
	if biVM.Settings["backup_type"] != "incremental" || biVM.Settings["parent_checkpoint"] != "cp-100" {
		t.Fatalf("VM shared checkpoint settings = %+v", biVM.Settings)
	}
	if capturedItemIsFull("vm", biVM.Settings) {
		t.Fatalf("expected capturedItemIsFull=false for shared VM incremental")
	}

	// 2. VM diverged checkpoint -> forced full, no parent_checkpoint!
	t2Diverged := &fanoutTarget{dest: db.StorageDestination{ID: 2}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 2, CreatedAt: now.Add(-1 * time.Hour), Metadata: metaVM("cp-200")}}}
	biVMDiv := engine.BackupItem{Name: "win11", Type: "vm", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1, VMMode: "snapshot"}, runID: 1, healthy: []*fanoutTarget{t1, t2Diverged}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&biVMDiv, vmItem, "vm-uuid-1", map[string]any{})
	if biVMDiv.Settings["backup_type"] != "full" || biVMDiv.Settings["parent_checkpoint"] != nil {
		t.Fatalf("VM diverged checkpoint must force full, got %+v", biVMDiv.Settings)
	}
	if !capturedItemIsFull("vm", biVMDiv.Settings) {
		t.Fatalf("expected capturedItemIsFull=true for diverged VM")
	}

	// 3. ZFS shared snapshot -> incremental with parent_snapshot.
	z1 := &fanoutTarget{dest: db.StorageDestination{ID: 1}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 3, CreatedAt: now.Add(-2 * time.Hour), Metadata: metaZFS("tank/data@vault-1")}}}
	z2 := &fanoutTarget{dest: db.StorageDestination{ID: 2}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 4, CreatedAt: now.Add(-1 * time.Hour), Metadata: metaZFS("tank/data@vault-1")}}}
	biZFS := engine.BackupItem{Name: "tank/data", Type: "zfs", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{z1, z2}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&biZFS, zfsItem, "tank/data", map[string]any{"dataset": "tank/data"})
	if biZFS.Settings["backup_type"] != "incremental" || biZFS.Settings["parent_snapshot"] != "tank/data@vault-1" {
		t.Fatalf("ZFS shared snapshot settings = %+v", biZFS.Settings)
	}

	// 4. ZFS diverged / missing snapshot -> forced full, no parent_snapshot!
	z2Missing := &fanoutTarget{dest: db.StorageDestination{ID: 2}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 4, CreatedAt: now.Add(-1 * time.Hour), Metadata: metaZFS("")}}}
	biZFSDiv := engine.BackupItem{Name: "tank/data", Type: "zfs", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{z1, z2Missing}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&biZFSDiv, zfsItem, "tank/data", map[string]any{"dataset": "tank/data"})
	if biZFSDiv.Settings["backup_type"] != "full" || biZFSDiv.Settings["parent_snapshot"] != nil {
		t.Fatalf("ZFS missing snapshot must force full, got %+v", biZFSDiv.Settings)
	}
	// Direct sharedFanoutParentToken nil ParentRP guard.
	if _, ok := sharedFanoutParentToken([]*fanoutTarget{{bt: backupTypeResult{ParentRP: nil}}}, func(db.RestorePoint) string { return "x" }); ok {
		t.Fatalf("expected false when ParentRP is nil")
	}

	// 5. deliverCapturedItemsToDest with all fullCapture items records BackupType="full", ParentRestorePointID=0
	// AND persists vm_checkpoints, zfs_snapshots, and flash metadata!
	dest := createLocalDestWithMode(t, d, "vm-zfs-dest", filepath.Join(t.TempDir(), "vz"), false)
	jobID, err := d.CreateJob(db.Job{Name: "vm-zfs-job", Enabled: true, BackupTypeChain: "incremental", Compression: "none", StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := d.GetJob(jobID)
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "incremental"})
	if err != nil {
		t.Fatal(err)
	}
	oldParentID, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: dest.ID, BackupType: "full", StoragePath: "vm-zfs-job/old"})
	if err != nil {
		t.Fatal(err)
	}
	oldParent, _ := d.GetRestorePoint(oldParentID)

	vmStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(vmStage, "disk.qcow2"), []byte("vm-bytes"), 0o600)
	zfsStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(zfsStage, "stream.zfs"), []byte("zfs-bytes"), 0o600)
	flashStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(flashStage, "data.tar"), []byte("flash-bytes"), 0o600)

	target := &fanoutTarget{
		dest:      dest,
		role:      db.JobRunDestRolePrimary,
		basePath:  "vm-zfs-job/2026-12-10_010000",
		startedAt: now,
		bt:        backupTypeResult{BackupType: "incremental", ParentRP: &oldParent},
	}
	captured := []capturedItemEntry{
		{
			engineItem:  engine.BackupItem{Name: "win11", Type: "vm", Settings: map[string]any{"backup_type": "full"}},
			dbItem:      vmItem,
			tmpDir:      vmStage,
			result:      &engine.BackupResult{ItemName: "win11", Success: true, Files: []engine.BackupFile{{Name: "disk.qcow2", Size: 8}}, Meta: map[string]any{"vm_checkpoint": "cp-new"}},
			fullCapture: true,
		},
		{
			engineItem:  engine.BackupItem{Name: "tank/data", Type: "zfs", Settings: map[string]any{"backup_type": "full", "dataset": "tank/data"}},
			dbItem:      zfsItem,
			tmpDir:      zfsStage,
			result:      &engine.BackupResult{ItemName: "tank/data", Success: true, Files: []engine.BackupFile{{Name: "stream.zfs", Size: 9}}, Meta: map[string]any{"zfs_snapshot": "tank/data@vault-2"}},
			fullCapture: true,
		},
		{
			engineItem:  engine.BackupItem{Name: "Unraid Flash", Type: "folder", Settings: map[string]any{}},
			dbItem:      db.JobItem{ItemName: "Unraid Flash", ItemType: "folder"},
			tmpDir:      flashStage,
			result:      &engine.BackupResult{ItemName: "Unraid Flash", Success: true, Files: []engine.BackupFile{{Name: "data.tar", Size: 11}}},
			fullCapture: true,
		},
	}
	r.deliverCapturedItemsToDest(ctx, job, nil, runID, "2026-12-10_010000", "", map[string]flash.Options{"Unraid Flash": {Scope: flash.ScopeConfig}}, captured, 0, 0, 0, target, 1)

	if target.status != "completed" || target.restorePointID == 0 {
		t.Fatalf("target delivery = status=%q rpID=%d err=%q", target.status, target.restorePointID, target.errMsg)
	}
	rp, err := d.GetRestorePoint(target.restorePointID)
	if err != nil {
		t.Fatal(err)
	}
	if rp.BackupType != "full" || rp.ParentRestorePointID != 0 {
		t.Fatalf("forced full capture RP = type=%q parent=%d, want full and parent=0", rp.BackupType, rp.ParentRestorePointID)
	}
	if rp.LocalVMCheckpoints()["win11"] != "cp-new" {
		t.Fatalf("expected vm_checkpoint=cp-new in metadata, got %s", rp.Metadata)
	}
	if rp.LocalZFSSnapshots()["tank/data"] != "tank/data@vault-2" {
		t.Fatalf("expected zfs_snapshot=tank/data@vault-2 in metadata, got %s", rp.Metadata)
	}
	if !strings.Contains(rp.Metadata, "flash_items") {
		t.Fatalf("expected flash metadata in RP metadata, got %s", rp.Metadata)
	}
}

// TestFanoutWorkerPanicRecoveryAndSecretRedaction verifies Fix 3 and Fix 5.
func TestFanoutWorkerPanicRecoveryAndSecretRedaction(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	dest := createLocalDestWithMode(t, d, "panic-dest", filepath.Join(t.TempDir(), "p"), false)
	jobID, _ := d.CreateJob(db.Job{Name: "panic-job", Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID})
	runID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})

	target := &fanoutTarget{
		dest:      dest,
		role:      db.JobRunDestRoleSecondary,
		status:    "running",
		startedAt: time.Now().UTC(),
	}
	r.recoverFanoutWorkerPanic(jobID, runID, target, "boom s3://admin:TopSecretPass@bucket.example.com/private/key?token=xyz")

	if target.status != "failed" {
		t.Fatalf("status after panic = %q, want failed", target.status)
	}
	if strings.Contains(target.errMsg, "TopSecretPass") || strings.Contains(target.errMsg, "token=xyz") {
		t.Fatalf("panic error leaked secret: %q", target.errMsg)
	}
	if !strings.Contains(target.errMsg, "panic during delivery") {
		t.Fatalf("unexpected panic errMsg: %q", target.errMsg)
	}
	rows, err := d.ListJobRunDestinations(runID)
	if err != nil || len(rows) != 1 || rows[0].Status != "failed" {
		t.Fatalf("persisted run destination after panic = %+v, %v", rows, err)
	}
	if strings.Contains(rows[0].Error, "TopSecretPass") {
		t.Fatalf("persisted DB error leaked secret: %q", rows[0].Error)
	}

	// Secret redaction in recordAllDestinationsUnavailable & failAllHealthyTargets.
	r.recordAllDestinationsUnavailable(
		db.Job{ID: jobID, Name: "panic-job", StorageDestID: dest.ID, BackupTypeChain: "full"},
		[]fanoutTarget{{
			dest:         dest,
			role:         db.JobRunDestRolePrimary,
			preflightErr: errors.New("dial https://user:MyS3cr3t@nas.local/share/dir: connection refused"),
		}},
		runOptions{manual: true},
		true,
	)
	runs, _ := d.GetJobRuns(jobID, 5)
	if len(runs) == 0 || strings.Contains(runs[0].Log, "MyS3cr3t") {
		t.Fatalf("recordAllDestinationsUnavailable leaked secret in run log: %+v", runs)
	}
	if len(runs[0].Destinations) == 0 || strings.Contains(runs[0].Destinations[0].Error, "MyS3cr3t") {
		t.Fatalf("recordAllDestinationsUnavailable leaked secret in dest row: %+v", runs[0].Destinations)
	}
}

// TestFanoutSummarizeOutcomeAndPartialItemsFailed verifies Fix 11 and all
// summarizeFanoutOutcome branches (completed, partial, failed, cancelled, zero-items).
func TestFanoutSummarizeOutcomeAndPartialItemsFailed(t *testing.T) {
	// Fix 11: partial delivery fails 1 item while capture had 0 failures -> ItemsFailed=1.
	partialTargets := []fanoutTarget{
		{dest: db.StorageDestination{ID: 1, Name: "p"}, role: db.JobRunDestRolePrimary, status: "completed", itemsDone: 2, sizeBytes: 100},
		{dest: db.StorageDestination{ID: 2, Name: "s"}, role: db.JobRunDestRoleSecondary, status: "partial", itemsDone: 1, itemsFailed: 1, sizeBytes: 50},
	}
	out := summarizeFanoutOutcome(partialTargets, 2, 2, 2, 0, 0, 0, false, false, nil)
	if out.status != "partial" || out.itemsFailed != 1 || out.itemsDone != 2 {
		t.Fatalf("partial target outcome = %+v, want status=partial itemsFailed=1 itemsDone=2", out)
	}

	// All destinations failed after capture -> itemsDone=0, itemsFailed=itemsToBackUp.
	allFailed := []fanoutTarget{
		{dest: db.StorageDestination{ID: 1, Name: "p"}, role: db.JobRunDestRolePrimary, status: "failed", itemsFailed: 2},
	}
	outFail := summarizeFanoutOutcome(allFailed, 2, 2, 2, 0, 0, 0, false, false, nil)
	if outFail.status != "failed" || outFail.itemsDone != 0 || outFail.itemsFailed != 2 {
		t.Fatalf("all-failed outcome = %+v", outFail)
	}

	// User cancelled vs stall watchdog cancelled.
	outUserCancel := summarizeFanoutOutcome(allFailed, 1, 1, 0, 0, 0, 0, true, true, nil)
	if outUserCancel.status != "cancelled" || !strings.Contains(outUserCancel.runLog, "by user") {
		t.Fatalf("user cancel outcome = %+v", outUserCancel)
	}
	outStallCancel := summarizeFanoutOutcome(allFailed, 1, 1, 0, 0, 0, 0, true, false, nil)
	if outStallCancel.status != "cancelled" || !strings.Contains(outStallCancel.runLog, "stall watchdog") {
		t.Fatalf("stall cancel outcome = %+v", outStallCancel)
	}

	// Zero items processed (coordinate-only vs configured items).
	zeroTargets := []fanoutTarget{
		{dest: db.StorageDestination{ID: 1, Name: "p"}, role: db.JobRunDestRolePrimary, status: "completed", itemsDone: 0},
	}
	outCoordOnly := summarizeFanoutOutcome(zeroTargets, 2, 0, 0, 0, 0, 0, false, false, nil)
	if outCoordOnly.status != "failed" || !outCoordOnly.zeroItemsProcessed || !strings.Contains(outCoordOnly.runLog, "Coordinate stop/start only") {
		t.Fatalf("coordinate-only zero-items outcome = %+v", outCoordOnly)
	}
	outZeroConfigured := summarizeFanoutOutcome(zeroTargets, 2, 2, 0, 0, 0, 0, false, false, nil)
	if outZeroConfigured.status != "failed" || !outZeroConfigured.zeroItemsProcessed || !strings.Contains(outZeroConfigured.runLog, "despite 2 item(s)") {
		t.Fatalf("configured zero-items outcome = %+v", outZeroConfigured)
	}

	// capturedItemIsFull default branch for unknown itemType.
	if !capturedItemIsFull("custom", map[string]any{}) {
		t.Fatalf("expected capturedItemIsFull=true for non-diff itemType")
	}
}

// TestImportBackupsScopedByStorageDestID verifies Fix 8:
// importing matching <job>/<timestamp> manifests from Primary and Secondary
// destinations creates two distinct Restore Points without falsely skipping
// the second destination as a duplicate, while re-importing the same destination
// skips duplicates cleanly.
func TestImportBackupsScopedByStorageDestID(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	primDir := filepath.Join(t.TempDir(), "p")
	secDir := filepath.Join(t.TempDir(), "s")
	prim := createLocalDestWithMode(t, d, "imp-prim", primDir, false)
	sec := createLocalDestWithMode(t, d, "imp-sec", secDir, false)

	manifestData, _ := json.Marshal(map[string]any{
		"job_name":    "shared-job",
		"backup_type": "full",
		"run_id":      1,
		"timestamp":   "2026-12-10_020000",
		"items_done":  1,
		"size_bytes":  1024,
		"items":       []map[string]any{{"name": "docs", "type": "folder", "id": "/data"}},
	})
	for _, dir := range []string{primDir, secDir} {
		rpDir := filepath.Join(dir, "shared-job", "2026-12-10_020000")
		if err := os.MkdirAll(rpDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rpDir, "manifest.json"), manifestData, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	backupEntry := map[string]any{
		"job_name":     "shared-job",
		"storage_path": "shared-job/2026-12-10_020000",
		"backup_type":  "full",
		"timestamp":    "2026-12-10_020000",
		"items_done":   float64(1),
		"size_bytes":   float64(1024),
		"items":        []any{map[string]any{"name": "docs", "type": "folder", "id": "/data"}},
	}

	n1, err := importCount(r, prim.ID, []map[string]any{backupEntry})
	if err != nil || n1 != 1 {
		t.Fatalf("ImportBackups(prim) = %d, %v; want 1", n1, err)
	}
	jobs, _ := d.ListJobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	// Attach sec as a Secondary Destination of shared-job, then import the matching path from Secondary.
	if err := d.SetJobDestinations(ctx, jobs[0].ID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	// Importing the same storage_path from Secondary MUST succeed!
	n2, err := importCount(r, sec.ID, []map[string]any{backupEntry})
	if err != nil || n2 != 1 {
		t.Fatalf("ImportBackups(sec) = %d, %v; want 1", n2, err)
	}
	// Re-importing from Secondary MUST skip duplicate!
	n3, err := importCount(r, sec.ID, []map[string]any{backupEntry})
	if err != nil || n3 != 0 {
		t.Fatalf("ImportBackups(sec duplicate) = %d, %v; want 0", n3, err)
	}

	primRPs, _ := d.ListRestorePointsForDest(ctx, jobs[0].ID, prim.ID)
	secRPs, _ := d.ListRestorePointsForDest(ctx, jobs[0].ID, sec.ID)
	if len(primRPs) != 1 || len(secRPs) != 1 {
		t.Fatalf("expected 1 RP per destination, got prim=%d sec=%d", len(primRPs), len(secRPs))
	}
}

// TestFanoutContainerPerContainerStopFailCaptureFailAndHealthRecovery exercises
// per_container groups orchestration, coordinate-only containers, stop failure,
// capture failure, health recovery, post-script failure, and CleanupJobStorage
// across Primary and Secondary destinations.
func TestFanoutContainerPerContainerStopFailCaptureFailAndHealthRecovery(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	prim := createLocalDestWithMode(t, d, "pc-prim", filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "pc-sec", filepath.Join(t.TempDir(), "s"), false)
	// Mark Primary health as failed in the past so MarkHealthRecoveredByBackup runs on success.
	_ = d.UpdateStorageDestinationHealth(prim.ID, "failed", "transient blip")
	_, _ = d.Exec(`UPDATE storage_destinations SET last_health_check_at = datetime('now', '-5 minutes') WHERE id = ?`, prim.ID)

	// Failing post-script with stdout output.
	failPost := filepath.Join(t.TempDir(), "fail_post.sh")
	_ = os.WriteFile(failPost, []byte("#!/bin/sh\necho post-output\nexit 1\n"), 0o750)

	// Custom container controller: "stopfail" fails Stop, "restartfail" fails Start, "good" succeeds.
	ctl := &selectiveFanoutContainerCtl{
		failStop:  map[string]error{"stopfail": errors.New("docker stop timeout"), "coordfail": errors.New("coord stop err")},
		failStart: map[string]error{"restartfail": errors.New("docker start failed")},
	}
	backupH := &selectiveFanoutContainerBackupHandler{
		failBackup: map[string]error{"stagefail": errors.New("tar read error")},
	}
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r.containerControl = func() (containerController, error) { return ctl, nil }
	r.containerBackupHandler = func() (engine.Handler, error) { return backupH, nil }
	r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}

	jobID, err := d.CreateJob(db.Job{
		Name:            "per-container-fanout",
		Enabled:         true,
		BackupTypeChain: "full",
		ContainerMode:   "per_container",
		Compression:     "none",
		VerifyBackup:    false,
		PostScript:      failPost,
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	for _, it := range []db.JobItem{
		{JobID: jobID, ItemType: "container", ItemName: "good", ItemID: "cid-good", Settings: `{}`},
		{JobID: jobID, ItemType: "container", ItemName: "stopfail", ItemID: "cid-sf", Settings: `{}`},
		{JobID: jobID, ItemType: "container", ItemName: "stagefail", ItemID: "cid-stf", Settings: `{}`},
		{JobID: jobID, ItemType: "container", ItemName: "restartfail", ItemID: "cid-rf", Settings: `{}`},
		{JobID: jobID, ItemType: "container", ItemName: "coordfail", ItemID: "cid-cf", Settings: `{"coordinate_only":true,"container_group":"db"}`},
	} {
		if _, err := d.AddJobItem(it); err != nil {
			t.Fatal(err)
		}
	}

	r.RunJobManual(jobID)

	runs, err := d.GetJobRuns(jobID, 2)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetJobRuns = %+v, %v", runs, err)
	}
	if runs[0].Status != "partial" {
		t.Fatalf("expected partial status with mixed container failures, got %q", runs[0].Status)
	}
	primAfter, _ := d.GetStorageDestination(prim.ID)
	if primAfter.LastHealthCheckStatus != "ok" {
		t.Fatalf("expected Primary health recovered to ok, got %q", primAfter.LastHealthCheckStatus)
	}

	// CleanupJobStorage deletes files across BOTH Primary and Secondary destinations!
	if err := r.CleanupJobStorage(jobID); err != nil {
		t.Fatalf("CleanupJobStorage multi-dest: %v", err)
	}

	// CleanupJobStorage refuses read-only legacy destination.
	roID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "ro-legacy", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`, ReadOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	roJobID, _ := d.CreateJob(db.Job{Name: "ro-job", Enabled: false, BackupTypeChain: "full", StorageDestID: roID})
	if err := r.CleanupJobStorage(roJobID); !errors.Is(err, ErrCleanupRefused) {
		t.Fatalf("expected ErrCleanupRefused for read-only destination, got %v", err)
	}

	// All items stale -> filterStaleItems exits cleanly with failed run.
	staleJobID, _ := d.CreateJob(db.Job{Name: "all-stale", Enabled: true, BackupTypeChain: "full", Compression: "none", StorageDestID: prim.ID})
	_ = d.SetJobDestinations(ctx, staleJobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: staleJobID, ItemType: "folder", ItemName: "missing", ItemID: "/nonexistent/path/xyz", Settings: `{"path":"/nonexistent/path/xyz"}`})
	r.RunJob(staleJobID)
	if staleRuns, _ := d.GetJobRuns(staleJobID, 2); len(staleRuns) != 1 || staleRuns[0].Status != "failed" {
		t.Fatalf("all-stale run = %+v, want status=failed", staleRuns)
	}

	// All items fail capture in Phase 1 -> healthy targets finalized as failed and auto-retry scheduled on non-manual run!
	allFailJobID, _ := d.CreateJob(db.Job{Name: "all-capture-fail", Enabled: true, BackupTypeChain: "full", ContainerMode: "stop_all", Compression: "none", StorageDestID: prim.ID})
	_ = d.SetJobDestinations(ctx, allFailJobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: allFailJobID, ItemType: "container", ItemName: "stagefail", ItemID: "cid-stf", Settings: `{}`})
	r.RunJob(allFailJobID)
	failRuns, _ := d.GetJobRuns(allFailJobID, 2)
	if len(failRuns) != 1 || failRuns[0].Status != "failed" || failRuns[0].RetryNextAt == nil {
		t.Fatalf("all-capture-fail run = %+v, want status=failed with RetryNextAt", failRuns)
	}

	// prepareFanoutTargets with missing Primary and missing Secondary destination IDs.
	missingTargets := r.prepareFanoutTargets(context.Background(), db.Job{
		ID:            999,
		StorageDestID: 88881,
		SecondaryDestinations: []db.JobDestination{
			{StorageDestID: 88882, StorageDestName: ""},
		},
	}, nil)
	if len(missingTargets) != 2 || missingTargets[0].healthy() || missingTargets[1].healthy() {
		t.Fatalf("expected both missing targets unhealthy: %+v", missingTargets)
	}

	// holdFanoutDestinations respects context cancellation when an exclusive lock is held.
	releaseExcl, ok := maintlock.TryExclusiveDestination(d, prim.ID)
	if !ok {
		t.Fatal("TryExclusiveDestination failed")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.holdFanoutDestinations(cancelCtx, 0, []*fanoutTarget{{dest: db.StorageDestination{ID: 0}}, {dest: prim}}); err == nil {
		t.Fatalf("expected holdFanoutDestinations to fail on cancelled ctx with held exclusive lock")
	}
	releaseExcl()

	// deliverCapturedItemsToDest error paths: cancelled ctx, delivery failure on one item (partial),
	// and plugin item with exclusions in configureBackupItem.
	partTarget := &fanoutTarget{
		dest:      db.StorageDestination{ID: 777, Name: "bad-upload", Type: "unknown-driver", Config: "{}"},
		role:      db.JobRunDestRoleSecondary,
		basePath:  "x/y",
		startedAt: time.Now().UTC(),
	}
	okStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(okStage, "a.txt"), []byte("hi"), 0o600)
	r.deliverCapturedItemsToDest(ctx, db.Job{ID: jobID, Name: "x"}, nil, runs[0].ID, "2026-12-10_000000", "", nil, []capturedItemEntry{
		{engineItem: engine.BackupItem{Name: "a", Type: "folder"}, dbItem: db.JobItem{ItemName: "a", ItemType: "folder"}, tmpDir: okStage, result: &engine.BackupResult{}},
	}, 0, 0, 0, partTarget, 1)
	if partTarget.status != "failed" || partTarget.itemsFailed != 1 {
		t.Fatalf("expected failed delivery target, got status=%q itemsFailed=%d", partTarget.status, partTarget.itemsFailed)
	}

	cancelTarget := &fanoutTarget{dest: prim, role: db.JobRunDestRolePrimary, startedAt: time.Now().UTC()}
	r.deliverCapturedItemsToDest(cancelCtx, db.Job{ID: jobID, Name: "x"}, nil, runs[0].ID, "2026-12-10_000000", "", nil, []capturedItemEntry{
		{engineItem: engine.BackupItem{Name: "a", Type: "folder"}, dbItem: db.JobItem{ItemName: "a", ItemType: "folder"}, tmpDir: okStage},
	}, 0, 0, 0, cancelTarget, 1)
	if cancelTarget.status != "cancelled" {
		t.Fatalf("expected cancelled delivery target, got %q", cancelTarget.status)
	}

	plugBI := engine.BackupItem{Name: "myplug", Type: "plugin", Settings: map[string]any{}}
	(&fanoutRun{r: r, job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{{dest: prim, bt: backupTypeResult{BackupType: "full"}}}, globalExcludes: []string{"/tmp"}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&plugBI, db.JobItem{ItemName: "myplug", ItemType: "plugin"}, "myplug", map[string]any{"exclude_paths": []any{"*.log"}})
	if plugBI.Settings["exclude_paths"] == nil {
		t.Fatalf("expected plugin exclude_paths merged")
	}
}

type selectiveFanoutContainerCtl struct {
	failStop  map[string]error
	failStart map[string]error
}

func (c *selectiveFanoutContainerCtl) StopContainersInOrder(_ context.Context, targets []engine.ContainerStopTarget) engine.BatchStopResult {
	var res engine.BatchStopResult
	for _, t := range targets {
		if err, ok := c.failStop[t.Name]; ok {
			if res.Failed == nil {
				res.Failed = map[string]error{}
			}
			res.Failed[t.Name] = err
			continue
		}
		res.Stopped = append(res.Stopped, t)
	}
	return res
}

func (c *selectiveFanoutContainerCtl) StartContainer(_ context.Context, id string) error {
	for name, err := range c.failStart {
		if strings.Contains(id, name) || id == "cid-rf" && name == "restartfail" {
			return err
		}
	}
	return nil
}

func (c *selectiveFanoutContainerCtl) Close() error { return nil }

type selectiveFanoutContainerBackupHandler struct {
	failBackup map[string]error
}

func (h *selectiveFanoutContainerBackupHandler) Backup(_ context.Context, item engine.BackupItem, destDir string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	if err, ok := h.failBackup[item.Name]; ok {
		return nil, err
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return nil, err
	}
	_ = os.WriteFile(filepath.Join(destDir, "config.json"), []byte(`{"Name":"/`+item.Name+`"}`), 0o600)
	_ = os.WriteFile(filepath.Join(destDir, "volumes.json"), []byte(`[]`), 0o600)
	return &engine.BackupResult{
		ItemName: item.Name,
		Success:  true,
		Files:    []engine.BackupFile{{Name: "config.json", Size: 20}},
		Meta:     map[string]any{engine.MetaSkippedFiles: []string{"/var/run/sock"}},
	}, nil
}

func (h *selectiveFanoutContainerBackupHandler) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}

func (h *selectiveFanoutContainerBackupHandler) ListItems() ([]engine.BackupItem, error) {
	return nil, nil
}

// TestFanoutBuildProbeItemDedupVsClassic verifies Fix 4:
// buildFanoutProbeItem omits changed_since whenever the earliest healthy target
// is Deduplicated (because Phase 1 degrades to full capture), sets changed_since
// when earliest is Classic, and resolves updated container IDs.
func TestFanoutBuildProbeItemDedupVsClassic(t *testing.T) {
	now := time.Now().UTC()
	validHex := hex.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	metaClassic, _ := json.Marshal(map[string]any{"item_types": map[string]string{"app": "container"}})
	metaDedup, _ := json.Marshal(map[string]any{
		"item_types":     map[string]string{"app": "container"},
		"item_manifests": map[string]string{"app": validHex},
	})
	item := db.JobItem{ItemName: "app", ItemType: "container", ItemID: "old-cid", Settings: `{}`}
	job := db.Job{ID: 1}

	tClassic := &fanoutTarget{
		dest: db.StorageDestination{ID: 1, Name: "classic", DedupEnabled: false},
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 10, CreatedAt: now.Add(-1 * time.Hour), Metadata: string(metaClassic)}},
	}
	tDedupEarlier := &fanoutTarget{
		dest: db.StorageDestination{ID: 2, Name: "dedup", DedupEnabled: true},
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 11, CreatedAt: now.Add(-2 * time.Hour), Metadata: string(metaDedup)}},
	}
	tDedupLater := &fanoutTarget{
		dest: db.StorageDestination{ID: 3, Name: "dedup2", DedupEnabled: true},
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 12, CreatedAt: now.Add(-30 * time.Minute), Metadata: string(metaDedup)}},
	}

	// Earliest is Dedup -> changed_since MUST be omitted; resolved ID applied.
	biDedup := buildFanoutProbeItem(job, item, []*fanoutTarget{tClassic, tDedupEarlier}, map[string]string{"app": "new-cid"}, nil, "/appdata", false)
	if biDedup.Settings["id"] != "new-cid" {
		t.Fatalf("expected resolved container ID new-cid, got %v", biDedup.Settings["id"])
	}
	if _, hasCS := biDedup.Settings["changed_since"]; hasCS {
		t.Fatalf("expected changed_since omitted when earliest target is Dedup, got %v", biDedup.Settings["changed_since"])
	}

	// Earliest is Classic (and Dedup target has valid manifest) -> changed_since MUST be set.
	biClassic := buildFanoutProbeItem(job, item, []*fanoutTarget{tClassic, tDedupLater}, nil, nil, "/appdata", false)
	if biClassic.Settings["changed_since"] != tClassic.bt.ParentRP.CreatedAt.Add(-flashClockStep).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("expected changed_since from earliest classic target, got %v", biClassic.Settings["changed_since"])
	}
	if biClassic.Settings[engine.SettingStreamedCapture] != false {
		t.Errorf("a classic capture is marked as streamed: %v", biClassic.Settings)
	}
}

// The probe decides whether a Container Group stops, so it must expect a full
// capture whenever the capture will not stream: also when a Deduplicated
// Destination is only the last healthy one of several (#1019).
func TestFanoutProbeItemMatchesStreaming(t *testing.T) {
	meta, _ := json.Marshal(map[string]any{
		"item_types":     map[string]string{"app": "container"},
		"item_manifests": map[string]string{"app": hex.EncodeToString(bytes.Repeat([]byte{0x11}, 32))},
	})
	healthy := []*fanoutTarget{{
		dest: db.StorageDestination{ID: 1, Name: "dedup", Type: "local", DedupEnabled: true},
		bt:   backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 11, CreatedAt: time.Now(), Metadata: string(meta)}},
	}}
	item := db.JobItem{ItemName: "app", ItemType: "container", ItemID: "cid", Settings: `{}`}
	for name, tc := range map[string]struct {
		job  db.Job
		want bool
	}{
		"only destination":        {db.Job{ID: 1}, true},
		"other destinations down": {db.Job{ID: 1, SecondaryDestinations: []db.JobDestination{{StorageDestID: 2}}}, false},
	} {
		bi := buildFanoutProbeItem(tc.job, item, healthy, nil, nil, "/appdata", false)
		if _, got := bi.Settings["changed_since"]; got != tc.want {
			t.Errorf("%s: changed_since set = %v, want %v", name, got, tc.want)
		}
		if got, _ := bi.Settings[engine.SettingStreamedCapture].(bool); got != tc.want {
			t.Errorf("%s: streamed = %v, want %v", name, got, tc.want)
		}
	}
}

type hookContainerBackupHandler struct {
	onBackup func(ctx context.Context, item engine.BackupItem, destDir string) (*engine.BackupResult, error)
}

func (h *hookContainerBackupHandler) Backup(ctx context.Context, item engine.BackupItem, destDir string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	return h.onBackup(ctx, item, destDir)
}
func (h *hookContainerBackupHandler) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}
func (h *hookContainerBackupHandler) ListItems() ([]engine.BackupItem, error) { return nil, nil }

// TestFanoutStopAllFailuresPanicAndCancellation exercises stop_all stop/restart/coord
// failures, container group restart failures, main goroutine panic recovery, and
// user cancellation during Phase 1 capture.
func TestFanoutStopAllFailuresPanicAndCancellation(t *testing.T) {
	ctx := context.Background()

	// 1. stop_all with schedule, adaptive enabled, auto_include, invalid item JSON,
	//    coordinate-only stop failure, regular container stop failure, and restart failure.
	r1, d1, _ := setupTestRunner(t)
	prim1 := createLocalDestWithMode(t, d1, "sa-prim", filepath.Join(t.TempDir(), "p"), false)
	sec1 := createLocalDestWithMode(t, d1, "sa-sec", filepath.Join(t.TempDir(), "s"), false)
	ctl1 := &selectiveFanoutContainerCtl{
		failStop:  map[string]error{"c-stopfail": errors.New("stop err"), "c-coordfail": errors.New("coord stop err")},
		failStart: map[string]error{"c-restartfail": errors.New("start err")},
	}
	r1.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r1.containerControl = func() (containerController, error) { return ctl1, nil }
	r1.containerBackupHandler = func() (engine.Handler, error) { return &selectiveFanoutContainerBackupHandler{}, nil }
	r1.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	job1ID, err := d1.CreateJob(db.Job{
		Name:                  "stop-all-edges",
		Enabled:               true,
		Schedule:              "0 3 * * *",
		BackupTypeChain:       "full",
		ContainerMode:         "stop_all",
		Compression:           "none",
		AdaptiveEnabled:       true,
		AutoIncludeContainers: true,
		StorageDestID:         prim1.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d1.SetJobDestinations(ctx, job1ID, []db.JobDestination{{StorageDestID: sec1.ID, InheritRetention: true}})
	for _, it := range []db.JobItem{
		{JobID: job1ID, ItemType: "container", ItemName: "c-stopfail", ItemID: "cid-sf", Settings: `{}`},
		{JobID: job1ID, ItemType: "container", ItemName: "c-coordfail", ItemID: "cid-cf", Settings: `{"coordinate_only":true,"container_group":"db"}`},
		{JobID: job1ID, ItemType: "container", ItemName: "c-restartfail", ItemID: "cid-restartfail", Settings: `{bad-json`},
	} {
		_, _ = d1.AddJobItem(it)
	}
	r1.RunJob(job1ID)
	if runs, _ := d1.GetJobRuns(job1ID, 2); len(runs) != 1 || runs[0].Status != "partial" {
		t.Fatalf("stop_all edge run = %+v, want partial", runs)
	}

	// 2. per_container with a Container Group so groups.outcomes & groups.restartFailures fire!
	jobGrpID, _ := d1.CreateJob(db.Job{
		Name: "group-edges", Enabled: true, BackupTypeChain: "full", ContainerMode: "one_by_one", Compression: "none", StorageDestID: prim1.ID,
	})
	_ = d1.SetJobDestinations(ctx, jobGrpID, []db.JobDestination{{StorageDestID: sec1.ID, InheritRetention: true}})
	_, _ = d1.AddJobItem(db.JobItem{JobID: jobGrpID, ItemType: "container", ItemName: "c-restartfail", ItemID: "cid-c-restartfail", Settings: `{"container_group":"web"}`})
	_, _ = d1.AddJobItem(db.JobItem{JobID: jobGrpID, ItemType: "container", ItemName: "c-coord-ok", ItemID: "cid-coord-ok", Settings: `{"coordinate_only":true,"container_group":"web"}`})
	r1.RunJobManual(jobGrpID)
	if runs, _ := d1.GetJobRuns(jobGrpID, 2); len(runs) != 1 || runs[0].Status != "partial" {
		t.Fatalf("group restart failure run = %+v, want partial", runs)
	}

	// Cover configureBackupItem for incremental container with Classic earliest (loadParentVolumeListingPaths).
	now := time.Now().UTC()
	metaCont, _ := json.Marshal(map[string]any{"item_types": map[string]string{"nginx": "container"}})
	contBI := engine.BackupItem{Name: "nginx", Type: "container", Settings: map[string]any{}}
	(&fanoutRun{r: r1, job: db.Job{ID: job1ID}, runID: 1, healthy: []*fanoutTarget{{dest: prim1, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 1, CreatedAt: now.Add(-time.Hour), StoragePath: "missing/rp", Metadata: string(metaCont)}}}}, flashRuns: map[string]flash.Options{}}).configureBackupItem(&contBI, db.JobItem{ItemName: "nginx", ItemType: "container"}, "cid-nginx", map[string]any{})
	if _, hasCS := contBI.Settings["changed_since"]; hasCS {
		t.Fatalf("expected changed_since cleared when container parent volume listing is missing")
	}

	// 3. Main goroutine panic recovery during multi-dest run!
	r2, d2, _ := setupTestRunner(t)
	prim2 := createLocalDestWithMode(t, d2, "pan-prim", filepath.Join(t.TempDir(), "p"), false)
	sec2 := createLocalDestWithMode(t, d2, "pan-sec", filepath.Join(t.TempDir(), "s"), false)
	r2.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r2.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }
	r2.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r2.containerBackupHandler = func() (engine.Handler, error) {
		return &hookContainerBackupHandler{onBackup: func(context.Context, engine.BackupItem, string) (*engine.BackupResult, error) {
			panic("simulated capture panic https://user:secret@host/path")
		}}, nil
	}
	panJobID, _ := d2.CreateJob(db.Job{Name: "panic-main", Enabled: true, BackupTypeChain: "full", ContainerMode: "stop_all", StorageDestID: prim2.ID})
	_ = d2.SetJobDestinations(ctx, panJobID, []db.JobDestination{{StorageDestID: sec2.ID, InheritRetention: true}})
	_, _ = d2.AddJobItem(db.JobItem{JobID: panJobID, ItemType: "container", ItemName: "boom", ItemID: "cid-boom", Settings: `{}`})
	r2.RunJobManual(panJobID)
	panRuns, _ := d2.GetJobRuns(panJobID, 2)
	if len(panRuns) != 1 || panRuns[0].Status != "failed" || strings.Contains(panRuns[0].Log, "secret") {
		t.Fatalf("main panic run = %+v, want failed without secret", panRuns)
	}
	// Greptile Issue 9: EVERY healthy destination row must transition from "running" to "failed" on capture-phase panic!
	panDests, err := d2.ListJobRunDestinations(panRuns[0].ID)
	if err != nil || len(panDests) != 2 {
		t.Fatalf("ListJobRunDestinations after panic = %+v, %v; want 2 rows", panDests, err)
	}
	for _, pd := range panDests {
		if pd.Status != "failed" || pd.CompletedAt == nil || pd.Error == "" || strings.Contains(pd.Error, "secret") {
			t.Errorf("panic dest row %q = status=%q completedAt=%v err=%q; want failed with completedAt and redacted error",
				pd.StorageDestName, pd.Status, pd.CompletedAt, pd.Error)
		}
	}

	// 4. User cancellation mid-capture!
	r3, d3, _ := setupTestRunner(t)
	prim3 := createLocalDestWithMode(t, d3, "can-prim", filepath.Join(t.TempDir(), "p"), false)
	sec3 := createLocalDestWithMode(t, d3, "can-sec", filepath.Join(t.TempDir(), "s"), false)
	r3.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r3.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }
	r3.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	canJobID, _ := d3.CreateJob(db.Job{Name: "cancel-mid", Enabled: true, BackupTypeChain: "full", ContainerMode: "stop_all", StorageDestID: prim3.ID})
	r3.containerBackupHandler = func() (engine.Handler, error) {
		return &hookContainerBackupHandler{onBackup: func(ctx context.Context, _ engine.BackupItem, _ string) (*engine.BackupResult, error) {
			_ = r3.CancelJob(canJobID)
			<-ctx.Done()
			return nil, ctx.Err()
		}}, nil
	}
	_ = d3.SetJobDestinations(ctx, canJobID, []db.JobDestination{{StorageDestID: sec3.ID, InheritRetention: true}})
	_, _ = d3.AddJobItem(db.JobItem{JobID: canJobID, ItemType: "container", ItemName: "slow1", ItemID: "cid-s1", Settings: `{}`})
	_, _ = d3.AddJobItem(db.JobItem{JobID: canJobID, ItemType: "container", ItemName: "slow2", ItemID: "cid-s2", Settings: `{}`})
	r3.RunJobManual(canJobID)
	canRuns, _ := d3.GetJobRuns(canJobID, 2)
	if len(canRuns) != 1 || canRuns[0].Status != "cancelled" || !strings.Contains(canRuns[0].Log, "cancelled by user") {
		t.Fatalf("cancelled run = %+v, want status=cancelled", canRuns)
	}
}

// TestFanoutIncrementalClassicPlusDedupLoadsParentManifest exercises incremental
// Classic (Primary) + Dedup (Secondary) fan-out: Run 1 takes a full capture, Run 2
// takes an incremental capture using Classic Primary's listing sidecar and Dedup
// Secondary loads its own parent manifest to carry forward unchanged files!
func TestFanoutIncrementalClassicPlusDedupLoadsParentManifest(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	ctx := context.Background()

	classicPrim := createLocalDestWithMode(t, d, "inc-classic-prim", filepath.Join(t.TempDir(), "p"), false)
	dedupSec := createLocalDestWithMode(t, d, "inc-dedup-sec", filepath.Join(t.TempDir(), "s"), true)
	srcDir := makeTestFolderSource(t, map[string]string{
		"unchanged.txt": "must-survive-incremental",
		"mutated.txt":   "version-1",
	})

	jobID, err := d.CreateJob(db.Job{
		Name:            "inc-classic-dedup",
		Enabled:         true,
		BackupTypeChain: "incremental",
		Compression:     "none",
		VerifyBackup:    true,
		StorageDestID:   classicPrim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: dedupSec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`})

	// Run 1: Full backup on both Primary (Classic) and Secondary (Dedup).
	r.RunJobManual(jobID)

	// Make Classic Primary's RP slightly earlier than Dedup Secondary's RP so Classic
	// is guaranteed to be earliestTarget for Run 2's incremental capture!
	primRP1, err := d.GetLastRestorePointForDest(jobID, classicPrim.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = d.Exec(`UPDATE restore_points SET created_at = datetime('now', '-10 minutes') WHERE id = ?`, primRP1.ID)
	secRP1, err := d.GetLastRestorePointForDest(jobID, dedupSec.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = d.Exec(`UPDATE restore_points SET created_at = datetime('now', '-5 minutes') WHERE id = ?`, secRP1.ID)

	// Modify only mutated.txt (leave unchanged.txt untouched with old mtime).
	oldTime := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(filepath.Join(srcDir, "unchanged.txt"), oldTime, oldTime)
	_ = os.WriteFile(filepath.Join(srcDir, "mutated.txt"), []byte("version-2"), 0o600)

	// Run 2: Incremental capture on Classic Primary + Dedup Secondary (carry-forward via parent manifest!).
	r.RunJobManual(jobID)

	secRP2, err := d.GetLastRestorePointForDest(jobID, dedupSec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if secRP2.BackupType != "incremental" || secRP2.ParentRestorePointID != secRP1.ID {
		t.Fatalf("Dedup Secondary Run 2 RP = type=%q parent=%d, want incremental parent=%d", secRP2.BackupType, secRP2.ParentRestorePointID, secRP1.ID)
	}

	// Restore from Dedup Secondary Run 2 MUST contain BOTH unchanged.txt (carried forward) AND mutated.txt v2!
	restoreDir := t.TempDir()
	if err := r.RestoreItem(secRP2, "docs", "folder", restoreDir, ""); err != nil {
		t.Fatalf("RestoreItem from Dedup Secondary incremental RP: %v", err)
	}
	gotUnchanged, _ := os.ReadFile(filepath.Join(restoreDir, "unchanged.txt"))
	gotMutated, _ := os.ReadFile(filepath.Join(restoreDir, "mutated.txt"))
	if string(gotUnchanged) != "must-survive-incremental" || string(gotMutated) != "version-2" {
		t.Fatalf("restored incremental dedup mismatch: unchanged=%q mutated=%q", gotUnchanged, gotMutated)
	}

	// Also cover openDedupRepoContext error path (no serverKey & no passphrase).
	rNoKey, _, _ := setupTestRunner(t)
	rNoKey.serverKey = nil
	if _, _, _, _, err := rNoKey.deliverStagedItemDedup(ctx, 1, capturedItemEntry{dbItem: db.JobItem{ItemName: "docs", ItemType: "folder"}}, &fanoutTarget{dest: dedupSec}, false); err == nil || !strings.Contains(err.Error(), "open dedup repo") {
		t.Fatalf("expected open dedup repo error with missing key, got %v", err)
	}
}

type spyContainerUpdater struct {
	mu       sync.Mutex
	prepared []string
}

func (s *spyContainerUpdater) Prepare(_ context.Context, target engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome) {
	s.mu.Lock()
	s.prepared = append(s.prepared, target.Name)
	s.mu.Unlock()
	return nil, engine.ContainerUpdateOutcome{Status: engine.UpdateUpToDate}
}

func (s *spyContainerUpdater) Hold(context.Context, engine.ContainerUpdateTarget) (pendingContainerUpdate, error) {
	return nil, nil
}

func (s *spyContainerUpdater) Reconcile(context.Context, engine.UpdateJournalEntry) engine.ReconcileResult {
	return engine.ReconcileResult{}
}

func (s *spyContainerUpdater) Close() error { return nil }

// TestFanoutAutoUpdateSkipsContainerWithAllDeliveriesFailed verifies Greptile
// Issue 2: a container that captured cleanly in Phase 1 but failed delivery on
// EVERY destination (while another item succeeded and created Restore Points)
// MUST NOT be passed to container auto-update. Conversely, when at least one
// destination persists a usable Restore Point containing the container, it IS
// eligible for auto-update.
func TestFanoutAutoUpdateSkipsContainerWithAllDeliveriesFailed(t *testing.T) {
	runCase := func(t *testing.T, writeConfigJSON bool) []string {
		t.Helper()
		r, d, _ := setupTestRunner(t)
		r.serverKey = bytes.Repeat([]byte{0x55}, 32)
		ctx := context.Background()

		prim := createLocalDestWithMode(t, d, "au-prim", filepath.Join(t.TempDir(), "p"), true)
		sec := createLocalDestWithMode(t, d, "au-sec", filepath.Join(t.TempDir(), "s"), true)
		folderSrc := makeTestFolderSource(t, map[string]string{"note.txt": "ok"})

		spy := &spyContainerUpdater{}
		r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
		r.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }
		r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
			return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
		}
		r.containerUpdate = func() (containerUpdater, error) { return spy, nil }
		r.containerBackupHandler = func() (engine.Handler, error) {
			return &hookContainerBackupHandler{onBackup: func(_ context.Context, item engine.BackupItem, destDir string) (*engine.BackupResult, error) {
				if err := os.MkdirAll(destDir, 0o750); err != nil {
					return nil, err
				}
				if writeConfigJSON {
					_ = os.WriteFile(filepath.Join(destDir, "config.json"), []byte(`{"Name":"/`+item.Name+`"}`), 0o600)
				}
				_ = os.WriteFile(filepath.Join(destDir, "volumes.json"), []byte(`[]`), 0o600)
				return &engine.BackupResult{
					ItemName: item.Name,
					Success:  true,
					Files:    []engine.BackupFile{{Name: "volumes.json", Size: 2}},
				}, nil
			}}, nil
		}

		autoOn := true
		jobID, err := d.CreateJob(db.Job{
			Name:                 "au-fanout",
			Enabled:              true,
			BackupTypeChain:      "full",
			ContainerMode:        "stop_all",
			Compression:          "none",
			AutoUpdateContainers: &autoOn,
			StorageDestID:        prim.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", ItemID: folderSrc, Settings: `{"path":"` + folderSrc + `"}`}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "app", ItemID: "cid-app", Settings: `{"auto_update":"on"}`}); err != nil {
			t.Fatal(err)
		}

		r.RunJobManual(jobID)

		// Verify Restore Points were created on both destinations (at least for "docs").
		primRPs, _ := d.ListRestorePointsForDest(ctx, jobID, prim.ID)
		secRPs, _ := d.ListRestorePointsForDest(ctx, jobID, sec.ID)
		if len(primRPs) != 1 || len(secRPs) != 1 {
			t.Fatalf("expected 1 RP per destination, got prim=%d sec=%d", len(primRPs), len(secRPs))
		}
		if !writeConfigJSON {
			runs, _ := d.GetJobRuns(jobID, 1)
			if len(runs) != 1 || runs[0].Status != "partial" {
				t.Fatalf("expected partial run when container failed delivery on all dests, got %+v", runs)
			}
			if !strings.Contains(runs[0].Log, `"status":"failed"`) || !strings.Contains(runs[0].Log, "its backup did not succeed in this run") {
				t.Fatalf("expected run log to mark app failed and auto-update skipped, got %s", runs[0].Log)
			}
		}

		spy.mu.Lock()
		defer spy.mu.Unlock()
		return append([]string(nil), spy.prepared...)
	}

	if prepared := runCase(t, false); len(prepared) != 0 {
		t.Fatalf("container whose delivery failed on EVERY destination MUST NOT be auto-updated, got prepared=%v", prepared)
	}
	if prepared := runCase(t, true); len(prepared) != 1 || prepared[0] != "app" {
		t.Fatalf("container persisted in Restore Point SHOULD be auto-updated, got prepared=%v", prepared)
	}
}

// TestFanoutRetryScheduledWhenPrimaryBreakerOpenAndSecondaryTransient verifies
// Greptile Issue 6: when Primary's circuit breaker is already open and
// Secondary fails a transient preflight error (so all destinations are
// unavailable), scheduleRetryIfDue picks the retry-eligible Secondary instead
// of Primary and schedules a retry. When all destinations have open breakers,
// no retry is scheduled.
func TestFanoutRetryScheduledWhenPrimaryBreakerOpenAndSecondaryTransient(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	ctx := context.Background()

	r.sleep = func(context.Context, time.Duration) error { return nil }
	// Primary: open breaker, and offline at run start (an open breaker
	// alone no longer skips a Destination, #961).
	primPath := filepath.Join(t.TempDir(), "p")
	prim := createLocalDestWithMode(t, d, "br-prim", primPath, false)
	if err := d.OpenBreaker(prim.ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(primPath); err != nil {
		t.Fatal(err)
	}

	// Secondary: closed breaker, then replace its local path with a regular file -> transient preflight failure.
	secPath := filepath.Join(t.TempDir(), "file-not-dir")
	sec := createLocalDestWithMode(t, d, "br-sec", secPath, false)
	if err := os.RemoveAll(secPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "1"})
	jobID, err := d.CreateJob(db.Job{
		Name:            "breaker-retry-job",
		Enabled:         true,
		BackupTypeChain: "full",
		Compression:     "none",
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`}); err != nil {
		t.Fatal(err)
	}

	// Non-manual run: Primary breaker open, Secondary transient preflight fail -> RetryNextAt MUST be set!
	r.RunJob(jobID)
	runs, err := d.GetJobRuns(jobID, 5)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetJobRuns = %+v, %v", runs, err)
	}
	if runs[0].Status != "skipped" {
		t.Fatalf("status = %q, want skipped", runs[0].Status)
	}
	if runs[0].RetryNextAt == nil {
		t.Fatalf("expected RetryNextAt to be scheduled when Secondary failed transient preflight while Primary breaker is open")
	}

	// Now open Secondary's breaker too -> all breakers open -> RetryNextAt MUST be nil!
	if err := d.OpenBreaker(sec.ID, 3); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	runs, err = d.GetJobRuns(jobID, 5)
	if err != nil || len(runs) < 2 {
		t.Fatalf("GetJobRuns 2 = %+v, %v", runs, err)
	}
	if runs[0].Status != "skipped" || runs[0].RetryNextAt != nil {
		t.Fatalf("when ALL breakers are open, expected skipped with nil RetryNextAt, got status=%q retry=%v", runs[0].Status, runs[0].RetryNextAt)
	}
	// Cover retryEligibleDest edge cases: empty, stale in-memory closed when DB is open (fallback), and unsaved dest (ID=0).
	if _, ok := r.retryEligibleDest(nil); ok {
		t.Errorf("expected retryEligibleDest(nil) == false")
	}
	staleClosed := db.StorageDestination{ID: prim.ID, Name: prim.Name, BreakerState: "closed"}
	if got, ok := r.retryEligibleDest([]fanoutTarget{{dest: staleClosed}}); !ok || got.ID != prim.ID {
		t.Errorf("expected fallback to targets[0] when DB breaker is open, got %+v, %v", got, ok)
	}
	if got, ok := r.retryEligibleDest([]fanoutTarget{{dest: db.StorageDestination{ID: 0, Name: "ephemeral"}}}); !ok || got.Name != "ephemeral" {
		t.Errorf("expected ephemeral dest returned when ID==0, got %+v, %v", got, ok)
	}

	// Cover applyFanoutDeliveryResults size backfill and default error message when no per-item/dest error was recorded.
	edgeResults := []map[string]any{
		{"name": "sized", "type": "folder", "status": "ok", "size_bytes": int64(0)},
		{"name": "noerr", "type": "container", "status": "ok", "size_bytes": int64(10)},
	}
	applyFanoutDeliveryResults(edgeResults, []fanoutTarget{
		{
			dest:           prim,
			restorePointID: 42,
			deliveredItems: map[fanoutItemKey]int64{{itemType: "folder", itemName: "sized"}: 999},
		},
	})
	if edgeResults[0]["size_bytes"] != int64(999) {
		t.Errorf("expected size_bytes backfilled to 999, got %v", edgeResults[0]["size_bytes"])
	}
	if edgeResults[1]["status"] != "failed" || edgeResults[1]["error"] != "delivery failed on all destinations" {
		t.Errorf("expected default delivery failure message, got %+v", edgeResults[1])
	}
}

// TestFanoutEmitsItemBackupDonePerItem verifies Greptile Issue 8: after
// multi-destination fan-out finishes, ONE combined terminal item_backup_done
// WebSocket event is emitted per Backup Item with accurate status
// ("completed" vs "failed"), items_done, items_total, and redacted errors.
func TestFanoutEmitsItemBackupDonePerItem(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x33}, 32)
	ctx := context.Background()

	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	r.hub = hub

	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	var (
		evMu   sync.Mutex
		events []map[string]any
		doneCh = make(chan struct{})
	)
	go func() {
		defer close(doneCh)
		for {
			_, raw, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				evMu.Lock()
				events = append(events, m)
				evMu.Unlock()
				if m["type"] == "job_run_completed" {
					return
				}
			}
		}
	}()

	prim := createLocalDestWithMode(t, d, "ws-prim", filepath.Join(t.TempDir(), "p"), true)
	sec := createLocalDestWithMode(t, d, "ws-sec", filepath.Join(t.TempDir(), "s"), true)
	folderSrc := makeTestFolderSource(t, map[string]string{"readme.txt": "hello world"})

	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }
	r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.containerBackupHandler = func() (engine.Handler, error) {
		return &hookContainerBackupHandler{onBackup: func(_ context.Context, item engine.BackupItem, destDir string) (*engine.BackupResult, error) {
			if item.Name == "cap-fail" {
				return nil, errors.New("capture boom https://u:SecretPass@host/x")
			}
			// "deliver-fail" omits config.json so Phase 2 dedup delivery fails on all destinations.
			_ = os.MkdirAll(destDir, 0o750)
			_ = os.WriteFile(filepath.Join(destDir, "volumes.json"), []byte(`[]`), 0o600)
			return &engine.BackupResult{ItemName: item.Name, Success: true, Files: []engine.BackupFile{{Name: "volumes.json", Size: 2}}}, nil
		}}, nil
	}

	jobID, err := d.CreateJob(db.Job{
		Name:            "ws-fanout",
		Enabled:         true,
		BackupTypeChain: "full",
		ContainerMode:   "stop_all",
		Compression:     "none",
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}})
	_, _ = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", ItemID: folderSrc, Settings: `{"path":"` + folderSrc + `"}`})
	_, _ = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "deliver-fail", ItemID: "cid-df", Settings: `{}`})
	_, _ = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "cap-fail", ItemID: "cid-cf", Settings: `{}`})

	r.RunJobManual(jobID)

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for job_run_completed WS event")
	}

	evMu.Lock()
	gotEvents := append([]map[string]any(nil), events...)
	evMu.Unlock()

	doneByName := map[string][]map[string]any{}
	for _, ev := range gotEvents {
		if ev["type"] == "item_backup_done" {
			name, _ := ev["item_name"].(string)
			doneByName[name] = append(doneByName[name], ev)
		}
	}

	for _, name := range []string{"docs", "deliver-fail", "cap-fail"} {
		if len(doneByName[name]) != 1 {
			t.Fatalf("expected exactly 1 item_backup_done for %q, got %d (%+v)", name, len(doneByName[name]), doneByName[name])
		}
	}
	// docs is done as soon as both Destinations have it (#954). It is its
	// own Stop Unit, delivered before the stop_all unit is captured (#956),
	// so no failure is known yet and items_failed is 0.
	if doneByName["docs"][0]["status"] != "completed" || doneByName["docs"][0]["items_done"] != float64(1) || doneByName["docs"][0]["items_total"] != float64(3) || doneByName["docs"][0]["items_failed"] != float64(0) {
		t.Errorf("docs item_backup_done = %+v", doneByName["docs"][0])
	}
	if doneByName["deliver-fail"][0]["status"] != "failed" || doneByName["deliver-fail"][0]["items_failed"] != float64(2) || doneByName["deliver-fail"][0]["error"] == "" {
		t.Errorf("deliver-fail item_backup_done = %+v", doneByName["deliver-fail"][0])
	}
	capErr, _ := doneByName["cap-fail"][0]["error"].(string)
	if doneByName["cap-fail"][0]["status"] != "failed" || doneByName["cap-fail"][0]["items_failed"] != float64(2) || capErr == "" || strings.Contains(capErr, "SecretPass") {
		t.Errorf("cap-fail item_backup_done = %+v (must be failed with redacted error)", doneByName["cap-fail"][0])
	}
}
