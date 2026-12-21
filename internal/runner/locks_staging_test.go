package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/ws"
)

// Destination locking and staging location for every Backup Run (#955,
// ADR 0006, ADR 0019). The fakes are the characterisation table's.

// lockProbeBackup is the table's container engine that also records, for
// each capture, the staging directory it wrote to and whether exclusive
// maintenance could have claimed the probed Destination at that moment.
type lockProbeBackup struct {
	*charBackup
	scope     any
	probeDest int64

	mu        sync.Mutex
	stageDirs []string
	claimable []bool
}

func (b *lockProbeBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	claimable := false
	if b.probeDest > 0 {
		if release, ok := maintlock.TryExclusiveDestination(b.scope, b.probeDest); ok {
			claimable = true
			release()
		}
	}
	b.mu.Lock()
	b.stageDirs = append(b.stageDirs, dest)
	b.claimable = append(b.claimable, claimable)
	b.mu.Unlock()
	return b.charBackup.Backup(ctx, item, dest, p)
}

type lockStagingHarness struct {
	r        *Runner
	database *db.DB
	backup   *lockProbeBackup
}

func newLockStagingHarness(t *testing.T) *lockStagingHarness {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)

	r := New(database, hub, nil)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"a\"\n1=\"b\"\n", "")
	r.sleep = func(context.Context, time.Duration) error { return nil }
	docker := &charDocker{running: map[string]bool{"id-a": true, "id-b": true}, filesAtStop: map[string]int{}}
	backup := &lockProbeBackup{charBackup: &charBackup{docker: docker}, scope: database}
	r.containerControl = func() (containerController, error) { return docker, nil }
	r.containerProbe = func() (containerProber, error) { return &charProber{docker: docker}, nil }
	r.containerBackupHandler = func() (engine.Handler, error) { return backup, nil }
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: charContainerA}, {Name: charContainerB}}, nil
	}
	r.containerHealth = func(_, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.snapshotReaper = func(context.Context) snapresume.ReapReport { return snapresume.ReapReport{} }
	return &lockStagingHarness{r: r, database: database, backup: backup}
}

// localDest creates a local Destination with its stage-beside setting.
func (h *lockStagingHarness) localDest(t *testing.T, name string, stageBeside, broken bool) (db.StorageDestination, string) {
	t.Helper()
	dest, dir := charDest(t, h.database, name, false, broken)
	if stageBeside {
		dest.StageBesideDestination = true
		if err := h.database.UpdateStorageDestination(dest); err != nil {
			t.Fatalf("UpdateStorageDestination: %v", err)
		}
	}
	return dest, dir
}

