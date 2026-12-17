package replication

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
