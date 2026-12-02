package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/ws"
)

func newTestRunnerWithHub(t *testing.T) (*Runner, *db.DB, <-chan []byte) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)

	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)

	events := make(chan []byte, 64)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			select {
			case events <- data:
			default:
			}
		}
	}()

	return New(database, hub, nil), database, events
}

func seedFailedHealth(t *testing.T, d *db.DB, jobID int64) int64 {
	t.Helper()
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob(%d): %v", jobID, err)
	}
	if err := d.UpdateStorageDestinationHealth(job.StorageDestID, "failed", "unreachable before backup"); err != nil {
		t.Fatalf("UpdateStorageDestinationHealth: %v", err)
	}
	// Ensure last_health_check_at is strictly in the past relative to jobStart
	// (CURRENT_TIMESTAMP has 1-second resolution).
	if _, err := d.Exec(
		`UPDATE storage_destinations SET last_health_check_at = datetime('now', '-2 minutes') WHERE id = ?`,
		job.StorageDestID,
	); err != nil {
		t.Fatalf("backdate health check: %v", err)
	}
	return job.StorageDestID
}

func collectStorageHealthEvents(t *testing.T, events <-chan []byte, timeout time.Duration) []map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	var out []map[string]any
	for {
		select {
		case raw := <-events:
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				if msg["type"] == "storage_health" {
					out = append(out, msg)
				}
				if msg["type"] == "job_run_completed" {
					return out
				}
			}
		case <-deadline:
			return out
		}
	}
}

