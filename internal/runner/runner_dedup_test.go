package runner

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

// testServerKey returns a fixed 32-byte AES key suitable for dedup InitRepo.
func testServerKey() []byte {
	k := make([]byte, crypto.ServerKeySize)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

// makeDedupDest creates a local destination with dedup_enabled=true. The
// dedup repo is NOT initialised on disk so callers can exercise the
// "repo not yet written" branch.
func makeDedupDest(t *testing.T, database *db.DB, storageDir string) db.StorageDestination {
	t.Helper()
	cfg := `{"path":"` + strings.ReplaceAll(storageDir, `\`, `\\`) + `"}`
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:         "dedup-local",
		Type:         "local",
		Config:       cfg,
		DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	dest, _ := database.GetStorageDestination(id)
	return dest
}

// TestGetDedupStatsNonDedupRefuses covers the early-return when the
// destination has dedup disabled.
func TestGetDedupStatsNonDedupRefuses(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir) // dedup disabled by default

	_, err := r.GetDedupStats(dest)
	if err == nil {
		t.Fatal("GetDedupStats on non-dedup destination should return an error")
	}
}

// TestGetDedupStatsUninitialised covers the "repo.json doesn't exist yet"
// branch — returns zero stats with no error so the UI doesn't render a
// broken card immediately after Add Storage.
func TestGetDedupStatsUninitialised(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := makeDedupDest(t, database, storageDir)

	stats, err := r.GetDedupStats(dest)
	if err != nil {
		t.Fatalf("GetDedupStats (uninitialised): %v", err)
	}
	if stats.TotalChunks != 0 || stats.TotalPacks != 0 {
		t.Errorf("expected zero stats from uninitialised repo, got %+v", stats)
	}
}

// TestGetDedupStatsInitialisedEmpty covers the open-existing-repo branch by
// pre-initialising the repo and then querying stats.
func TestGetDedupStatsInitialisedEmpty(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	// Initialise the repo on disk so the next GetDedupStats opens it.
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	if _, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey); err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	storage.CloseAdapter(adapter)

	stats, err := r.GetDedupStats(dest)
	if err != nil {
		t.Fatalf("GetDedupStats (initialised): %v", err)
	}
	if stats.TotalChunks != 0 {
		t.Errorf("fresh repo TotalChunks = %d, want 0", stats.TotalChunks)
	}
}

// TestGetDedupManifestNonDedupRefuses covers the early-return when the
// destination has dedup disabled.
func TestGetDedupManifestNonDedupRefuses(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)

	_, err := r.GetDedupManifest(dest, dedup.ID{})
	if err == nil {
		t.Fatal("GetDedupManifest on non-dedup destination should error")
	}
}

// TestGetDedupManifestNotFound exercises the open-repo + lookup-missing
// branch. Initialise the repo then query a manifest ID that doesn't exist.
func TestGetDedupManifestNotFound(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	if _, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey); err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	storage.CloseAdapter(adapter)

	var bogusID dedup.ID
	for i := range bogusID {
		bogusID[i] = 0xAB
	}
	_, err = r.GetDedupManifest(dest, bogusID)
	if err == nil {
		t.Fatal("GetDedupManifest for unknown ID should error")
	}
}

// OpenDedupManifests is the session GetDedupManifest is built on: browsing a
// container point resolves the item manifest and every volume sub-manifest
// through one repo open instead of one per lookup. Cover the refusal, the
// closer, and that a session serves repeated lookups.
func TestOpenDedupManifestsSession(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()

	t.Run("refuses a non-dedup destination", func(t *testing.T) {
		plain := createLocalDest(t, database, storageDir)
		get, closeSession, err := r.OpenDedupManifests(plain)
		if err == nil {
			t.Fatal("OpenDedupManifests on a non-dedup destination should error")
		}
		if get != nil || closeSession != nil {
			t.Error("a failed open must not hand back a fetcher or closer")
		}
	})

	t.Run("reports an unbuildable adapter", func(t *testing.T) {
		// Corrupt config: the adapter cannot be constructed at all, so the
		// error must surface before any repo work is attempted.
		broken := db.StorageDestination{
			Name: "dedup-broken-config", Type: "local",
			Config: `{"path":`, DedupEnabled: true,
		}
		get, closeSession, err := r.OpenDedupManifests(broken)
		if err == nil {
			t.Fatal("OpenDedupManifests with an unparsable config should error")
		}
		if get != nil || closeSession != nil {
			t.Error("a failed open must not hand back a fetcher or closer")
		}
	})

	// One initialised dedup repo, shared by the subtests below — destination
	// names are unique per database.
	dest := makeDedupDest(t, database, storageDir)
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	if _, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey); err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	storage.CloseAdapter(adapter)

	t.Run("reports an unsealable repo without leaking the adapter", func(t *testing.T) {
		// The failure a lost vault.key produces: the repo exists but its
		// master key was sealed with a different server key, so OpenRepo
		// fails after the adapter is already open. The adapter must be
		// closed on that path, and no fetcher handed back.
		// Rotate the key in place and put it back afterwards: Runner carries a
		// mutex, so it must not be copied, and the subtests here run in order.
		original := r.serverKey
		r.serverKey = bytes.Repeat([]byte{0x5c}, crypto.ServerKeySize)
		defer func() { r.serverKey = original }()

		get, closeSession, err := r.OpenDedupManifests(dest)
		if err == nil {
			closeSession()
			t.Fatal("opening a repo sealed with a different server key should error")
		}
		if get != nil || closeSession != nil {
			t.Error("a failed open must not hand back a fetcher or closer")
		}
	})

	t.Run("serves repeated lookups from one open", func(t *testing.T) {
		get, closeSession, err := r.OpenDedupManifests(dest)
		if err != nil {
			t.Fatalf("OpenDedupManifests: %v", err)
		}
		defer closeSession()

		var bogusID dedup.ID
		for i := range bogusID {
			bogusID[i] = 0xAB
		}
		// Two lookups on one session: both must reach the repo and report the
		// missing manifest rather than the session going stale after the first.
		// Asserting the specific chunk-lookup miss is what distinguishes a live
		// session from one that failed for some other reason on the second call.
		for i := range 2 {
			_, err := get(bogusID)
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("lookup %d: err = %v, want a missing-chunk lookup failure", i+1, err)
			}
		}
	})
}

