package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// healthCheckRecorder counts container health checks per container name and
// the container_health_check events broadcast for them.
type healthCheckRecorder struct {
	mu      sync.Mutex
	checks  map[string]int
	events  map[string]int
	stopped chan struct{}
}

func newHealthCheckRecorder(t *testing.T, r *Runner, events <-chan []byte) *healthCheckRecorder {
	t.Helper()
	rec := &healthCheckRecorder{
		checks:  map[string]int{},
		events:  map[string]int{},
		stopped: make(chan struct{}),
	}
	r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		rec.mu.Lock()
		rec.checks[name]++
		rec.mu.Unlock()
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	go func() {
		for {
			select {
			case raw := <-events:
				var msg map[string]any
				if json.Unmarshal(raw, &msg) == nil && msg["type"] == "container_health_check" {
					name, _ := msg["name"].(string)
					rec.mu.Lock()
					rec.events[name]++
					rec.mu.Unlock()
				}
			case <-rec.stopped:
				return
			}
		}
	}()
	t.Cleanup(func() { close(rec.stopped) })
	return rec
}

// waitFor polls until every name has been checked and broadcast at least
// once, then returns the counts.
func (rec *healthCheckRecorder) waitFor(names []string, timeout time.Duration) (checks, events map[string]int) {
	deadline := time.Now().Add(timeout)
	for {
		rec.mu.Lock()
		done := true
		for _, n := range names {
			if rec.checks[n] == 0 || rec.events[n] == 0 {
				done = false
			}
		}
		checks, events = copyCounts(rec.checks), copyCounts(rec.events)
		rec.mu.Unlock()
		if done || time.Now().After(deadline) {
			return checks, events
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func copyCounts(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// setupFanoutContainerJob creates a Job with a Primary and one Secondary
// Destination backing up the named containers in the given container mode.
func setupFanoutContainerJob(t *testing.T, r *Runner, d *db.DB, mode string, names []string) int64 {
	t.Helper()
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	r.containerBackupHandler = func() (engine.Handler, error) { return &fakeSingleCaptureContainerHandler{}, nil }
	r.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }

	prim := createLocalDestWithMode(t, d, "hc-prim-"+mode, filepath.Join(t.TempDir(), "p"), false)
	sec := createLocalDestWithMode(t, d, "hc-sec-"+mode, filepath.Join(t.TempDir(), "s"), false)
	jobID, err := d.CreateJob(db.Job{
		Name:            "fanout-health-" + mode,
		Enabled:         true,
		BackupTypeChain: "full",
		ContainerMode:   mode,
		Compression:     "none",
		StorageDestID:   prim.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{
		{StorageDestID: sec.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: n, ItemID: "cid-" + n, Settings: `{}`,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return jobID
}

func assertCheckedOnce(t *testing.T, names []string, checks, events map[string]int) {
	t.Helper()
	for _, n := range names {
		if checks[n] != 1 {
			t.Errorf("container %q health-checked %d time(s), want exactly 1 (checks=%v)", n, checks[n], checks)
		}
		if events[n] == 0 {
			t.Errorf("no container_health_check event broadcast for %q (events=%v)", n, events)
		}
	}
	if len(checks) != len(names) {
		t.Errorf("health-checked containers = %v, want only %v", checks, names)
	}
}

// Issue #950: on a Job with a Secondary Destination, a per-item container
// that is not in a Container Group is health-checked once after its capture.
func TestMultiDestPerItemContainerHealthChecked(t *testing.T) {
	r, d, events := newTestRunnerWithHub(t)
	rec := newHealthCheckRecorder(t, r, events)
	names := []string{"plex"}
	jobID := setupFanoutContainerJob(t, r, d, "one_by_one", names)

	r.RunJobManual(jobID)

	checks, evs := rec.waitFor(names, 5*time.Second)
	assertCheckedOnce(t, names, checks, evs)
}

// Issue #950: on a Job with a Secondary Destination, every container
// restarted after a stop_all batch is health-checked once.
func TestMultiDestStopAllContainersHealthChecked(t *testing.T) {
	r, d, events := newTestRunnerWithHub(t)
	rec := newHealthCheckRecorder(t, r, events)
	names := []string{"plex", "sonarr"}
	jobID := setupFanoutContainerJob(t, r, d, "stop_all", names)

	r.RunJobManual(jobID)

	checks, evs := rec.waitFor(names, 5*time.Second)
	assertCheckedOnce(t, names, checks, evs)
}

// The health check after a stop_all restart stops when the run is cancelled
// instead of checking each remaining container (Greptile review on #959).
func TestVerifyRestartedContainersStopsWhenRunCancelled(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var checked []string
	r.containerHealth = func(_ string, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		checked = append(checked, name)
		cancel() // the user cancels while the first container is checked
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	items := []db.JobItem{
		{ItemType: "container", ItemName: "plex", ItemID: "id-plex"},
		{ItemType: "container", ItemName: "sonarr", ItemID: "id-sonarr"},
		{ItemType: "container", ItemName: "radarr", ItemID: "id-radarr"},
	}

	r.verifyRestartedContainers(ctx, 0, db.Job{Name: "cancelled"}, items, nil, []string{"id-plex", "id-sonarr", "id-radarr"})

	if len(checked) != 1 || checked[0] != "plex" {
		t.Fatalf("checked %v after cancel; want only [plex]", checked)
	}
}

// A container recreated since the Job saved it is health-checked by the ID
// re-resolved for this run, not the removed one (Greptile review on #959).
func TestContainerHealthIDPrefersReResolvedID(t *testing.T) {
	item := db.JobItem{ItemType: "container", ItemName: "plex", ItemID: "old-id"}
	if got := containerHealthID(item, map[string]string{"plex": "new-id"}); got != "new-id" {
		t.Fatalf("containerHealthID with a re-resolved ID = %q, want new-id", got)
	}
	if got := containerHealthID(item, map[string]string{"sonarr": "other"}); got != "old-id" {
		t.Fatalf("containerHealthID without a re-resolved ID = %q, want old-id", got)
	}
	if got := containerHealthID(item, nil); got != "old-id" {
		t.Fatalf("containerHealthID with no resolutions = %q, want old-id", got)
	}
}
