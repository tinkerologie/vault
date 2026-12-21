package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// uniqueSeq provides monotonically increasing IDs for unique name generation.
var uniqueSeq atomic.Int64

// ---------------------------------------------------------------------------
// Helper: build a *JobHandler wired to a real temp-file DB + runner.
// ---------------------------------------------------------------------------

func newJobHandler(t *testing.T) *JobHandler {
	t.Helper()
	d := newTestDB(t)
	hub := ws.NewHub()
	go hub.Run()
	serverKey := bytes.Repeat([]byte{0xab}, 32)
	r := runner.New(d, hub, serverKey)
	intake := jobintake.New(d, r, func() error { return nil }, nil, nil)
	h := NewJobHandler(d, r, func() error { return nil }, intake)
	return h
}

// newJobHandlerDB returns the handler AND the underlying *db.DB so tests can
// seed rows directly via the repo layer.
func newJobHandlerDB(t *testing.T) (*JobHandler, *db.DB) {
	t.Helper()
	d := newTestDB(t)
	hub := ws.NewHub()
	go hub.Run()
	serverKey := bytes.Repeat([]byte{0xab}, 32)
	r := runner.New(d, hub, serverKey)
	// Registered after newTestDB's cleanups, so it runs first: every Backup or
	// Restore Run a handler admitted finishes before the database closes and
	// its temp directory is removed.
	t.Cleanup(func() { drainRunner(t, r) })
	intake := jobintake.New(d, r, func() error { return nil }, nil, nil)
	h := NewJobHandler(d, r, func() error { return nil }, intake)
	return h, d
}

// drainRunner waits for the runs r admitted and its background work.
// t.Context is already cancelled during cleanup, so it uses its own deadline.
func drainRunner(t *testing.T, r *runner.Runner) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := r.Drain(ctx); err != nil {
		t.Errorf("draining the runner: %v", err)
	}
	r.WaitForBackgroundWork()
}

// nextUnique returns a monotonically increasing integer as a string, used to
// generate unique names within a single test that calls seed helpers multiple
// times against the same DB (which has UNIQUE constraints on name columns).
func nextUnique() string {
	return strconv.FormatInt(uniqueSeq.Add(1), 10)
}

// seedStorageDest creates a uniquely named local storage destination and
// returns its ID.
func seedStorageDest(t *testing.T, d *db.DB) int64 {
	t.Helper()
	dir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": dir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "test-dest-" + nextUnique(),
		Type:   "local",
		Config: string(cfg),
	})
	if err != nil {
		t.Fatalf("seedStorageDest: %v", err)
	}
	return destID
}

// seedJob creates a minimal valid job in the DB and returns its ID.
// A storage destination is created first to satisfy the FK constraint.
func seedJob(t *testing.T, d *db.DB) int64 {
	t.Helper()
	destID := seedStorageDest(t, d)
	id, err := d.CreateJob(db.Job{
		Name:          "test-job-" + nextUnique(),
		Enabled:       true,
		Schedule:      "0 * * * *",
		Compression:   "none",
		Encryption:    "none",
		StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("seedJob: %v", err)
	}
	return id
}

// ---------------------------------------------------------------------------
// NewJobHandler + setters
// ---------------------------------------------------------------------------

func TestNewJobHandler_NotNil(t *testing.T) {
	h := newJobHandler(t)
	if h == nil {
		t.Fatal("expected non-nil *JobHandler")
	}
}

func TestSetNextRunResolver_SetsField(t *testing.T) {
	h := newJobHandler(t)
	called := false
	h.SetNextRunResolver(func(_ int64) (string, bool) {
		called = true
		return "2026-01-01T00:00:00Z", true
	})
	if h.nextRun == nil {
		t.Fatal("expected nextRun to be set")
	}
	_, _ = h.nextRun(1)
	if !called {
		t.Error("resolver was not called")
	}
}

func TestSetConfigChangeHook_SetsField(t *testing.T) {
	h := newJobHandler(t)
	called := false
	h.SetConfigChangeHook(func() { called = true })
	h.notifyConfigChange()
	if !called {
		t.Error("onConfigChange hook was not called")
	}
}

// ---------------------------------------------------------------------------
// notifyConfigChange / broadcastConfigChange / reloadScheduler
// ---------------------------------------------------------------------------

func TestNotifyConfigChange_NilHookNoPanic(t *testing.T) {
	h := newJobHandler(t)
	h.onConfigChange = nil
	// Must not panic.
	h.notifyConfigChange()
}

func TestBroadcastConfigChange_NilRunnerNoPanic(t *testing.T) {
	h := newJobHandler(t)
	h.runner = nil
	// Must not panic.
	h.broadcastConfigChange("job")
}

func TestBroadcastConfigChange_WithRunner(t *testing.T) {
	h := newJobHandler(t)
	// runner is non-nil; call should not panic.
	h.broadcastConfigChange("job")
}

func TestReloadScheduler_NilReloaderNoPanic(t *testing.T) {
	h := newJobHandler(t)
	h.schedReload = nil
	h.reloadScheduler()
}

func TestReloadScheduler_ErrorLogged(t *testing.T) {
	// A failing reload must not panic — it is only logged.
	h := newJobHandler(t)
	h.schedReload = func() error { return errForTest("reload failed") }
	h.reloadScheduler() // must not panic
}

// errForTest returns an error with the given text (avoids importing errors).
type testError string

func (e testError) Error() string { return string(e) }
func errForTest(s string) error   { return testError(s) }

// ---------------------------------------------------------------------------
// dedupManifestToTarIndex
// ---------------------------------------------------------------------------

func TestDedupManifestToTarIndex_Empty(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "test-item",
		Files:   map[string]dedup.ManifestEntry{},
	}
	idx := dedupManifestToTarIndex("test-item", "folder", m, nil)
	if idx.Version != 1 {
		t.Errorf("version = %d, want 1", idx.Version)
	}
	if idx.Archive != "test-item" {
		t.Errorf("archive = %q, want %q", idx.Archive, "test-item")
	}
	if len(idx.Files) != 0 {
		t.Errorf("files len = %d, want 0", len(idx.Files))
	}
}

func TestDedupManifestToTarIndex_SingleFile(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "mybackup",
		Files: map[string]dedup.ManifestEntry{
			"etc/hosts": {
				Mode:    0o644,
				ModTime: "2026-01-01T00:00:00Z",
				Size:    256,
				IsDir:   false,
			},
		},
	}
	idx := dedupManifestToTarIndex("mybackup", "folder", m, nil)
	if len(idx.Files) != 1 {
		t.Fatalf("files len = %d, want 1", len(idx.Files))
	}
	f := idx.Files[0]
	if f.Path != "etc/hosts" {
		t.Errorf("path = %q, want %q", f.Path, "etc/hosts")
	}
	if f.Size != 256 {
		t.Errorf("size = %d, want 256", f.Size)
	}
	if f.IsDir {
		t.Error("IsDir should be false for regular file")
	}
	// Mode should be formatted as 4-digit octal.
	if f.Mode != "0644" {
		t.Errorf("mode = %q, want %q", f.Mode, "0644")
	}
}

func TestDedupManifestToTarIndex_Directory(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "volbackup",
		Files: map[string]dedup.ManifestEntry{
			"var/log/": {
				Mode:  0o755,
				IsDir: true,
				Size:  0,
			},
		},
	}
	idx := dedupManifestToTarIndex("volbackup", "folder", m, nil)
	if len(idx.Files) != 1 {
		t.Fatalf("want 1 entry, got %d", len(idx.Files))
	}
	if !idx.Files[0].IsDir {
		t.Error("IsDir should be true for directory entry")
	}
}

func TestDedupManifestToTarIndex_MultipleFiles(t *testing.T) {
	files := map[string]dedup.ManifestEntry{
		"a": {Size: 1},
		"b": {Size: 2},
		"c": {Size: 3},
	}
	m := dedup.Manifest{Version: 1, Item: "multi", Files: files}
	idx := dedupManifestToTarIndex("multi", "folder", m, nil)
	if len(idx.Files) != 3 {
		t.Errorf("files len = %d, want 3", len(idx.Files))
	}
}