func TestRunJobHealthRecovery729(t *testing.T) {
	t.Run("completed run with items clears failed health and broadcasts storage_health", func(t *testing.T) {
		r, d, events := newTestRunnerWithHub(t)
		jobID := d458Seed(t, d, "", d458Job{
			items: []db.JobItem{d458FolderItem(t, "ok-folder")},
		})
		destID := seedFailedHealth(t, d, jobID)

		r.RunJob(jobID)
		r.mu.Lock()
		r.mu.Unlock() //nolint:staticcheck // SA2001: synchronize on RunJob completion

		run := d458LatestRun(t, d, jobID)
		if run.Status != "completed" || run.ItemsDone != 1 {
			t.Fatalf("run = %+v, want completed with items_done=1", run)
		}
		dest, err := d.GetStorageDestination(destID)
		if err != nil {
			t.Fatal(err)
		}
		if dest.LastHealthCheckStatus != "ok" {
			t.Errorf("LastHealthCheckStatus = %q, want ok", dest.LastHealthCheckStatus)
		}
		if dest.LastHealthCheckError != "" {
			t.Errorf("LastHealthCheckError = %q, want empty", dest.LastHealthCheckError)
		}

		healthMsgs := collectStorageHealthEvents(t, events, 2*time.Second)
		if len(healthMsgs) == 0 {
			t.Fatal("expected storage_health WS event before job_run_completed")
		}
		ev := healthMsgs[len(healthMsgs)-1]
		if gotID, _ := ev["storage_dest_id"].(float64); int64(gotID) != destID {
			t.Errorf("storage_dest_id = %v, want %d", ev["storage_dest_id"], destID)
		}
		if ev["status"] != "ok" || ev["error"] != "" {
			t.Errorf("unexpected storage_health payload: %+v", ev)
		}
		if s, _ := ev["last_health_check"].(string); s == "" {
			t.Errorf("expected non-empty last_health_check, got %+v", ev)
		}
	})

	t.Run("partial run with items clears failed health and broadcasts storage_health", func(t *testing.T) {
		r, d, events := newTestRunnerWithHub(t)
		jobID := d458Seed(t, d, "", d458Job{
			items: []db.JobItem{d458FolderItem(t, "good"), d458BrokenItem("broken")},
		})
		destID := seedFailedHealth(t, d, jobID)

		r.RunJob(jobID)
		r.mu.Lock()
		r.mu.Unlock() //nolint:staticcheck // SA2001: synchronize on RunJob completion

		run := d458LatestRun(t, d, jobID)
		if run.Status != "partial" || run.ItemsDone != 1 {
			t.Fatalf("run = %+v, want partial with items_done=1", run)
		}
		dest, err := d.GetStorageDestination(destID)
		if err != nil {
			t.Fatal(err)
		}
		if dest.LastHealthCheckStatus != "ok" {
			t.Errorf("LastHealthCheckStatus = %q, want ok", dest.LastHealthCheckStatus)
		}
		if dest.LastHealthCheckError != "" {
			t.Errorf("LastHealthCheckError = %q, want empty", dest.LastHealthCheckError)
		}

		healthMsgs := collectStorageHealthEvents(t, events, 2*time.Second)
		if len(healthMsgs) == 0 {
			t.Fatal("expected storage_health WS event for partial run")
		}
	})

	t.Run("failed run leaves failed health unchanged", func(t *testing.T) {
		r, d, events := newTestRunnerWithHub(t)
		jobID := d458Seed(t, d, "", d458Job{
			items: []db.JobItem{d458BrokenItem("only-broken")},
		})
		destID := seedFailedHealth(t, d, jobID)

		r.RunJob(jobID)
		r.mu.Lock()
		r.mu.Unlock() //nolint:staticcheck // SA2001: synchronize on RunJob completion

		run := d458LatestRun(t, d, jobID)
		if run.Status != "failed" {
			t.Fatalf("run status = %q, want failed", run.Status)
		}
		dest, err := d.GetStorageDestination(destID)
		if err != nil {
			t.Fatal(err)
		}
		if dest.LastHealthCheckStatus != "failed" {
			t.Errorf("LastHealthCheckStatus = %q, want failed", dest.LastHealthCheckStatus)
		}
		if dest.LastHealthCheckError != "unreachable before backup" {
			t.Errorf("LastHealthCheckError = %q, want original error", dest.LastHealthCheckError)
		}

		healthMsgs := collectStorageHealthEvents(t, events, 500*time.Millisecond)
		if len(healthMsgs) != 0 {
			t.Errorf("unexpected storage_health event on failed run: %+v", healthMsgs)
		}
	})

	t.Run("zero-item completed run leaves failed health unchanged", func(t *testing.T) {
		r, d, events := newTestRunnerWithHub(t)
		jobID := d458Seed(t, d, "", d458Job{
			items: nil,
		})
		destID := seedFailedHealth(t, d, jobID)

		r.RunJob(jobID)
		r.mu.Lock()
		r.mu.Unlock() //nolint:staticcheck // SA2001: synchronize on RunJob completion

		run := d458LatestRun(t, d, jobID)
		if run.ItemsDone != 0 {
			t.Fatalf("ItemsDone = %d, want 0", run.ItemsDone)
		}
		dest, err := d.GetStorageDestination(destID)
		if err != nil {
			t.Fatal(err)
		}
		if dest.LastHealthCheckStatus != "failed" {
			t.Errorf("LastHealthCheckStatus = %q, want failed", dest.LastHealthCheckStatus)
		}

		healthMsgs := collectStorageHealthEvents(t, events, 500*time.Millisecond)
		if len(healthMsgs) != 0 {
			t.Errorf("unexpected storage_health event on zero-item run: %+v", healthMsgs)
		}
	})
}

func TestHealthChecksScheduleSnapshotFlush729(t *testing.T) {
	t.Run("CheckStorageDestination schedules snapshot flush", func(t *testing.T) {
		r, d, storageDir := setupTestRunner(t)
		dest := createLocalDest(t, d, storageDir)

		snapPath := filepath.Join(t.TempDir(), "snap.db")
		sm := db.NewSnapshotManager(d, snapPath, snapPath)
		t.Cleanup(func() { _ = sm.Close() })
		r.SetSnapshotManager(sm)

		status, msg := r.CheckStorageDestination(dest)
		if status != "ok" || msg != "" {
			t.Fatalf("CheckStorageDestination = (%q, %q), want (ok, empty)", status, msg)
		}

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(snapPath); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("expected snapshot file %s to be flushed after CheckStorageDestination", snapPath)
	})

	t.Run("RunHealthChecks schedules snapshot flush", func(t *testing.T) {
		r, d, storageDir := setupTestRunner(t)
		_ = createLocalDest(t, d, storageDir)

		snapPath := filepath.Join(t.TempDir(), "sweep-snap.db")
		sm := db.NewSnapshotManager(d, snapPath, snapPath)
		t.Cleanup(func() { _ = sm.Close() })
		r.SetSnapshotManager(sm)

		r.RunHealthChecks()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(snapPath); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("expected snapshot file %s to be flushed after RunHealthChecks", snapPath)
	})
}
