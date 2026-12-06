package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Issue 9: Orphan scanning / deletion on an original writable local destination
// that overlaps a read-only legacy destination (including via symlink) must NEVER
// flag or delete repaired legacy archives.
func TestOrphanScan_ExcludesReadOnlyLegacySourcePaths(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	sharedRoot := filepath.Join(tmp, "appdata-backups")
	legacySetDir := filepath.Join(sharedRoot, "ab_20260401_030000")
	if err := os.MkdirAll(legacySetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyArchive := filepath.Join(legacySetDir, "plex.tar.gz")
	if err := os.WriteFile(legacyArchive, []byte("legacy-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Original writable destination pointing to the exact same directory (the repair scenario).
	origCfg, _ := json.Marshal(map[string]string{"path": sharedRoot})
	origDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Original Writable Dest",
		Type:   "local",
		Config: string(origCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	origDest, err := database.GetStorageDestination(origDestID)
	if err != nil {
		t.Fatal(err)
	}

	// Repaired read-only legacy destination pointing via a symlink alias to the same directory.
	symlinkRoot := filepath.Join(tmp, "legacy-symlink")
	if err := os.Symlink(sharedRoot, symlinkRoot); err != nil {
		t.Fatal(err)
	}
	legacyCfg, _ := json.Marshal(map[string]string{"path": symlinkRoot})
	if _, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "AppData Backup (Legacy)",
		Type:            "local",
		Config:          string(legacyCfg),
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	}); err != nil {
		t.Fatal(err)
	}

	r := New(database, nil, nil)
	orphans, totalBytes, err := r.ScanStorageOrphans(origDest)
	if err != nil {
		t.Fatalf("ScanStorageOrphans: %v", err)
	}
	if len(orphans) != 0 || totalBytes != 0 {
		t.Fatalf("expected 0 orphans on writable destination overlapping legacy source, got %v (%d bytes)", orphans, totalBytes)
	}

	deleted, errs := r.DeleteStorageOrphans(origDest, []string{"ab_20260401_030000/plex.tar.gz"})
	if deleted != 0 {
		t.Fatalf("expected 0 deletions, got %d (errs=%v)", deleted, errs)
	}
	if _, statErr := os.Stat(legacyArchive); statErr != nil {
		t.Fatalf("legacy archive must still exist on disk: %v", statErr)
	}
}

// Issue 10: Per-item no_stop=true propagates to the container engine in one_by_one
// mode so containers with dontStop="yes" stay running during backup.
func TestRunJob_ContainerNoStopPropagatesInOneByOneMode(t *testing.T) {
	var stopCalls atomic.Int32
	containerID := "nostop-container"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": containerID, "Names": []string{"/" + containerID}, "State": "running"}})
		case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         containerID,
				"Name":       "/" + containerID,
				"Config":     map[string]any{"Image": "fake:latest"},
				"HostConfig": map[string]any{},
				"State":      map[string]any{"Running": true, "Status": "running"},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/stop"):
			stopCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	destDir := filepath.Join(tmp, "dest")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]string{"path": destDir})
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "local-dest",
		Type:   "local",
		Config: string(cfgBytes),
	})
	if err != nil {
		t.Fatal(err)
	}

	jobID, err := database.CreateJob(db.Job{
		Name:            "one-by-one-nostop",
		Enabled:         true,
		BackupTypeChain: "full",
		ContainerMode:   "one_by_one",
		StorageDestID:   destID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "container",
		ItemName: containerID,
		ItemID:   containerID,
		Settings: `{"no_stop":true,"appdata_only":true}`,
	}); err != nil {
		t.Fatal(err)
	}

	r := New(database, nil, nil)
	r.RunJob(jobID)

	if stopCalls.Load() != 0 {
		t.Fatalf("expected 0 Docker /stop calls when item has no_stop=true, got %d", stopCalls.Load())
	}
}

// Issue 15 / 22: RunJob (scheduled trigger) must refuse to execute a job with
// ScheduleLocked=true as defense-in-depth.
func TestRunJob_RefusesScheduleLockedJob(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	destDir := filepath.Join(tmp, "dest")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]string{"path": destDir})
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "prod-dest",
		Type:   "local",
		Config: string(cfgBytes),
	})
	if err != nil {
		t.Fatal(err)
	}

	jobID, err := database.CreateJob(db.Job{
		Name:               "Locked Production Job",
		Enabled:            false,
		BackupTypeChain:    "full",
		StorageDestID:      destID,
		JobKind:            db.JobKindMigrationProduction,
		MigrationSessionID: 1,
		ScheduleLocked:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	r := New(database, nil, nil)
	r.RunJob(jobID)

	runs, err := database.GetJobRuns(jobID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 runs for schedule-locked job on scheduled trigger, got %d", len(runs))
	}
}
