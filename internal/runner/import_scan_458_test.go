package runner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

func b458JSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestScanStorageManifestsEdgeCasesB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)

	// Top-level plain file (skipped), a run entry that is a file (skipped),
	// a run with an invalid manifest, a run whose manifest is too new, a
	// dedup envelope whose repo cannot be opened, and one valid manifest.
	b458WriteFile(t, filepath.Join(storageDir, "README.txt"), "not a job")
	b458WriteFile(t, filepath.Join(storageDir, "jobX", "loose-file"), "x")
	b458WriteFile(t, filepath.Join(storageDir, "jobX", "run-bad", "manifest.json"), "{not json")
	b458WriteFile(t, filepath.Join(storageDir, "jobX", "run-new", "manifest.json"),
		b458JSON(t, map[string]any{"version": 99, "job_name": "jobX"}))
	b458WriteFile(t, filepath.Join(storageDir, "jobX", "run-ok", "manifest.json"),
		b458JSON(t, map[string]any{"version": 2, "job_name": "jobX"}))
	env, err := encodeManifestEnvelope("dedup", "aes-256-gcm", []byte("cipher"))
	if err != nil {
		t.Fatal(err)
	}
	b458WriteFile(t, filepath.Join(storageDir, "jobX", "run-dedup", "manifest.json"), string(env))
	b458WriteFile(t, filepath.Join(storageDir, "_vault", "repo.json"), "garbage-header")

	got, err := r.ScanStorageManifests(dest)
	if err != nil {
		t.Fatalf("ScanStorageManifests: %v", err)
	}
	var okFound, encFound bool
	for _, m := range got {
		sp, _ := m["storage_path"].(string)
		if strings.HasSuffix(sp, "run-ok") {
			okFound = true
		}
		if strings.HasSuffix(sp, "run-dedup") && m["encrypted"] == true {
			encFound = true
		}
		if strings.HasSuffix(sp, "run-new") || strings.HasSuffix(sp, "run-bad") {
			t.Errorf("unexpected manifest returned: %v", m)
		}
	}
	if !okFound || !encFound {
		t.Fatalf("expected ok and encrypted placeholder, got %v", got)
	}
}

func TestScanStorageManifestsErrorsB458(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	if _, err := r.ScanStorageManifests(db.StorageDestination{Type: "bogus-type", Config: "{}"}); err == nil {
		t.Fatal("adapter failure should error")
	}
	missing := db.StorageDestination{Type: "local", Config: b458JSON(t, map[string]string{"path": filepath.Join(t.TempDir(), "nope")})}
	if _, err := r.ScanStorageManifests(missing); err == nil {
		t.Fatal("listing a missing root should error")
	}
}

func TestScanAppdataBackupsEdgeCasesB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	b458WriteFile(t, filepath.Join(storageDir, "loose.tar.gz"), "x")
	b458WriteFile(t, filepath.Join(storageDir, "other_dir", "a.tar.gz"), "x")
	b458WriteFile(t, filepath.Join(storageDir, "ab_20260304_040001", "plex.tar.gz"), "x")
	b458WriteFile(t, filepath.Join(storageDir, "ab_20260304_040001", "nested", "inner.tar.gz"), "x")
	b458WriteFile(t, filepath.Join(storageDir, "ab_20260304_040001", "notes.log"), "x")

	got, err := r.ScanAppdataBackups(dest, "")
	if err != nil {
		t.Fatalf("ScanAppdataBackups: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("retired ScanAppdataBackups must return 0 raw items, got %v", got)
	}
	setsFound, err := r.CountAppdataBackupSets(dest, "")
	if err != nil {
		t.Fatalf("CountAppdataBackupSets: %v", err)
	}
	if setsFound != 1 {
		t.Fatalf("want 1 ab_* set detected, got %d", setsFound)
	}

	if _, err := r.ScanAppdataBackups(db.StorageDestination{Type: "bogus-type", Config: "{}"}, ""); err == nil {
		t.Fatal("adapter failure should error")
	}
	if _, err := r.ScanAppdataBackups(dest, "does-not-exist"); err == nil {
		t.Fatal("missing base path should error")
	}
}