// job creates a two-container Job on primary, with any Secondaries.
func (h *lockStagingHarness) job(t *testing.T, primary db.StorageDestination, retention int, secondaries ...db.StorageDestination) int64 {
	t.Helper()
	off := false
	jobID, err := h.database.CreateJob(db.Job{Name: "locks-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none", RetentionCount: retention,
		ContainerOrder: db.ContainerOrderUnraid, SnapshotResume: &off})
	if err != nil {
		t.Fatal(err)
	}
	var jds []db.JobDestination
	for _, s := range secondaries {
		jds = append(jds, db.JobDestination{StorageDestID: s.ID, InheritRetention: true})
	}
	if len(jds) > 0 {
		if err := h.database.SetJobDestinations(context.Background(), jobID, jds); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range []string{charContainerA, charContainerB} {
		item := ctr(name, i, "")
		item.JobID = jobID
		if _, err := h.database.AddJobItem(item); err != nil {
			t.Fatal(err)
		}
	}
	return jobID
}

func (h *lockStagingHarness) lastRun(t *testing.T, jobID int64) db.JobRun {
	t.Helper()
	runs, err := h.database.GetJobRuns(jobID, 5)
	if err != nil || len(runs) == 0 {
		t.Fatalf("GetJobRuns = %+v, %v; want a run", runs, err)
	}
	return runs[0]
}

// waitRunActive waits until the run has started and can be cancelled.
func (h *lockStagingHarness) waitRunActive(t *testing.T, jobID int64) {
	t.Helper()
	deadline := time.Now().Add(charObsTimeout)
	for time.Now().Before(deadline) {
		h.r.statusMu.RLock()
		active := h.r.currentRun != nil && h.r.currentRun.Active && h.r.currentRun.JobID == jobID
		h.r.statusMu.RUnlock()
		if active {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d did not start", jobID)
}

// waitRunLog waits until the Job's latest run has logged a line containing
// text.
func (h *lockStagingHarness) waitRunLog(t *testing.T, jobID int64, text string) {
	t.Helper()
	deadline := time.Now().Add(charObsTimeout)
	for time.Now().Before(deadline) {
		if runs, err := h.database.GetJobRuns(jobID, 1); err == nil && len(runs) == 1 {
			entries, _ := h.database.ListRunLogEntries(context.Background(), runs[0].ID, 0, 1000)
			for _, e := range entries {
				if strings.Contains(e.Message, text) {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d never logged %q", jobID, text)
}

func (h *lockStagingHarness) captures() int { return int(h.backup.captures.Load()) }

func TestSingleDestinationBackupRunHoldsMaintenanceLock(t *testing.T) {
	h := newLockStagingHarness(t)
	primary, _ := h.localDest(t, "primary", false, false)
	h.backup.probeDest = primary.ID
	jobID := h.job(t, primary, 1)

	h.r.RunJob(jobID)
	h.r.RunJob(jobID)

	if run := h.lastRun(t, jobID); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	h.backup.mu.Lock()
	claimable := append([]bool(nil), h.backup.claimable...)
	h.backup.mu.Unlock()
	if len(claimable) != 4 {
		t.Fatalf("captures probed = %d, want 4", len(claimable))
	}
	for i, c := range claimable {
		if c {
			t.Errorf("capture %d: exclusive maintenance claimed the Destination during the Backup Run", i)
		}
	}
	release, ok := maintlock.TryExclusiveDestination(h.database, primary.ID)
	if !ok {
		t.Fatal("the Backup Run left its shared maintenance lock held")
	}
	release()
	// Retention takes the exclusive lock, so the run must let go first.
	rps, err := h.database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rps) != 1 {
		t.Fatalf("restore points = %d, want 1 after retention keeps 1", len(rps))
	}
}

func TestSingleDestinationBackupRunWaitsForExclusiveMaintenance(t *testing.T) {
	h := newLockStagingHarness(t)
	primary, _ := h.localDest(t, "primary", false, false)
	jobID := h.job(t, primary, 0)

	release, ok := maintlock.TryExclusiveDestination(h.database, primary.ID)
	if !ok {
		t.Fatal("could not claim the Destination")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.r.RunJob(jobID)
	}()
	h.waitRunActive(t, jobID)
	h.waitRunLog(t, jobID, "Waiting for maintenance on Destination")
	if n := h.captures(); n != 0 {
		release()
		<-done
		t.Fatalf("captures = %d while exclusive maintenance held the Destination, want 0", n)
	}
	release()
	select {
	case <-done:
	case <-time.After(charObsTimeout):
		t.Fatal("run did not finish after maintenance released the Destination")
	}
	if run := h.lastRun(t, jobID); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	if n := h.captures(); n != 2 {
		t.Fatalf("captures = %d, want 2", n)
	}
}

func TestSingleDestinationBackupRunCancelledWhileWaitingForMaintenance(t *testing.T) {
	h := newLockStagingHarness(t)
	primary, _ := h.localDest(t, "primary", false, false)
	jobID := h.job(t, primary, 0)

	release, ok := maintlock.TryExclusiveDestination(h.database, primary.ID)
	if !ok {
		t.Fatal("could not claim the Destination")
	}
	defer release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.r.RunJob(jobID)
	}()
	h.waitRunActive(t, jobID)
	h.waitRunLog(t, jobID, "Waiting for maintenance on Destination")
	if err := h.r.CancelJob(jobID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	select {
	case <-done:
	case <-time.After(charObsTimeout):
		t.Fatal("cancelled run kept waiting for the maintenance lock")
	}
	run := h.lastRun(t, jobID)
	if run.Status != "cancelled" {
		t.Fatalf("run status = %q, want cancelled", run.Status)
	}
	if len(run.Destinations) != 1 || run.Destinations[0].Status != "cancelled" {
		t.Errorf("Destination Outcomes = %+v, want one cancelled, like the run", run.Destinations)
	}
	if n := h.captures(); n != 0 {
		t.Fatalf("captures = %d, want 0: nothing is written without the lock", n)
	}
	rps, err := h.database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rps) != 0 {
		t.Fatalf("restore points = %d, want 0", len(rps))
	}
}

// stagedUnder reports whether every recorded capture staged below base. The
// staging directories are gone by now, so base is matched as given and with
// its symlinks resolved (macOS temp dirs live behind /var -> /private/var).
func stagedUnder(t *testing.T, dirs []string, base string) bool {
	t.Helper()
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		return false
	}
	for _, d := range dirs {
		if !strings.HasPrefix(d, base+string(os.PathSeparator)) &&
			!strings.HasPrefix(d, resolvedBase+string(os.PathSeparator)) {
			return false
		}
	}
	return true
}

func TestFanoutStagesBesideLocalPrimary(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(tempdir.SetCachePathsForTest([]string{cache}))
	h := newLockStagingHarness(t)
	primary, primaryDir := h.localDest(t, "primary", true, false)
	secondary, _ := h.localDest(t, "secondary", true, false)
	jobID := h.job(t, primary, 0, secondary)

	h.r.RunJob(jobID)

	if run := h.lastRun(t, jobID); run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	h.backup.mu.Lock()
	dirs := append([]string(nil), h.backup.stageDirs...)
	h.backup.mu.Unlock()
	if !stagedUnder(t, dirs, primaryDir) {
		t.Fatalf("staged in %v, want beside the Primary %s", dirs, primaryDir)
	}
}

func TestFanoutIgnoresSecondaryStageBeside(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(tempdir.SetCachePathsForTest([]string{cache}))
	h := newLockStagingHarness(t)
	// The Primary is local but unreachable, so only the Secondary is a
	// healthy local target. Its stage-beside setting must not decide.
	primary, _ := h.localDest(t, "primary", true, true)
	secondary, _ := h.localDest(t, "secondary", true, false)
	jobID := h.job(t, primary, 0, secondary)

	h.r.RunJob(jobID)

	if run := h.lastRun(t, jobID); run.Status != "partial" {
		t.Fatalf("run status = %q, want partial", run.Status)
	}
	h.backup.mu.Lock()
	dirs := append([]string(nil), h.backup.stageDirs...)
	h.backup.mu.Unlock()
	if !stagedUnder(t, dirs, cache) {
		t.Fatalf("staged in %v, want the cache pool %s", dirs, cache)
	}
}
