package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/db"
	destintake "github.com/tinkerologie/vault/internal/destinations"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/engine"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	mcpserver "github.com/tinkerologie/vault/internal/mcp"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// These tests hold every path that reaches libvirt to one rule (#1070): the
// connections it opens are closed when it is done, however it ends.

func newVMRunner(t *testing.T) (*runner.Runner, *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	return runner.New(database, hub, nil), database
}

func getVMs(t *testing.T, database *db.DB) (available bool, body string) {
	t.Helper()
	w := httptest.NewRecorder()
	handlers.NewDiscoverHandler(database).ListVMs(w, httptest.NewRequest(http.MethodGet, "/api/v1/vms", http.NoBody))
	var got struct {
		Available bool `json:"available"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Errorf("GET /vms = %d %s: %v", w.Code, w.Body, err)
	}
	return got.Available, w.Body.String()
}

func callListVMs(t *testing.T, r *runner.Runner, database *db.DB) string {
	t.Helper()
	srv := mcpserver.New(database, r, jobintake.New(database, r, nil, nil, nil), destintake.New(database, r, nil, nil),
		replication.NewSources(database, r, nil, nil), mcpserver.Config{Version: "test"})
	clientSide, serverSide := sdk.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = srv.Server().Run(ctx, serverSide) }()
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_vms"})
	if err != nil || len(res.Content) != 1 {
		t.Fatalf("list_vms = %+v, %v", res, err)
	}
	return res.Content[0].(*sdk.TextContent).Text
}

func TestListingVMsReleasesItsConnection(t *testing.T) {
	paths := map[string]func(t *testing.T, r *runner.Runner, database *db.DB) (listed bool){
		"GET /vms": func(t *testing.T, _ *runner.Runner, database *db.DB) bool {
			available, _ := getVMs(t, database)
			return available
		},
		"live inventory": func(*testing.T, *runner.Runner, *db.DB) bool {
			return engine.GatherInventory().VMs["vm1"]
		},
		"MCP list_vms": func(t *testing.T, r *runner.Runner, database *db.DB) bool {
			return strings.Contains(callListVMs(t, r, database), "vm1")
		},
		"diagnostics bundle": func(t *testing.T, _ *runner.Runner, database *db.DB) bool {
			bundle, err := diagnostics.NewCollector(database, func() diagnostics.RunnerStatus { return diagnostics.RunnerStatus{} }, "test", nil).Collect()
			if err != nil {
				t.Fatal(err)
			}
			if !bundle.Connectivity.Libvirt.Available {
				t.Error("libvirt answered the connection but is reported unavailable")
			}
			return bundle.Connectivity.Libvirt.VMCount == 1 && bundle.Connectivity.Libvirt.Error == ""
		},
	}
	for name, list := range paths {
		for _, listErr := range []error{nil, errors.New("listing failed")} {
			t.Run(name+map[bool]string{true: "", false: ", list fails"}[listErr == nil], func(t *testing.T) {
				r, database := newVMRunner(t)
				host := &engine.FakeHypervisor{ListErr: listErr}
				host.Install(t)
				if listed := list(t, r, database); listed != (listErr == nil) {
					t.Fatalf("listed = %v with list error %v", listed, listErr)
				}
				host.CheckReleased(t, 1)
			})
		}
	}
}

func TestConcurrentVMRequestsLeaveNoConnectionOpen(t *testing.T) {
	_, database := newVMRunner(t)
	host := &engine.FakeHypervisor{}
	host.Install(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 5 {
				getVMs(t, database)
			}
		})
	}
	wg.Wait()
	host.CheckReleased(t, 40)
}

func TestVMRequestWhenLibvirtRefusesConnections(t *testing.T) {
	_, database := newVMRunner(t)
	host := &engine.FakeHypervisor{Refuse: errors.New("connection refused")}
	host.Install(t)
	if available, body := getVMs(t, database); available || !strings.Contains(body, "connection refused") {
		t.Fatalf("GET /vms = %s", body)
	}
	if n := host.Attempts.Load(); n != 1 {
		t.Fatalf("connection attempts = %d, want 1", n)
	}
}

// The list has no caller that could cancel it, so it must give up by itself.
func TestVMRequestWhenLibvirtStopsAnswering(t *testing.T) {
	_, database := newVMRunner(t)
	host := &engine.FakeHypervisor{MuteList: true}
	host.Install(t)
	if available, body := getVMs(t, database); available || !strings.Contains(body, "did not answer") {
		t.Fatalf("GET /vms = %s", body)
	}
	host.CheckReleased(t, 1)
}

// The idle check runs before a backup and the deletion of a checkpoint after one.
// Neither may hold up the next backup when libvirt stops answering (#1088).
func TestVMProbeAndCheckpointEndWhenLibvirtStopsAnswering(t *testing.T) {
	host := &engine.FakeHypervisor{MuteList: true, MuteCheck: true}
	host.Install(t)
	if sample := (engine.LocalVMs{}).ProbeActivity(t.Context(), "vm1"); sample != (engine.ActivitySample{}) {
		t.Errorf("probe = %+v", sample)
	}
	host.CheckReleased(t, 1)
	err := engine.WithVMHandler(func(h *engine.VMHandler) error { return h.DeleteCheckpoint("vm1", "cp1") })
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("deleting a checkpoint = %v", err)
	}
	host.CheckReleased(t, 2)
}

func TestVMReviewAndProbeReleaseTheirConnections(t *testing.T) {
	host := &engine.FakeHypervisor{}
	host.Install(t)
	vms := engine.LocalVMs{}
	if _, _, err := vms.ReviewVMRestore(context.Background(), engine.VMRestoreReviewInput{Name: "vm1"}); err == nil {
		t.Fatal("a review without a key succeeded")
	}
	host.CheckReleased(t, 1)
	vms.ProbeActivity(context.Background(), "vm1")
	host.CheckReleased(t, 2)

	host.Refuse = errors.New("connection refused")
	if _, _, err := vms.ReviewVMRestore(context.Background(), engine.VMRestoreReviewInput{Name: "vm1"}); !errors.Is(err, engine.ErrVMRestoreHostUnavailable) {
		t.Fatalf("review without libvirt = %v", err)
	}
	if sample := vms.ProbeActivity(context.Background(), "vm1"); sample != (engine.ActivitySample{}) {
		t.Fatalf("probe without libvirt = %+v", sample)
	}
}

func seedVMJob(t *testing.T, database *db.DB, dedup bool) int64 {
	t.Helper()
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "dest", Type: "local", Config: string(cfg), DedupEnabled: dedup})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := database.CreateJob(db.Job{Name: "vms", Enabled: true, StorageDestID: destID, BackupTypeChain: "full",
		VMMode: "cold", Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "vm", ItemName: "vm1", ItemID: "vm1", Settings: "{}"}); err != nil {
		t.Fatal(err)
	}
	return jobID
}

func lastRunStatus(t *testing.T, database *db.DB, jobID int64) string {
	t.Helper()
	runs, err := database.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v", runs, err)
	}
	return runs[0].Status
}

func TestVMBackupAndRestoreReleaseTheirConnections(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		dedup                bool
		backupErr, defineErr error
	}{
		{name: "both succeed"},
		{name: "Deduplicated Destination", dedup: true},
		{name: "backup fails", backupErr: errors.New("backup job refused")},
		{name: "restore fails", defineErr: errors.New("define refused")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, database := newVMRunner(t)
			jobID := seedVMJob(t, database, tt.dedup)
			host := &engine.FakeHypervisor{BackupErr: tt.backupErr, DefineErr: tt.defineErr}
			host.Install(t)

			r.RunJob(jobID)
			if status := lastRunStatus(t, database, jobID); (status == "completed") != (tt.backupErr == nil) {
				t.Fatalf("backup status = %q with backup error %v", status, tt.backupErr)
			}
			host.CheckReleased(t, -1)
			if tt.backupErr != nil {
				return
			}

			points, err := database.ListRestorePoints(jobID)
			if err != nil || len(points) != 1 {
				t.Fatalf("restore points = %v, %v", points, err)
			}
			before := host.Opened.Load()
			r.RunRestore(points[0], []runner.RestoreTarget{{Name: "vm1", Type: "vm"}}, t.TempDir(), "")
			if status := lastRunStatus(t, database, jobID); (status == "completed") != (tt.defineErr == nil) {
				t.Fatalf("restore status = %q with define error %v", status, tt.defineErr)
			}
			if host.Opened.Load() == before {
				t.Fatal("the restore never reached libvirt")
			}
			host.CheckReleased(t, -1)
		})
	}
}

// Retention deletes the libvirt checkpoint of each Restore Point it removes.
func TestRetentionReleasesItsConnection(t *testing.T) {
	r, database := newVMRunner(t)
	jobID := seedVMJob(t, database, false)
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.RetentionCount = 1
	if err := database.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	host := &engine.FakeHypervisor{}
	host.Install(t)
	r.RunJob(jobID)
	r.RunJob(jobID)
	if n := host.CheckpointsDeleted.Load(); n != 1 {
		t.Fatalf("checkpoints deleted = %d, want 1", n)
	}
	host.CheckReleased(t, -1)
}

// A cancelled run whose libvirt call never returns loses its connection to the
// abort guard, and cleanup may open a second one. Neither may stay open.
func TestCancelledVMRunReleasesItsConnections(t *testing.T) {
	r, database := newVMRunner(t)
	jobID := seedVMJob(t, database, false)
	(&engine.FakeHypervisor{}).Install(t)
	r.RunJob(jobID)
	points, err := database.ListRestorePoints(jobID)
	if err != nil || len(points) != 1 {
		t.Fatalf("restore points = %v, %v", points, err)
	}
	dest := t.TempDir()

	for name, tt := range map[string]struct {
		run         func()
		connections int64
	}{
		"backup":  {run: func() { r.RunJob(jobID) }, connections: 3}, // inventory, backup, and one to put the VM back
		"restore": {run: func() { r.RunRestore(points[0], []runner.RestoreTarget{{Name: "vm1", Type: "vm"}}, dest, "") }, connections: 1},
	} {
		t.Run(name, func(t *testing.T) {
			host := &engine.FakeHypervisor{HangOnce: true}
			host.Install(t)
			done := make(chan struct{})
			go func() { defer close(done); tt.run() }()
			select {
			case <-host.Hung:
			case <-time.After(30 * time.Second):
				t.Fatal("the run never reached the hanging libvirt call")
			}
			if err := r.CancelJob(jobID); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the cancelled run did not end")
			}
			host.CheckReleased(t, tt.connections)
		})
	}
}
