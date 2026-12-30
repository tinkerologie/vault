package replication

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// A peer's Restore Point on Proxmox Backup Server has no files to copy. It must
// not make every sync fail (#1119).
func TestSyncLeavesOutRestorePointsOnPBS(t *testing.T) {
	t.Parallel()
	onPBS := db.RestorePointRecord{BackupType: "full", PBS: &db.PBSSnapshot{Version: 1, BackupType: "host", BackupID: "tower-1-job-5", BackupTime: 1}}.RestorePoint("J")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{{ID: 5, Name: "J", StorageDestID: 9}})
		case "/api/v1/jobs/5/restore-points":
			_ = json.NewEncoder(w).Encode([]RemoteRestorePoint{
				{ID: 1, BackupType: "full", StoragePath: "J/run1"},
				{ID: 2, BackupType: "full", StorageDestID: 10, Metadata: onPBS.Metadata},
				{ID: 3, BackupType: "full", StorageDestID: 10, Metadata: `{"pbs":"damaged"}`},
			})
		case "/api/v1/storage/9/list":
			_ = json.NewEncoder(w).Encode([]StorageFile{{Name: "f", Path: r.URL.Query().Get("prefix") + "/f", Size: 1}})
		case "/api/v1/storage/9/files":
			_, _ = w.Write([]byte("x"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	d, srcID := setup585(t, srv.URL)
	res, err := NewSyncer(d, nil).SyncSource(srcID, nil)
	if err != nil || res.JobsFailed != 0 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	if n := countRows(t, d, "restore_points"); n != 1 {
		t.Errorf("%d Restore Points copied, want the one with files", n)
	}
}
