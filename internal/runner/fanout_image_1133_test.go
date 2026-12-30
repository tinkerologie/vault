package runner

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// The Restore Points from before #1133 have no image on the Deduplicated Destination.
// The next incremental backup adds it, also when the image did not change.
func TestIncrementalFanoutAddsAMissingImage(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "f"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := newFakeDockerDigestServer("own", volDir, "own:dev", "sha256:own-v1", []string{"own@" + runnerTestDigestA})
	fake.created = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	dest := func(name string, dedup bool) int64 {
		cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
		id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "local", Config: string(cfg), DedupEnabled: dedup})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	classic, dedupID := dest("classic", false), dest("dedup", true)
	jobID, err := d.CreateJob(db.Job{Name: "own", StorageDestID: classic, BackupTypeChain: "incremental", Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "one_by_one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{{StorageDestID: dedupID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "own", ItemID: "own-id", Settings: `{"no_stop":true,"appdata_only":false}`}); err != nil {
		t.Fatal(err)
	}
	hasImage := func() bool {
		t.Helper()
		runs, err := d.GetJobRuns(jobID, 1)
		if err != nil || runs[0].Status != "completed" {
			t.Fatalf("runs = %+v, err = %v", runs, err)
		}
		rp, err := d.GetLastRestorePointForDest(jobID, dedupID)
		if err != nil {
			t.Fatal(err)
		}
		target, err := d.GetStorageDestination(dedupID)
		if err != nil {
			t.Fatal(err)
		}
		get, closeRepo, err := r.OpenDedupManifestsContext(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}
		defer closeRepo()
		id, _, _ := rp.ItemManifest("own")
		m, err := get(id)
		if err != nil {
			t.Fatal(err)
		}
		return engine.HasContainerImage(m)
	}

	r.RunJobManual(jobID)
	if hasImage() {
		t.Fatal("an image that a registry has was stored")
	}
	// The Classic parent is the earlier one, so it decides what did not change.
	if _, err := d.Exec(`UPDATE restore_points SET created_at = datetime('now', '-10 minutes') WHERE storage_dest_id = ?`, classic); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.repoDigests = map[string][]string{}
	fake.mu.Unlock()
	for i := range 2 {
		r.RunJobManual(jobID)
		if !hasImage() {
			t.Fatalf("incremental backup %d has no image", i+1)
		}
	}
	rp, err := d.GetLastRestorePointForDest(jobID, dedupID)
	if err != nil || rp.BackupType != "incremental" {
		t.Errorf("last backup is %q, err %v", rp.BackupType, err)
	}
}