func TestParseAppdataTimestampB458(t *testing.T) {
	cases := map[string]string{
		"ab_20260304_040001": "2026-03-04T04:00:01Z",
		"ab_2026":            "",
		"ab_2026034_040001":  "",
		"ab_20261399_040001": "",
	}
	for in, want := range cases {
		if got := parseAppdataTimestamp(in); got != want {
			t.Errorf("parseAppdataTimestamp(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildImportJobItemsEdgeCasesB458(t *testing.T) {
	items := buildImportJobItems(map[string]any{
		"items": []any{
			"not-a-map",
			map[string]any{"type": "folder"}, // no name
			map[string]any{"name": "defaulted"},
			map[string]any{"name": "f", "type": "folder", "id": "id1", "settings": map[string]any{"path": "/x"}},
		},
	})
	if len(items) != 2 || items[0].ItemType != "container" || items[1].Settings != `{"path":"/x"}` {
		t.Fatalf("unexpected items: %+v", items)
	}

	// Items array with nothing usable falls through to item_sizes.
	items = buildImportJobItems(map[string]any{
		"items":      []any{"junk"},
		"item_sizes": map[string]any{"": 1.0, "a": 2.0},
	})
	if len(items) != 1 || items[0].ItemName != "a" {
		t.Fatalf("item_sizes fallback: %+v", items)
	}

	if items := buildImportJobItems(map[string]any{"source": "appdata.backup"}); items != nil {
		t.Fatalf("appdata without job name should yield nil, got %+v", items)
	}
	if items := buildImportJobItems(map[string]any{}); items != nil {
		t.Fatalf("empty manifest should yield nil, got %+v", items)
	}
}

func TestImportBackupsMetadataBranchesB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	manifestID := strings.Repeat("ab", 32)

	backups := []map[string]any{
		{
			"job_name":       "imp-meta",
			"storage_path":   "imp-meta/run1",
			"items_done":     1.0,
			"items_failed":   2.0,
			"created_at":     "2026-01-02T03:04:05Z",
			"checksums":      map[string]any{"a": map[string]any{"f": "h"}},
			"verified":       true,
			"item_sizes":     map[string]any{"a": 10.0},
			"item_manifests": map[string]any{"a": manifestID, "skip": 5.0},
		},
		{
			"job_name":     "imp-meta",
			"storage_path": "imp-meta/run2",
			"timestamp":    "2026-01-03_101112",
		},
		{
			"job_name":     "imp-meta",
			"storage_path": "imp-meta/run3",
			"created_at":   "not-a-time",
			"timestamp":    "also-bad",
		},
		{"job_name": "too-new", "storage_path": "x/y", "version": 50.0},
		{"job_name": "", "storage_path": "x/z"},
	}
	seedImportManifests(t, storageDir, backups)
	n, err := r.ImportBackups(dest.ID, backups)
	if err != nil {
		t.Fatalf("ImportBackups: %v", err)
	}
	if n != 3 {
		t.Fatalf("imported %d, want 3", n)
	}
	job, err := d.GetJobByName("imp-meta")
	if err != nil {
		t.Fatal(err)
	}
	rps, _ := d.ListRestorePoints(job.ID)
	var withManifest bool
	for _, rp := range rps {
		if rp.StoragePath == "imp-meta/run1" {
			withManifest = hex.EncodeToString(rp.ManifestID) == manifestID
			if !strings.Contains(rp.Metadata, `"items_failed":2`) || !strings.Contains(rp.Metadata, `"verified":true`) {
				t.Errorf("metadata missing fields: %s", rp.Metadata)
			}
		}
	}
	if !withManifest {
		t.Fatal("single item manifest ID should be promoted to the restore point")
	}
}

func TestImportBackupsEncryptedPlaceholdersB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)

	env, err := encodeManifestEnvelope("dedup", "aes-256-gcm", []byte("cipher"))
	if err != nil {
		t.Fatal(err)
	}
	// Two dedup envelopes: the repo open fails once and the cached failure
	// is reused for the second.
	b458WriteFile(t, filepath.Join(storageDir, "enc", "r1", "manifest.json"), string(env))
	b458WriteFile(t, filepath.Join(storageDir, "enc", "r2", "manifest.json"), string(env))
	// An age envelope with an undecryptable payload.
	ageEnv, _ := encodeManifestEnvelope("age", "age", []byte("not-age"))
	b458WriteFile(t, filepath.Join(storageDir, "enc", "r3", "manifest.json"), string(ageEnv))
	// A plaintext manifest presented as encrypted is closed and imported.
	b458WriteFile(t, filepath.Join(storageDir, "enc", "r4", "manifest.json"), `{"job_name":"enc","run_id":4,"backup_type":"full","items_done":1}`)

	backups := []map[string]any{
		{"encrypted": true, "storage_path": ""},
		{"encrypted": true, "storage_path": "enc/r1"},
		{"encrypted": true, "storage_path": "enc/r2"},
		{"encrypted": true, "storage_path": "enc/r3"},
		{"encrypted": true, "storage_path": "enc/missing"},
		{"encrypted": true, "storage_path": "enc/r4", "job_name": "enc"},
	}
	n, err := r.ImportBackups(dest.ID, backups, "wrong-pass")
	if err != nil {
		t.Fatalf("ImportBackups: %v", err)
	}
	if n != 1 {
		t.Fatalf("imported %d, want 1", n)
	}

	// Unknown destination and a destination whose adapter cannot be built.
	if n, _ := r.ImportBackups(987654, []map[string]any{{"encrypted": true, "storage_path": "enc/r1"}}); n != 0 {
		t.Fatalf("unknown destination imported %d", n)
	}
	badID, err := d.CreateStorageDestination(db.StorageDestination{Name: "bad", Type: "bogus-type", Config: "{}"})
	if err == nil {
		if n, _ := r.ImportBackups(badID, []map[string]any{{"encrypted": true, "storage_path": "enc/r1"}}); n != 0 {
			t.Fatalf("bogus adapter imported %d", n)
		}
	}
}

