package replication

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

// TestSyncRestorePointUsesRestorePointStorageDestID verifies Fix 10:
// replication downloads each Restore Point from rrp.StorageDestID when set
// (e.g., a Secondary Destination copy) and falls back to rj.StorageDestID when 0.
func TestSyncRestorePointUsesRestorePointStorageDestID(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	var (
		mu             sync.Mutex
		requestedDests []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/list"):
			destPart := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/storage/"), "/list")
			mu.Lock()
			requestedDests = append(requestedDests, destPart)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]StorageFile{
				{Name: "manifest.json", Path: r.URL.Query().Get("prefix") + "/manifest.json", Size: 2, IsDir: false},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/files"):
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	localDestDir := filepath.Join(t.TempDir(), "local")
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "local", Type: "local", Config: `{"path":"` + localDestDir + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	srcID, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "peer", Type: "remote_vault", URL: srv.URL, StorageDestID: destID, Config: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := d.GetReplicationSource(srcID)
	if err != nil {
		t.Fatal(err)
	}

	s := NewSyncer(d, nil)
	client, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	localAdapter := storage.NewLocalAdapter(localDestDir)

	rj := RemoteJob{ID: 7, Name: "Docs", BackupTypeChain: "full", StorageDestID: 11}
	localJobID, err := s.ensureLocalJob(src, destID, rj)
	if err != nil {
		t.Fatalf("ensureLocalJob: %v", err)
	}

	// 1. Restore Point with explicit Secondary StorageDestID=22 must browse/download dest 22.
	rrpSec := RemoteRestorePoint{
		ID:            101,
		JobID:         rj.ID,
		StorageDestID: 22,
		BackupType:    "full",
		StoragePath:   "Docs/2026-12-10_010000",
		CreatedAt:     "2026-12-10T01:00:00Z",
	}
	if _, _, err := s.syncRestorePoint(client, src, destID, rj, rrpSec, localJobID, 0, nil, localAdapter); err != nil {
		t.Fatalf("syncRestorePoint secondary: %v", err)
	}

	// 2. Legacy Restore Point with StorageDestID=0 must fall back to rj.StorageDestID=11.
	rrpLegacy := RemoteRestorePoint{
		ID:            102,
		JobID:         rj.ID,
		StorageDestID: 0,
		BackupType:    "full",
		StoragePath:   "Docs/2026-12-10_020000",
		CreatedAt:     "2026-12-10T02:00:00Z",
	}
	if _, _, err := s.syncRestorePoint(client, src, destID, rj, rrpLegacy, localJobID, 0, nil, localAdapter); err != nil {
		t.Fatalf("syncRestorePoint legacy fallback: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), requestedDests...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "22" || got[1] != "11" {
		t.Fatalf("requested remote storage dest IDs = %v, want [22 11]", got)
	}
}

// TestSyncJobMultiDestSharedStoragePathNoCollisionOrChainMixing verifies
// Greptile Issue 5:
//   - Two remote Restore Points sharing StoragePath from Primary (dest 11,
//     partial) and Secondary (dest 22, complete) sync to distinct local paths
//     without overwriting each other on disk or colliding in localIDs.
//   - Incremental children on Primary and Secondary each link strictly to their
//     own destination's local parent Restore Point, never mixing chains.
//   - If Secondary's full copy fails to download while Primary's succeeds at
//     the same StoragePath, Secondary's incremental copy MUST fail parent
//     resolution instead of attaching to Primary's partial copy.
func TestSyncJobMultiDestSharedStoragePathNoCollisionOrChainMixing(t *testing.T) {
	runScenario := func(t *testing.T, failSecondaryFull bool) {
		t.Helper()
		d, err := db.Open(":memory:")
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = d.Close() })

		rj := RemoteJob{ID: 7, Name: "Docs", BackupTypeChain: "incremental", StorageDestID: 11}
		remoteRPs := []RemoteRestorePoint{
			{
				ID:            10,
				JobID:         rj.ID,
				StorageDestID: 11, // Primary: partial copy
				BackupType:    "full",
				StoragePath:   "Docs/2026-12-10_010000",
				Metadata:      `{"items":1,"items_failed":1}`,
				CreatedAt:     "2026-12-10T01:00:00Z",
			},
			{
				ID:            11,
				JobID:         rj.ID,
				StorageDestID: 22, // Secondary: complete copy at SAME StoragePath
				BackupType:    "full",
				StoragePath:   "Docs/2026-12-10_010000",
				Metadata:      `{"items":2,"items_failed":0}`,
				CreatedAt:     "2026-12-10T01:00:00Z",
			},
			{
				ID:                   12,
				JobID:                rj.ID,
				StorageDestID:        11,
				BackupType:           "incremental",
				StoragePath:          "Docs/2026-12-10_020000",
				ParentRestorePointID: 10,
				Metadata:             `{"items":1}`,
				CreatedAt:            "2026-12-10T02:00:00Z",
			},
			{
				ID:                   13,
				JobID:                rj.ID,
				StorageDestID:        22,
				BackupType:           "incremental",
				StoragePath:          "Docs/2026-12-10_020000",
				ParentRestorePointID: 11,
				Metadata:             `{"items":2}`,
				CreatedAt:            "2026-12-10T02:00:00Z",
			},
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/jobs/7/restore-points":
				_ = json.NewEncoder(w).Encode(remoteRPs)
			case r.URL.Path == "/api/v1/jobs/7/history":
				_ = json.NewEncoder(w).Encode([]RemoteRun{})
			case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/list"):
				destID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/storage/"), "/list")
				prefix := r.URL.Query().Get("prefix")
				if failSecondaryFull && destID == "22" && prefix == "Docs/2026-12-10_010000" {
					http.Error(w, `{"error":"secondary full missing"}`, http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode([]StorageFile{
					{Name: "marker.txt", Path: prefix + "/marker.txt", Size: 16, IsDir: false},
				})
			case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/files"):
				destID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/storage/"), "/files")
				filePath := r.URL.Query().Get("path")
				_, _ = w.Write([]byte("dest=" + destID + ":" + filePath))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		localDestDir := filepath.Join(t.TempDir(), "local")
		destID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "local", Type: "local", Config: `{"path":"` + localDestDir + `"}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		srcID, err := d.CreateReplicationSource(db.ReplicationSource{
			Name: "peer", Type: "remote_vault", URL: srv.URL, StorageDestID: destID, Config: "{}",
		})
		if err != nil {
			t.Fatal(err)
		}
		src, err := d.GetReplicationSource(srcID)
		if err != nil {
			t.Fatal(err)
		}

		s := NewSyncer(d, nil)
		client, err := NewClient(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		localAdapter := storage.NewLocalAdapter(localDestDir)

		n, _, syncErr := s.syncJob(client, src, destID, rj, localAdapter)
		localJob, err := d.GetJobByName("[peer] Docs")
		if err != nil {
			t.Fatalf("GetJobByName: %v", err)
		}
		localRPs, err := d.ListRestorePoints(localJob.ID)
		if err != nil {
			t.Fatalf("ListRestorePoints: %v", err)
		}
		byPath := make(map[string]db.RestorePoint, len(localRPs))
		for _, rp := range localRPs {
			byPath[rp.StoragePath] = rp
		}

		if failSecondaryFull {
			if syncErr == nil {
				t.Fatalf("expected syncJob error when Secondary full fails")
			}
			if n != 2 || len(localRPs) != 2 {
				t.Fatalf("synced %d RPs (%d total), want only Primary chain (2)", n, len(localRPs))
			}
			if _, ok := byPath["Docs/2026-12-10_020000_dest22"]; ok {
				t.Fatalf("Secondary incremental MUST NOT sync or attach to Primary full when Secondary full failed")
			}
			return
		}

		if syncErr != nil {
			t.Fatalf("syncJob failed: %v", syncErr)
		}
		if n != 4 || len(localRPs) != 4 {
			t.Fatalf("synced %d RPs (%d total), want 4 distinct Primary + Secondary copies", n, len(localRPs))
		}

		primFull, ok1 := byPath["Docs/2026-12-10_010000_dest11"]
		secFull, ok2 := byPath["Docs/2026-12-10_010000_dest22"]
		primInc, ok3 := byPath["Docs/2026-12-10_020000_dest11"]
		secInc, ok4 := byPath["Docs/2026-12-10_020000_dest22"]
		if !ok1 || !ok2 || !ok3 || !ok4 {
			t.Fatalf("missing expected local paths in %+v", byPath)
		}
		if primInc.ParentRestorePointID != primFull.ID {
			t.Errorf("Primary incremental parent = %d, want Primary full %d", primInc.ParentRestorePointID, primFull.ID)
		}
		if secInc.ParentRestorePointID != secFull.ID {
			t.Errorf("Secondary incremental parent = %d, want Secondary full %d (must not mix with Primary %d)", secInc.ParentRestorePointID, secFull.ID, primFull.ID)
		}

		// Verify disk contents did not overwrite each other.
		primBytes, err := os.ReadFile(filepath.Join(localDestDir, primFull.StoragePath, "marker.txt"))
		if err != nil || string(primBytes) != "dest=11:Docs/2026-12-10_010000/marker.txt" {
			t.Fatalf("Primary marker = %q, %v", primBytes, err)
		}
		secBytes, err := os.ReadFile(filepath.Join(localDestDir, secFull.StoragePath, "marker.txt"))
		if err != nil || string(secBytes) != "dest=22:Docs/2026-12-10_010000/marker.txt" {
			t.Fatalf("Secondary marker = %q, %v", secBytes, err)
		}

		// Re-syncing MUST skip all 4 already-synced copies (0 new).
		n2, _, err := s.syncJob(client, src, destID, rj, localAdapter)
		if err != nil || n2 != 0 {
			t.Fatalf("second syncJob = %d, %v; want 0 new", n2, err)
		}

		// Promoting Secondary (dest 22) to Primary (rj.StorageDestID = 22) must
		// NOT re-sync existing copies or link dest 22's new incremental to dest 11.
		rj.StorageDestID = 22
		remoteRPs = append(remoteRPs, RemoteRestorePoint{
			ID:                   14,
			JobID:                rj.ID,
			StorageDestID:        22,
			BackupType:           "incremental",
			StoragePath:          "Docs/2026-12-10_030000",
			ParentRestorePointID: 13,
			Metadata:             `{"items":2}`,
			CreatedAt:            "2026-12-10T03:00:00Z",
		})
		n3, _, err := s.syncJob(client, src, destID, rj, localAdapter)
		if err != nil || n3 != 1 {
			t.Fatalf("post-promotion syncJob = %d, %v; want exactly 1 new RP", n3, err)
		}
		afterPromo, err := d.ListRestorePoints(localJob.ID)
		if err != nil || len(afterPromo) != 5 {
			t.Fatalf("post-promotion RPs = %d (%v), want 5", len(afterPromo), err)
		}
		var promotedInc db.RestorePoint
		for _, rp := range afterPromo {
			if rp.StoragePath == "Docs/2026-12-10_030000_dest22" {
				promotedInc = rp
			}
		}
		if promotedInc.ID == 0 || promotedInc.ParentRestorePointID != secInc.ID {
			t.Fatalf("promoted incremental = %+v, want parent=%d (dest 22 chain), not %d (dest 11)", promotedInc, secInc.ID, primInc.ID)
		}
	}

	t.Run("both chains stay isolated", func(t *testing.T) { runScenario(t, false) })
	t.Run("secondary incremental refuses primary parent when secondary full missing", func(t *testing.T) { runScenario(t, true) })
}

// TestSyncJobUpgradeFromBarePathsNoRedownload verifies that an upgraded replica
// holding pre-#803 bare paths (e.g. "Docs/2026-12-10_010000") does NOT
// re-download its existing retained primary history when the peer starts
// returning concrete StorageDestIDs, and chains new post-upgrade incrementals
// onto the existing pre-upgrade local full copy.
func TestSyncJobUpgradeFromBarePathsNoRedownload(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	rj := RemoteJob{ID: 7, Name: "Docs", BackupTypeChain: "incremental", StorageDestID: 11}
	remoteRPs := []RemoteRestorePoint{
		{
			ID:            10,
			JobID:         rj.ID,
			StorageDestID: 11,
			BackupType:    "full",
			StoragePath:   "Docs/2026-12-10_010000",
			CreatedAt:     "2026-12-10T01:00:00Z",
		},
		{
			ID:                   11,
			JobID:                rj.ID,
			StorageDestID:        11,
			BackupType:           "incremental",
			StoragePath:          "Docs/2026-12-10_020000",
			ParentRestorePointID: 10,
			CreatedAt:            "2026-12-10T02:00:00Z",
		},
	}

	var (
		mu             sync.Mutex
		listedPrefixes []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/jobs/7/restore-points":
			_ = json.NewEncoder(w).Encode(remoteRPs)
		case r.URL.Path == "/api/v1/jobs/7/history":
			_ = json.NewEncoder(w).Encode([]RemoteRun{})
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/list"):
			prefix := r.URL.Query().Get("prefix")
			mu.Lock()
			listedPrefixes = append(listedPrefixes, prefix)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]StorageFile{
				{Name: "marker.txt", Path: prefix + "/marker.txt", Size: 6, IsDir: false},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/") && strings.HasSuffix(r.URL.Path, "/files"):
			_, _ = w.Write([]byte("synced"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	localDestDir := filepath.Join(t.TempDir(), "local")
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "local", Type: "local", Config: `{"path":"` + localDestDir + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	srcID, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "peer", Type: "remote_vault", URL: srv.URL, StorageDestID: destID, Config: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := d.GetReplicationSource(srcID)
	if err != nil {
		t.Fatal(err)
	}

	s := NewSyncer(d, nil)
	client, err := NewClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	localAdapter := storage.NewLocalAdapter(localDestDir)

	// Seed pre-upgrade local job + bare-path Restore Point (no _dest11 suffix).
	localJobID, err := s.ensureLocalJob(src, destID, rj)
	if err != nil {
		t.Fatal(err)
	}
	preRunID, err := d.CreateJobRun(db.JobRun{JobID: localJobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	preFullID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      preRunID,
		JobID:         localJobID,
		StorageDestID: destID,
		BackupType:    "full",
		StoragePath:   "Docs/2026-12-10_010000",
		SourceID:      src.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Post-upgrade sync MUST skip the already-synced bare full copy and sync ONLY the new incremental.
	n, _, err := s.syncJob(client, src, destID, rj, localAdapter)
	if err != nil {
		t.Fatalf("syncJob failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("synced %d new RPs, want 1 (must NOT re-download pre-upgrade full)", n)
	}
	mu.Lock()
	gotListed := append([]string(nil), listedPrefixes...)
	mu.Unlock()
	if len(gotListed) != 1 || gotListed[0] != "Docs/2026-12-10_020000" {
		t.Fatalf("listed remote prefixes = %v, want only [Docs/2026-12-10_020000]", gotListed)
	}

	localRPs, err := d.ListRestorePoints(localJobID)
	if err != nil || len(localRPs) != 2 {
		t.Fatalf("local RPs = %+v (%v), want 2", localRPs, err)
	}
	var incRP db.RestorePoint
	for _, rp := range localRPs {
		if rp.StoragePath == "Docs/2026-12-10_020000_dest11" {
			incRP = rp
		}
	}
	if incRP.ID == 0 || incRP.ParentRestorePointID != preFullID {
		t.Fatalf("post-upgrade incremental = %+v, want parent=%d (pre-upgrade bare full)", incRP, preFullID)
	}

	// Second sync MUST be a no-op (0 new).
	n2, _, err := s.syncJob(client, src, destID, rj, localAdapter)
	if err != nil || n2 != 0 {
		t.Fatalf("second syncJob = %d, %v; want 0 new", n2, err)
	}
}
