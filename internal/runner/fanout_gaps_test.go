package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/ws"
)

// Fan-out Backup Run gaps closed against the old single-Destination path (#954, spec #951).

// TestMultiDestMissingDedupParentManifestFallsBackToFull: when a Deduplicated
// Destination's parent manifest for an item is gone, the item is chunked
// fully instead of failing it.
func TestMultiDestMissingDedupParentManifestFallsBackToFull(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	ctx := context.Background()

	prim := createLocalDestWithMode(t, d, "gap-prim", filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "gap-sec", filepath.Join(t.TempDir(), "s"), true)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "v1"})

	jobID, err := d.CreateJob(db.Job{
		Name: "gap-parent", Enabled: true, BackupTypeChain: "incremental",
		Compression: "none", RetentionCount: 10, StorageDestID: prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJobManual(jobID)
	secRP1, err := d.GetLastRestorePointForDest(jobID, sec.ID)
	if err != nil || !strings.Contains(secRP1.Metadata, "item_manifests") {
		t.Fatalf("run 1 secondary RP = %+v, %v; want a Deduplicated Restore Point", secRP1, err)
	}
	// Point the Secondary's parent at a manifest the repository does not hold.
	missing := strings.Repeat("ab", 32)
	meta := strings.Replace(secRP1.Metadata, `"data":"`, `"data":"`+missing+`","was":"`, 1)
	if _, err := d.Exec(`UPDATE restore_points SET metadata = ?, manifest_id = NULL WHERE id = ?`, meta, secRP1.ID); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(srcDir, "b.txt"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)

	runs, err := d.GetJobRuns(jobID, 5)
	if err != nil || len(runs) != 2 {
		t.Fatalf("GetJobRuns = %d, %v", len(runs), err)
	}
	if runs[0].Status != "completed" {
		t.Fatalf("run 2 status = %q, want completed (log=%s)", runs[0].Status, runs[0].Log)
	}
	secRP2, err := d.GetLastRestorePointForDest(jobID, sec.ID)
	if err != nil || secRP2.ID == secRP1.ID {
		t.Fatalf("run 2 recorded no Secondary Restore Point: %+v, %v", secRP2, err)
	}
	if secRP2.BackupType != "full" {
		t.Fatalf("run 2 Secondary backup type = %q, want full", secRP2.BackupType)
	}
	restoreDir := t.TempDir()
	if err := r.RestoreItem(secRP2, "data", "folder", restoreDir, ""); err != nil {
		t.Fatalf("RestoreItem: %v", err)
	}
	for name, want := range map[string]string{"a.txt": "v1", "b.txt": "v2"} {
		if got, err := os.ReadFile(filepath.Join(restoreDir, name)); err != nil || string(got) != want {
			t.Fatalf("restored %s = %q, %v; want %q", name, got, err, want)
		}
	}
}

// TestMultiDestVMItemResultCarriesChainMetadata: a fan-out VM item result
// records the checkpoint and backup type the engine reported, as the single
// path does.
func TestMultiDestVMItemResultCarriesChainMetadata(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	withFakeVMHandler(t, &fakeVMHandler{backup: func(_ context.Context, _ engine.BackupItem, dest string) (*engine.BackupResult, error) {
		res := writeVMBackup(t, dest)
		res.Meta["vm_checkpoint"] = "vault-cp-1"
		return res, nil
	}})
	prim := createLocalDestWithMode(t, d, "vm-prim", filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "vm-sec", filepath.Join(t.TempDir(), "s"), false)
	jobID, err := d.CreateJob(db.Job{Name: "vm-fanout", Enabled: true, BackupTypeChain: "full",
		Compression: "none", Encryption: "none", VMMode: "cold", StorageDestID: prim.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "vm", ItemName: "win11", ItemID: "win11", Settings: "{}"}); err != nil {
		t.Fatal(err)
	}

	r.RunJobManual(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("GetJobRuns = %+v, %v; want one completed run", runs, err)
	}
	res := itemResult(t, runs[0])
	if res["vm_checkpoint"] != "vault-cp-1" || res["vm_backup_type"] != "full" {
		t.Fatalf("VM item result = %v; want vm_checkpoint=vault-cp-1, vm_backup_type=full", res)
	}
}

// TestNoteCapturedChainMetaZFS: a ZFS item result records its dataset,
// snapshot and backup type.
func TestNoteCapturedChainMetaZFS(t *testing.T) {
	c := capturedItemEntry{
		engineItem: engine.BackupItem{Name: "tank", Type: "zfs", Settings: map[string]any{"dataset": "pool/tank"}},
		dbItem:     db.JobItem{ItemType: "zfs", ItemName: "tank"},
		result: &engine.BackupResult{Meta: map[string]any{
			"zfs_snapshot": "pool/tank@vault-1", "zfs_backup_type": "incremental",
		}},
	}
	res := map[string]any{}
	noteCapturedChainMeta(res, c)
	want := map[string]any{"zfs_dataset": "pool/tank", "zfs_snapshot": "pool/tank@vault-1", "zfs_backup_type": "incremental"}
	for k, v := range want {
		if res[k] != v {
			t.Fatalf("ZFS item result %s = %v, want %v (all=%v)", k, res[k], v, res)
		}
	}

	// A VM capture with no engine result records nothing.
	empty := map[string]any{}
	noteCapturedChainMeta(empty, capturedItemEntry{dbItem: db.JobItem{ItemType: "vm", ItemName: "win11"}})
	if len(empty) != 0 {
		t.Fatalf("VM item result without engine result = %v, want empty", empty)
	}
}

// TestMultiDestDedupUnchangedItemFromManifests: on Deduplicated Destinations
// an item is unchanged when its new manifest matches the parent's
// (chunkedItemUnchanged).
func TestMultiDestDedupUnchangedItemFromManifests(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	prim := createLocalDestWithMode(t, d, "un-prim", filepath.Join(t.TempDir(), "p"), true)
	sec := createLocalDestWithMode(t, d, "un-sec", filepath.Join(t.TempDir(), "s"), true)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "v1"})
	jobID, err := d.CreateJob(db.Job{Name: "unchanged", Enabled: true, BackupTypeChain: "incremental",
		Compression: "none", RetentionCount: 10, StorageDestID: prim.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir,
		Settings: `{"path":"` + srcDir + `"}`}); err != nil {
		t.Fatal(err)
	}
	lastResult := func() map[string]any {
		t.Helper()
		runs, err := d.GetJobRuns(jobID, 1)
		if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
			t.Fatalf("GetJobRuns = %+v, %v; want a completed run", runs, err)
		}
		return itemResult(t, runs[0])
	}

	r.RunJobManual(jobID)
	if res := lastResult(); res["unchanged"] != nil {
		t.Fatalf("first run item result = %v; a full backup is never unchanged", res)
	}
	r.RunJobManual(jobID)
	if res := lastResult(); res["unchanged"] != true {
		t.Fatalf("second run item result = %v; want unchanged", res)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "b.txt"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	if res := lastResult(); res["unchanged"] != nil {
		t.Fatalf("third run item result = %v; a changed item is not unchanged", res)
	}
}

