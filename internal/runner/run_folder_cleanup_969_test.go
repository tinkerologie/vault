package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// A Destination that ends a Backup Run without a Restore Point has its run
// folder removed when it holds nothing, so cancelled runs do not leave empty
// folders that retention never sees (#969).

type runFolderFixture struct {
	r       *Runner
	d       *db.DB
	dest    db.StorageDestination
	root    string
	jobID   int64
	runID   int64
	jobName string
}

func newRunFolderFixture(t *testing.T, name string) runFolderFixture {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	root := filepath.Join(t.TempDir(), "dest")
	dest := createLocalDestWithMode(t, d, name, root, false)
	jobID, err := d.CreateJob(db.Job{Name: name, Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	return runFolderFixture{r: r, d: d, dest: dest, root: root, jobID: jobID, runID: runID, jobName: name}
}

// stagedItems stages one small file per name, as a capture would.
func stagedItems(t *testing.T, names ...string) []capturedItemEntry {
	t.Helper()
	out := make([]capturedItemEntry, 0, len(names))
	for _, name := range names {
		stage := t.TempDir()
		if err := os.WriteFile(filepath.Join(stage, "data.tar"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		out = append(out, capturedItemEntry{
			engineItem: engine.BackupItem{Name: name, Type: "folder"}, dbItem: db.JobItem{ItemName: name, ItemType: "folder"},
			tmpDir: stage, fullCapture: true, result: &engine.BackupResult{Files: []engine.BackupFile{{Name: "data.tar", Size: int64(len(name))}}},
		})
	}
	return out
}

func (f runFolderFixture) runLogText(t *testing.T) string {
	t.Helper()
	entries, err := f.d.ListRunLogEntries(context.Background(), f.runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Level + ": " + e.Message + "\n")
	}
	return b.String()
}

func TestCancelBeforeDeliveryRemovesEmptyRunFolder(t *testing.T) {
	f := newRunFolderFixture(t, "cancel-empty")
	base := f.jobName + "/2026-12-21_211154"
	// The interrupted upload left the item's folder behind, empty.
	if err := os.MkdirAll(filepath.Join(f.root, base, "one"), 0o750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := &fanoutTarget{dest: f.dest, role: db.JobRunDestRolePrimary, basePath: base, bt: backupTypeResult{BackupType: "full"}}
	f.r.deliverCapturedItemsToDest(ctx, db.Job{ID: f.jobID, Name: f.jobName}, nil, f.runID, "2026-12-21_211154", "", nil, stagedItems(t, "one"), 0, 0, 0, target, 1)

	if target.status != "cancelled" || target.restorePointID != 0 {
		t.Fatalf("target status=%q restorePointID=%d; want cancelled without a Restore Point", target.status, target.restorePointID)
	}
	if _, err := os.Stat(filepath.Join(f.root, base)); !os.IsNotExist(err) {
		t.Fatalf("run folder still present (stat err=%v); want it removed", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, f.jobName)); err != nil {
		t.Fatalf("job folder: %v; want it kept", err)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "Removed empty run folder") {
		t.Fatalf("run log = %q; want a line about the removed run folder", logs)
	}
}

func TestCancelAfterPartialDeliveryKeepsRestorePointFolder(t *testing.T) {
	f := newRunFolderFixture(t, "cancel-partial")
	base := f.jobName + "/2026-12-21_211154"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := &fanoutTarget{dest: f.dest, role: db.JobRunDestRolePrimary, basePath: base, bt: backupTypeResult{BackupType: "full"},
		// The operator cancels as soon as item one has reached the Destination.
		itemFinished: func(fanoutItemKey, int64, string) { cancel() }}
	f.r.deliverCapturedItemsToDest(ctx, db.Job{ID: f.jobID, Name: f.jobName}, nil, f.runID, "2026-12-21_211154", "", nil, stagedItems(t, "one", "two"), 0, 0, 0, target, 1)

	if target.status != "cancelled" || target.restorePointID == 0 {
		t.Fatalf("target status=%q restorePointID=%d; want cancelled with a Restore Point", target.status, target.restorePointID)
	}
	for _, rel := range []string{"manifest.json", "one/data.tar"} {
		if _, err := os.Stat(filepath.Join(f.root, base, rel)); err != nil {
			t.Errorf("%s: %v; want the Restore Point's folder kept whole", rel, err)
		}
	}
	// The Restore Point and its manifest name only the delivered item (#964).
	manifest, err := os.ReadFile(filepath.Join(f.root, base, "manifest.json"))
	if err != nil || !strings.Contains(string(manifest), `"one"`) || strings.Contains(string(manifest), `"two"`) {
		t.Errorf("manifest = %s, %v; want item one only", manifest, err)
	}
	if rp, err := f.d.GetRestorePoint(target.restorePointID); err != nil || strings.Contains(rp.Metadata, `"two"`) {
		t.Errorf("Restore Point metadata = %+v, %v; want no item two", rp.Metadata, err)
	}
	if _, err := os.Stat(filepath.Join(f.root, base, "two")); !os.IsNotExist(err) {
		t.Errorf("item two folder: stat err=%v; want nothing of the undelivered item", err)
	}
	if logs := f.runLogText(t); strings.Contains(logs, "run folder") {
		t.Fatalf("run log = %q; want no run-folder cleanup line for a Destination with a Restore Point", logs)
	}
}

func TestCancelledRunFolderWithUnexpectedContentIsKeptAndLogged(t *testing.T) {
	f := newRunFolderFixture(t, "cancel-stray")
	base := f.jobName + "/2026-12-21_211154"
	stray := filepath.Join(f.root, base, "one", "partial.tar")
	if err := os.MkdirAll(filepath.Dir(stray), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := &fanoutTarget{dest: f.dest, role: db.JobRunDestRolePrimary, basePath: base, bt: backupTypeResult{BackupType: "full"}}
	f.r.deliverCapturedItemsToDest(ctx, db.Job{ID: f.jobID, Name: f.jobName}, nil, f.runID, "2026-12-21_211154", "", nil, stagedItems(t, "one"), 0, 0, 0, target, 1)

	if target.status != "cancelled" {
		t.Fatalf("target status=%q; want cancelled (cleanup must not change the outcome)", target.status)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatalf("stray file: %v; want it kept", err)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Kept run folder") || !strings.Contains(logs, "holds files") {
		t.Fatalf("run log = %q; want a warning that the run folder was kept", logs)
	}
}

// An object store has no folders: a run prefix with an object under it is
// kept and logged, and an empty one needs no delete at all.
func TestRunFolderOnObjectStoreGoesThroughTheAdapter(t *testing.T) {
	f := newRunFolderFixture(t, "s3-job")
	job := db.Job{ID: f.jobID, Name: f.jobName}
	adapter := dedup.NewFakeAdapter()
	if err := adapter.Write("s3-job/run-a/one/part.tar", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	f.r.removeEmptyRunFolder(context.Background(), adapter, job, f.runID, f.dest, "s3-job/run-a")
	if _, err := adapter.Stat("s3-job/run-a/one/part.tar"); err != nil {
		t.Fatalf("object under the run prefix: %v; want it kept", err)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "holds files") {
		t.Fatalf("run log = %q; want the kept prefix logged", logs)
	}

	empty := &deleteCountingAdapter{Adapter: dedup.NewFakeAdapter()}
	f.r.removeEmptyRunFolder(context.Background(), empty, job, f.runID, f.dest, "s3-job/run-b")
	if empty.deletes != 0 {
		t.Fatalf("deletes on an empty prefix = %d; want 0", empty.deletes)
	}
	if logs := f.runLogText(t); strings.Contains(logs, "run-b") {
		t.Fatalf("run log = %q; want nothing logged for a prefix that does not exist", logs)
	}
}

// deleteCountingAdapter counts deletes and can fail them.
type deleteCountingAdapter struct {
	storage.Adapter
	deletes   int
	deleteErr error
}

func (a *deleteCountingAdapter) Delete(p string) error {
	a.deletes++
	if a.deleteErr != nil {
		return a.deleteErr
	}
	return a.Adapter.Delete(p)
}

// davLikeAdapter is a storage chain whose provider has no "remove if
// empty" primitive (WebDAV): its middleware reports the removal unsupported.
type davLikeAdapter struct {
	*deleteCountingAdapter
	removeErr error
}

func (a davLikeAdapter) RemoveEmptyDir(dir string) error {
	if a.removeErr != nil {
		return a.removeErr
	}
	return storage.ErrDirRemovalUnsupported
}

// A provider that can only delete recursively (WebDAV, whose List hides
// chunk folders) is never sent a delete: the folder is kept and logged.
func TestRunFolderWithoutEmptyFolderRemovalIsNeverDeleted(t *testing.T) {
	f := newRunFolderFixture(t, "dav-job")
	if err := os.MkdirAll(filepath.Join(f.root, "dav-job", "run", "one", "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	a := davLikeAdapter{deleteCountingAdapter: &deleteCountingAdapter{Adapter: localAdapter514(t, f.root)}}
	f.r.removeEmptyRunFolder(context.Background(), a, db.Job{ID: f.jobID, Name: f.jobName}, f.runID, f.dest, "dav-job/run")
	if a.deletes != 0 {
		t.Fatalf("deletes = %d; want none on a provider without empty-folder removal", a.deletes)
	}
	if _, err := os.Stat(filepath.Join(f.root, "dav-job", "run", "one", "nested")); err != nil {
		t.Fatalf("run folder: %v; want it kept", err)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "Left empty run folder") {
		t.Fatalf("run log = %q; want the folder left in place logged", logs)
	}
}

func TestRunFolderKeptWhenItCannotBeRemoved(t *testing.T) {
	f := newRunFolderFixture(t, "stuck-job")
	if err := os.MkdirAll(filepath.Join(f.root, "stuck-job", "run"), 0o750); err != nil {
		t.Fatal(err)
	}
	a := davLikeAdapter{deleteCountingAdapter: &deleteCountingAdapter{Adapter: localAdapter514(t, f.root)}, removeErr: errors.New("permission denied")}
	f.r.removeEmptyRunFolder(context.Background(), a, db.Job{ID: f.jobID, Name: f.jobName}, f.runID, f.dest, "stuck-job/run")
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not remove empty run folder") {
		t.Fatalf("run log = %q; want a warning about the failed removal", logs)
	}
}

// hangingListAdapter never answers a listing until its context ends, like
// an SFTP server that stops replying.
type hangingListAdapter struct{ storage.Adapter }

func (hangingListAdapter) List(string) ([]storage.FileInfo, error) {
	select {} // a List without a context would hang the run
}

func (hangingListAdapter) ReadContext(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}

func (hangingListAdapter) ListContext(ctx context.Context, _ string) ([]storage.FileInfo, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The cleanup's deadline stops a listing that never returns.
func TestRunFolderCleanupStopsAtItsDeadline(t *testing.T) {
	f := newRunFolderFixture(t, "hang-job")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.r.removeEmptyRunFolder(ctx, hangingListAdapter{}, db.Job{ID: f.jobID, Name: f.jobName}, f.runID, f.dest, "hang-job/run")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup did not stop at its deadline")
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not check run folder") {
		t.Fatalf("run log = %q; want a warning that the folder could not be checked", logs)
	}
}

// listFailAdapter fails every List with a non-missing error.
type listFailAdapter struct{ storage.Adapter }

func (listFailAdapter) List(string) ([]storage.FileInfo, error) {
	return nil, errors.New("connection reset")
}

func TestRunFolderKeptWhenItCannotBeListed(t *testing.T) {
	f := newRunFolderFixture(t, "list-job")
	f.r.removeEmptyRunFolder(context.Background(), listFailAdapter{}, db.Job{ID: f.jobID, Name: f.jobName}, f.runID, f.dest, "list-job/run")
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not check run folder") {
		t.Fatalf("run log = %q; want a warning that the folder could not be checked", logs)
	}
}

// A folder a Restore Point uses, of this Job or another, and a path outside
// the Job's own folder are never touched, even when empty.
func TestRunFolderOutsideTheJobOrHeldByARestorePointIsKept(t *testing.T) {
	f := newRunFolderFixture(t, "own-job")
	otherID, err := f.d.CreateJob(db.Job{Name: "other-job", Enabled: true, BackupTypeChain: "full", StorageDestID: f.dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	otherRun, err := f.d.CreateJobRun(db.JobRun{JobID: otherID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.CreateRestorePoint(db.RestorePoint{JobRunID: otherRun, JobID: otherID, StorageDestID: f.dest.ID,
		BackupType: "full", StoragePath: "own-job/held", Metadata: "{}"}); err != nil {
		t.Fatal(err)
	}
	job := db.Job{ID: f.jobID, Name: f.jobName}
	for _, rel := range []string{"own-job/held", "other-job/run", "own-job", "own-job/run/../../other-job/run"} {
		if err := os.MkdirAll(filepath.Join(f.root, filepath.FromSlash(rel)), 0o750); err != nil {
			t.Fatal(err)
		}
		f.r.removeEmptyRunFolder(context.Background(), localAdapter514(t, f.root), job, f.runID, f.dest, rel)
		if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s: %v; want it kept", rel, err)
		}
	}
	logs := f.runLogText(t)
	if !strings.Contains(logs, "a Restore Point uses it") || !strings.Contains(logs, "not a run folder of Job") {
		t.Fatalf("run log = %q; want both refusals logged", logs)
	}
}

// scriptedListAdapter answers List from a fixed tree; a path missing from
// the tree is reported as not found.
type scriptedListAdapter struct {
	storage.Adapter
	tree map[string][]storage.FileInfo
}

func (a scriptedListAdapter) List(p string) ([]storage.FileInfo, error) {
	if entries, ok := a.tree[p]; ok {
		return entries, nil
	}
	return nil, fs.ErrNotExist
}

func (a scriptedListAdapter) Stat(p string) (storage.FileInfo, error) {
	return storage.FileInfo{Path: p, IsDir: true}, nil
}

func TestWalkRunFolder(t *testing.T) {
	dir := func(p string) storage.FileInfo { return storage.FileInfo{Path: p, IsDir: true} }
	// A subfolder that vanished while walking counts as empty.
	gone := scriptedListAdapter{tree: map[string][]storage.FileInfo{"j/run": {dir("j/run/gone")}}}
	if dirs, files, err := walkRunFolder(context.Background(), gone, "j/run"); err != nil || files != 0 || len(dirs) != 2 {
		t.Fatalf("vanished subfolder: dirs=%v files=%d err=%v; want 2 dirs, no files", dirs, files, err)
	}
	// An entry the adapter places outside the run folder is kept as content.
	escape := scriptedListAdapter{tree: map[string][]storage.FileInfo{"j/run": {dir("j/other")}}}
	if _, files, err := walkRunFolder(context.Background(), escape, "j/run"); err != nil || files == 0 {
		t.Fatalf("entry outside the run folder: files=%d err=%v; want it counted as content", files, err)
	}
	// A tree too big to walk is kept.
	big := make([]storage.FileInfo, 0, maxRunFolderDirs)
	for i := range maxRunFolderDirs {
		big = append(big, dir(fmt.Sprintf("j/run/d%d", i)))
	}
	huge := scriptedListAdapter{tree: map[string][]storage.FileInfo{"j/run": big}}
	if _, files, err := walkRunFolder(context.Background(), huge, "j/run"); err != nil || files == 0 {
		t.Fatalf("oversized tree: files=%d err=%v; want it kept", files, err)
	}
}

// A Destination whose adapter cannot be opened is logged and left alone.
func TestRunFolderCleanupWithUnusableDestinationIsLogged(t *testing.T) {
	f := newRunFolderFixture(t, "bad-dest")
	target := &fanoutTarget{dest: db.StorageDestination{ID: f.dest.ID, Name: "broken", Type: "no-such-type"}, basePath: "bad-dest/run"}
	f.r.removeUndeliveredRunFolder(db.Job{ID: f.jobID, Name: f.jobName}, f.runID, target)
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not check run folder") {
		t.Fatalf("run log = %q; want a warning", logs)
	}
}

// expiringListAdapter lists an empty folder, and the cleanup's deadline
// passes as the listing returns.
type expiringListAdapter struct {
	*deleteCountingAdapter
	expire context.CancelFunc
}

func (a expiringListAdapter) RemoveEmptyDir(string) error {
	a.deletes++
	return nil
}

func (a expiringListAdapter) List(string) ([]storage.FileInfo, error) {
	a.expire()
	return nil, nil
}

// A deadline that passes after the check stops the removal before it starts.
func TestRunFolderCleanupDeadlineStopsRemoval(t *testing.T) {
	f := newRunFolderFixture(t, "late-job")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := expiringListAdapter{deleteCountingAdapter: &deleteCountingAdapter{}, expire: cancel}
	f.r.removeEmptyRunFolder(ctx, a, db.Job{ID: f.jobID, Name: f.jobName}, f.runID, f.dest, "late-job/run")
	if a.deletes != 0 {
		t.Fatalf("removals = %d; want none after the deadline", a.deletes)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not remove empty run folder") {
		t.Fatalf("run log = %q; want a warning that the removal stopped", logs)
	}
}
