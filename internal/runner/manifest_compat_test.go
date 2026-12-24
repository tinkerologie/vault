package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

func readManifestJSON(t *testing.T, storageDir, storagePath string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(storageDir, filepath.FromSlash(storagePath), "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json at %s: %v", storagePath, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json at %s: %v", storagePath, err)
	}
	return m
}

func TestRunner_ConditionalManifestVersionV2VsV3(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "app.conf"), []byte("hello=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	canonicalDigest := "ghcr.io/example/web@" + runnerTestDigestA
	fake := newFakeDockerDigestServer("web", volDir, "ghcr.io/example/web:latest", "sha256:img-v1", []string{canonicalDigest})
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	t.Run("classic digest-only writes manifest v3 with item_image_formats and digests", func(t *testing.T) {
		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		cfg, _ := json.Marshal(map[string]string{"path": storageDir})
		destID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "classic-v3", Type: "local", Config: string(cfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		jobID, err := d.CreateJob(db.Job{
			Name:                     "digest-v3-job",
			Enabled:                  true,
			BackupTypeChain:          "full",
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
			StorageDestID:            destID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id"}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)
		rps, err := d.ListRestorePoints(jobID)
		if err != nil || len(rps) != 1 {
			t.Fatalf("ListRestorePoints = %d, %v; want 1", len(rps), err)
		}
		m := readManifestJSON(t, storageDir, rps[0].StoragePath)
		if got, _ := m["version"].(float64); int(got) != 3 {
			t.Fatalf("manifest version = %v, want 3", m["version"])
		}
		formats, _ := m["item_image_formats"].(map[string]any)
		if formats["web"] != db.ImageFormatDigest {
			t.Fatalf("manifest item_image_formats = %v, want web=digest", formats)
		}
		digests, _ := m["item_image_digests"].(map[string]any)
		if digests["web"] != canonicalDigest {
			t.Fatalf("manifest item_image_digests = %v, want web=%s", digests, canonicalDigest)
		}
	})

	t.Run("classic archive-only writes manifest v2", func(t *testing.T) {
		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		cfg, _ := json.Marshal(map[string]string{"path": storageDir})
		destID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "classic-v2", Type: "local", Config: string(cfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		jobID, err := d.CreateJob(db.Job{
			Name:                     "archive-v2-job",
			Enabled:                  true,
			BackupTypeChain:          "full",
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: false,
			StorageDestID:            destID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id"}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)
		rps, err := d.ListRestorePoints(jobID)
		if err != nil || len(rps) != 1 {
			t.Fatalf("ListRestorePoints = %d, %v; want 1", len(rps), err)
		}
		m := readManifestJSON(t, storageDir, rps[0].StoragePath)
		if got, _ := m["version"].(float64); int(got) != 2 {
			t.Fatalf("manifest version = %v, want 2 for archive-only run", m["version"])
		}
	})

	t.Run("opted-in job with digest-less fallback writes manifest v2", func(t *testing.T) {
		localFake := newFakeDockerDigestServer("localapp", volDir, "local/custom:dev", "sha256:local-only", nil)
		localSrv := httptest.NewServer(localFake.handler())
		defer localSrv.Close()
		t.Setenv("DOCKER_HOST", localSrv.URL)

		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		cfg, _ := json.Marshal(map[string]string{"path": storageDir})
		destID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "classic-fallback-v2", Type: "local", Config: string(cfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		jobID, err := d.CreateJob(db.Job{
			Name:                     "fallback-v2-job",
			Enabled:                  true,
			BackupTypeChain:          "full",
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
			StorageDestID:            destID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "localapp", ItemID: "localapp-id"}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)
		rps, err := d.ListRestorePoints(jobID)
		if err != nil || len(rps) != 1 {
			t.Fatalf("ListRestorePoints = %d, %v; want 1", len(rps), err)
		}
		m := readManifestJSON(t, storageDir, rps[0].StoragePath)
		if got, _ := m["version"].(float64); int(got) != 2 {
			t.Fatalf("manifest version = %v, want 2 when all containers fell back to archive", m["version"])
		}
	})

	t.Run("fanout writes v3 on classic digest destination and v2 on dedup destination", func(t *testing.T) {
		r, d := newTestRunner(t)
		r.serverKey = []byte("0123456789abcdef0123456789abcdef")

		classicDir := t.TempDir()
		classicCfg, _ := json.Marshal(map[string]string{"path": classicDir})
		classicDestID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "fanout-classic", Type: "local", Config: string(classicCfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		dedupDir := t.TempDir()
		dedupCfg, _ := json.Marshal(map[string]string{"path": dedupDir})
		dedupDestID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "fanout-dedup", Type: "local", Config: string(dedupCfg), DedupEnabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		jobID, err := d.CreateJob(db.Job{
			Name:                     "fanout-v3-v2-job",
			Enabled:                  true,
			BackupTypeChain:          "full",
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
			StorageDestID:            classicDestID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{
			{StorageDestID: dedupDestID, InheritRetention: true},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id"}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)

		classicRPs, err := d.ListRestorePointsForDest(context.Background(), jobID, classicDestID)
		if err != nil || len(classicRPs) != 1 {
			t.Fatalf("classicRPs = %d, %v", len(classicRPs), err)
		}
		classicM := readManifestJSON(t, classicDir, classicRPs[0].StoragePath)
		if got, _ := classicM["version"].(float64); int(got) != 3 {
			t.Fatalf("classic fanout manifest version = %v, want 3", classicM["version"])
		}
		if fmts, _ := classicM["item_image_formats"].(map[string]any); fmts["web"] != db.ImageFormatDigest {
			t.Fatalf("classic fanout item_image_formats = %v, want web=digest", fmts)
		}

		dedupDest, err := d.GetStorageDestination(dedupDestID)
		if err != nil {
			t.Fatal(err)
		}
		dedupScanned, err := r.ScanStorageManifests(dedupDest)
		if err != nil || len(dedupScanned) != 1 {
			t.Fatalf("ScanStorageManifests(dedup) = %d, %v", len(dedupScanned), err)
		}
		if got, _ := dedupScanned[0]["version"].(float64); int(got) != 2 {
			t.Fatalf("dedup fanout manifest version = %v, want 2", dedupScanned[0]["version"])
		}
		if _, has := dedupScanned[0]["item_image_formats"]; has {
			t.Fatalf("dedup fanout manifest should not carry classic item_image_formats: %v", dedupScanned[0]["item_image_formats"])
		}
	})
}

func TestRunner_ScanAndImportCompatibilityGatingAndMetadataPropagation(t *testing.T) {
	r, d := newTestRunner(t)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "compat-scan-dest", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	dest, err := d.GetStorageDestination(destID)
	if err != nil {
		t.Fatal(err)
	}

	canonicalDigest := "ghcr.io/example/web@" + runnerTestDigestA
	writeRawManifest := func(relPath string, payload []byte) {
		t.Helper()
		fullDir := filepath.Join(storageDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(fullDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fullDir, "manifest.json"), payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeObjManifest := func(relPath string, m map[string]any) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		writeRawManifest(relPath, raw)
	}

	validDigestManifest := map[string]any{
		"version":                     3,
		"job_name":                    "digest-job",
		"run_id":                      1,
		"backup_type":                 "full",
		"backup_type_chain":           "incremental",
		"container_image_digest_only": true,
		"items_done":                  2,
		"items": []map[string]any{
			{"name": "web", "type": "container", "id": "web-id"},
			{"name": "localapp", "type": "container", "id": "local-id"},
		},
		"item_image_formats": map[string]any{
			"web":      "digest",
			"localapp": "archive",
		},
		"item_image_digests": map[string]any{
			"web": canonicalDigest,
		},
		"created_at": "2026-04-01T00:00:00Z",
	}
	validArchiveManifest := map[string]any{
		"version":           2,
		"job_name":          "legacy-archive-job",
		"run_id":            2,
		"backup_type":       "full",
		"backup_type_chain": "full",
		"items_done":        1,
		"items": []map[string]any{
			{"name": "db", "type": "container", "id": "db-id"},
		},
		"created_at": "2026-04-01T01:00:00Z",
	}
	futureVersionManifest := map[string]any{
		"version":     4,
		"job_name":    "future-v4-job",
		"run_id":      3,
		"items_done":  1,
		"backup_type": "full",
	}
	unsupportedFmtManifest := map[string]any{
		"version":            3,
		"job_name":           "future-fmt-job",
		"run_id":             4,
		"items_done":         1,
		"backup_type":        "full",
		"item_image_formats": map[string]any{"web": "oci-v2"},
	}
	malformedValManifest := map[string]any{
		"version":            3,
		"job_name":           "malformed-val-job",
		"run_id":             5,
		"items_done":         1,
		"backup_type":        "full",
		"item_image_formats": map[string]any{"web": 42},
	}
	malformedObjManifest := map[string]any{
		"version":            3,
		"job_name":           "malformed-obj-job",
		"run_id":             6,
		"items_done":         1,
		"backup_type":        "full",
		"item_image_formats": "oci-v2",
	}

	writeObjManifest("digest-job/2026-04-01_000000", validDigestManifest)
	writeObjManifest("legacy-archive-job/2026-04-01_010000", validArchiveManifest)
	writeObjManifest("future-v4-job/2026-04-01_020000", futureVersionManifest)
	writeObjManifest("future-fmt-job/2026-04-01_030000", unsupportedFmtManifest)
	writeObjManifest("malformed-val-job/2026-04-01_040000", malformedValManifest)
	writeObjManifest("malformed-obj-job/2026-04-01_050000", malformedObjManifest)

	// Also seed an age-encrypted manifest with an unsupported image format.
	passphrase := "compat-test-passphrase"
	encPlain, _ := json.Marshal(map[string]any{
		"version":            3,
		"job_name":           "enc-future-fmt-job",
		"run_id":             7,
		"items_done":         1,
		"backup_type":        "full",
		"encryption":         "age",
		"item_image_formats": map[string]any{"web": "future-enc-fmt"},
	})
	encReader, err := crypto.EncryptReader(passphrase, bytes.NewReader(encPlain))
	if err != nil {
		t.Fatal(err)
	}
	cipherBytes, err := io.ReadAll(encReader)
	_ = encReader.Close()
	if err != nil {
		t.Fatal(err)
	}
	envBytes, err := encodeManifestEnvelope("age", "age", cipherBytes)
	if err != nil {
		t.Fatal(err)
	}
	writeRawManifest("enc-future-fmt-job/2026-04-01_060000", envBytes)

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	scanned, err := r.ScanStorageManifests(dest, passphrase)
	if err != nil {
		t.Fatalf("ScanStorageManifests: %v", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("scanned count = %d, want 2 (valid digest v3 + legacy archive v2); got %+v", len(scanned), scanned)
	}
	scanLogs := logBuf.String()
	for _, needle := range []string{"oci-v2", "future-enc-fmt", "upgrade Vault"} {
		if !strings.Contains(scanLogs, needle) {
			t.Errorf("scan logs missing %q:\n%s", needle, scanLogs)
		}
	}

	imported, err := importCount(r, destID, scanned, passphrase)
	if err != nil {
		t.Fatalf("ImportBackups(scanned): %v", err)
	}
	if imported != 2 {
		t.Fatalf("imported = %d, want 2", imported)
	}

	// Verify imported digest-only restore point preserved item_image_formats & item_image_digests.
	digestJob, err := d.GetJobByName("digest-job")
	if err != nil {
		t.Fatalf("GetJobByName(digest-job): %v", err)
	}
	if !digestJob.ContainerImageDigestOnly {
		t.Errorf("imported digest-job ContainerImageDigestOnly = false, want true")
	}
	rps, err := d.ListRestorePoints(digestJob.ID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("digest-job restore points = %d, %v; want 1", len(rps), err)
	}
	gotFormats := rps[0].ItemImageFormats()
	if gotFormats["web"] != db.ImageFormatDigest || gotFormats["localapp"] != db.ImageFormatArchive {
		t.Fatalf("imported RP ItemImageFormats() = %v, want web=digest, localapp=archive", gotFormats)
	}
	gotDigests := rps[0].ItemImageDigests()
	if gotDigests["web"] != canonicalDigest {
		t.Fatalf("imported RP ItemImageDigests() = %v, want web=%s", gotDigests, canonicalDigest)
	}

	// Also verify direct ImportBackups skips unsupported manifests (both plaintext & encrypted placeholder)
	// with upgrade warnings while still importing a valid manifest in the same batch.
	validExtra := map[string]any{
		"version":            float64(3),
		"job_name":           "direct-valid-job",
		"run_id":             float64(8),
		"items_done":         float64(1),
		"storage_path":       "direct-valid-job/2026-04-01_070000",
		"backup_type":        "full",
		"item_image_formats": map[string]any{"web": "digest"},
		"item_image_digests": map[string]any{"web": canonicalDigest},
	}
	writeObjManifest("direct-valid-job/2026-04-01_070000", validExtra)

	logBuf.Reset()
	directBatch := []map[string]any{
		{
			"version":            float64(3),
			"job_name":           "future-fmt-job",
			"storage_path":       "future-fmt-job/2026-04-01_030000",
			"backup_type":        "full",
			"item_image_formats": map[string]any{"web": "oci-v2"},
		},
		{
			"job_name":     "enc-future-fmt-job",
			"storage_path": "enc-future-fmt-job/2026-04-01_060000",
			"encrypted":    true,
			"key":          "age",
			"algo":         "age",
		},
		validExtra,
	}
	directImported, err := importCount(r, destID, directBatch, passphrase)
	if err != nil {
		t.Fatalf("ImportBackups(directBatch): %v", err)
	}
	if directImported != 1 {
		t.Fatalf("directImported = %d, want 1; logs:\n%s", directImported, logBuf.String())
	}
	importLogs := logBuf.String()
	for _, needle := range []string{"oci-v2", "future-enc-fmt", "upgrade Vault"} {
		if !strings.Contains(importLogs, needle) {
			t.Errorf("import logs missing %q:\n%s", needle, importLogs)
		}
	}
	if _, err := d.GetJobByName("future-fmt-job"); err == nil {
		t.Fatal("future-fmt-job should not have been created")
	}
	if _, err := d.GetJobByName("enc-future-fmt-job"); err == nil {
		t.Fatal("enc-future-fmt-job should not have been created")
	}
	directJob, err := d.GetJobByName("direct-valid-job")
	if err != nil {
		t.Fatalf("direct-valid-job should have been imported: %v", err)
	}
	directRPs, err := d.ListRestorePoints(directJob.ID)
	if err != nil || len(directRPs) != 1 || directRPs[0].ItemImageFormats()["web"] != db.ImageFormatDigest {
		t.Fatalf("direct-valid-job RPs = %+v, err = %v", directRPs, err)
	}
}

func TestRunner_CatalogueRestoreAndPreflightFailFastOnUnsupportedImageFormat(t *testing.T) {
	var dockerCalls atomic.Int64
	dockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dockerCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dockerSrv.Close()
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	r, d := newTestRunner(t)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "failfast-dest", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:          "failfast-job",
		Enabled:       true,
		Compression:   "none",
		Encryption:    "none",
		ContainerMode: "one_by_one",
		StorageDestID: destID,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}

	// Prepare workload target directory with sentinel file.
	workloadDir := t.TempDir()
	sentinelPath := filepath.Join(workloadDir, "sentinel.txt")
	if err := os.WriteFile(sentinelPath, []byte("untouched-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkUntouched := func(t *testing.T) {
		t.Helper()
		if got := dockerCalls.Load(); got != 0 {
			t.Fatalf("Docker API was called %d times, want 0", got)
		}
		data, err := os.ReadFile(sentinelPath)
		if err != nil || string(data) != "untouched-v1" {
			t.Fatalf("sentinel file altered: data=%q err=%v", string(data), err)
		}
	}

	// Create storage directories so PreflightRestore "present" check can pass when testing preflight.
	makeStorageDir := func(rel string) {
		p := filepath.Join(storageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "placeholder"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	makeStorageDir("failfast-job/rp-unsupported")
	rpUnsupportedID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID,
		JobID:         jobID,
		StorageDestID: destID,
		BackupType:    "full",
		StoragePath:   "failfast-job/rp-unsupported",
		Metadata:      `{"items":1,"item_sizes":{"web":100},"item_image_formats":{"web":"oci-v2"}}`,
		SizeBytes:     100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpUnsupported, _ := d.GetRestorePoint(rpUnsupportedID)

	makeStorageDir("failfast-job/rp-malformed")
	rpMalformedID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID,
		JobID:         jobID,
		StorageDestID: destID,
		BackupType:    "full",
		StoragePath:   "failfast-job/rp-malformed",
		Metadata:      `{"items":1,"item_image_formats":"oci-v2"}`,
		SizeBytes:     100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpMalformed, _ := d.GetRestorePoint(rpMalformedID)

	makeStorageDir("failfast-job/rp-child")
	rpChildID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:             runID,
		JobID:                jobID,
		StorageDestID:        destID,
		BackupType:           "incremental",
		ParentRestorePointID: rpUnsupportedID,
		StoragePath:          "failfast-job/rp-child",
		Metadata:             `{"items":1,"item_sizes":{"web":50},"item_image_formats":{"web":"digest"}}`,
		SizeBytes:            50,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpChild, _ := d.GetRestorePoint(rpChildID)

	makeStorageDir("failfast-job/rp-supported")
	rpSupportedID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID,
		JobID:         jobID,
		StorageDestID: destID,
		BackupType:    "full",
		StoragePath:   "failfast-job/rp-supported",
		Metadata:      `{"items":1,"item_sizes":{"web":100},"item_image_formats":{"web":"digest"}}`,
		SizeBytes:     100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpSupported, _ := d.GetRestorePoint(rpSupportedID)

	t.Run("RestoreItem fails fast on unsupported full RP", func(t *testing.T) {
		err := r.RestoreItem(rpUnsupported, "web", "container", workloadDir, "")
		if !errors.Is(err, ErrUnsupportedImageFormat) || !strings.Contains(err.Error(), "upgrade Vault") {
			t.Fatalf("RestoreItem(unsupported) = %v, want ErrUnsupportedImageFormat with upgrade hint", err)
		}
		checkUntouched(t)
	})

	t.Run("RestoreItem fails fast on malformed item_image_formats", func(t *testing.T) {
		err := r.RestoreItem(rpMalformed, "web", "container", workloadDir, "")
		if !errors.Is(err, ErrUnsupportedImageFormat) {
			t.Fatalf("RestoreItem(malformed) = %v, want ErrUnsupportedImageFormat", err)
		}
		checkUntouched(t)
	})

	t.Run("RestoreItem fails fast on incremental chain with unsupported ancestor", func(t *testing.T) {
		err := r.RestoreItem(rpChild, "web", "container", workloadDir, "")
		if !errors.Is(err, ErrUnsupportedImageFormat) || !strings.Contains(err.Error(), "upgrade Vault") {
			t.Fatalf("RestoreItem(chain with unsupported ancestor) = %v, want ErrUnsupportedImageFormat", err)
		}
		checkUntouched(t)
	})

	t.Run("restoreSinglePoint fails fast before staging", func(t *testing.T) {
		err := r.restoreSinglePoint(context.Background(), rpUnsupported, "web", "container", workloadDir, "", nil, false, restoreProgressReporter{})
		if !errors.Is(err, ErrUnsupportedImageFormat) {
			t.Fatalf("restoreSinglePoint(unsupported) = %v, want ErrUnsupportedImageFormat", err)
		}
		checkUntouched(t)
	})

	t.Run("PreflightRestore blocks unsupported point and chain, allows supported digest point", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rp   db.RestorePoint
			opts PreflightRestoreOptions
		}{
			{"whole-point unsupported", rpUnsupported, PreflightRestoreOptions{}},
			{"item-scoped unsupported", rpUnsupported, PreflightRestoreOptions{Items: []string{"web"}}},
			{"chain ancestor unsupported", rpChild, PreflightRestoreOptions{Items: []string{"web"}}},
			{"malformed metadata", rpMalformed, PreflightRestoreOptions{}},
		} {
			res := r.PreflightRestore(t.Context(), job, tc.rp, tc.opts)
			if res.OK {
				t.Errorf("%s: PreflightRestore OK = true, want false; checks=%+v", tc.name, res.Checks)
			}
			foundFail := false
			for _, c := range res.Checks {
				if c.ID == "image_format" && c.Status == "fail" && strings.Contains(c.Detail, "upgrade Vault") {
					foundFail = true
				}
			}
			if !foundFail {
				t.Errorf("%s: PreflightRestore missing failing image_format check with upgrade hint: %+v", tc.name, res.Checks)
			}
		}

		okRes := r.PreflightRestore(t.Context(), job, rpSupported, PreflightRestoreOptions{Items: []string{"web"}})
		if !okRes.OK {
			t.Errorf("supported digest RP PreflightRestore OK = false, checks=%+v", okRes.Checks)
		}
		wholeOKRes := r.PreflightRestore(t.Context(), job, rpSupported, PreflightRestoreOptions{})
		if !wholeOKRes.OK {
			t.Errorf("supported digest RP whole-point PreflightRestore OK = false, checks=%+v", wholeOKRes.Checks)
		}
		// Unrelated item on a mixed RP with an unsupported container should not be blocked.
		otherRes := r.PreflightRestore(t.Context(), job, rpUnsupported, PreflightRestoreOptions{Items: []string{"other-folder"}})
		if !otherRes.OK {
			t.Errorf("unrelated item on mixed RP PreflightRestore OK = false, checks=%+v", otherRes.Checks)
		}
		checkUntouched(t)
	})
}