// TestApplyFanoutDeliveryResultsUnchangedNeedsEveryDestination: an item is
// unchanged only when every Destination that delivered it reports so.
func TestApplyFanoutDeliveryResultsUnchangedNeedsEveryDestination(t *testing.T) {
	key := fanoutItemKey{itemType: "container", itemName: "plex"}
	target := func(id int64, unchanged bool) fanoutTarget {
		return fanoutTarget{dest: db.StorageDestination{ID: id}, restorePointID: id,
			deliveredItems: map[fanoutItemKey]int64{key: 1}, unchangedItems: map[fanoutItemKey]bool{key: unchanged}}
	}
	for _, tc := range []struct {
		name    string
		targets []fanoutTarget
		want    any
	}{
		{"all unchanged", []fanoutTarget{target(1, true), target(2, true)}, true},
		{"one changed", []fanoutTarget{target(1, true), target(2, false)}, nil},
		{"failed Destination ignored", []fanoutTarget{target(1, true), {dest: db.StorageDestination{ID: 2}, errMsg: "boom"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := []map[string]any{{"name": "plex", "type": "container", "status": "ok", "size_bytes": int64(1)}}
			applyFanoutDeliveryResults(res, tc.targets)
			if res[0]["unchanged"] != tc.want {
				t.Fatalf("unchanged = %v, want %v (result %v)", res[0]["unchanged"], tc.want, res[0])
			}
		})
	}
}

// TestDeliverCapturedItemsToDestKeepsItemsDeliveredBeforeCancel: a run
// cancelled during delivery keeps a Restore Point holding the items that
// fully reached the Destination before the cancel, and stops there: the
// next item is not uploaded. Its outcome is cancelled.
func TestDeliverCapturedItemsToDestKeepsItemsDeliveredBeforeCancel(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	dest := createLocalDestWithMode(t, d, "cancel-mid", filepath.Join(t.TempDir(), "p"), false)
	jobID, err := d.CreateJob(db.Job{Name: "cancel-mid", Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	captured := make([]capturedItemEntry, 0, 2)
	for _, name := range []string{"one", "two"} {
		stage := t.TempDir()
		if err := os.WriteFile(filepath.Join(stage, "data.tar"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		captured = append(captured, capturedItemEntry{
			engineItem: engine.BackupItem{Name: name, Type: "folder"}, dbItem: db.JobItem{ItemName: name, ItemType: "folder"},
			tmpDir: stage, fullCapture: true, result: &engine.BackupResult{Files: []engine.BackupFile{{Name: "data.tar", Size: int64(len(name))}}},
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := &fanoutTarget{dest: dest, role: db.JobRunDestRolePrimary, basePath: "cancel-mid/run", bt: backupTypeResult{BackupType: "full"},
		// The operator cancels as soon as item one has reached the Destination.
		itemFinished: func(fanoutItemKey, int64, string) { cancel() }}
	r.deliverCapturedItemsToDest(ctx, db.Job{ID: jobID, Name: "cancel-mid"}, nil, runID, "2026-12-21_000000", "", nil, captured, 0, 0, 0, target, 1)

	if target.status != "cancelled" || target.restorePointID == 0 {
		t.Fatalf("target status=%q restorePointID=%d; want cancelled with a Restore Point", target.status, target.restorePointID)
	}
	if _, one := target.deliveredItems[fanoutItemKey{"folder", "one"}]; !one || len(target.deliveredItems) != 1 {
		t.Fatalf("delivered items = %v; want only item one", target.deliveredItems)
	}
	rp, err := d.GetRestorePoint(target.restorePointID)
	if err != nil || !strings.Contains(rp.Metadata, `"one"`) || strings.Contains(rp.Metadata, `"two"`) {
		t.Fatalf("Restore Point = %+v, %v; want it to hold item one only", rp, err)
	}
}

// TestMultiDestItemBackupDoneArrivesAsEachItemIsDelivered: fan-out sends
// item_backup_done once per item as soon as every Destination has finished
// it, not in one batch after delivery ends.
func TestMultiDestItemBackupDoneArrivesAsEachItemIsDelivered(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	events := charCaptureEvents(t, hub)
	r := New(d, hub, nil)

	prim := createLocalDestWithMode(t, d, "live-prim", filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "live-sec", filepath.Join(t.TempDir(), "s"), false)
	jobID, err := d.CreateJob(db.Job{Name: "live", Enabled: true, BackupTypeChain: "full", Compression: "none",
		StorageDestID: prim.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: sec.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		src := makeTestFolderSource(t, map[string]string{name + ".txt": name})
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: name, ItemID: src,
			Settings: `{"path":"` + src + `"}`}); err != nil {
			t.Fatal(err)
		}
	}

	r.RunJobManual(jobID)
	r.broadcast(map[string]any{"type": charSentinelEventType})
	select {
	case <-events.done:
	case <-time.After(charObsTimeout):
		t.Fatal("broadcast sentinel did not arrive")
	}

	events.mu.Lock()
	defer events.mu.Unlock()
	var order []string
	done := map[string]int{}
	for _, ev := range events.events {
		switch ev["type"] {
		case "item_backup_done":
			name, _ := ev["item_name"].(string)
			done[name]++
			if ev["status"] != "completed" {
				t.Errorf("item_backup_done %s status = %v, want completed", name, ev["status"])
			}
			order = append(order, "item:"+name)
		case "destination_backup_done", "job_run_completed":
			order = append(order, ev["type"].(string))
		}
	}
	if done["one"] != 1 || done["two"] != 1 {
		t.Fatalf("item_backup_done counts = %v, want one per item (order %v)", done, order)
	}
	// Item one is done once both Destinations hold it, which is before the
	// last Destination finishes item two.
	itemOne, lastDest := -1, -1
	for i, ev := range order {
		switch ev {
		case "item:one":
			itemOne = i
		case "destination_backup_done":
			lastDest = i
		}
	}
	if itemOne < 0 || itemOne > lastDest {
		t.Fatalf("event order = %v; item one must be done before the last Destination finishes", order)
	}
}

// TestSummarizeFanoutOutcomeCancelledRunKeepsDeliveredItems: a cancelled run
// whose Destinations kept a Restore Point reports the items they hold.
func TestSummarizeFanoutOutcomeCancelledRunKeepsDeliveredItems(t *testing.T) {
	targets := []fanoutTarget{
		{status: "cancelled", restorePointID: 7, itemsDone: 1},
		{status: "cancelled", restorePointID: 8, itemsDone: 1},
	}
	out := summarizeFanoutOutcome(targets, 2, 2, 1, 0, 0, 0, true, true, nil)
	if out.status != "cancelled" || out.itemsDone != 1 || out.itemsFailed != 0 {
		t.Fatalf("outcome = status %q, done %d, failed %d; want cancelled, 1, 0", out.status, out.itemsDone, out.itemsFailed)
	}
}

// TestMarkMissingDedupParentsSkipsWhatItCannotCheck: items that are not
// chunked from staging, parents with no manifest for the item, and a
// repository that cannot be opened mark nothing; delivery reports the latter.
func TestMarkMissingDedupParentsSkipsWhatItCannotCheck(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	parent := &db.RestorePoint{ID: 1, Metadata: `{"item_manifests":{"docs":"` + strings.Repeat("ab", 32) + `"}}`}
	noRepo := db.StorageDestination{ID: 9, Name: "no-repo", Type: "local", DedupEnabled: true,
		Config: `{"path":"` + filepath.Join(t.TempDir(), "absent") + `"}`}
	noManifest := &fanoutTarget{dest: noRepo, bt: backupTypeResult{BackupType: "incremental", ParentRP: &db.RestorePoint{ID: 2, Metadata: `{}`}}}
	unopenable := &fanoutTarget{dest: noRepo, bt: backupTypeResult{BackupType: "incremental", ParentRP: parent}}
	items := []db.JobItem{{ItemType: "vm", ItemName: "win11"}, {ItemType: "folder", ItemName: "docs"}}

	r.markMissingDedupParents(context.Background(), 1, []*fanoutTarget{noManifest, unopenable}, items)

	if noManifest.missingParents != nil || unopenable.missingParents != nil {
		t.Fatalf("missingParents = %v, %v; want none", noManifest.missingParents, unopenable.missingParents)
	}
}

// TestMarkMissingDedupParentsCountsOnlyNotFound: only a parent manifest the
// repository does not hold is missing. A manifest that cannot be read for
// another reason (here a chunk that is not a manifest) is left to delivery,
// which reports it, instead of silently forcing a full capture.
func TestMarkMissingDedupParentsCountsOnlyNotFound(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	dest := createLocalDestWithMode(t, d, "mark-dedup", filepath.Join(t.TempDir(), "d"), true)
	srcDir := makeTestFolderSource(t, map[string]string{"a.txt": "v1"})
	jobID, err := d.CreateJob(db.Job{Name: "mark-parent", Enabled: true, BackupTypeChain: "full",
		Compression: "none", RetentionCount: 10, StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: srcDir,
		Settings: `{"path":"` + srcDir + `"}`}); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	rp, err := d.GetLastRestorePointForDest(jobID, dest.ID)
	if err != nil {
		t.Fatalf("GetLastRestorePointForDest: %v", err)
	}
	manifest, ok := resolveManifestID(rp, "data")
	if !ok {
		t.Fatalf("restore point has no manifest: %s", rp.Metadata)
	}
	var dataChunk []byte
	if err := d.QueryRowDedup(context.Background(), `SELECT chunk_id FROM dedup_chunks WHERE storage_id = ? AND chunk_id != ? LIMIT 1`,
		[]any{dest.ID, manifest[:]}, &dataChunk); err != nil {
		t.Fatalf("find a data chunk: %v", err)
	}
	parentOn := func(id string) *fanoutTarget {
		return &fanoutTarget{dest: dest, bt: backupTypeResult{BackupType: "incremental",
			ParentRP: &db.RestorePoint{ID: rp.ID, Metadata: `{"item_manifests":{"data":"` + id + `"}}`}}}
	}
	unreadable := parentOn(hex.EncodeToString(dataChunk))
	missing := parentOn(strings.Repeat("ab", 32))
	items := []db.JobItem{{ItemType: "folder", ItemName: "data"}}

	r.markMissingDedupParents(context.Background(), 1, []*fanoutTarget{unreadable, missing}, items)

	if unreadable.missingParents["data"] {
		t.Error("a parent manifest that cannot be decoded was counted as missing")
	}
	if !missing.missingParents["data"] {
		t.Error("a parent manifest the repository does not hold was not counted as missing")
	}
}

// TestFanoutItemProgressCountsARestartFailureOnce: a container Vault could
// not restart is one failed item in the live counters, whether its unit
// restarts before delivery (staged) or after it (fallback, streaming).
func TestFanoutItemProgressCountsARestartFailureOnce(t *testing.T) {
	key := fanoutItemKey{itemType: "container", itemName: "b"}
	restartErr := errors.New("start b: no such container")
	var none *fanoutItemProgress
	none.restartFailed(key, restartErr) // a run that delivered nothing has no progress
	for _, tc := range []struct {
		name         string
		deliverFirst bool
	}{
		{name: "restart before delivery"},
		{name: "restart after delivery", deliverFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := setupTestRunner(t)
			p := r.newFanoutItemProgress(1, 1, 2, false, 1, 0)
			if tc.deliverFirst {
				p.finish(key, 10, "primary", "")
				p.restartFailed(key, restartErr)
			} else {
				p.restartFailed(key, restartErr)
				p.finish(key, 10, "primary", "")
			}
			p.restartFailed(key, restartErr) // a second report changes nothing
			if p.done != 0 || p.failed != 1 {
				t.Errorf("live counters done=%d failed=%d, want 0 done and 1 failed", p.done, p.failed)
			}
			if !tc.deliverFirst && p.sent[key] != "failed" {
				t.Errorf("live status = %q, want failed", p.sent[key])
			}
		})
	}
}