// TestResolveItemManifestIDFromMetadata covers the multi-item dedup path
// where the item-manifest mapping lives in metadata.
func TestResolveItemManifestIDFromMetadata(t *testing.T) {
	t.Parallel()
	const hexID = "ababababababababababababababababababababababababababababababcdef"
	rp := db.RestorePoint{
		Metadata: `{"item_manifests":{"plex":"` + hexID + `","sonarr":"deadbeef"}}`,
	}

	id, ok := ResolveItemManifestID(rp, "plex")
	if !ok {
		t.Fatal("ResolveItemManifestID(plex) returned ok=false")
	}
	want, _ := hex.DecodeString(hexID)
	for i := range id {
		if id[i] != want[i] {
			t.Errorf("byte %d: got %02x want %02x", i, id[i], want[i])
		}
	}
}

func TestResolveItemManifestIDFromRowFallback(t *testing.T) {
	t.Parallel()
	raw, _ := hex.DecodeString("1212121212121212121212121212121212121212121212121212121212121212")
	rp := db.RestorePoint{ManifestID: raw}
	id, ok := ResolveItemManifestID(rp, "any-item")
	if !ok {
		t.Fatal("ResolveItemManifestID with raw ManifestID returned ok=false")
	}
	if id[0] != 0x12 {
		t.Errorf("first byte = %02x, want 12", id[0])
	}
}

func TestResolveItemManifestIDNotDedup(t *testing.T) {
	t.Parallel()
	rp := db.RestorePoint{Metadata: `{}`}
	if _, ok := ResolveItemManifestID(rp, "plex"); ok {
		t.Error("ResolveItemManifestID on non-dedup restore point returned ok=true")
	}
}

func TestResolveItemManifestIDBadHex(t *testing.T) {
	t.Parallel()
	// Hex too short / bad chars are silently skipped.
	rp := db.RestorePoint{Metadata: `{"item_manifests":{"plex":"not-hex"}}`}
	if _, ok := ResolveItemManifestID(rp, "plex"); ok {
		t.Error("bad hex item_manifest should not resolve")
	}
}

// TestRunDedupGCNonDedup covers the refuse branch; broadcasting to a nil
// hub is also exercised here.
func TestRunDedupGCNonDedup(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir) // dedup disabled

	// Should return cleanly after broadcasting a failed event.
	r.RunDedupGC(dest, "test-run-1")
}

// TestRunDedupGCEmptyRepo runs GC against a freshly initialised repo with
// no live manifests; the GC should complete without error and broadcast a
// dedup_gc_complete event.
func TestRunDedupGCEmptyRepo(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	if _, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey); err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	storage.CloseAdapter(adapter)

	r.RunDedupGC(dest, "gc-run-empty")
}

// TestCollectLiveManifestIDsEmptyDB exercises the empty-result path —
// no restore points means no live IDs.
func TestCollectLiveManifestIDsEmptyDB(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}

	ids, err := r.collectLiveManifestIDs(repo, dest.ID)
	if err != nil {
		t.Fatalf("collectLiveManifestIDs: %v", err)
	}
	if len(ids) != 0 {
		t.Errorf("got %d live IDs, want 0", len(ids))
	}
}