// --- container manifests (issue #333) ---------------------------------------
//
// A container manifest holds only synthetic keys; real files live one level
// down in a FolderHandler sub-manifest per volume. These cover the three ways
// the old pass-through leaked engine internals into the picker.

// subManifestStub serves sub-manifests by chunk ID, and reports how many
// lookups were made so a test can assert a volume was never dereferenced.
func subManifestStub(t *testing.T, byID map[dedup.ID]dedup.Manifest, calls *int) subManifestFunc {
	t.Helper()
	return func(id dedup.ID) (dedup.Manifest, error) {
		if calls != nil {
			*calls++
		}
		m, ok := byID[id]
		if !ok {
			return dedup.Manifest{}, fmt.Errorf("no sub-manifest %x", id[:4])
		}
		return m, nil
	}
}

func TestDedupManifestToTarIndex_DropsSyntheticContainerKeys(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "plex",
		Files: map[string]dedup.ManifestEntry{
			"__inspect":    {Size: 4096, Chunks: []dedup.ID{{1}}},
			"__image_meta": {Size: 128, Chunks: []dedup.ID{{2}}},
		},
	}
	idx := dedupManifestToTarIndex("plex", "container", m, subManifestStub(t, nil, nil))
	if len(idx.Files) != 0 {
		t.Fatalf("engine metadata leaked into picker: %+v", idx.Files)
	}
}

func TestDedupManifestToTarIndex_DropsSkippedVolumes(t *testing.T) {
	calls := 0
	m := dedup.Manifest{
		Version: 1,
		Item:    "plex",
		Files: map[string]dedup.ManifestEntry{
			// The sentinel an excluded/skipped mount is recorded with. This is
			// what rendered as "-1 B" in the picker.
			"__vol__/movies": {Size: -1},
			// Defensive: a volume with no chunks is equally not restorable.
			"__vol__/music": {Size: 0},
		},
	}
	idx := dedupManifestToTarIndex("plex", "container", m, subManifestStub(t, nil, &calls))
	if len(idx.Files) != 0 {
		t.Fatalf("excluded volumes listed as restorable: %+v", idx.Files)
	}
	if calls != 0 {
		t.Errorf("skipped volumes were dereferenced %d times, want 0", calls)
	}
}

func TestDedupManifestToTarIndex_ExpandsVolumeSubManifest(t *testing.T) {
	subID := dedup.ID{9}
	sub := dedup.Manifest{
		Version: 1,
		Files: map[string]dedup.ManifestEntry{
			"settings.yml":  {Size: 512, Mode: 0o644, ModTime: "2026-01-01T00:00:00Z"},
			"db/":           {Size: 0, Mode: 0o755, IsDir: true},
			"db/library.db": {Size: 1048576, Mode: 0o600},
		},
	}
	m := dedup.Manifest{
		Version: 1,
		Item:    "plex",
		Files: map[string]dedup.ManifestEntry{
			"__inspect":      {Size: 4096, Chunks: []dedup.ID{{1}}},
			"__vol__/config": {Size: 64, Chunks: []dedup.ID{subID}},
			"__vol__/movies": {Size: -1},
		},
	}
	idx := dedupManifestToTarIndex("plex", "container", m, subManifestStub(t, map[dedup.ID]dedup.Manifest{subID: sub}, nil))

	got := map[string]int64{}
	for _, f := range idx.Files {
		got[f.Path] = f.Size
	}
	want := map[string]int64{
		"/config/settings.yml":  512,
		"/config/db":            0,
		"/config/db/library.db": 1048576,
	}
	if len(got) != len(want) {
		t.Fatalf("files = %+v, want %d entries", idx.Files, len(want))
	}
	for p, size := range want {
		if got[p] != size {
			t.Errorf("%s size = %d, want %d", p, got[p], size)
		}
	}
	// Paths must be container-absolute so a picker selection matches what the
	// user sees inside the container.
	for _, f := range idx.Files {
		if !strings.HasPrefix(f.Path, "/config/") {
			t.Errorf("path %q is not prefixed with the volume destination", f.Path)
		}
	}
}

func TestDedupManifestToTarIndex_SortsAndOmitsUnreadableVolume(t *testing.T) {
	okID, badID := dedup.ID{7}, dedup.ID{8}
	sub := dedup.Manifest{
		Version: 1,
		Files: map[string]dedup.ManifestEntry{
			"z.txt": {Size: 1},
			"a.txt": {Size: 2},
		},
	}
	m := dedup.Manifest{
		Version: 1,
		Item:    "app",
		Files: map[string]dedup.ManifestEntry{
			"__vol__/data":   {Size: 64, Chunks: []dedup.ID{okID}},
			"__vol__/broken": {Size: 64, Chunks: []dedup.ID{badID}},
		},
	}
	idx := dedupManifestToTarIndex("app", "container", m, subManifestStub(t, map[dedup.ID]dedup.Manifest{okID: sub}, nil))

	if len(idx.Files) != 2 {
		t.Fatalf("files = %+v, want the 2 readable entries only", idx.Files)
	}
	if idx.Files[0].Path != "/data/a.txt" || idx.Files[1].Path != "/data/z.txt" {
		t.Errorf("files not sorted by path: %+v", idx.Files)
	}
}

func TestDedupManifestToTarIndex_NilResolverOmitsVolumes(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "app",
		Files: map[string]dedup.ManifestEntry{
			"__vol__/data": {Size: 64, Chunks: []dedup.ID{{5}}},
		},
	}
	// Without a resolver the pointer entry's size describes the sub-manifest,
	// not the volume — omit rather than report a misleading size.
	idx := dedupManifestToTarIndex("app", "container", m, nil)
	if len(idx.Files) != 0 {
		t.Fatalf("files = %+v, want none", idx.Files)
	}
}

// A database_dump-enabled container adds __dbdump__ (the chunked logical
// dump) and __dbdump_replay__ (a zero-value marker). Both are engine
// metadata: restore replays the dump into the live server rather than
// extracting it to a path, so neither may reach the picker (issue #333).
func TestDedupManifestToTarIndex_DropsDatabaseDumpKeys(t *testing.T) {
	subID := dedup.ID{7}
	m := dedup.Manifest{
		Version: 1,
		Item:    "mysql",
		Files: map[string]dedup.ManifestEntry{
			engine.ContainerDBDumpKey:   {Size: 4096, Chunks: []dedup.ID{{3}}},
			engine.ContainerDBReplayKey: {},
			"__vol__/var/lib/mysql":     {Size: 1, Chunks: []dedup.ID{subID}},
		},
	}
	sub := dedup.Manifest{Version: 1, Files: map[string]dedup.ManifestEntry{
		"ibdata1": {Size: 12},
	}}
	idx := dedupManifestToTarIndex("mysql", "container", m, subManifestStub(t, map[dedup.ID]dedup.Manifest{subID: sub}, nil))
	if len(idx.Files) != 1 {
		t.Fatalf("files = %+v, want only the volume's file", idx.Files)
	}
	if idx.Files[0].Path != "/var/lib/mysql/ibdata1" || idx.Files[0].Size != 12 {
		t.Errorf("file = %+v, want /var/lib/mysql/ibdata1 at 12 bytes", idx.Files[0])
	}
}

// A folder/plugin manifest has no synthetic keys and must pass through
// untouched even when a resolver is available.
func TestDedupManifestToTarIndex_FolderManifestUnaffected(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "docs",
		Files: map[string]dedup.ManifestEntry{
			"b.txt": {Size: 2},
			"a.txt": {Size: 1},
		},
	}
	idx := dedupManifestToTarIndex("docs", "folder", m, subManifestStub(t, nil, nil))
	if len(idx.Files) != 2 {
		t.Fatalf("files = %+v, want 2", idx.Files)
	}
	if idx.Files[0].Path != "a.txt" || idx.Files[1].Path != "b.txt" {
		t.Errorf("files not sorted: %+v", idx.Files)
	}
}