func TestImportBackupsDecryptedInvalidJSONB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	writeEncryptedStorageFile(t, b458LocalAdapter(t, storageDir), "bad/r1/manifest.json.raw", "not json", "pw")
	raw, err := os.ReadFile(filepath.Join(storageDir, "bad", "r1", "manifest.json.raw"))
	if err != nil {
		t.Fatal(err)
	}
	env, _ := encodeManifestEnvelope("age", "age", raw)
	b458WriteFile(t, filepath.Join(storageDir, "bad", "r1", "manifest.json"), string(env))
	n, err := r.ImportBackups(dest.ID, []map[string]any{{"encrypted": true, "storage_path": "bad/r1"}}, "pw")
	if err != nil || n != 0 {
		t.Fatalf("invalid decrypted manifest: n=%d err=%v", n, err)
	}
}

func b458LocalAdapter(t *testing.T, dir string) storage.Adapter {
	t.Helper()
	return storage.NewLocalAdapter(dir)
}

func TestRunnerContextCancellationBranchesB458(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	b458WriteFile(t, filepath.Join(storageDir, "jobA", "run1", "manifest.json"), `{"version":2,"job_name":"jobA"}`)
	b458WriteFile(t, filepath.Join(storageDir, "jobB", "run1", "manifest.json"), `{"version":2,"job_name":"jobB"}`)

	cctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := r.ScanStorageManifestsContext(cctx, dest); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanStorageManifestsContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := ScanManifestsContext(cctx, b458LocalAdapter(t, storageDir), d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanManifestsContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := r.openDedupRepoContext(cctx, b458LocalAdapter(t, storageDir), dest); !errors.Is(err, context.Canceled) {
		t.Errorf("openDedupRepoContext(canceled) = %v, want context.Canceled", err)
	}
	dedupDest := db.StorageDestination{Name: "dedup-dest", Type: "local", Config: b458JSON(t, map[string]string{"path": storageDir}), DedupEnabled: true}
	dedupID, err := d.CreateStorageDestination(dedupDest)
	if err != nil {
		t.Fatal(err)
	}
	dedupDest.ID = dedupID
	if _, err := r.RewrapDedupKeysContext(cctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("RewrapDedupKeysContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := r.GetDedupStatsContext(cctx, dedupDest); !errors.Is(err, context.Canceled) {
		t.Errorf("GetDedupStatsContext(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := r.OpenDedupManifestsContext(cctx, dedupDest); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenDedupManifestsContext(canceled) = %v, want context.Canceled", err)
	}

	// Cancel mid-walk inside ScanManifestsContext.
	midCtx, midCancel := context.WithCancel(t.Context())
	adapter := &cancelOnListAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onList: func(prefix string) {
			if prefix == "jobA" {
				midCancel()
			}
		},
	}
	if _, err := ScanManifestsContext(midCtx, adapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("mid-walk ScanManifestsContext = %v, want context.Canceled", err)
	}
	// Cancel right after root listing inside ScanManifestsContext, and verify ScanManifests wrapper.
	rootCtx, rootCancel := context.WithCancel(t.Context())
	rootAdapter := &cancelOnListAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onList: func(prefix string) {
			if prefix == "" {
				rootCancel()
			}
		},
	}
	if _, err := ScanManifestsContext(rootCtx, rootAdapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("root-list cancel ScanManifestsContext = %v, want context.Canceled", err)
	}
	if got, err := ScanManifests(b458LocalAdapter(t, storageDir), d, dest.ID, r.serverKey, ""); err != nil || len(got) != 2 {
		t.Errorf("ScanManifests wrapper = (%d, %v), want (2, nil)", len(got), err)
	}
}

