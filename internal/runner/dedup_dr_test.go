package runner

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/ws"
)

func TestDisasterRecovery_EmptyDedupDBAutoRebuildsAcrossVerifyRestoreAndBackup(t *testing.T) {
	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	origBody := bytes.Repeat([]byte("disaster-recovery-payload-"), 256)
	if err := os.WriteFile(filepath.Join(sourceDir, "data.bin"), origBody, 0o644); err != nil {
		t.Fatal(err)
	}

	origDir := t.TempDir()
	origDB, err := db.OpenWithOptions(filepath.Join(origDir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(origDir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer origDB.Close()

	serverKey := bytes.Repeat([]byte{0xcd}, 32)
	hub := ws.NewHub()
	go hub.Run()
	r1 := New(origDB, hub, serverKey)

	destCfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := origDB.CreateStorageDestination(db.StorageDestination{
		Name:                  "dr-local",
		Type:                  "local",
		Config:                string(destCfg),
		DedupEnabled:          true,
		BackupDatabaseEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := origDB.CreateJob(db.Job{
		Name:            "dr-folder-job",
		StorageDestID:   destID,
		BackupTypeChain: "incremental",
		Enabled:         true,
		VerifyBackup:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"path": sourceDir})
	if _, err := origDB.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	r1.RunJob(jobID)

	rps, err := origDB.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("expected 1 restore point after initial backup, got %d (%v)", len(rps), err)
	}

	// Verify the remote _vault/vault.db.latest.db backup has NO dedup tables.
	latestRemoteDB := filepath.Join(storageDir, "_vault", "vault.db.latest.db")
	rawRemote, err := sql.Open("sqlite", latestRemoteDB)
	if err != nil {
		t.Fatalf("open remote db backup: %v", err)
	}
	for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
		var dummy string
		err := rawRemote.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&dummy)
		if err != sql.ErrNoRows {
			t.Errorf("remote DB backup %s unexpectedly contains table %s", latestRemoteDB, tbl)
		}
	}
	_ = rawRemote.Close()

	// Simulate Disaster Recovery: restore the compact vault.db onto a fresh host
	// with a brand-new empty dedup.db.
	drDir := t.TempDir()
	drVaultPath := filepath.Join(drDir, "vault.db")
	drDedupPath := filepath.Join(drDir, "pool", "dedup.db")
	srcF, err := os.Open(latestRemoteDB)
	if err != nil {
		t.Fatal(err)
	}
	dstF, err := os.Create(drVaultPath)
	if err != nil {
		_ = srcF.Close()
		t.Fatal(err)
	}
	if _, err := io.Copy(dstF, srcF); err != nil {
		_ = srcF.Close()
		_ = dstF.Close()
		t.Fatal(err)
	}
	_ = srcF.Close()
	_ = dstF.Close()

	drDB, err := db.OpenWithOptions(drVaultPath, db.OpenOptions{DedupPath: drDedupPath})
	if err != nil {
		t.Fatalf("open restored DR DB: %v", err)
	}
	defer drDB.Close()

	hasPacks, err := drDB.HasDedupPacks(context.Background(), destID)
	if err != nil {
		t.Fatal(err)
	}
	if hasPacks {
		t.Fatal("expected empty dedup.db right after restoring compact vault.db")
	}

	drHub := ws.NewHub()
	go drHub.Run()
	r2 := New(drDB, drHub, serverKey)

	// 1. Verification succeeds transparently without manual CLI repair.
	verifyID, err := r2.RunVerify(rps[0], VerifyModeDeep)
	if err != nil {
		t.Fatalf("RunVerify after DR: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var vRun db.VerifyRun
	for time.Now().Before(deadline) {
		vRun, err = drDB.GetVerifyRun(verifyID)
		if err != nil {
			t.Fatalf("GetVerifyRun: %v", err)
		}
		if vRun.Status != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if vRun.Status != "passed" {
		t.Fatalf("verify run status = %q (err=%q), want passed", vRun.Status, vRun.ErrorSummary)
	}

	// 2. Restore succeeds and recovers exact bytes.
	restoreOut := t.TempDir()
	if err := r2.RestoreItem(rps[0], "src", "folder", restoreOut, ""); err != nil {
		t.Fatalf("RestoreItem after DR: %v", err)
	}
	restoredBytes, err := os.ReadFile(filepath.Join(restoreOut, "data.bin"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if !bytes.Equal(restoredBytes, origBody) {
		t.Fatal("restored file bytes do not match original")
	}

	// 3. Incremental Backup succeeds on top of the rebuilt dedup.db.
	if err := os.WriteFile(filepath.Join(sourceDir, "extra.bin"), []byte("new-incremental-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2.RunJob(jobID)
	rps2, err := drDB.ListRestorePoints(jobID)
	if err != nil || len(rps2) != 2 {
		t.Fatalf("expected 2 restore points after incremental backup, got %d (%v)", len(rps2), err)
	}
}
