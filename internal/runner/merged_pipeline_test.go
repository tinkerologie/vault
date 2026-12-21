package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// Single-Destination Jobs on the one Backup Run pipeline (#957, ADR 0019).
// The fakes are the characterisation table's.

// streamProbeBackup is the table's container engine. It counts staged
// (Backup) and streamed (BackupChunked) captures, records how many staging
// directories exist while each item streams, can fail one item, and runs
// during a hook at each capture.
type streamProbeBackup struct {
	*charBackup
	stageRoot string
	failOn    string
	failErr   error
	during    func(item string)

	staged     atomic.Int32
	mu         sync.Mutex
	stagedSeen []int
}

func (b *streamProbeBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	b.staged.Add(1)
	return b.charBackup.Backup(ctx, item, dest, p)
}

func (b *streamProbeBackup) BackupChunked(ctx context.Context, item engine.BackupItem, repo *dedup.Repo, parent *dedup.Manifest, p engine.ProgressFunc) (dedup.ID, error) {
	entries, _ := os.ReadDir(b.stageRoot)
	b.mu.Lock()
	b.stagedSeen = append(b.stagedSeen, len(entries))
	b.mu.Unlock()
	if b.during != nil {
		b.during(item.Name)
	}
	if item.Name == b.failOn {
		b.captures.Add(1)
		if b.failErr != nil {
			return dedup.ID{}, b.failErr
		}
		return dedup.ID{}, errors.New("chunk store unavailable")
	}
	return b.charBackup.BackupChunked(ctx, item, repo, parent, p)
}