type cancelOnListAdapter struct {
	storage.Adapter
	onList func(string)
}

func (a *cancelOnListAdapter) List(prefix string) ([]storage.FileInfo, error) {
	res, err := a.Adapter.List(prefix)
	if a.onList != nil {
		a.onList(prefix)
	}
	return res, err
}

type blockingScanAdapter struct {
	storage.Adapter
	onList func(context.Context, string) ([]storage.FileInfo, error)
	onRead func(context.Context, string) (io.ReadCloser, error)
}

func (a *blockingScanAdapter) ListContext(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
	if a.onList != nil {
		return a.onList(ctx, prefix)
	}
	return storage.ListContext(ctx, a.Adapter, prefix)
}

func (a *blockingScanAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	if a.onRead != nil {
		return a.onRead(ctx, path)
	}
	return storage.ReadContext(ctx, a.Adapter, path)
}

func TestScanManifestsContext_CancelsBlockedStorageCalls(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	b458WriteFile(t, filepath.Join(storageDir, "jobA", "run1", "manifest.json"), `{"version":2,"job_name":"jobA"}`)

	// 1. Cancelled while top-level ListContext("") is in flight.
	topCtx, topCancel := context.WithCancel(t.Context())
	topAdapter := &blockingScanAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onList: func(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
			topCancel()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	if _, err := ScanManifestsContext(topCtx, topAdapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanManifestsContext blocked root ListContext = %v, want context.Canceled", err)
	}

	// 2. Cancelled while run-level ListContext("jobA") is in flight (even on last jobDir).
	runCtx, runCancel := context.WithCancel(t.Context())
	runAdapter := &blockingScanAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onList: func(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
			if prefix == "jobA" {
				runCancel()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return storage.ListContext(ctx, b458LocalAdapter(t, storageDir), prefix)
		},
	}
	if _, err := ScanManifestsContext(runCtx, runAdapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanManifestsContext blocked run ListContext = %v, want context.Canceled", err)
	}

	// 3. Cancelled while ReadContext(manifest.json) is in flight.
	readCtx, readCancel := context.WithCancel(t.Context())
	readAdapter := &blockingScanAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			readCancel()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	if _, err := ScanManifestsContext(readCtx, readAdapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanManifestsContext blocked ReadContext = %v, want context.Canceled", err)
	}

	// 4. Cancelled while reading the returned manifest ReadCloser body.
	bodyCtx, bodyCancel := context.WithCancel(t.Context())
	bodyAdapter := &blockingScanAdapter{
		Adapter: b458LocalAdapter(t, storageDir),
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			bodyCancel()
			return io.NopCloser(&scanErrReader{err: context.Canceled}), nil
		},
	}
	if _, err := ScanManifestsContext(bodyCtx, bodyAdapter, d, dest.ID, r.serverKey, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanManifestsContext body Read failure on cancel = %v, want context.Canceled", err)
	}
}