// The synthetic-key rules belong to container manifests only. A folder or
// plugin may legitimately hold a file named __inspect or a directory named
// __vol__ — those paths must survive untouched.
func TestDedupManifestToTarIndex_FolderKeepsContainerLookalikePaths(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "docs",
		Files: map[string]dedup.ManifestEntry{
			"__inspect":      {Size: 11},
			"__image_meta":   {Size: 22},
			"__vol__/movies": {Size: 33, Chunks: []dedup.ID{{9}}},
		},
	}
	// A resolver is supplied but must never be consulted for a folder item.
	idx := dedupManifestToTarIndex("docs", "folder", m, subManifestStub(t, nil, nil))
	got := map[string]int64{}
	for _, f := range idx.Files {
		got[f.Path] = f.Size
	}
	want := map[string]int64{"__inspect": 11, "__image_meta": 22, "__vol__/movies": 33}
	if len(got) != len(want) {
		t.Fatalf("files = %+v, want %v", idx.Files, want)
	}
	for path, size := range want {
		if got[path] != size {
			t.Errorf("%s size = %d, want %d", path, got[path], size)
		}
	}
}

// itemType decides whether the container synthetic-key rules apply, so each of
// its three outcomes is pinned: the item's own type, "" for an item the job no
// longer configures (a restore point can outlive its item), and "" when the
// lookup itself fails. All three must leave a folder/plugin path untouched.
func TestJobHandler_ItemType(t *testing.T) {
	h, d := newJobHandlerDB(t)

	jobID, err := d.CreateJob(db.Job{Name: "item-type-job", Enabled: true})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	for _, it := range []db.JobItem{
		{JobID: jobID, ItemType: "container", ItemName: "plex"},
		{JobID: jobID, ItemType: "folder", ItemName: "docs"},
	} {
		if _, err := d.AddJobItem(it); err != nil {
			t.Fatalf("add item %s: %v", it.ItemName, err)
		}
	}

	for _, tc := range []struct {
		name     string
		jobID    int64
		itemName string
		want     string
	}{
		{"container item", jobID, "plex", "container"},
		{"folder item", jobID, "docs", "folder"},
		{"item no longer configured", jobID, "gone", ""},
		{"removed item recorded by the restore point", jobID, "removed", "container"},
		{"unknown job", jobID + 4242, "plex", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			point := db.RestorePoint{Metadata: `{"item_types":{"removed":"container"}}`}
			if got := h.itemType(context.Background(), tc.jobID, point, tc.itemName); got != tc.want {
				t.Errorf("itemType(%d, %q) = %q, want %q", tc.jobID, tc.itemName, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// List
// ---------------------------------------------------------------------------

func TestJobList_EmptyReturnsArray(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, w.Body.String())
	}
}

func TestJobList_WithJobs(t *testing.T) {
	h, d := newJobHandlerDB(t)
	seedJob(t, d)

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp) != 1 {
		t.Errorf("want 1 job, got %d", len(resp))
	}
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

func TestJobCreate_ValidJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)

	body, _ := json.Marshal(map[string]any{
		"name":            "new-job-" + nextUnique(),
		"enabled":         true,
		"compression":     "none",
		"encryption":      "none",
		"storage_dest_id": destID,
		"items":           []any{},
	})
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body))

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["id"] == nil || resp["id"].(float64) == 0 {
		t.Errorf("expected non-zero id, got %v", resp["id"])
	}
}

func TestJobCreate_WithItems(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)

	body, _ := json.Marshal(map[string]any{
		"name":            "job-with-items-" + nextUnique(),
		"enabled":         false,
		"compression":     "none",
		"encryption":      "none",
		"storage_dest_id": destID,
		"items": []map[string]any{
			{"item_type": "folder", "item_name": "/mnt/data", "item_id": "", "settings": "", "sort_order": 0},
		},
	})
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body))

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	items, _ := resp["items"].([]any)
	if len(items) != 1 {
		t.Errorf("expected 1 item in response, got %d", len(items))
	}
}