// TestCollectLiveManifestIDsWithUnreadableManifest exercises the
// "manifest can't be read" branch: we insert a restore point with a
// manifest ID that doesn't exist on disk; collectLiveManifestIDs must fail so
// GC deletes nothing, as the set it would return is incomplete.
func TestCollectLiveManifestIDsWithUnreadableManifest(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	// Create a job + run + restore point referencing a synthetic manifest_id
	// that doesn't exist in the dedup repo (32 bytes of 0xAA).
	jobID, err := database.CreateJob(db.Job{
		Name: "dedup-job", BackupTypeChain: "full", StorageDestID: dest.ID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	runID, err := database.CreateJobRun(db.JobRun{
		JobID: jobID, Status: "completed", BackupType: "full",
	})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	bogus := make([]byte, 32)
	for i := range bogus {
		bogus[i] = 0xAA
	}
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full",
		StoragePath: "dedup-job/1_run", Metadata: "{}",
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	if err := database.SetRestorePointManifestID(rpID, bogus); err != nil {
		t.Fatalf("SetRestorePointManifestID: %v", err)
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}

	if ids, err := r.collectLiveManifestIDs(repo, dest.ID); err == nil {
		t.Fatalf("collectLiveManifestIDs = %x, want an error", ids)
	}
}

// TestCollectLiveManifestIDsFromMetadataItemManifests confirms multi-item
// dedup metadata (item_manifests map) is also extracted.
func TestCollectLiveManifestIDsFromMetadataItemManifests(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	jobID, err := database.CreateJob(db.Job{
		Name: "multi-dedup-job", BackupTypeChain: "full", StorageDestID: dest.ID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	runID, _ := database.CreateJobRun(db.JobRun{
		JobID: jobID, Status: "completed", BackupType: "full",
	})
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}

	idA, err := repo.PutManifest("appdata", dedup.Manifest{})
	if err != nil {
		t.Fatalf("PutManifest: %v", err)
	}
	idB, err := repo.PutManifest("config", dedup.Manifest{Files: map[string]dedup.ManifestEntry{"f": {Size: 1}}})
	if err != nil {
		t.Fatalf("PutManifest: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	meta := `{"item_manifests":{"appdata":"` + hex.EncodeToString(idA[:]) + `","config":"` + hex.EncodeToString(idB[:]) + `"}}`
	if _, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full",
		StoragePath: "multi-dedup-job/1_run", Metadata: meta,
	}); err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}

	ids, err := r.collectLiveManifestIDs(repo, dest.ID)
	if err != nil {
		t.Fatalf("collectLiveManifestIDs: %v", err)
	}
	if len(ids) != 2 {
		t.Errorf("got %d live IDs, want 2: %x", len(ids), ids)
	}
}

// Regression test for #867 at the Runner GC seam: multiple restore points
// referencing the same segmented manifest remain readable and pass consecutive
// CollectLiveManifestIDs + RunGC cycles (with compaction enabled).
func TestCollectLiveManifestIDsAndGCPreserveSegmentedManifest(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, database, storageDir)

	jobID, err := database.CreateJob(db.Job{
		Name: "02-Docker-Config-Build-Recovery", BackupTypeChain: "full", StorageDestID: dest.ID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(database, adapter, dest.ID, r.serverKey)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}

	leafID, err := repo.Put([]byte("security-updates-payload"))
	if err != nil {
		t.Fatalf("Put leaf: %v", err)
	}
	files := make(map[string]dedup.ManifestEntry, 12000)
	longPrefix := strings.Repeat("subdir/", 40)
	for i := range 12000 {
		files[fmt.Sprintf("%sfile-%06d.dat", longPrefix, i)] = dedup.ManifestEntry{
			Mode:    0o644,
			ModTime: "2026-12-14T00:00:00Z",
			Size:    24,
			Chunks:  []dedup.ID{leafID},
		}
	}
	mID, err := repo.PutManifest("security-updates", dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    "security-updates",
		Files:   files,
	})
	if err != nil {
		t.Fatalf("PutManifest: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Retain multiple restore points referencing the same segmented manifest.
	for i := range 3 {
		runID, err := database.CreateJobRun(db.JobRun{
			JobID: jobID, Status: "completed", BackupType: "full",
		})
		if err != nil {
			t.Fatalf("CreateJobRun %d: %v", i, err)
		}
		rpID, err := database.CreateRestorePoint(db.RestorePoint{
			JobRunID: runID, JobID: jobID, BackupType: "full",
			StoragePath: fmt.Sprintf("02-Docker-Config-Build-Recovery/%d_run", i+1),
		})
		if err != nil {
			t.Fatalf("CreateRestorePoint %d: %v", i, err)
		}
		if err := database.SetRestorePointManifestID(rpID, mID[:]); err != nil {
			t.Fatalf("SetRestorePointManifestID %d: %v", i, err)
		}
	}

	live1, err := r.collectLiveManifestIDs(repo, dest.ID)
	if err != nil {
		t.Fatalf("first collectLiveManifestIDs: %v", err)
	}
	if len(live1) != 1 || live1[0] != mID {
		t.Fatalf("live1 = %x, want [%x]", live1, mID)
	}
	if _, err := dedup.RunGC(repo, live1, dedup.GCOptions{CompactMinDeadRatio: 0.01}); err != nil {
		t.Fatalf("first RunGC: %v", err)
	}
	if _, err := repo.GetManifest(mID); err != nil {
		t.Fatalf("GetManifest after first GC: %v", err)
	}

	live2, err := r.collectLiveManifestIDs(repo, dest.ID)
	if err != nil {
		t.Fatalf("second collectLiveManifestIDs: %v", err)
	}
	if _, err := dedup.RunGC(repo, live2, dedup.GCOptions{CompactMinDeadRatio: 0.01}); err != nil {
		t.Fatalf("second RunGC: %v", err)
	}
}