type scanErrReader struct{ err error }

func (e *scanErrReader) Read([]byte) (int, error) { return 0, e.err }

func TestHeartbeatAndRecordedNamesAdapters_ContextReader(t *testing.T) {
	t.Parallel()

	type ctxKey struct{}
	var seenReadCtx, seenListCtx context.Context
	inner := &blockingScanAdapter{
		Adapter: b458LocalAdapter(t, t.TempDir()),
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			seenReadCtx = ctx
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return io.NopCloser(strings.NewReader("payload")), nil
		},
		onList: func(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
			seenListCtx = ctx
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return []storage.FileInfo{{Path: "item"}}, nil
		},
	}

	hb := &heartbeatAdapter{Adapter: inner, beat: func(int64) {}}
	var _ storage.ContextReader = hb

	ctx := context.WithValue(t.Context(), ctxKey{}, "hb-val")
	rc, err := storage.ReadContext(ctx, hb, "p")
	if err != nil {
		t.Fatalf("heartbeatAdapter ReadContext: %v", err)
	}
	_ = rc.Close()
	if seenReadCtx == nil || seenReadCtx.Value(ctxKey{}) != "hb-val" {
		t.Errorf("heartbeatAdapter did not forward ReadContext caller ctx")
	}

	files, err := storage.ListContext(ctx, hb, "")
	if err != nil || len(files) != 1 {
		t.Fatalf("heartbeatAdapter ListContext = (%+v, %v)", files, err)
	}
	if seenListCtx == nil || seenListCtx.Value(ctxKey{}) != "hb-val" {
		t.Errorf("heartbeatAdapter did not forward ListContext caller ctx")
	}

	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := hb.ReadContext(cctx, "p"); !errors.Is(err, context.Canceled) {
		t.Errorf("heartbeatAdapter ReadContext(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := hb.ListContext(cctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("heartbeatAdapter ListContext(cancelled) = %v, want context.Canceled", err)
	}

	// recordedNamesOnly forwards ReadContext and refuses ListContext while honoring cancellation.
	rno := recordedNamesOnly{Adapter: inner}
	var _ storage.ContextReader = rno
	seenReadCtx = nil
	rc2, err := storage.ReadContext(ctx, rno, "p")
	if err != nil {
		t.Fatalf("recordedNamesOnly ReadContext: %v", err)
	}
	_ = rc2.Close()
	if seenReadCtx == nil || seenReadCtx.Value(ctxKey{}) != "hb-val" {
		t.Errorf("recordedNamesOnly did not forward ReadContext caller ctx")
	}
	if _, err := storage.ListContext(ctx, rno, ""); !errors.Is(err, ErrApprovedStorageUnavailable) {
		t.Errorf("recordedNamesOnly ListContext = %v, want ErrApprovedStorageUnavailable", err)
	}
	if _, err := rno.ListContext(cctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("recordedNamesOnly ListContext(cancelled) = %v, want context.Canceled", err)
	}
}