// singleDedupJob creates a two-container Job whose only Destination is a
// Deduplicated one, with the given chain and container settings.
func singleDedupJob(t *testing.T, h *lockStagingHarness, chain string, settings [2]string) (int64, db.StorageDestination) {
	t.Helper()
	primary, _ := charDest(t, h.database, "dedup-primary", true, false)
	off := false
	jobID, err := h.database.CreateJob(db.Job{Name: "stream-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: chain, Enabled: true, Compression: "none", Encryption: "none", RetentionCount: 5,
		ContainerOrder: db.ContainerOrderUnraid, SnapshotResume: &off, VerifyBackup: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{charContainerA, charContainerB} {
		item := ctr(name, i, settings[i])
		item.JobID = jobID
		if _, err := h.database.AddJobItem(item); err != nil {
			t.Fatal(err)
		}
	}
	return jobID, primary
}

func newStreamProbe(t *testing.T, h *lockStagingHarness) *streamProbeBackup {
	t.Helper()
	cache := t.TempDir()
	t.Cleanup(tempdir.SetCachePathsForTest([]string{cache}))
	b := &streamProbeBackup{charBackup: h.backup.charBackup, stageRoot: filepath.Join(cache, tempdir.StageDirName)}
	h.r.containerBackupHandler = func() (engine.Handler, error) { return b, nil }
	return b
}

func TestSingleDedupJobStreamsWithoutStaging(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings [2]string
	}{
		{name: "per-item", settings: [2]string{"", ""}},
		{name: "container group", settings: [2]string{`{"group":"stack"}`, `{"group":"stack"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLockStagingHarness(t)
			probe := newStreamProbe(t, h)
			jobID, _ := singleDedupJob(t, h, "full", tc.settings)

			h.r.RunJob(jobID)

			run := h.lastRun(t, jobID)
			if run.Status != "completed" {
				t.Fatalf("run status = %q, want completed", run.Status)
			}
			if n := probe.staged.Load(); n != 0 {
				t.Errorf("staged captures = %d, want 0: a lone Deduplicated Destination streams", n)
			}
			probe.mu.Lock()
			seen := append([]int(nil), probe.stagedSeen...)
			probe.mu.Unlock()
			if len(seen) != 2 {
				t.Fatalf("streamed captures = %d, want 2", len(seen))
			}
			for i, n := range seen {
				if n != 0 {
					t.Errorf("capture %d saw %d staging dirs, want 0", i, n)
				}
			}
			rp, err := h.database.GetLastRestorePoint(jobID)
			if err != nil {
				t.Fatalf("GetLastRestorePoint: %v", err)
			}
			for _, name := range []string{charContainerA, charContainerB} {
				if _, ok := resolveManifestID(rp, name); !ok {
					t.Errorf("restore point has no manifest for %s", name)
				}
			}
			if !strings.Contains(rp.Metadata, `"verified":true`) {
				t.Errorf("restore point metadata = %s, want verified", rp.Metadata)
			}
		})
	}
}

// An incremental on a lone Deduplicated Destination carries forward from
// its parent: the item is captured with changed_since and the Restore Point
// stays an incremental of the first.
func TestSingleDedupJobIncrementalStreamsFromParent(t *testing.T) {
	h := newLockStagingHarness(t)
	probe := newStreamProbe(t, h)
	var changedSince []string
	var csMu sync.Mutex
	h.r.containerBackupHandler = func() (engine.Handler, error) {
		return &changedSinceRecorder{streamProbeBackup: probe, record: func(cs string) {
			csMu.Lock()
			changedSince = append(changedSince, cs)
			csMu.Unlock()
		}}, nil
	}
	jobID, _ := singleDedupJob(t, h, "incremental", [2]string{"", ""})

	h.r.RunJob(jobID)
	first, err := h.database.GetLastRestorePoint(jobID)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	h.r.RunJob(jobID)

	second, err := h.database.GetLastRestorePoint(jobID)
	if err != nil || second.ID == first.ID {
		t.Fatalf("second run made no Restore Point: %v", err)
	}
	if second.BackupType != "incremental" || second.ParentRestorePointID != first.ID {
		t.Errorf("second Restore Point = %s with parent %d, want incremental of %d", second.BackupType, second.ParentRestorePointID, first.ID)
	}
	csMu.Lock()
	defer csMu.Unlock()
	if len(changedSince) != 4 || changedSince[0] != "" || changedSince[2] == "" || changedSince[3] == "" {
		t.Errorf("changed_since per capture = %q, want empty on the full run and set on the incremental", changedSince)
	}
	if n := probe.staged.Load(); n != 0 {
		t.Errorf("staged captures = %d, want 0", n)
	}
}

type changedSinceRecorder struct {
	*streamProbeBackup
	record func(string)
}

func (c *changedSinceRecorder) BackupChunked(ctx context.Context, item engine.BackupItem, repo *dedup.Repo, parent *dedup.Manifest, p engine.ProgressFunc) (dedup.ID, error) {
	cs, _ := item.Settings["changed_since"].(string)
	c.record(cs)
	return c.streamProbeBackup.BackupChunked(ctx, item, repo, parent, p)
}

// A streamed item that fails is a failed item: the run is partial and its
// Restore Point holds only the item that streamed.
func TestSingleDedupJobStreamFailureIsPartial(t *testing.T) {
	h := newLockStagingHarness(t)
	probe := newStreamProbe(t, h)
	probe.failOn = charContainerB
	jobID, _ := singleDedupJob(t, h, "full", [2]string{"", ""})

	h.r.RunJob(jobID)

	run := h.lastRun(t, jobID)
	if run.Status != "partial" || run.ItemsDone != 1 || run.ItemsFailed != 1 {
		t.Fatalf("run = %s done=%d failed=%d, want partial 1/1", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	rp, err := h.database.GetLastRestorePoint(jobID)
	if err != nil {
		t.Fatalf("GetLastRestorePoint: %v", err)
	}
	if _, ok := resolveManifestID(rp, charContainerA); !ok {
		t.Errorf("restore point has no manifest for %s", charContainerA)
	}
	if _, ok := resolveManifestID(rp, charContainerB); ok {
		t.Errorf("restore point has a manifest for the failed %s", charContainerB)
	}
	if len(run.Destinations) != 1 || run.Destinations[0].Status != "partial" {
		t.Errorf("Destination Outcomes = %+v, want one partial", run.Destinations)
	}
}

// A streamed capture can fail inside the storage layer (opening the
// Destination's adapter or repository), so its error is redacted before it
// reaches the run log and the item's result like any storage error.
func TestSingleDedupJobStreamFailureIsRedacted(t *testing.T) {
	h := newLockStagingHarness(t)
	probe := newStreamProbe(t, h)
	probe.failOn = charContainerB
	probe.failErr = errors.New("open sftp://backup:hunter2@nas.example/vault: auth failed")
	jobID, _ := singleDedupJob(t, h, "full", [2]string{"", ""})

	h.r.RunJob(jobID)

	run := h.lastRun(t, jobID)
	if run.ItemsFailed != 1 {
		t.Fatalf("run = %s failed=%d, want 1 failed item", run.Status, run.ItemsFailed)
	}
	if strings.Contains(run.Log, "hunter2") {
		t.Errorf("run details leak the storage credential: %s", run.Log)
	}
	if !strings.Contains(run.Log, "[redacted]@nas.example") {
		t.Errorf("run details = %s, want the redacted storage error", run.Log)
	}
	entries, err := h.database.ListRunLogEntries(context.Background(), run.ID, 0, 1000)
	if err != nil {
		t.Fatalf("ListRunLogEntries: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Message, "hunter2") || strings.Contains(e.Data, "hunter2") {
			t.Errorf("run log leaks the storage credential: %s %s", e.Message, e.Data)
		}
	}
}

// A single-Destination Backup Run records its Primary's Destination Outcome
// row when it starts. When the Job's Primary moves from A to B mid-run, the
// running run is still recorded on A, which is what a scheduled Restore
// Drill reading a point on A waits on (PR #962).
func TestSingleDestRunRecordsPrimaryOutcomeAtStart(t *testing.T) {
	h := newLockStagingHarness(t)
	destA, _ := h.localDest(t, "dest-a", false, false)
	destB, _ := h.localDest(t, "dest-b", false, false)
	jobID := h.job(t, destA, 5)

	var midRun []db.JobRunDestination
	moved := false
	h.r.containerBackupHandler = func() (engine.Handler, error) {
		return &stagedHook{charBackup: h.backup.charBackup, hook: func() {
			if moved {
				return
			}
			moved = true
			job, err := h.database.GetJob(jobID)
			if err != nil {
				t.Errorf("GetJob: %v", err)
				return
			}
			job.StorageDestID = destB.ID
			if err := h.database.UpdateJob(job); err != nil {
				t.Errorf("UpdateJob: %v", err)
				return
			}
			runs, err := h.database.GetJobRuns(jobID, 1)
			if err != nil || len(runs) != 1 {
				t.Errorf("GetJobRuns = %v, %v", runs, err)
				return
			}
			midRun, _ = h.database.ListJobRunDestinations(runs[0].ID)
			// A scheduled Restore Drill on A must still wait for this run
			// after the Primary moved to B (PR #962).
			if n, err := h.database.CountActiveRunsOnDestination(context.Background(), destA.ID); err != nil || n != 1 {
				t.Errorf("CountActiveRunsOnDestination(A) = %d, %v; want 1", n, err)
			}
		}}, nil
	}

	h.r.RunJob(jobID)

	if len(midRun) != 1 || midRun[0].StorageDestID != destA.ID || midRun[0].Status != "running" {
		t.Fatalf("mid-run Destination Outcomes = %+v, want one running row on A (%d)", midRun, destA.ID)
	}
	run := h.lastRun(t, jobID)
	if run.Status != "completed" || len(run.Destinations) != 1 || run.Destinations[0].StorageDestID != destA.ID {
		t.Errorf("run = %s, outcomes %+v; want completed on A", run.Status, run.Destinations)
	}
}

// stagedHook is the table's container engine with a hook at each capture.
type stagedHook struct {
	*charBackup
	hook func()
}

func (s *stagedHook) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	s.hook()
	return s.charBackup.Backup(ctx, item, dest, p)
}

// An item with no chunked capture (a VM) in a run that streams is staged and
// delivered after its capture, as on any other Destination.
func TestSingleDedupJobStagesItemsWithoutChunkedCapture(t *testing.T) {
	h := newLockStagingHarness(t)
	vm := &fakeVMHandler{backup: func(_ context.Context, _ engine.BackupItem, dest string) (*engine.BackupResult, error) {
		return writeVMBackup(t, dest), nil
	}}
	withFakeVMHandler(t, vm)
	jobID, _ := singleDedupJob(t, h, "full", [2]string{"", ""})
	if _, err := h.database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "vm", ItemName: "win11", ItemID: "win11", Settings: "{}", SortOrder: 2}); err != nil {
		t.Fatal(err)
	}

	h.r.RunJob(jobID)

	run := h.lastRun(t, jobID)
	if run.Status != "completed" || run.ItemsDone != 3 {
		t.Fatalf("run = %s done=%d, want completed 3", run.Status, run.ItemsDone)
	}
	rp, err := h.database.GetLastRestorePoint(jobID)
	if err != nil {
		t.Fatalf("GetLastRestorePoint: %v", err)
	}
	if sizes, _ := rp.ItemSizes(); sizes["win11"] == 0 {
		t.Errorf("restore point item sizes = %v, want win11 delivered", sizes)
	}
}

// Once the streaming target has failed (a staged item's delivery panicked),
// later items are no longer streamed into it: they are staged, and delivery
// finishes them as failed on that Destination.
func TestChunkedHandlerStopsStreamingIntoFailedTarget(t *testing.T) {
	h := newLockStagingHarness(t)
	newStreamProbe(t, h)
	target := &fanoutTarget{dest: db.StorageDestination{ID: 1, DedupEnabled: true}, status: "running"}
	p := &fanoutRun{r: h.r, streamTo: target}

	if _, streams := p.chunkedHandler("container"); !streams {
		t.Fatal("a running Deduplicated target should be streamed into")
	}
	target.status = "failed"
	if _, streams := p.chunkedHandler("container"); streams {
		t.Error("a failed target is still streamed into")
	}
}
