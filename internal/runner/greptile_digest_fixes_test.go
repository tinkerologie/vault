package runner

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

func TestImportBackups_ReconnectsDigestOnlyChainAndRestoresBaseFiles(t *testing.T) {
	const (
		imgIDA  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		imgIDB  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		digestA = "docker.io/library/nginx@" + imgIDA
		digestB = "docker.io/library/nginx@" + imgIDB
	)

	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "base.txt"), []byte("from-full"), 0o600); err != nil {
		t.Fatal(err)
	}

	fake := newFakeMultiContainerDocker()
	spec := fake.addContainer("app", volDir, "nginx:1.27", imgIDA, []string{digestA})
	fake.remote[digestA] = imgIDA
	fake.remoteDigests[digestA] = []string{digestA}
	fake.remote[digestB] = imgIDB
	fake.remoteDigests[digestB] = []string{digestB}

	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	// Source instance: run full + incremental digest-only backups.
	srcRunner, srcDB := newTestRunner(t)
	storageRoot := t.TempDir()
	destCfg, _ := json.Marshal(map[string]string{"path": storageRoot})
	srcDestID, err := srcDB.CreateStorageDestination(db.StorageDestination{
		Name:   "local-src",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	srcJobID, err := srcDB.CreateJob(db.Job{
		Name:                     "digest-import-chain",
		StorageDestID:            srcDestID,
		BackupTypeChain:          "incremental",
		Enabled:                  true,
		Compression:              "none",
		Encryption:               "none",
		ContainerMode:            "one_by_one",
		ContainerImageDigestOnly: true,
		VerifyBackup:             true,
	})
	if err != nil {
		t.Fatal(err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
	if _, err := srcDB.AddJobItem(db.JobItem{
		JobID:    srcJobID,
		ItemType: "container",
		ItemName: "app",
		ItemID:   "app",
		Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	srcRunner.RunJob(srcJobID)
	fullRP, err := srcDB.GetLastRestorePoint(srcJobID)
	if err != nil || fullRP.BackupType != "full" {
		t.Fatalf("fullRP = %+v, err = %v", fullRP, err)
	}

	// Ensure distinct timestamp directory and mtime for the incremental run.
	time.Sleep(1100 * time.Millisecond)
	fake.mu.Lock()
	spec.runningImageID = imgIDB
	fake.tags["nginx:1.27"] = imgIDB
	fake.repoDigests[imgIDB] = []string{digestB}
	fake.mu.Unlock()
	if err := os.WriteFile(filepath.Join(volDir, "inc.txt"), []byte("from-inc"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcRunner.RunJob(srcJobID)
	incRP, err := srcDB.GetLastRestorePoint(srcJobID)
	if err != nil || incRP.BackupType != "incremental" || incRP.ParentRestorePointID != fullRP.ID {
		t.Fatalf("incRP = %+v, err = %v (want incremental with parent %d)", incRP, err, fullRP.ID)
	}

	// Verify full manifest omits parent_storage_path and incremental manifest records it.
	readManifest := func(relPath string) map[string]any {
		t.Helper()
		raw, rErr := os.ReadFile(filepath.Join(storageRoot, relPath, "manifest.json"))
		if rErr != nil {
			t.Fatalf("read manifest %s: %v", relPath, rErr)
		}
		var m map[string]any
		if uErr := json.Unmarshal(raw, &m); uErr != nil {
			t.Fatalf("unmarshal manifest %s: %v", relPath, uErr)
		}
		return m
	}
	if _, hasParent := readManifest(fullRP.StoragePath)["parent_storage_path"]; hasParent {
		t.Fatal("full backup manifest unexpectedly recorded parent_storage_path")
	}
	if got, _ := readManifest(incRP.StoragePath)["parent_storage_path"].(string); got != fullRP.StoragePath {
		t.Fatalf("incremental manifest parent_storage_path = %q, want %q", got, fullRP.StoragePath)
	}

	t.Run("importing_full_and_increment_reconnects_chain_and_restores_all_files", func(t *testing.T) {
		dstRunner, dstDB := newTestRunner(t)
		dstDestID, dErr := dstDB.CreateStorageDestination(db.StorageDestination{
			Name:   "local-dst",
			Type:   "local",
			Config: string(destCfg),
		})
		if dErr != nil {
			t.Fatal(dErr)
		}
		dstDest, _ := dstDB.GetStorageDestination(dstDestID)
		manifests, sErr := dstRunner.ScanStorageManifests(dstDest)
		if sErr != nil || len(manifests) != 2 {
			t.Fatalf("ScanStorageManifests = %d, err = %v (want 2)", len(manifests), sErr)
		}
		// Reverse order so the incremental manifest appears before the full manifest.
		slices.SortFunc(manifests, func(a, b map[string]any) int {
			btA, _ := a["backup_type"].(string)
			btB, _ := b["backup_type"].(string)
			if btA == btB {
				return 0
			}
			if btA == "incremental" {
				return -1
			}
			return 1
		})

		imported, iErr := importCount(dstRunner, dstDestID, manifests)
		if iErr != nil || imported != 2 {
			t.Fatalf("ImportBackups = %d, err = %v (want 2)", imported, iErr)
		}

		dstJob, jErr := dstDB.GetJobByName("digest-import-chain")
		if jErr != nil {
			t.Fatalf("GetJobByName: %v", jErr)
		}
		rps, lErr := dstDB.ListRestorePoints(dstJob.ID)
		if lErr != nil || len(rps) != 2 {
			t.Fatalf("ListRestorePoints = %+v, err = %v", rps, lErr)
		}
		var importedFull, importedInc db.RestorePoint
		for _, rp := range rps {
			if rp.BackupType == "full" {
				importedFull = rp
			} else {
				importedInc = rp
			}
		}
		if importedFull.ID == 0 || importedInc.ID == 0 {
			t.Fatalf("expected both full and incremental RPs, got %+v", rps)
		}
		if importedInc.ParentRestorePointID != importedFull.ID {
			t.Fatalf("imported incremental ParentRestorePointID = %d, want %d", importedInc.ParentRestorePointID, importedFull.ID)
		}

		// Preflight on the connected imported incremental must pass.
		pf := dstRunner.PreflightRestore(t.Context(), dstJob, importedInc, PreflightRestoreOptions{Items: []string{"app"}})
		if !pf.OK {
			t.Fatalf("PreflightRestore(connected imported inc) OK = false: %+v", pf.Checks)
		}

		// Wipe live volume and restore the imported incremental backup.
		for _, f := range []string{"base.txt", "inc.txt"} {
			if err := os.Remove(filepath.Join(volDir, f)); err != nil {
				t.Fatal(err)
			}
		}
		fake.mu.Lock()
		fake.createdImages = map[string][]string{}
		fake.pullCalls = nil
		delete(fake.tags, digestB)
		fake.mu.Unlock()

		dstRunner.RunRestore(importedInc, []RestoreTarget{{Name: "app", Type: "container", AllowHostPrivileges: true}}, "", "")
		runs, rErr := dstDB.GetJobRuns(dstJob.ID, 5)
		// The imported runs can have started in the same second.
		runs = slices.DeleteFunc(runs, func(run db.JobRun) bool { return run.RunType != "restore" })
		if rErr != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].ItemsDone != 1 || runs[0].ItemsFailed != 0 {
			t.Fatalf("imported chain RunRestore runs = %+v, err = %v", runs, rErr)
		}
		if got, err := os.ReadFile(filepath.Join(volDir, "base.txt")); err != nil || string(got) != "from-full" {
			t.Fatalf("base.txt after imported chain restore = %q, err = %v (want from-full)", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(volDir, "inc.txt")); err != nil || string(got) != "from-inc" {
			t.Fatalf("inc.txt after imported chain restore = %q, err = %v (want from-inc)", got, err)
		}
		fake.mu.Lock()
		created := append([]string(nil), fake.createdImages["app"]...)
		fake.mu.Unlock()
		if len(created) != 1 || created[0] != imgIDB {
			t.Fatalf("restored container image IDs = %v, want [%s]", created, imgIDB)
		}
	})

	t.Run("importing_only_increment_without_full_refuses_restore_and_preflight", func(t *testing.T) {
		orphanRunner, orphanDB := newTestRunner(t)
		orphanDestID, dErr := orphanDB.CreateStorageDestination(db.StorageDestination{
			Name:   "local-orphan",
			Type:   "local",
			Config: string(destCfg),
		})
		if dErr != nil {
			t.Fatal(dErr)
		}
		orphanDest, _ := orphanDB.GetStorageDestination(orphanDestID)
		manifests, sErr := orphanRunner.ScanStorageManifests(orphanDest)
		if sErr != nil {
			t.Fatal(sErr)
		}
		var onlyInc []map[string]any
		for _, m := range manifests {
			if bt, _ := m["backup_type"].(string); bt == "incremental" {
				onlyInc = append(onlyInc, m)
			}
		}
		if len(onlyInc) != 1 {
			t.Fatalf("expected 1 incremental manifest, got %d", len(onlyInc))
		}
		imported, iErr := importCount(orphanRunner, orphanDestID, onlyInc)
		if iErr != nil || imported != 1 {
			t.Fatalf("ImportBackups(only inc) = %d, err = %v", imported, iErr)
		}

		orphanJob, jErr := orphanDB.GetJobByName("digest-import-chain")
		if jErr != nil {
			t.Fatal(jErr)
		}
		orphanRP, rErr := orphanDB.GetLastRestorePoint(orphanJob.ID)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if orphanRP.ParentRestorePointID != 0 {
			t.Fatalf("orphanRP.ParentRestorePointID = %d, want 0", orphanRP.ParentRestorePointID)
		}

		// Preflight must fail with a blocking chain check.
		pf := orphanRunner.PreflightRestore(t.Context(), orphanJob, orphanRP, PreflightRestoreOptions{Items: []string{"app"}})
		if pf.OK {
			t.Fatalf("PreflightRestore(disconnected inc) OK = true, want false; checks=%+v", pf.Checks)
		}
		chainCheck := checkByID(pf, "chain")
		if chainCheck.Status != "fail" || !strings.Contains(chainCheck.Detail, "missing base full backup") {
			t.Fatalf("PreflightRestore chain check = %+v, want fail with missing base full backup", chainCheck)
		}

		// Preflight must also fail when ParentRestorePointID references a missing parent row.
		brokenParentRP := orphanRP
		brokenParentRP.ParentRestorePointID = 999999
		pfBroken := orphanRunner.PreflightRestore(t.Context(), orphanJob, brokenParentRP, PreflightRestoreOptions{Items: []string{"app"}})
		if pfBroken.OK || checkByID(pfBroken, "chain").Status != "fail" {
			t.Fatalf("PreflightRestore(broken parent) = %+v, want failing chain check", pfBroken)
		}

		// Deduplicated incremental point carries a complete manifest and is not blocked by checkChainPreflight.
		dedupIncRP := orphanRP
		dedupIncRP.Metadata = `{"item_manifests":{"app":"` + strings.Repeat("a", 64) + `"}}`
		if c, blocked := orphanRunner.checkChainPreflight(dedupIncRP, PreflightRestoreOptions{Items: []string{"app"}}); blocked {
			t.Fatalf("checkChainPreflight(dedup inc) unexpectedly blocked: %+v", c)
		}

		// Restore must refuse BEFORE touching Docker or volumes.
		sentinel := filepath.Join(volDir, "untouched.txt")
		if err := os.WriteFile(sentinel, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.createdImages = map[string][]string{}
		fake.pullCalls = nil
		fake.mu.Unlock()

		err := orphanRunner.RestoreItem(orphanRP, "app", "container", "", "")
		if err == nil || !strings.Contains(err.Error(), "missing base full backup in chain") {
			t.Fatalf("RestoreItem(disconnected inc) err = %v, want missing base full backup error", err)
		}
		fake.mu.Lock()
		created := append([]string(nil), fake.createdImages["app"]...)
		pulls := append([]string(nil), fake.pullCalls...)
		fake.mu.Unlock()
		if len(created) != 0 || len(pulls) != 0 {
			t.Fatalf("disconnected restore mutated Docker: created=%v pulls=%v", created, pulls)
		}
		if got, err := os.ReadFile(sentinel); err != nil || string(got) != "keep-me" {
			t.Fatalf("sentinel altered: %q, %v", got, err)
		}
	})
}

func TestImportBackups_OutOfOrderMultiStepAndCycleGuard(t *testing.T) {
	r, d := newTestRunner(t)
	storageRoot := t.TempDir()
	destCfg, _ := json.Marshal(map[string]string{"path": storageRoot})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "order-dest", Type: "local", Config: string(destCfg)})
	if err != nil {
		t.Fatal(err)
	}

	writeManifestFile := func(rel string, body map[string]any) map[string]any {
		t.Helper()
		dir := filepath.Join(storageRoot, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		for k, v := range body {
			out[k] = v
		}
		out["storage_path"] = rel
		return out
	}

	sameTime := "2026-04-01T12:00:00Z"
	// Deliberately pass inc2 (a-inc2) before inc1 (z-inc1) before full with identical created_at
	// to exercise the post-pass linking for out-of-order dependent chains.
	mFull := writeManifestFile("chainjob/2026-04-01_120000", map[string]any{
		"version":     3,
		"job_name":    "chainjob",
		"run_id":      1,
		"backup_type": "full",
		"created_at":  sameTime,
		"items_done":  1,
		"size_bytes":  100,
	})
	mInc1 := writeManifestFile("chainjob/z-inc1", map[string]any{
		"version":             3,
		"job_name":            "chainjob",
		"run_id":              2,
		"backup_type":         "incremental",
		"parent_storage_path": "chainjob/2026-04-01_120000",
		"created_at":          sameTime,
		"items_done":          1,
		"size_bytes":          50,
	})
	mInc2 := writeManifestFile("chainjob/a-inc2", map[string]any{
		"version":             3,
		"job_name":            "chainjob",
		"run_id":              3,
		"backup_type":         "incremental",
		"parent_storage_path": "chainjob/z-inc1",
		"created_at":          sameTime,
		"items_done":          1,
		"size_bytes":          25,
	})

	imported, err := importCount(r, destID, []map[string]any{mInc2, mInc1, mFull})
	if err != nil || imported != 3 {
		t.Fatalf("ImportBackups = %d, err = %v (want 3)", imported, err)
	}
	job, err := d.GetJobByName("chainjob")
	if err != nil {
		t.Fatal(err)
	}
	rps, err := d.ListRestorePoints(job.ID)
	if err != nil || len(rps) != 3 {
		t.Fatalf("ListRestorePoints = %+v, err = %v", rps, err)
	}
	byPath := map[string]db.RestorePoint{}
	for _, rp := range rps {
		byPath[rp.StoragePath] = rp
	}
	rpFull := byPath["chainjob/2026-04-01_120000"]
	rpInc1 := byPath["chainjob/z-inc1"]
	rpInc2 := byPath["chainjob/a-inc2"]
	if rpInc1.ParentRestorePointID != rpFull.ID {
		t.Fatalf("inc1 parent = %d, want %d", rpInc1.ParentRestorePointID, rpFull.ID)
	}
	if rpInc2.ParentRestorePointID != rpInc1.ID {
		t.Fatalf("inc2 parent = %d, want %d", rpInc2.ParentRestorePointID, rpInc1.ID)
	}

	// Crafted mutual cycle (a -> b, b -> a) must not create a DB parent cycle.
	cA := writeManifestFile("cyclejob/a-inc", map[string]any{
		"version":             3,
		"job_name":            "cyclejob",
		"run_id":              10,
		"backup_type":         "incremental",
		"parent_storage_path": "cyclejob/b-inc",
		"created_at":          sameTime,
		"items_done":          1,
	})
	cB := writeManifestFile("cyclejob/b-inc", map[string]any{
		"version":             3,
		"job_name":            "cyclejob",
		"run_id":              11,
		"backup_type":         "incremental",
		"parent_storage_path": "cyclejob/a-inc",
		"created_at":          sameTime,
		"items_done":          1,
	})
	if n, err := importCount(r, destID, []map[string]any{cA, cB}); err != nil || n != 2 {
		t.Fatalf("ImportBackups(cycle) = %d, err = %v", n, err)
	}
	cJob, err := d.GetJobByName("cyclejob")
	if err != nil {
		t.Fatal(err)
	}
	cRPs, _ := d.ListRestorePoints(cJob.ID)
	for _, rp := range cRPs {
		if _, failure := walkRestoreChain(t.Context(), d, rp, 0); failure != nil {
			t.Fatalf("cyclic parent link persisted for rp %d: %v", rp.ID, failure)
		}
	}
}

func TestDigestOnlyChainRestore_RefusesMissingLatestImageRef(t *testing.T) {
	const (
		imgIDA  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		imgIDB  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		digestA = "docker.io/library/nginx@" + imgIDA
		digestB = "docker.io/library/nginx@" + imgIDB
	)

	for _, tc := range []struct {
		name         string
		verifyBackup bool
		damage       func(t *testing.T, itemDir string)
	}{
		{
			name:         "verify_backup_true_missing_image_ref",
			verifyBackup: true,
			damage: func(t *testing.T, itemDir string) {
				if err := os.Remove(filepath.Join(itemDir, engine.ContainerImageRefFile)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:         "verify_backup_false_missing_image_ref",
			verifyBackup: false,
			damage: func(t *testing.T, itemDir string) {
				if err := os.Remove(filepath.Join(itemDir, engine.ContainerImageRefFile)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:         "verify_backup_false_missing_item_dir",
			verifyBackup: false,
			damage: func(t *testing.T, itemDir string) {
				if err := os.RemoveAll(itemDir); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:         "verify_backup_false_empty_image_ref",
			verifyBackup: false,
			damage: func(t *testing.T, itemDir string) {
				if err := os.WriteFile(filepath.Join(itemDir, engine.ContainerImageRefFile), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			volDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(volDir, "base.txt"), []byte("v1"), 0o600); err != nil {
				t.Fatal(err)
			}

			fake := newFakeMultiContainerDocker()
			spec := fake.addContainer("app", volDir, "nginx:1.27", imgIDA, []string{digestA})
			fake.remote[digestA] = imgIDA
			fake.remoteDigests[digestA] = []string{digestA}
			fake.remote[digestB] = imgIDB
			fake.remoteDigests[digestB] = []string{digestB}

			srv := httptest.NewServer(fake.handler())
			t.Cleanup(srv.Close)
			t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
			t.Setenv("DOCKER_TLS_VERIFY", "")
			t.Setenv("DOCKER_CERT_PATH", "")
			t.Setenv("DOCKER_API_VERSION", "")

			r, d := newTestRunner(t)
			storageRoot := t.TempDir()
			destCfg, _ := json.Marshal(map[string]string{"path": storageRoot})
			destID, err := d.CreateStorageDestination(db.StorageDestination{
				Name:   "local-" + tc.name,
				Type:   "local",
				Config: string(destCfg),
			})
			if err != nil {
				t.Fatal(err)
			}
			jobID, err := d.CreateJob(db.Job{
				Name:                     "missing-ref-" + tc.name,
				StorageDestID:            destID,
				BackupTypeChain:          "incremental",
				Enabled:                  true,
				Compression:              "none",
				Encryption:               "none",
				ContainerMode:            "one_by_one",
				ContainerImageDigestOnly: true,
				VerifyBackup:             tc.verifyBackup,
			})
			if err != nil {
				t.Fatal(err)
			}
			settings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
			if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "app", ItemID: "app", Settings: string(settings)}); err != nil {
				t.Fatal(err)
			}

			r.RunJob(jobID)
			time.Sleep(1100 * time.Millisecond)
			fake.mu.Lock()
			spec.runningImageID = imgIDB
			fake.tags["nginx:1.27"] = imgIDB
			fake.repoDigests[imgIDB] = []string{digestB}
			fake.mu.Unlock()
			if err := os.WriteFile(filepath.Join(volDir, "inc.txt"), []byte("v2"), 0o600); err != nil {
				t.Fatal(err)
			}
			r.RunJob(jobID)

			incRP, err := d.GetLastRestorePoint(jobID)
			if err != nil || incRP.BackupType != "incremental" {
				t.Fatalf("incRP = %+v, err = %v", incRP, err)
			}

			// Damage the latest step's image_ref.json.
			tc.damage(t, filepath.Join(storageRoot, incRP.StoragePath, "app"))

			// Reset volume to sentinel state and clear Docker counters.
			if err := os.WriteFile(filepath.Join(volDir, "base.txt"), []byte("live-untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.createdImages = map[string][]string{}
			fake.pullCalls = nil
			fake.mu.Unlock()

			err = r.RestoreItem(incRP, "app", "container", "", "")
			want := engine.ContainerImageRefFile
			if _, statErr := os.Stat(filepath.Join(storageRoot, incRP.StoragePath, "app")); statErr != nil {
				want = "no longer holds any file of it" // the whole step is gone (#1085)
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("RestoreItem(missing latest image_ref.json) err = %v, want missing %s error", err, want)
			}
			fake.mu.Lock()
			created := append([]string(nil), fake.createdImages["app"]...)
			pulls := append([]string(nil), fake.pullCalls...)
			fake.mu.Unlock()
			if len(created) != 0 || len(pulls) != 0 {
				t.Fatalf("damaged digest-only restore mutated Docker (must not fall back to older digest): created=%v pulls=%v", created, pulls)
			}
			if got, err := os.ReadFile(filepath.Join(volDir, "base.txt")); err != nil || string(got) != "live-untouched" {
				t.Fatalf("live volume mutated during failed restore: %q, %v", got, err)
			}
		})
	}
}

// TestImportBackups_DedupAndMixedVMChainApproval verifies both:
//  1. Consecutive imported deduplicated increments without their base full keep
//     parent links AND are still confirmed by InspectRecovery because each dedup
//     manifest is a complete snapshot (standaloneImportedDedup).
//  2. Mixed VM+container backups on a deduplicated Destination preserve parent
//     links across import so the classic VM increment retains its base full in
//     its restore chain (#665 Greptile round 3).
func TestImportBackups_DedupAndMixedVMChainApproval(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	storageRoot := t.TempDir()
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:         "dedup-import-dest",
		Type:         "local",
		Config:       fmt.Sprintf(`{"path":%q}`, storageRoot),
		DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	writeManifests := func(entries []map[string]any) {
		t.Helper()
		for _, b := range entries {
			sp := b["storage_path"].(string)
			dir := filepath.Join(storageRoot, filepath.FromSlash(sp))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	r := New(d, nil, nil)
	manifestHex1 := strings.Repeat("a", 64)
	manifestHex2 := strings.Repeat("b", 64)

	// Subcase 1: Two consecutive dedup increments imported without their base full.
	dedupOnlyBackups := []map[string]any{
		{
			"version":             float64(2),
			"job_name":            "dedup-import-job",
			"run_id":              float64(1),
			"backup_type":         "incremental",
			"backup_type_chain":   "incremental",
			"storage_path":        "dedup-import-job/2026-12-17_10-00-00",
			"parent_storage_path": "dedup-import-job/2026-12-17_09-00-00",
			"timestamp":           "2026-12-17_10-00-00",
			"created_at":          "2026-12-17T10:00:00Z",
			"items":               []any{map[string]any{"name": "app", "type": "container", "id": "app"}},
			"items_done":          float64(1),
			"size_bytes":          float64(512),
			"item_sizes":          map[string]any{"app": float64(512)},
			"item_manifests":      map[string]any{"app": manifestHex1},
		},
		{
			"version":             float64(2),
			"job_name":            "dedup-import-job",
			"run_id":              float64(2),
			"backup_type":         "incremental",
			"backup_type_chain":   "incremental",
			"storage_path":        "dedup-import-job/2026-12-17_11-00-00",
			"parent_storage_path": "dedup-import-job/2026-12-17_10-00-00",
			"timestamp":           "2026-12-17_11-00-00",
			"created_at":          "2026-12-17T11:00:00Z",
			"items":               []any{map[string]any{"name": "app", "type": "container", "id": "app"}},
			"items_done":          float64(1),
			"size_bytes":          float64(512),
			"item_sizes":          map[string]any{"app": float64(512)},
			"item_manifests":      map[string]any{"app": manifestHex2},
		},
	}
	writeManifests(dedupOnlyBackups)
	if imported, err := importCount(r, destID, dedupOnlyBackups, ""); err != nil || imported != 2 {
		t.Fatalf("ImportBackups(dedup-only) = (%d, %v), want (2, nil)", imported, err)
	}
	job, err := d.GetJobByName("dedup-import-job")
	if err != nil {
		t.Fatalf("GetJobByName: %v", err)
	}
	rps, err := d.ListRestorePoints(job.ID)
	if err != nil || len(rps) != 2 {
		t.Fatalf("ListRestorePoints = (%d, %v), want 2", len(rps), err)
	}
	for _, rp := range rps {
		if rp.ParentRestorePointID != 0 {
			t.Fatalf("pure dedup imported rp %d got ParentRestorePointID=%d, want 0", rp.ID, rp.ParentRestorePointID)
		}
		ev, err := InspectRecovery(t.Context(), d, rp.ID, ItemSelection{ItemType: "container", ItemName: "app"}, func(a storage.Adapter) RecoveryMetadata { return a })
		if err != nil {
			t.Fatalf("InspectRecovery(%d): %v", rp.ID, err)
		}
		if ev.Chain.Status != Confirmed || ev.Chain.Reason != "" {
			t.Fatalf("imported dedup rp %d (parent=%d) chain = %+v, want Confirmed with empty reason", rp.ID, rp.ParentRestorePointID, ev.Chain)
		}
	}

	// Subcase 2: Mixed VM (classic) + container (dedup) job on a dedup destination
	// preserves parent links on import so the VM increment stays connected to its full base.
	mixedBackups := []map[string]any{
		{
			"version":           float64(2),
			"job_name":          "mixed-vm-dedup-job",
			"run_id":            float64(10),
			"backup_type":       "full",
			"backup_type_chain": "incremental",
			"storage_path":      "mixed-vm-dedup-job/2026-12-17_12-00-00",
			"timestamp":         "2026-12-17_12-00-00",
			"created_at":        "2026-12-17T12:00:00Z",
			"items": []any{
				map[string]any{"name": "app", "type": "container", "id": "app"},
				map[string]any{"name": "ubuntu-vm", "type": "vm", "id": "ubuntu-vm"},
			},
			"items_done":     float64(2),
			"size_bytes":     float64(2048),
			"item_sizes":     map[string]any{"app": float64(512), "ubuntu-vm": float64(1536)},
			"item_manifests": map[string]any{"app": manifestHex1},
		},
		{
			"version":             float64(2),
			"job_name":            "mixed-vm-dedup-job",
			"run_id":              float64(11),
			"backup_type":         "incremental",
			"backup_type_chain":   "incremental",
			"storage_path":        "mixed-vm-dedup-job/2026-12-17_13-00-00",
			"parent_storage_path": "mixed-vm-dedup-job/2026-12-17_12-00-00",
			"timestamp":           "2026-12-17_13-00-00",
			"created_at":          "2026-12-17T13:00:00Z",
			"items": []any{
				map[string]any{"name": "app", "type": "container", "id": "app"},
				map[string]any{"name": "ubuntu-vm", "type": "vm", "id": "ubuntu-vm"},
			},
			"items_done":     float64(2),
			"size_bytes":     float64(1024),
			"item_sizes":     map[string]any{"app": float64(512), "ubuntu-vm": float64(512)},
			"item_manifests": map[string]any{"app": manifestHex2},
		},
	}
	writeManifests(mixedBackups)
	if imported, err := importCount(r, destID, mixedBackups, ""); err != nil || imported != 2 {
		t.Fatalf("ImportBackups(mixed) = (%d, %v), want (2, nil)", imported, err)
	}
	mixedJob, err := d.GetJobByName("mixed-vm-dedup-job")
	if err != nil {
		t.Fatalf("GetJobByName(mixed): %v", err)
	}
	mixedRPs, err := d.ListRestorePoints(mixedJob.ID)
	if err != nil || len(mixedRPs) != 2 {
		t.Fatalf("ListRestorePoints(mixed) = (%d, %v), want 2", len(mixedRPs), err)
	}
	var fullRP, incRP db.RestorePoint
	for _, rp := range mixedRPs {
		if rp.BackupType == "full" {
			fullRP = rp
		} else {
			incRP = rp
		}
	}
	if incRP.ParentRestorePointID != fullRP.ID {
		t.Fatalf("mixed VM+dedup incRP.ParentRestorePointID = %d, want fullRP.ID = %d", incRP.ParentRestorePointID, fullRP.ID)
	}
	vmEv, err := InspectRecovery(t.Context(), d, incRP.ID, ItemSelection{ItemType: "vm", ItemName: "ubuntu-vm"}, func(a storage.Adapter) RecoveryMetadata { return a })
	if err != nil {
		t.Fatalf("InspectRecovery(vm): %v", err)
	}
	if vmEv.Chain.Status != Confirmed || len(vmEv.Chain.Steps) != 2 {
		t.Fatalf("mixed VM chain = %+v, want Confirmed with 2 steps [full, inc]", vmEv.Chain)
	}

	// Subcase 3: A long chain (> maxEvidenceChainDepth = 128) of imported
	// deduplicated increments still confirms immediately without hitting depth_limit.
	longJobID, err := d.CreateJob(db.Job{Name: "long-dedup-import", StorageDestID: destID, BackupTypeChain: "incremental", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	longRunID, err := d.CreateJobRun(db.JobRun{JobID: longJobID, Status: db.JobRunStatusImported, BackupType: "incremental"})
	if err != nil {
		t.Fatal(err)
	}
	longMeta, _ := json.Marshal(map[string]any{
		"items":          1,
		"job_name":       "long-dedup-import",
		"backup_type":    "incremental",
		"imported":       true,
		"item_sizes":     map[string]int64{"app": 512},
		"item_manifests": map[string]string{"app": manifestHex2},
	})
	var prevID int64
	for i := range maxEvidenceChainDepth + 5 {
		rpID, err := d.CreateRestorePoint(db.RestorePoint{
			JobRunID:             longRunID,
			JobID:                longJobID,
			StorageDestID:        destID,
			BackupType:           "incremental",
			StoragePath:          fmt.Sprintf("long-dedup-import/run-%03d", i+1),
			Metadata:             string(longMeta),
			SizeBytes:            512,
			ParentRestorePointID: prevID,
		})
		if err != nil {
			t.Fatal(err)
		}
		prevID = rpID
	}
	longEv, err := InspectRecovery(t.Context(), d, prevID, ItemSelection{ItemType: "container", ItemName: "app"}, func(a storage.Adapter) RecoveryMetadata { return a })
	if err != nil {
		t.Fatalf("InspectRecovery(long dedup): %v", err)
	}
	if longEv.Chain.Status != Confirmed || longEv.Chain.Reason != "" || len(longEv.Chain.Steps) != 1 {
		t.Fatalf("long imported dedup chain = %+v, want Confirmed single self-contained step", longEv.Chain)
	}
}