func TestJobListDetailsIncludesItemsAndBaseline(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)
	jobID, err := d.CreateJob(db.Job{Name: "detailed-job-" + nextUnique(), StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "data", Settings: `{"path":"/mnt/user/data"}`}); err != nil {
		t.Fatal(err)
	}
	if err = d.UpsertJobBaseline(db.JobBaseline{JobID: jobID, SampleCount: 7, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	emptyJobID, err := d.CreateJob(db.Job{Name: "empty-detailed-job-" + nextUnique(), StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var rows []struct {
		ID       int64          `json:"id"`
		Items    []db.JobItem   `json:"items"`
		Baseline db.JobBaseline `json:"baseline"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d detailed jobs, want 2: %+v", len(rows), rows)
	}
	byID := make(map[int64]struct {
		items    []db.JobItem
		baseline db.JobBaseline
	}, len(rows))
	for _, row := range rows {
		byID[row.ID] = struct {
			items    []db.JobItem
			baseline db.JobBaseline
		}{row.Items, row.Baseline}
	}
	if len(byID[jobID].items) != 1 || byID[jobID].baseline.SampleCount != 7 {
		t.Fatalf("populated detail mismatch: %+v", byID[jobID])
	}
	if len(byID[emptyJobID].items) != 0 || byID[emptyJobID].baseline.JobID != emptyJobID || byID[emptyJobID].baseline.SampleCount != 0 {
		t.Fatalf("empty detail mismatch: %+v", byID[emptyJobID])
	}
}

func TestJobCreate_InvalidJSON(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", []byte("not-json")))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Get
// ---------------------------------------------------------------------------

func TestJobGet_NotFound(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/9999", nil), "id", "9999")
	h.Get(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestJobGet_Found(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10), nil), "id", strconv.FormatInt(id, 10))
	h.Get(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	job, ok := resp["job"].(map[string]any)
	if !ok {
		t.Fatalf("response missing 'job' object; got %v", resp)
	}
	// Name includes a unique suffix; verify the prefix only.
	name, _ := job["name"].(string)
	if len(name) < 9 || name[:9] != "test-job-" {
		t.Errorf("name = %v, want prefix test-job-", job["name"])
	}
}

func TestJobGet_InvalidID(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/abc", nil), "id", "abc")
	h.Get(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

func TestJobUpdate_NotFound(t *testing.T) {
	h := newJobHandler(t)
	body, _ := json.Marshal(map[string]any{"name": "updated"})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/9999", body), "id", "9999")
	h.Update(w, r)
	// Update verifies the job exists first: UpdateJob is an UPDATE … WHERE id=?
	// that affects 0 rows for an unknown id without erroring, so the handler
	// now returns 404 rather than a misleading 200 (silent no-op).
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestJobUpdate_ValidJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	// Look up the seeded job's storage_dest_id so we can preserve it in the update.
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"name":            "updated-name-" + nextUnique(),
		"enabled":         false,
		"compression":     "zstd",
		"encryption":      "none",
		"storage_dest_id": job.StorageDestID,
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(id, 10), body), "id", strconv.FormatInt(id, 10))
	h.Update(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestJobUpdate_KeepsStoredDeferRemoteUpload pins #951: the retired
// Deferred Upload column is kept for downgrades, so saving a Job from the
// API, which no longer sends it, must not wipe a stored value.
func TestJobUpdate_KeepsStoredDeferRemoteUpload(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	if _, err := d.Exec(`UPDATE jobs SET defer_remote_upload = 1 WHERE id = ?`, id); err != nil {
		t.Fatalf("set defer_remote_upload: %v", err)
	}
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"name":                "kept-defer-" + nextUnique(),
		"enabled":             true,
		"storage_dest_id":     job.StorageDestID,
		"defer_remote_upload": false,
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(id, 10), body), "id", strconv.FormatInt(id, 10))
	h.Update(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	got, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("get job after update: %v", err)
	}
	if !got.DeferRemoteUpload {
		t.Error("saving the Job wiped the stored defer_remote_upload value")
	}
}

func TestJobUpdate_WithItems(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"name":            "updated-with-items-" + nextUnique(),
		"enabled":         true,
		"storage_dest_id": job.StorageDestID,
		"items": []map[string]any{
			{"item_type": "folder", "item_name": "/mnt/data2", "item_id": "", "settings": "", "sort_order": 0},
		},
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(id, 10), body), "id", strconv.FormatInt(id, 10))
	h.Update(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

func TestJobUpdate_InvalidJSON(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(id, 10), []byte("!bad")), "id", strconv.FormatInt(id, 10))
	h.Update(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Delete
// ---------------------------------------------------------------------------

func TestJobDelete_Found(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id, 10), nil), "id", strconv.FormatInt(id, 10))
	h.Delete(w, r)

	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body: %s", w.Code, w.Body.String())
	}
}

func TestJobDelete_InvalidID(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodDelete, "/api/v1/jobs/bad", nil), "id", "bad")
	h.Delete(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestJobDelete_WithDeleteFilesFlag(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	// deleteFiles=true on a job with a valid storage destination now returns
	// 202 Accepted — the DB row is deleted synchronously and the remote file
	// cleanup is handed off to a background goroutine (issue #111).
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"?deleteFiles=true", nil), "id", strconv.FormatInt(id, 10))
	r.URL.RawQuery = "deleteFiles=true"
	h.Delete(w, r)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body: %s", w.Code, w.Body.String())
	}
	// The job row must be gone immediately regardless of background cleanup.
	if _, err := d.GetJob(id); err == nil {
		t.Error("job should be deleted from DB synchronously")
	}
}

// TestJobDelete_DeleteFilesOrphanedJob covers an orphaned job (issue #113:
// storage_dest_id == 0). There is no destination to clean, so the handler must
// fall back to a synchronous 204 rather than spawning a no-op cleanup.
func TestJobDelete_DeleteFilesOrphanedJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id, err := d.CreateJob(db.Job{Name: "orphan-job-" + nextUnique(), Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"?deleteFiles=true", nil), "id", strconv.FormatInt(id, 10))
	r.URL.RawQuery = "deleteFiles=true"
	h.Delete(w, r)

	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (no destination to clean); body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// GetHistory
// ---------------------------------------------------------------------------

func TestJobGetHistory_NoRuns(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/history", nil), "id", strconv.FormatInt(id, 10))
	h.GetHistory(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, w.Body.String())
	}
	if len(resp) != 0 {
		t.Errorf("want empty array, got %d entries", len(resp))
	}
}

func TestJobGetHistory_WithRuns(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	// Seed a completed job run.
	_, err := d.CreateJobRun(db.JobRun{
		JobID:      id,
		Status:     "success",
		BackupType: "full",
	})
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/history", nil), "id", strconv.FormatInt(id, 10))
	h.GetHistory(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp) != 1 {
		t.Errorf("want 1 run, got %d", len(resp))
	}
}

func TestJobGetHistory_LimitParam(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	req := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/history?limit=5", nil), "id", strconv.FormatInt(id, 10))
	req.URL.RawQuery = "limit=5"
	h.GetHistory(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

func TestJobGetHistory_InvalidLimit(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	req := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/history?limit=abc", nil), "id", strconv.FormatInt(id, 10))
	req.URL.RawQuery = "limit=abc"
	h.GetHistory(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestJobGetHistory_NegativeLimit(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	req := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/history?limit=-1", nil), "id", strconv.FormatInt(id, 10))
	req.URL.RawQuery = "limit=-1"
	h.GetHistory(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// GetRestorePoints
// ---------------------------------------------------------------------------

func TestJobGetRestorePoints_JobNotFound(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/9999/restore-points", nil), "id", "9999")
	h.GetRestorePoints(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestJobGetRestorePoints_Empty(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points", nil), "id", strconv.FormatInt(id, 10))
	h.GetRestorePoints(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, w.Body.String())
	}
	if len(resp) != 0 {
		t.Errorf("want empty array, got %d entries", len(resp))
	}
}

func TestJobGetRestorePoints_WithPoint(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	_, _ = d.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       id,
		BackupType:  "full",
		StoragePath: "/vault/test-job/20260101",
	})

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points", nil), "id", strconv.FormatInt(id, 10))
	h.GetRestorePoints(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp) != 1 {
		t.Errorf("want 1 restore point, got %d", len(resp))
	}
}

// ---------------------------------------------------------------------------
// RestorePointContents
// ---------------------------------------------------------------------------

func TestRestorePointContents_RestorePointNotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/9999/contents", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", "9999")
	r.URL.RawQuery = "item=testitem"
	h.RestorePointContents(w, r)

	// When the restore point doesn't exist, GetRestorePoint returns sql.ErrNoRows
	// (not db.ErrNotFound), so the handler returns 500 (internal error).
	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 for missing restore point, got 200; body: %s", w.Body.String())
	}
}

func TestRestorePointContents_MissingItemParam(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       id,
		BackupType:  "full",
		StoragePath: "/vault/test-job/20260101",
	})

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/contents", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	// No ?item= query param
	h.RestorePointContents(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestRestorePointContents_WrongJobID(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	id2 := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       id,
		BackupType:  "full",
		StoragePath: "/vault/test-job/20260101",
	})

	// Request with job id2 but restore point belonging to id1.
	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id2, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/contents", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id2, 10), "rpid", strconv.FormatInt(rpID, 10))
	r.URL.RawQuery = "item=test"
	h.RestorePointContents(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestRestorePointContents_NoStorageDestFails(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       id,
		BackupType:  "full",
		StoragePath: "/vault/test-job/20260101",
	})

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/contents", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	r.URL.RawQuery = "item=testitem"
	h.RestorePointContents(w, r)

	// Expect either 404 (storage dest not found → no tar index) or 500 (internal).
	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 when no storage dest exists, got 200; body: %s", w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// RetentionPreview
// ---------------------------------------------------------------------------

func TestRetentionPreview_JobNotFound(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/9999/retention-preview", nil), "id", "9999")
	h.RetentionPreview(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestRetentionPreview_InactivePolicy(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/retention-preview", nil), "id", strconv.FormatInt(id, 10))
	h.RetentionPreview(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["policy_active"] != false {
		t.Errorf("expected policy_active=false when no keep_* params given, got %v", resp["policy_active"])
	}
}

func TestRetentionPreview_ActivePolicy(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	// Seed a few restore points.
	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	for i := range 3 {
		_, _ = d.CreateRestorePoint(db.RestorePoint{
			JobRunID:    runID,
			JobID:       id,
			BackupType:  "full",
			StoragePath: "/vault/test-job/2026010" + strconv.Itoa(i+1),
		})
		time.Sleep(1 * time.Millisecond) // ensure distinct created_at
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/retention-preview?keep_latest=2", nil), "id", strconv.FormatInt(id, 10))
	r.URL.RawQuery = "keep_latest=2"
	h.RetentionPreview(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["policy_active"] != true {
		t.Errorf("expected policy_active=true, got %v", resp["policy_active"])
	}
	if resp["total_restore_points"].(float64) != 3 {
		t.Errorf("expected total_restore_points=3, got %v", resp["total_restore_points"])
	}
}

// ---------------------------------------------------------------------------
// DeleteRestorePoint
// ---------------------------------------------------------------------------

func TestDeleteRestorePoint_NotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/9999", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", "9999")
	h.DeleteRestorePoint(w, r)

	// GetRestorePoint returns sql.ErrNoRows (not db.ErrNotFound) for missing rows,
	// so the handler responds with 500. Either way it's non-200.
	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 for missing restore point, got 200; body: %s", w.Body.String())
	}
}

func TestDeleteRestorePoint_WrongJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id1 := seedJob(t, d)
	destID2 := seedStorageDest(t, d)
	id2, _ := d.CreateJob(db.Job{Name: "other-job-" + nextUnique(), StorageDestID: destID2})

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id1, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id1,
		BackupType: "full",
	})

	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id2, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10), nil)
	r = withURLParams(r, "id", strconv.FormatInt(id2, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.DeleteRestorePoint(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestDeleteRestorePoint_Success(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
		// No StoragePath so we skip the storage cleanup path
	})

	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10), nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.DeleteRestorePoint(w, r)

	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// VerifyRestorePoint
// ---------------------------------------------------------------------------

func TestVerifyRestorePoint_RestorePointNotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	body, _ := json.Marshal(map[string]string{"mode": "quick"})
	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/9999/verify", body)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", "9999")
	h.VerifyRestorePoint(w, r)

	// GetRestorePoint doesn't map sql.ErrNoRows to db.ErrNotFound, so missing
	// restore points produce 500 rather than 404 here.
	if w.Code == http.StatusOK || w.Code == http.StatusAccepted {
		t.Fatalf("expected error status for missing restore point, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestVerifyRestorePoint_InvalidMode(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full"})

	body, _ := json.Marshal(map[string]string{"mode": "invalid"})
	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify", body)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.VerifyRestorePoint(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestVerifyRestorePoint_InvalidJSON(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/1/verify", []byte("!bad"))
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", "1")
	h.VerifyRestorePoint(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestVerifyRestorePoint_WrongJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id1 := seedJob(t, d)
	destID2 := seedStorageDest(t, d)
	id2, _ := d.CreateJob(db.Job{Name: "other-job-v-" + nextUnique(), StorageDestID: destID2})

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id1, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id1, BackupType: "full"})

	body, _ := json.Marshal(map[string]string{"mode": "quick"})
	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id2, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify", body)
	r = withURLParams(r, "id", strconv.FormatInt(id2, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.VerifyRestorePoint(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestVerifyRestorePoint_DefaultModeQuick(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full"})

	// Empty body — mode should default to "quick".
	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify", []byte("{}"))
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.VerifyRestorePoint(w, r)

	// Accepted (202) or internal error depending on storage — either is fine,
	// but we must not get 400.
	if w.Code == http.StatusBadRequest {
		t.Fatalf("unexpected 400; body: %s", w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// GetVerifyRun
// ---------------------------------------------------------------------------

func TestGetVerifyRun_NotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/verify-runs/9999", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "vrid", "9999")
	h.GetVerifyRun(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestGetVerifyRun_Found(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full"})
	vrID, _ := d.CreateVerifyRun(rpID, "quick")

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/verify-runs/"+strconv.FormatInt(vrID, 10), nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "vrid", strconv.FormatInt(vrID, 10))
	h.GetVerifyRun(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["mode"] != "quick" {
		t.Errorf("mode = %v, want quick", resp["mode"])
	}
}

// ---------------------------------------------------------------------------
// ListRestorePointVerifyRuns
// ---------------------------------------------------------------------------

func TestListRestorePointVerifyRuns_NotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/9999/verify-runs", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", "9999")
	h.ListRestorePointVerifyRuns(w, r)

	// GetRestorePoint doesn't return ErrNotFound, so missing restore point → 500.
	if w.Code == http.StatusOK {
		t.Fatalf("expected error for missing restore point, got 200; body: %s", w.Body.String())
	}
}

func TestListRestorePointVerifyRuns_WrongJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id1 := seedJob(t, d)
	destID2 := seedStorageDest(t, d)
	id2, _ := d.CreateJob(db.Job{Name: "other-job-lvr-" + nextUnique(), StorageDestID: destID2})

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id1, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id1, BackupType: "full"})

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id2, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify-runs", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id2, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.ListRestorePointVerifyRuns(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestListRestorePointVerifyRuns_Success(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full"})
	_, _ = d.CreateVerifyRun(rpID, "deep")

	w := httptest.NewRecorder()
	r := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify-runs", nil)
	r = withURLParams(r, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.ListRestorePointVerifyRuns(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp []any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp) != 1 {
		t.Errorf("want 1 verify run, got %d", len(resp))
	}
}

func TestListRestorePointVerifyRuns_LimitParam(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full"})

	w := httptest.NewRecorder()
	req := newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/verify-runs", nil)
	req = withURLParams(req, "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	req.URL.RawQuery = "limit=5"
	h.ListRestorePointVerifyRuns(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// RunNow
// ---------------------------------------------------------------------------

func TestRunNow_JobNotFound(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/9999/run", nil), "id", "9999")
	h.RunNow(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestRunNow_ValidJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/run", nil), "id", strconv.FormatInt(id, 10))
	h.RunNow(w, r)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["message"] != "backup started" {
		t.Errorf("message = %v, want 'backup started'", resp["message"])
	}
	// Drain the background goroutine so it doesn't leak into other tests.
	time.Sleep(50 * time.Millisecond)
}

// ---------------------------------------------------------------------------
// Cancel
// ---------------------------------------------------------------------------

func TestCancel_NoActiveJob(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	// No job is running, so CancelJob returns an error → 409 Conflict.
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/cancel", nil), "id", strconv.FormatInt(id, 10))
	h.Cancel(w, r)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// CancelQueueEntry
// ---------------------------------------------------------------------------

func TestCancelQueueEntry_NotFound(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/queue/q-missing/cancel", nil), "id", "q-missing")
	h.CancelQueueEntry(w, r)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
}

func TestCancelQueueEntry_MissingID(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := newReq(http.MethodPost, "/api/v1/queue//cancel", nil)
	h.CancelQueueEntry(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestCancelQueueEntry_CannotCancelDelete(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)
	dest, _ := d.GetStorageDestination(destID)
	h.runner.CleanupJobStorageAsync(1, "job-del", dest, nil)

	var entryID string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s := h.runner.Status()
		if len(s.Queue) > 0 {
			entryID = s.Queue[0].ID
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if entryID == "" {
		t.Fatal("delete queue entry never appeared")
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/queue/"+entryID+"/cancel", nil), "id", entryID)
	h.CancelQueueEntry(w, r)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
}

func TestCancelQueueEntry_Success(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)
	scriptPath := filepath.Join(t.TempDir(), "pre.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nsleep 2\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	jobID1, err := d.CreateJob(db.Job{
		Name:            "slow-job-1",
		StorageDestID:   destID,
		BackupTypeChain: "full",
		PreScript:       scriptPath,
		Enabled:         true,
	})
	if err != nil {
		t.Fatalf("create job 1: %v", err)
	}
	jobID2, err := d.CreateJob(db.Job{
		Name:            "queued-job-2",
		StorageDestID:   destID,
		BackupTypeChain: "full",
		Enabled:         true,
	})
	if err != nil {
		t.Fatalf("create job 2: %v", err)
	}

	// Trigger job 1 (running)
	w1 := httptest.NewRecorder()
	r1 := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(jobID1, 10)+"/run", nil), "id", strconv.FormatInt(jobID1, 10))
	h.RunNow(w1, r1)
	if w1.Code != http.StatusAccepted {
		t.Fatalf("run job 1 status = %d, want 202", w1.Code)
	}

	// Wait until job 1 is actively running
	deadlineJob1 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadlineJob1) {
		s := h.runner.Status()
		if s.Active && s.JobID == jobID1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Trigger job 2 (queued behind job 1)
	w2 := httptest.NewRecorder()
	r2 := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(jobID2, 10)+"/run", nil), "id", strconv.FormatInt(jobID2, 10))
	h.RunNow(w2, r2)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("run job 2 status = %d, want 202", w2.Code)
	}

	// Wait for job 2 to appear in queue
	var entryID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := h.runner.Status()
		for _, q := range s.Queue {
			if q.JobID == jobID2 {
				entryID = q.ID
				break
			}
		}
		if entryID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if entryID == "" {
		t.Fatal("job 2 never appeared in runner queue")
	}

	// Cancel job 2 via CancelQueueEntry handler
	w3 := httptest.NewRecorder()
	r3 := withURLParam(newReq(http.MethodPost, "/api/v1/queue/"+entryID+"/cancel", nil), "id", entryID)
	h.CancelQueueEntry(w3, r3)

	if w3.Code != http.StatusAccepted {
		t.Fatalf("CancelQueueEntry status = %d, want 202; body: %s", w3.Code, w3.Body.String())
	}
}

// ---------------------------------------------------------------------------
// RunnerStatus
// ---------------------------------------------------------------------------

func TestRunnerStatus_ReturnsOK(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	h.RunnerStatus(w, newReq(http.MethodGet, "/api/v1/runner/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := resp["active"]; !ok {
		t.Error("response missing 'active' field")
	}
}

// ---------------------------------------------------------------------------
// Restore
// ---------------------------------------------------------------------------

func TestRestore_InvalidJSON(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", []byte("!bad")), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestRestore_MissingRestorePointID(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	body, _ := json.Marshal(map[string]any{"restore_point_id": 0})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestRestore_RestorePointNotFound(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	body, _ := json.Marshal(map[string]any{"restore_point_id": int64(9999)})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestRestore_NoItemsToRestore(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
	})

	// No items/item_name — job has no items either, so targets will be empty.
	body, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		// items: omitted, item_name: omitted → restore all, but job has no items
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (no items to restore); body: %s", w.Code, w.Body.String())
	}
}

func TestRestore_LegacySingleItem(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
	})

	body, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"item_name":        "mycontainer",
		"item_type":        "container",
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	// 202 accepted (goroutine is fired). Drain so tests don't race.
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body: %s", w.Code, w.Body.String())
	}
	time.Sleep(50 * time.Millisecond)
}

func TestRestore_UnknownItemInList(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
	})

	body, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"items":            []string{"unknown-item"},
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestRestore_ItemNotInRestorePointMetadata(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	// Add two items to the job
	seedJobItem(t, d, id, "folder", "item1")
	seedJobItem(t, d, id, "folder", "item2")

	// Restore point metadata records only item1
	meta := `{"item_sizes":{"item1":1024}}`
	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
		Metadata:   meta,
	})

	// Request restoring both items
	body, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"items":            []string{"item1", "item2"},
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "item2 is not in this restore point") {
		t.Fatalf("expected error mentioning item2 is not in this restore point, got: %s", w.Body.String())
	}
}

func TestRestorePreflight_RejectsUnsafeDestination(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
	})

	unsafeDests := []string{
		"/mnt/../etc/passwd",
		"../relative/path",
		"/etc/passwd/../../root",
		"/invalid/root/path",
	}

	for _, dest := range unsafeDests {
		body, _ := json.Marshal(map[string]any{
			"destination": dest,
		})
		w := httptest.NewRecorder()
		r := withURLParam(withURLParam(newReq(http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/restore-points/%d/preflight", id, rpID), body), "id", strconv.FormatInt(id, 10)), "rpid", strconv.FormatInt(rpID, 10))
		h.RestorePointPreflight(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("RestorePointPreflight(%q) status = %d, want 400; body: %s", dest, w.Code, w.Body.String())
		}
	}
}

func TestRestore_RejectsUnsafeDestinationAndFilePaths(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", BackupType: "full"})
	rpID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:   runID,
		JobID:      id,
		BackupType: "full",
	})

	// Test unsafe destination
	body, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"destination":      "/mnt/../etc/shadow",
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Restore with unsafe destination status = %d, want 400", w.Code)
	}

	// Test unsafe file paths (traversal with ../)
	body, _ = json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"file_paths": map[string][]string{
			"item1": {"../escape.txt"},
		},
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Restore with traversing file_paths status = %d, want 400", w.Code)
	}

	// Test unsafe file paths (traversal component /../)
	body, _ = json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"file_paths": map[string][]string{
			"item1": {"config/../../etc/passwd"},
		},
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Restore with traversing file_paths component status = %d, want 400", w.Code)
	}

	// Test valid container-internal path passes path validation
	body, _ = json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"file_paths": map[string][]string{
			"item1": {"/config/settings.yml"},
		},
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no items to restore") {
		t.Fatalf("expected 400 no items to restore, got %d: %s", w.Code, w.Body.String())
	}

	// Test valid destination in preflight
	validPreflightBody, _ := json.Marshal(map[string]any{
		"destination": "/mnt/user/appdata",
	})
	w = httptest.NewRecorder()
	r = withURLParams(newReq(http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/restore-points/%d/preflight", id, rpID), validPreflightBody), "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.RestorePointPreflight(w, r)
	if strings.Contains(w.Body.String(), "invalid destination") {
		t.Fatalf("RestorePointPreflight rejected valid destination: %s", w.Body.String())
	}

	// Test invalid destination in preflight
	invalidPreflightBody, _ := json.Marshal(map[string]any{
		"destination": "../invalid/dest",
	})
	w = httptest.NewRecorder()
	r = withURLParams(newReq(http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/restore-points/%d/preflight", id, rpID), invalidPreflightBody), "id", strconv.FormatInt(id, 10), "rpid", strconv.FormatInt(rpID, 10))
	h.RestorePointPreflight(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid destination") {
		t.Fatalf("expected 400 invalid destination, got %d: %s", w.Code, w.Body.String())
	}

	// Test unsafe file paths (traversal with ..\)
	body, _ = json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"file_paths": map[string][]string{
			"item1": {"..\\escape.txt"},
		},
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Restore with backslash traversing file_paths status = %d, want 400", w.Code)
	}

	// Test unsafe file paths (trailing component /..)
	body, _ = json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"file_paths": map[string][]string{
			"item1": {"config/.."},
		},
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", body), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("Restore with trailing .. file_paths status = %d, want 400", w.Code)
	}

	// Test valid destination in Restore
	validRestoreBody, _ := json.Marshal(map[string]any{
		"restore_point_id": rpID,
		"destination":      "/mnt/user/appdata",
	})
	w = httptest.NewRecorder()
	r = withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/restore", validRestoreBody), "id", strconv.FormatInt(id, 10))
	h.Restore(w, r)
	if strings.Contains(w.Body.String(), "invalid destination") {
		t.Fatalf("Restore rejected valid destination: %s", w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// NextRun
// ---------------------------------------------------------------------------

func TestNextRun_NilResolver(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/next-run", nil), "id", strconv.FormatInt(id, 10))
	h.NextRun(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["scheduled"] != false {
		t.Errorf("expected scheduled=false when no resolver set, got %v", resp["scheduled"])
	}
}

func TestNextRun_ScheduledFalse(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	h.SetNextRunResolver(func(_ int64) (string, bool) { return "", false })

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/next-run", nil), "id", strconv.FormatInt(id, 10))
	h.NextRun(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["scheduled"] != false {
		t.Errorf("expected scheduled=false, got %v", resp["scheduled"])
	}
}

func TestNextRun_ScheduledTrue(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	const nextTime = "2026-06-01T00:00:00Z"
	h.SetNextRunResolver(func(_ int64) (string, bool) { return nextTime, true })

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/next-run", nil), "id", strconv.FormatInt(id, 10))
	h.NextRun(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["scheduled"] != true {
		t.Errorf("expected scheduled=true, got %v", resp["scheduled"])
	}
	if resp["next_run"] != nextTime {
		t.Errorf("next_run = %v, want %q", resp["next_run"], nextTime)
	}
}

// ---------------------------------------------------------------------------
// AllNextRuns
// ---------------------------------------------------------------------------

func TestAllNextRuns_Empty(t *testing.T) {
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	h.AllNextRuns(w, newReq(http.MethodGet, "/api/v1/jobs/next-runs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

func TestAllNextRuns_WithResolver(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)

	const nextTime = "2026-06-01T00:00:00Z"
	h.SetNextRunResolver(func(jid int64) (string, bool) {
		if jid == id {
			return nextTime, true
		}
		return "", false
	})

	w := httptest.NewRecorder()
	h.AllNextRuns(w, newReq(http.MethodGet, "/api/v1/jobs/next-runs", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	key := strconv.FormatInt(id, 10)
	if resp[key] != nextTime {
		t.Errorf("resp[%q] = %v, want %q", key, resp[key], nextTime)
	}
}

func TestAllNextRuns_NilResolver(t *testing.T) {
	h, d := newJobHandlerDB(t)
	seedJob(t, d)

	// Ensure nextRun is nil.
	h.nextRun = nil

	w := httptest.NewRecorder()
	h.AllNextRuns(w, newReq(http.MethodGet, "/api/v1/jobs/next-runs", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// max_parallel_uploads clamping
// ---------------------------------------------------------------------------

func TestJobCreate_ClampsParallelUploads(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)
	body, _ := json.Marshal(map[string]any{
		"name":                 "clamp-" + nextUnique(),
		"backup_type_chain":    "full",
		"compression":          "none",
		"storage_dest_id":      destID,
		"max_parallel_uploads": 99,
		"items":                []any{},
	})
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	job, _ := d.GetJob(resp.ID)
	if job.MaxParallelUploads != 16 {
		t.Errorf("stored MaxParallelUploads = %d, want clamped 16", job.MaxParallelUploads)
	}
}

func TestJobCreate_PreservesZeroParallelUploads(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)
	body, _ := json.Marshal(map[string]any{
		"name":                 "zero-" + nextUnique(),
		"backup_type_chain":    "full",
		"compression":          "none",
		"storage_dest_id":      destID,
		"max_parallel_uploads": 0,
		"items":                []any{},
	})
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	job, _ := d.GetJob(resp.ID)
	if job.MaxParallelUploads != 0 {
		t.Errorf("stored MaxParallelUploads = %d, want 0 (sentinel preserved)", job.MaxParallelUploads)
	}
}

func TestJobUpdate_ClampsParallelUploads(t *testing.T) {
	h, d := newJobHandlerDB(t)
	id := seedJob(t, d)
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	body, _ := json.Marshal(map[string]any{
		"name":                 "clamp-update-" + nextUnique(),
		"compression":          "none",
		"storage_dest_id":      job.StorageDestID,
		"max_parallel_uploads": 99,
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(id, 10), body), "id", strconv.FormatInt(id, 10))
	h.Update(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
	}
	updated, _ := d.GetJob(id)
	if updated.MaxParallelUploads != 16 {
		t.Errorf("stored MaxParallelUploads = %d, want clamped 16", updated.MaxParallelUploads)
	}
}

// ---------------------------------------------------------------------------
// sortRestorePointsNewestFirst
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// DeleteJobItem
// ---------------------------------------------------------------------------

// seedJobItem adds a job item to the DB and returns its ID.
func seedJobItem(t *testing.T, d *db.DB, jobID int64, itemType, itemName string) int64 {
	t.Helper()
	id, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: itemType,
		ItemName: itemName,
		Settings: "{}",
	})
	if err != nil {
		t.Fatalf("seedJobItem: %v", err)
	}
	return id
}

func TestDeleteJobItem_ValidItem(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	item1 := seedJobItem(t, d, jobID, "folder", "/mnt/data")
	item2 := seedJobItem(t, d, jobID, "folder", "/mnt/backup")

	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/items/"+strconv.FormatInt(item1, 10), nil)
	r = withURLParams(r, "id", strconv.FormatInt(jobID, 10), "itemId", strconv.FormatInt(item1, 10))
	h.DeleteJobItem(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["deleted"].(float64) != float64(item1) {
		t.Errorf("deleted = %v, want %d", resp["deleted"], item1)
	}

	// item1 should be gone; item2 should survive.
	remaining, err := d.GetJobItems(jobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	if len(remaining) != 1 {
		t.Errorf("remaining items = %d, want 1", len(remaining))
	}
	if remaining[0].ID != item2 {
		t.Errorf("surviving item ID = %d, want %d", remaining[0].ID, item2)
	}
}

func TestDeleteJobItem_NotFound(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	_ = seedJobItem(t, d, jobID, "folder", "/mnt/data")

	// itemId 9999 does not belong to this job.
	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/items/9999", nil)
	r = withURLParams(r, "id", strconv.FormatInt(jobID, 10), "itemId", "9999")
	h.DeleteJobItem(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestDeleteJobItem_WrongJob(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID1 := seedJob(t, d)
	jobID2 := seedJob(t, d)
	item := seedJobItem(t, d, jobID1, "folder", "/mnt/data")

	// Try to delete an item belonging to job1 via job2's URL.
	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(jobID2, 10)+"/items/"+strconv.FormatInt(item, 10), nil)
	r = withURLParams(r, "id", strconv.FormatInt(jobID2, 10), "itemId", strconv.FormatInt(item, 10))
	h.DeleteJobItem(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
	// Item should still exist in job1.
	items, _ := d.GetJobItems(jobID1)
	if len(items) != 1 {
		t.Errorf("item should still exist in job1, got %d items", len(items))
	}
}

func TestDeleteJobItem_InvalidJobID(t *testing.T) {
	t.Parallel()
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/bad/items/1", nil)
	r = withURLParams(r, "id", "bad", "itemId", "1")
	h.DeleteJobItem(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestDeleteJobItem_InvalidItemID(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	w := httptest.NewRecorder()
	r := newReq(http.MethodDelete, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/items/nope", nil)
	r = withURLParams(r, "id", strconv.FormatInt(jobID, 10), "itemId", "nope")
	h.DeleteJobItem(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// GetStaleItems / RemoveStaleItems
// ---------------------------------------------------------------------------

// TestGetStaleItems_EmptyItems exercises the happy path when a job has no items
// at all — engine is not consulted and the response must be an empty array (not null).
func TestGetStaleItems_EmptyItems(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items", nil), "id", strconv.FormatInt(jobID, 10))
	h.GetStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0", resp["count"])
	}
	items, _ := resp["stale_items"].([]any)
	if len(items) != 0 {
		t.Errorf("stale_items len = %d, want 0", len(items))
	}
}

// TestGetStaleItems_FolderMissing adds a folder item with a non-existent path
// and asserts it is returned as stale (StatusMissing via StatExists).
func TestGetStaleItems_FolderMissing(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	// Use a path that certainly doesn't exist on this host.
	missingPath := t.TempDir() + "/definitely-does-not-exist-subfolder"
	settings, _ := json.Marshal(map[string]string{"path": missingPath})
	itemID, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "folder",
		ItemName: "Missing Folder",
		Settings: string(settings),
	})
	if err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items", nil), "id", strconv.FormatInt(jobID, 10))
	h.GetStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 1 {
		t.Errorf("count = %v, want 1", resp["count"])
	}

	// missing_since should have been persisted by the handler.
	items, err := d.GetJobItems(jobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	var found bool
	for _, it := range items {
		if it.ID == itemID {
			found = true
			if it.MissingSince == nil {
				t.Error("MissingSince should be non-nil after GetStaleItems scan")
			}
		}
	}
	if !found {
		t.Error("item not found in GetJobItems after scan")
	}
}

// TestGetStaleItems_FolderPresent adds a folder item whose path EXISTS and
// asserts it is NOT returned as stale.
func TestGetStaleItems_FolderPresent(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	existingPath := t.TempDir() // TempDir() is guaranteed to exist.
	settings, _ := json.Marshal(map[string]string{"path": existingPath})
	_, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "folder",
		ItemName: "Present Folder",
		Settings: string(settings),
	})
	if err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items", nil), "id", strconv.FormatInt(jobID, 10))
	h.GetStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0 (folder exists)", resp["count"])
	}
}

// TestGetStaleItems_InvalidJobID tests that a non-integer job ID returns 400.
func TestGetStaleItems_InvalidJobID(t *testing.T) {
	t.Parallel()
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/bad/stale-items", nil), "id", "bad")
	h.GetStaleItems(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// TestRemoveStaleItems_NoStale calls RemoveStaleItems on a job with no items;
// the response must be count=0 and an empty array (not null).
func TestRemoveStaleItems_NoStale(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items/remove", nil), "id", strconv.FormatInt(jobID, 10))
	h.RemoveStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0", resp["count"])
	}
	removed, _ := resp["removed"].([]any)
	if len(removed) != 0 {
		t.Errorf("removed len = %d, want 0", len(removed))
	}
}

// TestRemoveStaleItems_MissingFolder adds a folder item with a non-existent
// path, then calls RemoveStaleItems. The item should be deleted and returned.
func TestRemoveStaleItems_MissingFolder(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	missingPath := t.TempDir() + "/gone"
	settings, _ := json.Marshal(map[string]string{"path": missingPath})
	_, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "folder",
		ItemName: "Gone Folder",
		Settings: string(settings),
	})
	if err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items/remove", nil), "id", strconv.FormatInt(jobID, 10))
	h.RemoveStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 1 {
		t.Errorf("count = %v, want 1", resp["count"])
	}

	// Item must be gone from the DB.
	remaining, err := d.GetJobItems(jobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("remaining items = %d, want 0 after RemoveStaleItems", len(remaining))
	}
}

// TestRemoveStaleItems_PresentFolderNotRemoved ensures a present folder is
// never deleted even if RemoveStaleItems is called.
func TestRemoveStaleItems_PresentFolderNotRemoved(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	existingPath := t.TempDir()
	settings, _ := json.Marshal(map[string]string{"path": existingPath})
	_, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "folder",
		ItemName: "Still Here",
		Settings: string(settings),
	})
	if err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/stale-items/remove", nil), "id", strconv.FormatInt(jobID, 10))
	h.RemoveStaleItems(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0 (present folder must not be removed)", resp["count"])
	}
	remaining, _ := d.GetJobItems(jobID)
	if len(remaining) != 1 {
		t.Errorf("remaining items = %d, want 1 (item must survive)", len(remaining))
	}
}

// TestRemoveStaleItems_InvalidJobID tests that a non-integer job ID returns 400.
func TestRemoveStaleItems_InvalidJobID(t *testing.T) {
	t.Parallel()
	h := newJobHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/jobs/bad/stale-items/remove", nil), "id", "bad")
	h.RemoveStaleItems(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// sortRestorePointsNewestFirst
// ---------------------------------------------------------------------------

func TestSortRestorePointsNewestFirst_Empty(t *testing.T) {
	out := sortRestorePointsNewestFirst(nil)
	if len(out) != 0 {
		t.Errorf("expected empty, got %d", len(out))
	}
}

func TestSortRestorePointsNewestFirst_Ordering(t *testing.T) {
	now := time.Now()
	points := []db.RestorePoint{
		{ID: 1, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: 2, CreatedAt: now},
		{ID: 3, CreatedAt: now.Add(-1 * time.Hour)},
	}
	sorted := sortRestorePointsNewestFirst(points)
	if sorted[0].ID != 2 {
		t.Errorf("first = %d, want 2 (newest)", sorted[0].ID)
	}
	if sorted[2].ID != 1 {
		t.Errorf("last = %d, want 1 (oldest)", sorted[2].ID)
	}
}

// TestDedupManifestToTarIndex_ListsSingleFileMounts covers the #380 branch: a
// single-file bind mount carries its chunks on the container manifest itself,
// so the picker must list it directly under its container-internal path
// instead of trying to expand a sub-manifest it does not have.
func TestDedupManifestToTarIndex_ListsSingleFileMounts(t *testing.T) {
	calls := 0
	m := dedup.Manifest{
		Version: 1,
		Item:    "tailscale",
		Files: map[string]dedup.ManifestEntry{
			"__volfile__/config/serve.json": {
				Size:    42,
				Mode:    0o755,
				ModTime: "2026-01-02T03:04:05Z",
				Chunks:  []dedup.ID{{7}},
			},
		},
	}

	idx := dedupManifestToTarIndex("tailscale", "container", m, subManifestStub(t, nil, &calls))
	if len(idx.Files) != 1 {
		t.Fatalf("file mount not listed exactly once: %+v", idx.Files)
	}
	got := idx.Files[0]
	if got.Path != "/config/serve.json" {
		t.Errorf("path = %q, want the container-internal path", got.Path)
	}
	if got.Size != 42 {
		t.Errorf("size = %d, want 42", got.Size)
	}
	if got.Mode != "0755" {
		t.Errorf("mode = %q, want 0755", got.Mode)
	}
	if got.ModTime != "2026-01-02T03:04:05Z" {
		t.Errorf("modtime = %q, want the recorded mtime", got.ModTime)
	}
	if got.IsDir {
		t.Error("a file mount must not be reported as a directory")
	}
	if calls != 0 {
		t.Errorf("file mount dereferenced a sub-manifest %d times, want 0", calls)
	}
}

// A folder item may legitimately hold a file whose name starts with the
// container prefix; the #380 branch must not claim it.
func TestDedupManifestToTarIndex_FolderKeepsVolFileNames(t *testing.T) {
	m := dedup.Manifest{
		Version: 1,
		Item:    "docs",
		Files:   map[string]dedup.ManifestEntry{"__volfile__/notes.txt": {Size: 9, Mode: 0o644}},
	}

	idx := dedupManifestToTarIndex("docs", "folder", m, nil)
	if len(idx.Files) != 1 || idx.Files[0].Path != "__volfile__/notes.txt" {
		t.Fatalf("folder path rewritten as a file mount: %+v", idx.Files)
	}
}

func TestJobHandler_ContainerImageDigestOnlyCreateAndUpdate(t *testing.T) {
	h, d := newJobHandlerDB(t)
	destID := seedStorageDest(t, d)

	// 1. Legacy create payload omitting container_image_digest_only defaults to false.
	createBody := fmt.Sprintf(`{"name":"legacy-rest","storage_dest_id":%d,"backup_type_chain":"full","compression":"none","encryption":"none","items":[{"item_type":"container","item_name":"nginx","item_id":"c1"}]}`, destID)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(createBody))
	rec := httptest.NewRecorder()
	h.Create(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created struct {
		db.Job
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.ContainerImageDigestOnly {
		t.Fatalf("omitted container_image_digest_only on create = true, want false")
	}

	// 2. Explicit PUT enabling container_image_digest_only persists true.
	updateTrueBody := fmt.Sprintf(`{"name":"legacy-rest","storage_dest_id":%d,"backup_type_chain":"full","compression":"none","encryption":"none","container_image_digest_only":true}`, destID)
	req = withURLParams(httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/jobs/%d", created.ID), strings.NewReader(updateTrueBody)), "id", strconv.FormatInt(created.ID, 10))
	rec = httptest.NewRecorder()
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT true status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got, err := d.GetJob(created.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !got.ContainerImageDigestOnly {
		t.Fatalf("ContainerImageDigestOnly after PUT true = false, want true")
	}

	// 3. Legacy PUT omitting container_image_digest_only defaults back to false.
	updateOmittedBody := fmt.Sprintf(`{"name":"legacy-rest","storage_dest_id":%d,"backup_type_chain":"full","compression":"none","encryption":"none"}`, destID)
	req = withURLParams(httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/jobs/%d", created.ID), strings.NewReader(updateOmittedBody)), "id", strconv.FormatInt(created.ID, 10))
	rec = httptest.NewRecorder()
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT omitted status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got2, err := d.GetJob(created.ID)
	if err != nil {
		t.Fatalf("GetJob after omitted PUT: %v", err)
	}
	if got2.ContainerImageDigestOnly {
		t.Fatalf("ContainerImageDigestOnly after omitted PUT = true, want false")
	}
}
