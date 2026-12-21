package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// Stop Unit capture on fan-out Backup Runs (#956, ADR 0019). The fakes are
// the characterisation table's.

// stagingPeakBackup is the table's container engine that records, at each
// capture, how many other staging directories still exist.
type stagingPeakBackup struct {
	*charBackup
	stageRoot string

	mu         sync.Mutex
	otherStage []int
}

func (b *stagingPeakBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	entries, _ := os.ReadDir(b.stageRoot)
	others := 0
	for _, e := range entries {
		if e.IsDir() && filepath.Join(b.stageRoot, e.Name()) != dest {
			others++
		}
	}
	b.mu.Lock()
	b.otherStage = append(b.otherStage, others)
	b.mu.Unlock()
	return b.charBackup.Backup(ctx, item, dest, p)
}

// stopUnitJob creates a fan-out Job of containers a and b on primary with
// one Secondary; settings gives each container's settings.
func stopUnitJob(t *testing.T, h *lockStagingHarness, containerMode string, primary, secondary db.StorageDestination, settings [2]string) int64 {
	t.Helper()
	off := false
	jobID, err := h.database.CreateJob(db.Job{Name: "units-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none", RetentionCount: 5,
		ContainerMode: containerMode, ContainerOrder: db.ContainerOrderUnraid, SnapshotResume: &off})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.database.SetJobDestinations(context.Background(), jobID, []db.JobDestination{
		{StorageDestID: secondary.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{charContainerA, charContainerB} {
		item := ctr(name, i, settings[i])
		item.JobID = jobID
		if _, err := h.database.AddJobItem(item); err != nil {
			t.Fatal(err)
		}
	}
	return jobID
}

func restorePointsPerDest(t *testing.T, d *db.DB, jobID int64, primary db.StorageDestination, dests ...db.StorageDestination) []int {
	t.Helper()
	rps, err := d.ListRestorePoints(jobID)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int, len(dests))
	for i, dest := range dests {
		for _, rp := range rps {
			if db.EffectiveStorageDestID(rp, db.Job{StorageDestID: primary.ID}) == dest.ID {
				out[i]++
			}
		}
	}
	return out
}

func TestFanoutFreesStagingBetweenStopUnits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings [2]string
	}{
		{name: "per-item", settings: [2]string{"", ""}},
		{name: "container groups", settings: [2]string{`{"group":"one"}`, `{"group":"two"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLockStagingHarness(t)
			cache := t.TempDir()
			t.Cleanup(tempdir.SetCachePathsForTest([]string{cache}))
			peak := &stagingPeakBackup{charBackup: h.backup.charBackup, stageRoot: filepath.Join(cache, tempdir.StageDirName)}
			h.r.containerBackupHandler = func() (engine.Handler, error) { return peak, nil }
			primary, _ := h.localDest(t, "primary", false, false)
			secondary, _ := h.localDest(t, "secondary", false, false)
			jobID := stopUnitJob(t, h, "", primary, secondary, tc.settings)

			h.r.RunJob(jobID)

			if run := h.lastRun(t, jobID); run.Status != "completed" {
				t.Fatalf("run status = %q, want completed", run.Status)
			}
			peak.mu.Lock()
			others := append([]int(nil), peak.otherStage...)
			peak.mu.Unlock()
			if len(others) != 2 {
				t.Fatalf("captures = %d, want 2", len(others))
			}
			if others[1] != 0 {
				t.Errorf("container a was still staged while b was captured (%d other staging dirs): staging must be freed between Stop Units", others[1])
			}
			if got := restorePointsPerDest(t, h.database, jobID, primary, primary, secondary); got[0] != 1 || got[1] != 1 {
				t.Errorf("restore points per Destination = %v, want [1 1]", got)
			}
		})
	}
}

// stubStagingFree makes the staging space report free bytes.
func stubStagingFree(t *testing.T, free uint64) {
	t.Helper()
	orig := stagingFreeBytes
	t.Cleanup(func() { stagingFreeBytes = orig })
	stagingFreeBytes = func(db.StorageDestination, string) uint64 { return free }
}

func TestFanoutStopUnitLargerThanStagingFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name         string
		free         uint64
		wantFallback bool
	}{
		{name: "fits", free: 10_000},
		{name: "short", free: 1_000, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLockStagingHarness(t)
			stubStagingFree(t, tc.free)
			primary, primaryDir := h.localDest(t, "primary", false, false)
			secondary, secondaryDir := h.localDest(t, "secondary", false, false)
			h.backup.docker.destDirs = []string{primaryDir, secondaryDir}
			jobID := stopUnitJob(t, h, "", primary, secondary, [2]string{`{"group":"stack"}`, `{"group":"stack"}`})
			// The last Restore Point says a and b take 600 bytes each.
			prevRun, err := h.database.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed"})
			if err != nil {
				t.Fatal(err)
			}
			meta, _ := json.Marshal(map[string]any{"item_sizes": map[string]int64{charContainerA: 600, charContainerB: 600}})
			if _, err := h.database.CreateRestorePoint(db.RestorePoint{JobRunID: prevRun, JobID: jobID, StorageDestID: primary.ID,
				BackupType: "full", StoragePath: "old", Metadata: string(meta)}); err != nil {
				t.Fatal(err)
			}

			h.r.RunJob(jobID)

			run := h.lastRun(t, jobID)
			if run.Status != "completed" {
				t.Fatalf("run status = %q, want completed", run.Status)
			}
			entries, err := h.database.ListRunLogEntries(context.Background(), run.ID, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var warning *db.RunLogEntry
			for i, e := range entries {
				if strings.Contains(e.Message, "Staging space is short") {
					warning = &entries[i]
				}
			}
			docker := h.backup.docker
			docker.mu.Lock()
			deliveredWhileStopped := docker.deliveredWhileStopped
			docker.mu.Unlock()
			if !tc.wantFallback {
				if warning != nil {
					t.Errorf("unexpected staging warning: %q", warning.Message)
				}
				if deliveredWhileStopped {
					t.Error("a Destination gained files while the group was stopped")
				}
				return
			}
			if warning == nil || warning.Level != runLogLevelWarn {
				t.Fatalf("no staging shortfall warning in the run log: %+v", entries)
			}
			var data struct {
				Estimate  int64 `json:"estimate_bytes"`
				Free      int64 `json:"free_bytes"`
				Shortfall int64 `json:"shortfall_bytes"`
			}
			if err := json.Unmarshal([]byte(warning.Data), &data); err != nil {
				t.Fatal(err)
			}
			if data.Estimate != 1200 || data.Free != 1000 || data.Shortfall != 200 {
				t.Errorf("warning data = %+v, want estimate 1200, free 1000, shortfall 200", data)
			}
			if !strings.Contains(warning.Message, `Container Group "stack"`) || !strings.Contains(warning.Message, "short by 200 B") {
				t.Errorf("warning = %q, want it to name the group and the shortfall", warning.Message)
			}
			if !deliveredWhileStopped {
				t.Error("the fallback should deliver item by item while the group stays stopped")
			}
			if got := restorePointsPerDest(t, h.database, jobID, primary, primary, secondary); got[0] != 2 || got[1] != 1 {
				t.Errorf("restore points per Destination = %v, want [2 1] (one old, one new on the Primary)", got)
			}
		})
	}
}

func TestChooseCaptureStrategy(t *testing.T) {
	for _, tc := range []struct {
		estimate      int64
		free          uint64
		want          captureStrategy
		wantShortfall int64
	}{
		{estimate: 0, free: 10, want: captureStaged},
		{estimate: 10, free: 0, want: captureStaged},
		{estimate: 10, free: 10, want: captureStaged},
		{estimate: 11, free: 10, want: captureFallback, wantShortfall: 1},
	} {
		got, shortfall := chooseCaptureStrategy(tc.estimate, tc.free)
		if got != tc.want || shortfall != tc.wantShortfall {
			t.Errorf("chooseCaptureStrategy(%d, %d) = %v, %d; want %v, %d", tc.estimate, tc.free, got, shortfall, tc.want, tc.wantShortfall)
		}
	}
}

func TestPlanStopUnits(t *testing.T) {
	folder := db.JobItem{ItemType: "folder", ItemName: "docs"}
	items := []db.JobItem{folder, ctr("a", 0, `{"group":"g"}`), ctr("b", 1, `{"group":"g"}`), ctr("c", 2, ""), {ItemType: "vm", ItemName: "vm1"}}
	describe := func(units []stopUnit) string {
		var parts []string
		for _, u := range units {
			parts = append(parts, u.label()+"="+names(u.items))
		}
		return strings.Join(parts, "; ")
	}
	if got, want := describe(planStopUnits(db.Job{}, items)), `docs (folder)=docs; Container Group "g"=a,b; c (container)=c; vm1 (vm)=vm1`; got != want {
		t.Errorf("per-item units = %s\nwant %s", got, want)
	}
	if got, want := describe(planStopUnits(db.Job{ContainerMode: "stop_all"}, items)), `docs (folder)=docs; all containers (stop_all)=a,b,c; vm1 (vm)=vm1`; got != want {
		t.Errorf("stop_all units = %s\nwant %s", got, want)
	}
}

func TestFanoutFailsClosedOnDestinationDeletedWhileWaiting(t *testing.T) {
	h := newLockStagingHarness(t)
	primary, _ := h.localDest(t, "primary", false, false)
	secondary, secondaryDir := h.localDest(t, "secondary", false, false)
	jobID := stopUnitJob(t, h, "", primary, secondary, [2]string{"", ""})

	release, ok := maintlock.TryExclusiveDestination(h.database, secondary.ID)
	if !ok {
		t.Fatal("could not claim the Secondary")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.r.RunJob(jobID)
	}()
	h.waitRunActive(t, jobID)
	if _, err := h.database.Exec(`DELETE FROM storage_destinations WHERE id = ?`, secondary.ID); err != nil {
		release()
		<-done
		t.Fatal(err)
	}
	release()
	<-done

	run := h.lastRun(t, jobID)
	if run.Status != "partial" {
		t.Errorf("run status = %q, want partial", run.Status)
	}
	var secondaryOutcome *db.JobRunDestination
	for i, rd := range run.Destinations {
		if rd.StorageDestID == secondary.ID {
			secondaryOutcome = &run.Destinations[i]
		}
	}
	if secondaryOutcome == nil || secondaryOutcome.Status != "failed" || !strings.Contains(secondaryOutcome.Error, "deleted") {
		t.Fatalf("Secondary outcome = %+v, want failed naming the deletion", secondaryOutcome)
	}
	if got := restorePointsPerDest(t, h.database, jobID, primary, primary, secondary); got[0] != 1 || got[1] != 0 {
		t.Errorf("restore points per Destination = %v, want [1 0]", got)
	}
	var written []string
	_ = filepath.WalkDir(secondaryDir, func(p string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			written = append(written, p)
		}
		return nil
	})
	if len(written) > 0 {
		t.Errorf("files written to the deleted Destination: %v", written)
	}
}

func TestFanoutCapturesAllFull(t *testing.T) {
	parent := &db.RestorePoint{ID: 1}
	classic := &fanoutTarget{dest: db.StorageDestination{ID: 1}, bt: backupTypeResult{BackupType: "incremental", ParentRP: parent}}
	deduped := &fanoutTarget{dest: db.StorageDestination{ID: 2, DedupEnabled: true}, bt: backupTypeResult{BackupType: "incremental", ParentRP: parent}}
	fullOnly := &fanoutTarget{dest: db.StorageDestination{ID: 3}, bt: backupTypeResult{BackupType: "full"}}
	coordinate := ctr("db", 0, `{"group":"g","skip_backup":true}`)
	for _, tc := range []struct {
		name    string
		healthy []*fanoutTarget
		items   []db.JobItem
		want    bool
	}{
		{name: "full chain", healthy: []*fanoutTarget{fullOnly}, items: []db.JobItem{ctr("a", 0, "")}, want: true},
		{name: "classic incremental container", healthy: []*fanoutTarget{classic}, items: []db.JobItem{ctr("a", 0, "")}, want: false},
		{name: "coordinate-only member is never captured", healthy: []*fanoutTarget{classic}, items: []db.JobItem{coordinate}, want: true},
		{name: "incremental VM", healthy: []*fanoutTarget{classic}, items: []db.JobItem{{ItemType: "vm", ItemName: "vm1"}}, want: false},
		{name: "plugin on a classic chain", healthy: []*fanoutTarget{classic}, items: []db.JobItem{{ItemType: "plugin", ItemName: "p"}}, want: false},
		{name: "flash has no diff listing", healthy: []*fanoutTarget{classic}, items: []db.JobItem{{ItemType: "flash", ItemName: "f"}}, want: true},
		{name: "Deduplicated earliest parent captures in full", healthy: []*fanoutTarget{deduped}, items: []db.JobItem{{ItemType: "folder", ItemName: "docs"}}, want: true},
	} {
		if got := fanoutCapturesAllFull(tc.healthy, tc.items); got != tc.want {
			t.Errorf("%s: fanoutCapturesAllFull = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFailDeletedTargetsSkipsSettledTargets(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	gone := &fanoutTarget{dest: db.StorageDestination{ID: 999, Name: "gone"}, status: "failed", errMsg: "earlier"}
	r.failDeletedTargets(1, 1, []*fanoutTarget{gone})
	if gone.errMsg != "earlier" {
		t.Errorf("a target that already failed was re-failed: %q", gone.errMsg)
	}
	if anyRunningTarget([]*fanoutTarget{gone}) {
		t.Error("anyRunningTarget = true with no running target")
	}
	_ = d.Close()
	open := &fanoutTarget{dest: db.StorageDestination{ID: 1, Name: "x"}, status: "running"}
	r.failDeletedTargets(1, 1, []*fanoutTarget{open})
	if open.status != "failed" || !strings.Contains(open.errMsg, "could not re-read destination") {
		t.Errorf("target = %q %q, want failed closed when the Destination cannot be read", open.status, open.errMsg)
	}
}

// deliverCapturedItemsToDest drives one Destination the way a fan-out run
// does across its Stop Units: it delivers every captured item, then records
// the Restore Point and settles the Destination's outcome.
func (r *Runner) deliverCapturedItemsToDest(
	ctx context.Context,
	job db.Job,
	allItems []db.JobItem,
	runID int64,
	timestamp string,
	encryptPassphrase string,
	flashRuns map[string]flash.Options,
	captured []capturedItemEntry,
	captureFailedCount int,
	itemsWithSkips int,
	itemsWithDumpFailures int,
	t *fanoutTarget,
	concurrency int,
) {
	allCapturedFull := true
	for _, c := range captured {
		if !c.fullCapture {
			allCapturedFull = false
			break
		}
	}
	r.beginFanoutDelivery(job, runID, t, allCapturedFull)
	r.deliverItemsToDest(ctx, job, runID, encryptPassphrase, captured, t, concurrency)
	p := &fanoutRun{r: r, job: job, items: allItems, runID: runID, encryptPassphrase: encryptPassphrase, flashRuns: flashRuns}
	p.finishDelivery(ctx, t, timestamp, captureFailedCount, itemsWithSkips, itemsWithDumpFailures)
}

// restartFailingDocker is the table's Docker whose StartContainer fails for
// one container.
type restartFailingDocker struct {
	*charDocker
	failID string
}

func (d *restartFailingDocker) StartContainer(ctx context.Context, id string) error {
	if id == d.failID {
		return errors.New("start " + id + ": no such container")
	}
	return d.charDocker.StartContainer(ctx, id)
}

// A Container Group member Vault could not restart is one failed item in
// the run's live progress, even though its capture is then delivered: the
// next Stop Unit's capture sees 1 done and 1 failed, not 2 done and 1 failed.
func TestFanoutRestartFailureCountedOnceInLiveProgress(t *testing.T) {
	h := newLockStagingHarness(t)
	h.r.dockerUserPrefsPath, h.r.dockerAutostartPath = writeDockerFiles(t, "0=\"a\"\n1=\"b\"\n2=\"c\"\n", "")
	docker := h.backup.docker
	docker.running["id-c"] = true
	h.r.containerControl = func() (containerController, error) {
		return &restartFailingDocker{charDocker: docker, failID: "id-b"}, nil
	}
	h.r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: charContainerA}, {Name: charContainerB}, {Name: "c"}}, nil
	}
	primary, _ := h.localDest(t, "primary", false, false)
	off := false
	jobID, err := h.database.CreateJob(db.Job{Name: "restart-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none", RetentionCount: 5,
		ContainerOrder: db.ContainerOrderUnraid, SnapshotResume: &off})
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range []db.JobItem{
		ctr(charContainerA, 0, `{"group":"stack"}`), ctr(charContainerB, 1, `{"group":"stack"}`), ctr("c", 2, ""),
	} {
		it.JobID = jobID
		it.SortOrder = i
		if _, err := h.database.AddJobItem(it); err != nil {
			t.Fatal(err)
		}
	}
	var seenDone, seenFailed = -1, -1
	h.r.containerBackupHandler = func() (engine.Handler, error) {
		return &stagedHookItem{charBackup: h.backup.charBackup, hook: func(name string) {
			if name != "c" {
				return
			}
			runs, err := h.database.GetJobRuns(jobID, 1)
			if err != nil || len(runs) != 1 {
				t.Errorf("GetJobRuns = %v, %v", runs, err)
				return
			}
			seenDone, seenFailed = runs[0].ItemsDone, runs[0].ItemsFailed
		}}, nil
	}

	h.r.RunJob(jobID)

	if seenDone != 1 || seenFailed != 1 {
		t.Errorf("live progress before c = %d done, %d failed; want 1 done and 1 failed", seenDone, seenFailed)
	}
	if run := h.lastRun(t, jobID); run.ItemsDone != 2 || run.ItemsFailed != 1 {
		t.Errorf("run = %s done=%d failed=%d, want 2 done and 1 failed", run.Status, run.ItemsDone, run.ItemsFailed)
	}
}

// stagedHookItem is the table's container engine with a hook, given the
// item name, at each staged capture.
type stagedHookItem struct {
	*charBackup
	hook func(name string)
}

func (s *stagedHookItem) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	s.hook(item.Name)
	return s.charBackup.Backup(ctx, item, dest, p)
}

// A one-item Stop Unit gains nothing from the fallback, so its staging
// notice says the item may not fit instead of claiming it was delivered
// item by item. A multi-item unit's notice is unchanged.
func TestNoteStagingShortfallWording(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	jobID, err := d.CreateJob(db.Job{Name: "short-" + nextUniqueRunner(t), BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	p := &fanoutRun{r: r, runID: runID}
	single := stopUnit{kind: unitItem, items: []db.JobItem{ctr(charContainerA, 0, "")}}
	group := stopUnit{kind: unitGroup, group: "stack", items: []db.JobItem{ctr(charContainerA, 0, ""), ctr(charContainerB, 1, "")}}

	p.noteStagingShortfall(single, 1200, 1000, 200)
	p.noteStagingShortfall(group, 1200, 1000, 200)

	if len(p.stagingNotes) != 2 {
		t.Fatalf("staging notes = %q, want 2", p.stagingNotes)
	}
	if strings.Contains(p.stagingNotes[0], "item by item") || !strings.Contains(p.stagingNotes[0], "may not fit") {
		t.Errorf("one-item note = %q, want it to say the item may not fit", p.stagingNotes[0])
	}
	if !strings.Contains(p.stagingNotes[1], "delivered item by item") {
		t.Errorf("group note = %q, want item by item", p.stagingNotes[1])
	}
	entries, err := d.ListRunLogEntries(context.Background(), runID, 0, 100)
	if err != nil || len(entries) != 2 {
		t.Fatalf("run log = %+v, %v; want 2 entries", entries, err)
	}
	if strings.Contains(entries[0].Message, "item by item") {
		t.Errorf("one-item warning = %q, want no item-by-item claim", entries[0].Message)
	}
	if !strings.Contains(entries[1].Message, "item by item while it stays stopped") {
		t.Errorf("group warning = %q, want item by item while it stays stopped", entries[1].Message)
	}
}

// A Stop Unit that stops its containers together (stop_all or a Container
// Group) stages their Database Dumps before the stop, so its estimate adds
// each wanted dump's last recorded size. A one-item unit dumps in its own
// turn and adds nothing.
func TestUnitEstimateIncludesPreStopDatabaseDumps(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	jobID, err := d.CreateJob(db.Job{Name: "dumps-" + nextUniqueRunner(t), BackupTypeChain: "full", ContainerMode: "stop_all"})
	if err != nil {
		t.Fatal(err)
	}
	dumped := ctr(charContainerA, 0, `{"database_dump":true}`)
	kept := ctr(charContainerB, 1, `{"database_dump":true,"no_stop":true}`)
	for _, it := range []db.JobItem{dumped, kept} {
		it.JobID = jobID
		if _, err := d.AddJobItem(it); err != nil {
			t.Fatal(err)
		}
	}
	prevRun, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{charContainerA, charContainerB} {
		if err := d.RecordDBDumpSample(db.DBDumpSample{JobID: jobID, RunID: prevRun, ItemName: name, Kind: "postgres", UncompressedBytes: 500}); err != nil {
			t.Fatal(err)
		}
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	p := &fanoutRun{r: r, job: db.Job{ID: jobID}, runID: runID,
		itemSizes: map[string]int64{charContainerA: 600, charContainerB: 600}}

	if got := p.unitEstimate(stopUnit{kind: unitStopAll, items: []db.JobItem{dumped, kept}}); got != 1700 {
		t.Errorf("stop_all estimate = %d, want 1700 (two items and a's dump; b keeps running)", got)
	}
	if got := p.unitEstimate(stopUnit{kind: unitGroup, group: "g", items: []db.JobItem{dumped}}); got != 1100 {
		t.Errorf("group estimate = %d, want 1100", got)
	}
	if got := p.unitEstimate(stopUnit{kind: unitItem, items: []db.JobItem{dumped}}); got != 600 {
		t.Errorf("one-item estimate = %d, want 600", got)
	}
}
