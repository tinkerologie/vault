package replication

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestSyncSourceDigestOnlyAndUnsupportedImageFormats(t *testing.T) {
	const digestA = "ghcr.io/example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const digestB = "ghcr.io/example/web@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	t.Run("preserves digest-only and legacy archive metadata cleanly", func(t *testing.T) {
		t.Parallel()
		rps := []RemoteRestorePoint{
			{
				ID:          1,
				BackupType:  "full",
				StoragePath: "J/digest-full",
				Metadata:    `{"items":1,"item_image_formats":{"web":"digest"},"item_image_digests":{"web":"` + digestA + `"}}`,
			},
			{
				ID:                   2,
				BackupType:           "incremental",
				StoragePath:          "J/digest-inc",
				ParentRestorePointID: 1,
				Metadata:             `{"items":1,"item_image_formats":{"web":"digest"},"item_image_digests":{"web":"` + digestB + `"}}`,
			},
			{
				ID:          3,
				BackupType:  "full",
				StoragePath: "J/legacy-archive",
				Metadata:    `{"items":1}`,
			},
		}
		var mu sync.Mutex
		listed := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
			case "/api/v1/jobs":
				_ = json.NewEncoder(w).Encode([]RemoteJob{{ID: 5, Name: "J", StorageDestID: 9, ContainerImageDigestOnly: true}})
			case "/api/v1/jobs/5/restore-points":
				_ = json.NewEncoder(w).Encode(rps)
			case "/api/v1/storage/9/list":
				prefix := r.URL.Query().Get("prefix")
				mu.Lock()
				listed[prefix]++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode([]StorageFile{{Name: "config.json", Path: prefix + "/web/config.json", Size: 2}})
			case "/api/v1/storage/9/files":
				_, _ = w.Write([]byte("{}"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		d, srcID := setup585(t, srv.URL)
		res, err := NewSyncer(d, nil).SyncSource(srcID, nil)
		if err != nil {
			t.Fatalf("SyncSource: %v", err)
		}
		if res.RestorePointsNew != 3 || res.JobsFailed != 0 {
			t.Fatalf("SyncSource result = %+v, want 3 synced and 0 failed", res)
		}
		src, _ := d.GetReplicationSource(srcID)
		if src.LastSyncStatus != "success" {
			t.Fatalf("LastSyncStatus = %q, want success", src.LastSyncStatus)
		}

		job, err := d.GetJobByName("[P] J")
		if err != nil {
			t.Fatalf("GetJobByName: %v", err)
		}
		localRPs, err := d.ListRestorePoints(job.ID)
		if err != nil || len(localRPs) != 3 {
			t.Fatalf("ListRestorePoints = %d, %v; want 3", len(localRPs), err)
		}
		byPath := map[string]db.RestorePoint{}
		for _, rp := range localRPs {
			byPath[rp.StoragePath] = rp
		}
		fullRP := byPath["J/digest-full"]
		incRP := byPath["J/digest-inc"]
		if fullRP.ItemImageFormats()["web"] != db.ImageFormatDigest || fullRP.ItemImageDigests()["web"] != digestA {
			t.Errorf("fullRP metadata lost digest info: formats=%v digests=%v", fullRP.ItemImageFormats(), fullRP.ItemImageDigests())
		}
		if incRP.ItemImageFormats()["web"] != db.ImageFormatDigest || incRP.ItemImageDigests()["web"] != digestB {
			t.Errorf("incRP metadata lost digest info: formats=%v digests=%v", incRP.ItemImageFormats(), incRP.ItemImageDigests())
		}
		if incRP.ParentRestorePointID != fullRP.ID || fullRP.ID == 0 {
			t.Errorf("incRP parent = %d, want fullRP %d", incRP.ParentRestorePointID, fullRP.ID)
		}
	})

	t.Run("skips unsupported future formats with upgrade warning while syncing valid points", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		rps := []RemoteRestorePoint{
			{
				ID:          10,
				BackupType:  "full",
				StoragePath: "J/valid-digest",
				Metadata:    `{"items":1,"item_image_formats":{"web":"digest"},"item_image_digests":{"web":"` + digestA + `"}}`,
			},
			{
				ID:          11,
				BackupType:  "full",
				StoragePath: "J/future-oci-v2",
				Metadata:    `{"items":1,"item_image_formats":{"web":"oci-v2"}}`,
			},
			{
				ID:                   12,
				BackupType:           "incremental",
				StoragePath:          "J/future-oci-v2-child",
				ParentRestorePointID: 11,
				Metadata:             `{"items":1,"item_image_formats":{"web":"digest"}}`,
			},
			{
				ID:          13,
				BackupType:  "full",
				StoragePath: "J/malformed-number",
				Metadata:    `{"items":1,"item_image_formats":{"web":99}}`,
			},
			{
				ID:          14,
				BackupType:  "full",
				StoragePath: "J/malformed-non-object",
				Metadata:    `{"items":1,"item_image_formats":"oci-v2"}`,
			},
			{
				ID:          16,
				BackupType:  "full",
				StoragePath: "J/malformed-array",
				Metadata:    `{"items":1,"item_image_formats":["oci-v2"]}`,
			},
			{
				ID:          15,
				BackupType:  "full",
				StoragePath: "J/valid-archive",
				Metadata:    `{"items":1,"item_image_formats":{"web":"archive"}}`,
			},
		}
		var mu sync.Mutex
		listed := map[string]int{}
		downloaded := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
			case "/api/v1/jobs":
				_ = json.NewEncoder(w).Encode([]RemoteJob{{ID: 5, Name: "J", StorageDestID: 9}})
			case "/api/v1/jobs/5/restore-points":
				_ = json.NewEncoder(w).Encode(rps)
			case "/api/v1/storage/9/list":
				prefix := r.URL.Query().Get("prefix")
				mu.Lock()
				listed[prefix]++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode([]StorageFile{{Name: "f", Path: prefix + "/f", Size: 1}})
			case "/api/v1/storage/9/files":
				p := r.URL.Query().Get("path")
				mu.Lock()
				downloaded[p]++
				mu.Unlock()
				_, _ = w.Write([]byte("x"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		d := openTestDB(t)
		storageDir := t.TempDir()
		destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "l", Type: "local", Config: `{"path":"` + storageDir + `"}`})
		if err != nil {
			t.Fatal(err)
		}
		srcID, err := d.CreateReplicationSource(db.ReplicationSource{Name: "P", URL: srv.URL, StorageDestID: destID})
		if err != nil {
			t.Fatal(err)
		}

		res, err := NewSyncer(d, nil).SyncSource(srcID, nil)
		if err != nil {
			t.Fatalf("SyncSource: %v", err)
		}
		if res.RestorePointsNew != 2 || res.JobsFailed != 1 {
			t.Fatalf("SyncSource result = %+v, want 2 valid points synced and 1 job partial/failed", res)
		}
		src, _ := d.GetReplicationSource(srcID)
		if src.LastSyncStatus != "partial" {
			t.Fatalf("LastSyncStatus = %q, want partial", src.LastSyncStatus)
		}

		// Unsupported points must NEVER have been listed, downloaded, or written to local storage.
		for _, bad := range []string{"J/future-oci-v2", "J/future-oci-v2-child", "J/malformed-number", "J/malformed-non-object", "J/malformed-array"} {
			if listed[bad] != 0 {
				t.Errorf("unsupported point %s was listed %d times", bad, listed[bad])
			}
			if downloaded[bad+"/f"] != 0 {
				t.Errorf("unsupported point %s was downloaded %d times", bad, downloaded[bad+"/f"])
			}
			if _, statErr := os.Stat(filepath.Join(storageDir, filepath.FromSlash(bad))); !os.IsNotExist(statErr) {
				t.Errorf("unsupported point %s left files on local storage", bad)
			}
		}

		// Valid points must have synced with metadata intact.
		job, err := d.GetJobByName("[P] J")
		if err != nil {
			t.Fatalf("GetJobByName: %v", err)
		}
		localRPs, err := d.ListRestorePoints(job.ID)
		if err != nil || len(localRPs) != 2 {
			t.Fatalf("ListRestorePoints = %d, %v; want 2", len(localRPs), err)
		}
		byPath := map[string]db.RestorePoint{}
		for _, rp := range localRPs {
			byPath[rp.StoragePath] = rp
		}
		if byPath["J/valid-digest"].ItemImageFormats()["web"] != db.ImageFormatDigest {
			t.Errorf("valid-digest missing digest format: %v", byPath["J/valid-digest"].ItemImageFormats())
		}
		if byPath["J/valid-archive"].ItemImageFormats()["web"] != db.ImageFormatArchive {
			t.Errorf("valid-archive missing archive format: %v", byPath["J/valid-archive"].ItemImageFormats())
		}

		// Verify explicit upgrade warning in structured logs.
		logStr := logs.String()
		for _, needle := range []string{"level=WARN", "oci-v2", "upgrade Vault"} {
			if !strings.Contains(logStr, needle) {
				t.Errorf("sync logs missing %q:\n%s", needle, logStr)
			}
		}
	})

	t.Run("unsupportedImageFormat returns typed ErrUnsupportedImageFormat", func(t *testing.T) {
		t.Parallel()
		if err := unsupportedImageFormat(RemoteRestorePoint{Metadata: `{"item_image_formats":{"web":"oci-v2"}}`}); !errors.Is(err, ErrUnsupportedImageFormat) || !strings.Contains(err.Error(), "upgrade Vault") {
			t.Errorf("unsupportedImageFormat(oci-v2) = %v, want ErrUnsupportedImageFormat with upgrade hint", err)
		}
		if err := unsupportedImageFormat(RemoteRestorePoint{Metadata: `{"item_image_formats":"bad"}`}); !errors.Is(err, ErrUnsupportedImageFormat) {
			t.Errorf("unsupportedImageFormat(non-object) = %v, want ErrUnsupportedImageFormat", err)
		}
		if err := unsupportedImageFormat(RemoteRestorePoint{Metadata: `{"item_image_formats":{"web":"digest","db":"archive"}}`}); err != nil {
			t.Errorf("unsupportedImageFormat(valid) = %v, want nil", err)
		}
		if err := unsupportedImageFormat(RemoteRestorePoint{}); err != nil {
			t.Errorf("unsupportedImageFormat(empty) = %v, want nil", err)
		}
	})
}
