package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

func openTestDedupRepoForStaged(t *testing.T) (*dedup.Repo, func()) {
	t.Helper()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	destDir := t.TempDir()
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-staged", Type: "local", Config: `{"path":"` + destDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	adapter, err := storage.NewAdapter("local", `{"path":"`+destDir+`"}`)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	repo, err := dedup.InitRepo(d, adapter, destID, key)
	if err != nil {
		t.Fatalf("dedup.OpenOrInit: %v", err)
	}
	return repo, func() {
		storage.CloseAdapter(adapter)
		_ = d.Close()
	}
}

func TestChunkStagedItemFolderAndDedup(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "alpha.txt"), []byte("hello alpha content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "beta.txt"), []byte("hello beta content"), 0o600); err != nil {
		t.Fatal(err)
	}

	fh := &FolderHandler{}
	item := BackupItem{
		Name:        "docs",
		Type:        "folder",
		Settings:    map[string]any{"path": srcDir},
		Compression: "zstd",
	}

	stage1 := t.TempDir()
	if _, err := fh.Backup(ctx, item, stage1, func(string, int, string) {}); err != nil {
		t.Fatalf("FolderHandler.Backup 1: %v", err)
	}

	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	mid1, err := ChunkStagedItem(ctx, item, stage1, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatalf("ChunkStagedItem 1: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}

	// Restore from the chunked manifest and verify exact content.
	restoreDir := t.TempDir()
	if err := fh.RestoreChunked(ctx, item, repo, mid1, restoreDir, func(string, int, string) {}); err != nil {
		t.Fatalf("RestoreChunked: %v", err)
	}
	gotAlpha, err := os.ReadFile(filepath.Join(restoreDir, "alpha.txt"))
	if err != nil || string(gotAlpha) != "hello alpha content" {
		t.Fatalf("restored alpha.txt = %q, %v", gotAlpha, err)
	}
	gotBeta, err := os.ReadFile(filepath.Join(restoreDir, "beta.txt"))
	if err != nil || string(gotBeta) != "hello beta content" {
		t.Fatalf("restored beta.txt = %q, %v", gotBeta, err)
	}

	// Modify only alpha.txt and stage again: beta.txt chunks MUST deduplicate!
	if err := os.WriteFile(filepath.Join(srcDir, "alpha.txt"), []byte("modified alpha content"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage2 := t.TempDir()
	if _, err := fh.Backup(ctx, item, stage2, func(string, int, string) {}); err != nil {
		t.Fatalf("FolderHandler.Backup 2: %v", err)
	}
	parent, err := repo.GetManifest(mid1)
	if err != nil {
		t.Fatalf("GetManifest 1: %v", err)
	}
	mid2, err := ChunkStagedItem(ctx, item, stage2, repo, &parent, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatalf("ChunkStagedItem 2: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush 2: %v", err)
	}
	m2, err := repo.GetManifest(mid2)
	if err != nil {
		t.Fatalf("GetManifest 2: %v", err)
	}
	if len(m2.Files["beta.txt"].Chunks) == 0 || m2.Files["beta.txt"].Chunks[0] != parent.Files["beta.txt"].Chunks[0] {
		t.Fatalf("expected beta.txt chunk ID to deduplicate identically across staged runs")
	}
	if m2.Files["alpha.txt"].Chunks[0] == parent.Files["alpha.txt"].Chunks[0] {
		t.Fatalf("expected modified alpha.txt to produce a new chunk ID")
	}
}

func TestChunkStagedItemContainer(t *testing.T) {
	ctx := context.Background()
	stageDir := t.TempDir()

	// Build a realistic frozen classic container capture in stageDir.
	if err := os.WriteFile(filepath.Join(stageDir, "config.json"), []byte(`{"Name":"/app","Config":{"Image":"nginx:latest"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "image_meta.json"), []byte(`{"image_tag":"nginx:latest"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, containerTemplateFile), []byte(`<Container><Name>app</Name></Container>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, DatabaseDumpFile), []byte("SELECT 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteDatabaseDumpMeta(stageDir, DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: 10, Validated: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, DatabaseReplayMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a directory volume archive + a single-file volume archive.
	volSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(volSrc, "settings.yml"), []byte("port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	volArchive := volumeArchiveBase("/mnt/user/appdata/app") + ".zst"
	if err := tarDirectory(ctx, volSrc, filepath.Join(stageDir, volArchive), nil, "zstd"); err != nil {
		t.Fatalf("tarDirectory: %v", err)
	}

	singleFile := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(singleFile, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fileArchive := volumeArchiveBase("/mnt/user/appdata/hook.sh") + ".gz"
	if err := tarFile(ctx, singleFile, filepath.Join(stageDir, fileArchive), "gzip"); err != nil {
		t.Fatalf("tarFile: %v", err)
	}

	vols := []volumeManifestEntry{
		{Source: "/mnt/user/appdata/app", Destination: "/config", BackedUp: true, Archive: volArchive},
		{Source: "/mnt/user/appdata/hook.sh", Destination: "/hook.sh", BackedUp: true, IsFile: true, Archive: fileArchive},
		{Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", BackedUp: false, SkipReason: "socket"},
	}
	volsBytes, _ := json.Marshal(vols)
	if err := os.WriteFile(filepath.Join(stageDir, "volumes.json"), volsBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	item := BackupItem{Name: "app", Type: "container"}
	mid, err := ChunkStagedItem(ctx, item, stageDir, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatalf("ChunkStagedItem container: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	m, err := repo.GetManifest(mid)
	if err != nil {
		t.Fatalf("GetManifest: %v", err)
	}
	for _, key := range []string{ContainerInspectKey, ContainerImageMetaKey, ContainerTemplateKey, ContainerDBDumpKey, ContainerDBDumpMetaKey, ContainerDBReplayKey, containerVolPrefix + "/config", containerVolFilePrefix + "/hook.sh"} {
		if _, ok := m.Files[key]; !ok {
			t.Errorf("missing expected manifest key %q", key)
		}
	}
	if !IsSkippedVolumeEntry(m.Files[containerVolPrefix+"/var/run/docker.sock"]) {
		t.Errorf("expected docker.sock to be recorded as skipped volume entry")
	}

	// Verify the volume sub-manifest holds settings.yml!
	subID := m.Files[containerVolPrefix+"/config"].Chunks[0]
	sub, err := repo.GetManifest(subID)
	if err != nil {
		t.Fatalf("GetManifest sub: %v", err)
	}
	if _, ok := sub.Files["settings.yml"]; !ok {
		t.Fatalf("expected settings.yml in volume sub-manifest, got %+v", sub.Files)
	}
}

func TestChunkStagedItemPluginAndErrors(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	// Plugin with .plg + config.tar.zst.
	cfgSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgSrc, "plugin.cfg"), []byte("ENABLED=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stageDir, "myplug.plg"), []byte("<PLUGIN/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tarDirectory(ctx, cfgSrc, filepath.Join(stageDir, "config.tar.zst"), nil, "zstd"); err != nil {
		t.Fatal(err)
	}
	mid, err := ChunkStagedItem(ctx, BackupItem{Name: "myplug", Type: "plugin"}, stageDir, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatalf("ChunkStagedItem plugin: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(mid)
	if err != nil {
		t.Fatal(err)
	}
	if m.Installer == nil || len(m.Installer.Chunks) != 1 {
		t.Fatalf("expected plugin Installer entry, got %+v", m.Installer)
	}
	if _, ok := m.Files["plugin.cfg"]; !ok {
		t.Fatalf("expected plugin.cfg in manifest, got %+v", m.Files)
	}

	// Incremental carry-forward with .listing.json + parent manifest!
	incStage := t.TempDir()
	incSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(incSrc, "new.cfg"), []byte("NEW=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tarDirectory(ctx, incSrc, filepath.Join(incStage, "config.tar.gz"), nil, "gzip"); err != nil {
		t.Fatal(err)
	}
	idxBytes, _ := json.Marshal(TarIndex{
		Version: 1,
		Files:   []TarIndexEntry{{Path: "plugin.cfg"}, {Path: "new.cfg"}},
	})
	if err := os.WriteFile(filepath.Join(incStage, "config.tar.gz"+ListingSuffix), idxBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mid2, err := ChunkStagedItem(ctx, BackupItem{Name: "myplug", Type: "plugin"}, incStage, repo, &m, StagedChunkOptions{Incremental: true}, nil)
	if err != nil {
		t.Fatalf("ChunkStagedItem plugin incremental: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m2, err := repo.GetManifest(mid2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Files["plugin.cfg"]; !ok {
		t.Errorf("expected unchanged plugin.cfg carried forward from parent manifest")
	}
	if _, ok := m2.Files["new.cfg"]; !ok {
		t.Errorf("expected new.cfg in incremental manifest")
	}

	// Error cases.
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "x", Type: "folder"}, stageDir, nil, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for nil repo")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "x", Type: "vm"}, stageDir, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for unsupported type vm")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "empty", Type: "folder"}, t.TempDir(), repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for folder stageDir with no data.tar*")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "missing", Type: "folder"}, filepath.Join(t.TempDir(), "does-not-exist"), repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for nonexistent stageDir")
	}
	if SupportsStagedChunking("vm") || SupportsStagedChunking("zfs") || !SupportsStagedChunking("folder") || !SupportsStagedChunking("container") || !SupportsStagedChunking("plugin") {
		t.Errorf("SupportsStagedChunking returned unexpected results")
	}
	if cleanStagedTarRel("../escape") != "" || cleanStagedTarRel("./a/b") != "a/b" || cleanStagedTarRel(".") != "" {
		t.Errorf("cleanStagedTarRel returned unexpected results")
	}
}

func TestChunkStagedItemSQLiteSnapshotAndCarryForward(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	// Folder with a subdirectory + SQLite database marked sqlite_snapshot in .listing.json.
	srcDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "app.db"), []byte("SQLite format 3\x00data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "plain.txt"), []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageDir := t.TempDir()
	if err := tarDirectory(ctx, srcDir, filepath.Join(stageDir, "data.tar"), nil, "none"); err != nil {
		t.Fatal(err)
	}
	// Listing sidecar marks sub/app.db as a verified SQLite Online Backup snapshot even with parent == nil!
	listingBytes, _ := json.Marshal(TarIndex{
		Version: 1,
		Files: []TarIndexEntry{
			{Path: ".", IsDir: true},
			{Path: "./sub/app.db", SQLiteSnapshot: true},
			{Path: "plain.txt"},
		},
	})
	if err := os.WriteFile(filepath.Join(stageDir, "data.tar"+ListingSuffix), listingBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var progressEvents int
	prog := func(string, int, string) { progressEvents++ }
	mid, err := ChunkStagedItem(ctx, BackupItem{Name: "db-folder", Type: "folder"}, stageDir, repo, nil, StagedChunkOptions{}, prog)
	if err != nil {
		t.Fatalf("ChunkStagedItem folder with sqlite snapshot: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(mid)
	if err != nil {
		t.Fatal(err)
	}
	if progressEvents == 0 {
		t.Errorf("expected progress callbacks to fire")
	}
	if !m.Files["sub"].IsDir {
		t.Errorf("expected sub directory entry in manifest, got %+v", m.Files["sub"])
	}
	if !m.Files["sub/app.db"].SQLiteSnapshot {
		t.Errorf("expected SQLiteSnapshot=true on sub/app.db even when parent==nil")
	}
	if m.Files["plain.txt"].SQLiteSnapshot {
		t.Errorf("expected SQLiteSnapshot=false on plain.txt")
	}

	// Incremental container carry-forward: unchanged template, skipped unchanged dir volume,
	// skipped unchanged file mount, and incremental dir volume with sub-manifest parent.
	stage1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage1, "config.json"), []byte(`{"Name":"/c1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage1, containerTemplateFile), []byte(`<Container>v1</Container>`), 0o600); err != nil {
		t.Fatal(err)
	}
	vol1Src := t.TempDir()
	if err := os.WriteFile(filepath.Join(vol1Src, "keep.txt"), []byte("keep-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	vol1Arch := volumeArchiveBase("/data1") + ".tar"
	if err := tarDirectory(ctx, vol1Src, filepath.Join(stage1, vol1Arch), nil, "none"); err != nil {
		t.Fatal(err)
	}
	vol2Src := t.TempDir()
	if err := os.WriteFile(filepath.Join(vol2Src, "unchanged.txt"), []byte("stay"), 0o600); err != nil {
		t.Fatal(err)
	}
	vol2Arch := volumeArchiveBase("/data2") + ".tar"
	if err := tarDirectory(ctx, vol2Src, filepath.Join(stage1, vol2Arch), nil, "none"); err != nil {
		t.Fatal(err)
	}
	fMount := filepath.Join(t.TempDir(), "one.conf")
	if err := os.WriteFile(fMount, []byte("k=v"), 0o600); err != nil {
		t.Fatal(err)
	}
	fArch := volumeArchiveBase("/one.conf") + ".tar"
	if err := tarFile(ctx, fMount, filepath.Join(stage1, fArch), "none"); err != nil {
		t.Fatal(err)
	}
	vols1, _ := json.Marshal([]volumeManifestEntry{
		{Source: "/data1", Destination: "/data1", BackedUp: true, Archive: vol1Arch},
		{Source: "/data2", Destination: "/data2", BackedUp: true, Archive: vol2Arch},
		{Source: "/one.conf", Destination: "/one.conf", BackedUp: true, IsFile: true, Archive: fArch},
	})
	if err := os.WriteFile(filepath.Join(stage1, "volumes.json"), vols1, 0o600); err != nil {
		t.Fatal(err)
	}
	cMid1, err := ChunkStagedItem(ctx, BackupItem{Name: "c1", Type: "container"}, stage1, repo, nil, StagedChunkOptions{}, prog)
	if err != nil {
		t.Fatalf("container full chunk: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	cParent, err := repo.GetManifest(cMid1)
	if err != nil {
		t.Fatal(err)
	}

	// Stage 2: no template.xml (carry forward), /data1 incremental (only delta.txt + listing with keep.txt),
	// /data2 skipped unchanged (carry forward dir pointer), /one.conf skipped unchanged (carry forward file mount).
	stage2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage2, "config.json"), []byte(`{"Name":"/c1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	vol1IncSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(vol1IncSrc, "delta.txt"), []byte("new-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tarDirectory(ctx, vol1IncSrc, filepath.Join(stage2, vol1Arch), nil, "none"); err != nil {
		t.Fatal(err)
	}
	vol1Listing, _ := json.Marshal(TarIndex{
		Version: 1,
		Files:   []TarIndexEntry{{Path: "."}, {Path: "keep.txt"}, {Path: "delta.txt"}},
	})
	if err := os.WriteFile(filepath.Join(stage2, vol1Arch+ListingSuffix), vol1Listing, 0o600); err != nil {
		t.Fatal(err)
	}
	vols2, _ := json.Marshal([]volumeManifestEntry{
		{Source: "/data1", Destination: "/data1", BackedUp: true, Archive: vol1Arch},
		{Source: "/data2", Destination: "/data2", BackedUp: false, SkipReason: SkipReasonUnchanged},
		{Source: "/one.conf", Destination: "/one.conf", BackedUp: false, IsFile: true, SkipReason: SkipReasonUnchanged},
	})
	if err := os.WriteFile(filepath.Join(stage2, "volumes.json"), vols2, 0o600); err != nil {
		t.Fatal(err)
	}
	cMid2, err := ChunkStagedItem(ctx, BackupItem{Name: "c1", Type: "container"}, stage2, repo, &cParent, StagedChunkOptions{Incremental: true}, prog)
	if err != nil {
		t.Fatalf("container incremental chunk: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	cM2, err := repo.GetManifest(cMid2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cM2.Files[ContainerTemplateKey]; !ok {
		t.Errorf("expected unchanged template carried forward from parent")
	}
	if got := cM2.Files[containerVolPrefix+"/data2"]; len(got.Chunks) == 0 || got.Chunks[0] != cParent.Files[containerVolPrefix+"/data2"].Chunks[0] {
		t.Errorf("expected unchanged /data2 volume pointer carried forward")
	}
	if got := cM2.Files[containerVolFilePrefix+"/one.conf"]; len(got.Chunks) == 0 || got.Chunks[0] != cParent.Files[containerVolFilePrefix+"/one.conf"].Chunks[0] {
		t.Errorf("expected unchanged /one.conf file mount carried forward")
	}
	subData1, err := repo.GetManifest(cM2.Files[containerVolPrefix+"/data1"].Chunks[0])
	if err != nil {
		t.Fatalf("GetManifest(/data1): %v", err)
	}
	if _, ok := subData1.Files["keep.txt"]; !ok {
		t.Errorf("expected keep.txt carried forward into /data1 sub-manifest")
	}
	if _, ok := subData1.Files["delta.txt"]; !ok {
		t.Errorf("expected delta.txt in /data1 sub-manifest")
	}
}

func TestChunkStagedItemErrorBranchesAndCancellation(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	// 1. Plugin invalid name (path traversal).
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "../evil", Type: "plugin", Settings: map[string]any{"id": "../evil"}}, t.TempDir(), repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for invalid plugin name")
	}
	// 2. Plugin corrupt config.tar + .plg is a directory (read error).
	plugBadTar := t.TempDir()
	_ = os.WriteFile(filepath.Join(plugBadTar, "config.tar"), []byte("not-a-valid-tar-archive-at-all"), 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1", Type: "plugin"}, plugBadTar, repo, nil, StagedChunkOptions{}, func(string, int, string) {}); err == nil {
		t.Errorf("expected error for corrupt plugin config.tar")
	}
	plugBadPlg := t.TempDir()
	_ = os.MkdirAll(filepath.Join(plugBadPlg, "p1.plg"), 0o750)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1", Type: "plugin"}, plugBadPlg, repo, nil, StagedChunkOptions{}, func(string, int, string) {}); err == nil {
		t.Errorf("expected error when .plg is a directory")
	}
	// Plugin with progress callback and no config.tar.
	plugOnly := t.TempDir()
	_ = os.WriteFile(filepath.Join(plugOnly, "p1.plg"), []byte("<PLUGIN/>"), 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1", Type: "plugin"}, plugOnly, repo, nil, StagedChunkOptions{}, func(string, int, string) {}); err != nil {
		t.Errorf("plugin with only .plg failed: %v", err)
	}

	// 3. Container missing config.json.
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, t.TempDir(), repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for missing config.json")
	}
	// 4. Container image_meta.json read error (directory instead of file — Fix 6).
	badMeta := t.TempDir()
	_ = os.WriteFile(filepath.Join(badMeta, "config.json"), []byte(`{}`), 0o600)
	_ = os.MkdirAll(filepath.Join(badMeta, "image_meta.json"), 0o750)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badMeta, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error when image_meta.json is unreadable directory")
	}
	// 5. Container template.xml read error (directory).
	badTmpl := t.TempDir()
	_ = os.WriteFile(filepath.Join(badTmpl, "config.json"), []byte(`{}`), 0o600)
	_ = os.MkdirAll(filepath.Join(badTmpl, containerTemplateFile), 0o750)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badTmpl, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error when template.xml is directory")
	}
	// 6. Container database dump meta read error (directory).
	badDumpMeta := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDumpMeta, "config.json"), []byte(`{}`), 0o600)
	_ = os.WriteFile(filepath.Join(badDumpMeta, DatabaseDumpFile), []byte("SELECT 1;"), 0o600)
	_ = os.MkdirAll(filepath.Join(badDumpMeta, DatabaseDumpMetaFile), 0o750)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badDumpMeta, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error when database.meta.json is directory")
	}
	// 7. Container database dump bad gzip stream.
	badDump := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDump, "config.json"), []byte(`{}`), 0o600)
	_ = os.WriteFile(filepath.Join(badDump, DatabaseDumpFile+".gz"), []byte{0x1f, 0x8b, 0x08, 0x00, 0xff}, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badDump, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for corrupt gzip database dump")
	}
	// 8. Container invalid volumes.json & directory volumes.json.
	badVolJSON := t.TempDir()
	_ = os.WriteFile(filepath.Join(badVolJSON, "config.json"), []byte(`{}`), 0o600)
	_ = os.WriteFile(filepath.Join(badVolJSON, "volumes.json"), []byte("{not-json"), 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badVolJSON, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for invalid volumes.json")
	}
	badVolDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badVolDir, "config.json"), []byte(`{}`), 0o600)
	_ = os.MkdirAll(filepath.Join(badVolDir, "volumes.json"), 0o750)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, badVolDir, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error when volumes.json is directory")
	}
	// 9. Unsafe volume archive name.
	unsafeVol := t.TempDir()
	_ = os.WriteFile(filepath.Join(unsafeVol, "config.json"), []byte(`{}`), 0o600)
	unsafeBytes, _ := json.Marshal([]volumeManifestEntry{{Destination: "/cfg", BackedUp: true, Archive: "../escape.tar"}})
	_ = os.WriteFile(filepath.Join(unsafeVol, "volumes.json"), unsafeBytes, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, unsafeVol, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for unsafe volume archive name")
	}
	// 10. Missing volume archive & missing single-file archive & empty single-file tar.
	missingVol := t.TempDir()
	_ = os.WriteFile(filepath.Join(missingVol, "config.json"), []byte(`{}`), 0o600)
	missVolBytes, _ := json.Marshal([]volumeManifestEntry{{Destination: "/cfg", BackedUp: true, Archive: volumeArchiveBase("/cfg") + ".tar"}})
	_ = os.WriteFile(filepath.Join(missingVol, "volumes.json"), missVolBytes, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, missingVol, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for missing volume archive")
	}
	missingFileVol := t.TempDir()
	_ = os.WriteFile(filepath.Join(missingFileVol, "config.json"), []byte(`{}`), 0o600)
	missFileBytes, _ := json.Marshal([]volumeManifestEntry{{Destination: "/f", BackedUp: true, IsFile: true, Archive: volumeArchiveBase("/f") + ".tar"}})
	_ = os.WriteFile(filepath.Join(missingFileVol, "volumes.json"), missFileBytes, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, missingFileVol, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for missing single-file archive")
	}
	emptyFileVol := t.TempDir()
	_ = os.WriteFile(filepath.Join(emptyFileVol, "config.json"), []byte(`{}`), 0o600)
	emptyDir := t.TempDir()
	emptyTarName := volumeArchiveBase("/f") + ".tar"
	_ = tarDirectory(ctx, emptyDir, filepath.Join(emptyFileVol, emptyTarName), nil, "none")
	emptyFileBytes, _ := json.Marshal([]volumeManifestEntry{{Destination: "/f", BackedUp: true, IsFile: true, Archive: emptyTarName}})
	_ = os.WriteFile(filepath.Join(emptyFileVol, "volumes.json"), emptyFileBytes, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, emptyFileVol, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected error for single-file archive containing no regular file")
	}

	// 11. Cancelled context in folder, container volume loop, and chunkSingleFileFromStagedTar (Fix 6).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	folderStage := t.TempDir()
	fSrc := t.TempDir()
	_ = os.WriteFile(filepath.Join(fSrc, "a.txt"), []byte("hello"), 0o600)
	_ = tarDirectory(ctx, fSrc, filepath.Join(folderStage, "data.tar"), nil, "none")
	if _, err := ChunkStagedItem(cancelCtx, BackupItem{Name: "f", Type: "folder"}, folderStage, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected context cancelled error for folder")
	}
	if _, err := ChunkStagedItem(cancelCtx, BackupItem{Name: "c", Type: "container"}, missingVol, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected context cancelled error in container volume loop")
	}
	root, err := os.OpenRoot(folderStage)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := chunkSingleFileFromStagedTar(cancelCtx, root, "data.tar", repo); err == nil {
		t.Errorf("expected context cancelled error in chunkSingleFileFromStagedTar")
	}
	if _, ok, rErr := readRootListing(root, "corrupt.listing.json"); ok || rErr != nil {
		t.Errorf("expected readRootListing (false, nil) for missing file, got (%v, %v)", ok, rErr)
	}
	_ = os.WriteFile(filepath.Join(folderStage, "corrupt.listing.json"), []byte("{bad"), 0o600)
	if _, ok, rErr := readRootListing(root, "corrupt.listing.json"); ok || rErr == nil {
		t.Errorf("expected readRootListing (false, err) for corrupt JSON, got (%v, %v)", ok, rErr)
	}

	// 12. Corrupt gzip/zstd stream hits DecompressingReader error paths in folder, single-file, and db dump.
	badGzipStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(badGzipStage, "data.tar.gz"), []byte{0x1f, 0x8b, 0x00, 0x00}, 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "badgz", Type: "folder"}, badGzipStage, repo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected decompressor error for corrupt data.tar.gz")
	}
	badGzipRoot, err := os.OpenRoot(badGzipStage)
	if err != nil {
		t.Fatal(err)
	}
	defer badGzipRoot.Close()
	if _, err := chunkSingleFileFromStagedTar(ctx, badGzipRoot, "data.tar.gz", repo); err == nil {
		t.Errorf("expected decompressor error in chunkSingleFileFromStagedTar")
	}
	if _, err := chunkDecompressedRootFile(ctx, badGzipRoot, "missing.sql", repo); err == nil {
		t.Errorf("expected open error in chunkDecompressedRootFile")
	}
	// Single-file tar containing a directory entry followed by a regular file (exercises hdr.Typeflag != tar.TypeReg skip).
	dirThenFileSrc := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dirThenFileSrc, "sub"), 0o750)
	_ = os.WriteFile(filepath.Join(dirThenFileSrc, "sub", "only.txt"), []byte("payload"), 0o600)
	_ = tarDirectory(ctx, dirThenFileSrc, filepath.Join(badGzipStage, "mixed.tar"), nil, "none")
	if entry, err := chunkSingleFileFromStagedTar(ctx, badGzipRoot, "mixed.tar", repo); err != nil || entry.Size != 7 {
		t.Fatalf("chunkSingleFileFromStagedTar mixed = %+v, %v; want size 7", entry, err)
	}
	// Corrupt tar stream inside chunkSingleFileFromStagedTar.
	_ = os.WriteFile(filepath.Join(badGzipStage, "corrupt.tar"), []byte("definitely-not-a-tar-header"), 0o600)
	if _, err := chunkSingleFileFromStagedTar(ctx, badGzipRoot, "corrupt.tar", repo); err == nil {
		t.Errorf("expected tar read error in chunkSingleFileFromStagedTar")
	}

	// 13. Failing storage adapter + pre-filled pack buffer triggers Put/PutManifest error branches.
	failDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = failDB.Close() })
	failDir := t.TempDir()
	failDestID, err := failDB.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-fail", Type: "local", Config: `{"path":"` + failDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	baseAdapter, err := storage.NewAdapter("local", `{"path":"`+failDir+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.CloseAdapter(baseAdapter) })
	fa := &toggleFailWriteAdapter{Adapter: baseAdapter}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 2)
	}
	failRepo, err := dedup.InitRepo(failDB, fa, failDestID, key)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}

	// Pre-fill pack buffer right below PackTargetSize so the next non-dedup Put
	// (even a 1-byte chunk, which encrypts to 18 bytes) triggers a pack flush
	// through fa.Write and returns os.ErrPermission.
	filler := make([]byte, dedup.PackTargetSize-24)
	var fillSeq byte
	primeNextPutFail := func() {
		fa.failWrite = false
		_ = failRepo.Flush()
		fillSeq++
		filler[0] = fillSeq
		if _, pErr := failRepo.Put(filler); pErr != nil {
			t.Fatalf("prime filler Put: %v", pErr)
		}
		fa.failWrite = true
	}

	// Folder: chunk already exists in failRepo? No, folderStage has fresh content -> chunk Put fails.
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "f-chunk", Type: "folder"}, folderStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected folder chunk Put error on failing adapter")
	}
	// Put folder content once with writes allowed, then re-run with primeNextPutFail so PutManifest fails!
	fa.failWrite = false
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "f-seed", Type: "folder"}, folderStage, failRepo, nil, StagedChunkOptions{}, nil); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := failRepo.Flush(); err != nil {
		t.Fatalf("flush seed: %v", err)
	}
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "f-manifest-fail", Type: "folder"}, folderStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected folder PutManifest error on failing adapter")
	}

	// Plugin: .plg Put fails, then seed .plg and fail PutManifest.
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1", Type: "plugin"}, plugOnly, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected plugin .plg Put error on failing adapter")
	}
	fa.failWrite = false
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1", Type: "plugin"}, plugOnly, failRepo, nil, StagedChunkOptions{}, nil); err != nil {
		t.Fatalf("seed plugin: %v", err)
	}
	_ = failRepo.Flush()
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "p1-manifest-fail", Type: "plugin"}, plugOnly, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected plugin PutManifest error on failing adapter")
	}

	// Container: inspect Put fails, image_meta Put fails, volume PutManifest fails, top-level PutManifest fails.
	contStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(contStage, "config.json"), []byte(`{"id":"unique-c-inspect-12345678901234567890"}`), 0o600)
	_ = os.WriteFile(filepath.Join(contStage, "image_meta.json"), []byte(`{"img":"unique-img-meta-12345678901234567890"}`), 0o600)
	volArch := volumeArchiveBase("/v") + ".tar"
	_ = tarDirectory(ctx, fSrc, filepath.Join(contStage, volArch), nil, "none")
	volJSON, _ := json.Marshal([]volumeManifestEntry{{Source: "/v", Destination: "/v", BackedUp: true, Archive: volArch}})
	_ = os.WriteFile(filepath.Join(contStage, "volumes.json"), volJSON, 0o600)

	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c-insp", Type: "container"}, contStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected container inspect Put error")
	}
	// Seed config.json so image_meta is the first new Put!
	fa.failWrite = false
	_, _ = failRepo.Put([]byte(`{"id":"unique-c-inspect-12345678901234567890"}`))
	_ = failRepo.Flush()
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c-meta", Type: "container"}, contStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected container image_meta Put error")
	}
	// Seed image_meta so volume PutManifest is the first new Put!
	fa.failWrite = false
	_, _ = failRepo.Put([]byte(`{"img":"unique-img-meta-12345678901234567890"}`))
	_ = failRepo.Flush()
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c-vol-mf", Type: "container"}, contStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected container volume PutManifest error")
	}
	// Seed full container so top-level PutManifest (with new item name) fails!
	fa.failWrite = false
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c-seed", Type: "container"}, contStage, failRepo, nil, StagedChunkOptions{}, nil); err != nil {
		t.Fatalf("seed container: %v", err)
	}
	_ = failRepo.Flush()
	primeNextPutFail()
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c-top-manifest-fail-unique-name-12345", Type: "container"}, contStage, failRepo, nil, StagedChunkOptions{}, nil); err == nil {
		t.Errorf("expected container top-level PutManifest error")
	}

	// Single-file tar & decompressed file & small file Put errors (each uses distinct content).
	_ = os.WriteFile(filepath.Join(badGzipStage, "uniq-decomp.txt"), []byte("unique-decompressed-file-payload-1111111111111111111111"), 0o600)
	_ = os.WriteFile(filepath.Join(badGzipStage, "uniq-small.txt"), []byte("unique-small-file-payload-22222222222222222222222222222"), 0o600)
	uniqDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(uniqDir, "u.txt"), []byte("unique-single-tar-payload-33333333333333333333333333333"), 0o600)
	_ = tarDirectory(ctx, uniqDir, filepath.Join(badGzipStage, "uniq.tar"), nil, "none")
	primeNextPutFail()
	if _, err := chunkSingleFileFromStagedTar(ctx, badGzipRoot, "uniq.tar", failRepo); err == nil {
		t.Errorf("expected single-file chunk Put error")
	}
	primeNextPutFail()
	if _, err := chunkDecompressedRootFile(ctx, badGzipRoot, "uniq-decomp.txt", failRepo); err == nil {
		t.Errorf("expected decompressed chunk Put error")
	}
	primeNextPutFail()
	if _, _, err := chunkRootSmallFile(badGzipRoot, "uniq-small.txt", failRepo); err == nil {
		t.Errorf("expected small-file Put error")
	}
}

type toggleFailWriteAdapter struct {
	storage.Adapter
	failWrite bool
}

func (a *toggleFailWriteAdapter) Write(path string, r io.Reader) error {
	if a.failWrite {
		return os.ErrPermission
	}
	return a.Adapter.Write(path, r)
}

// TestChunkStagedContainerDatabaseDumpEngines verifies Greptile Issue 1:
// PostgreSQL/MySQL (database.sql), MongoDB (database.archive), Redis/Valkey
// (database.rdb), and standalone SQLite metadata (database.meta.json) are all
// preserved identically to direct BackupChunked, including compression,
// companion metadata, and replay markers.
func TestChunkStagedContainerDatabaseDumpEngines(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	writeCompressed := func(t *testing.T, path, codec string, payload []byte) {
		t.Helper()
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		cw, closeComp, err := compressedWriter(f, codec)
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err := cw.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := closeComp(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name       string
		dumpFile   string
		codec      string
		payload    []byte
		meta       DatabaseDumpMeta
		withReplay bool
		expectDump bool
	}{
		{
			name:       "postgres-sql",
			dumpFile:   DatabaseDumpFile + ".gz",
			codec:      "gzip",
			payload:    []byte("CREATE TABLE t(id int); INSERT INTO t VALUES (1);\n"),
			meta:       DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: 48, Validated: true},
			withReplay: true,
			expectDump: true,
		},
		{
			name:       "mongodb-archive",
			dumpFile:   MongoDumpFile + ".zst",
			codec:      "zstd",
			payload:    []byte("MONGO-ARCHIVE-BSON-PAYLOAD-12345"),
			meta:       DatabaseDumpMeta{Kind: DatabaseMongoDB, UncompressedBytes: 32, Validated: true, Oplog: true},
			withReplay: true,
			expectDump: true,
		},
		{
			name:       "redis-rdb",
			dumpFile:   RedisDumpFile + ".gz",
			codec:      "gzip",
			payload:    []byte("REDIS0011\xff\x01\x02\x03\x04\x05\x06\x07\x08"),
			meta:       DatabaseDumpMeta{Kind: DatabaseRedis, UncompressedBytes: 18, Validated: true},
			withReplay: true,
			expectDump: true,
		},
		{
			name:       "valkey-rdb-plain",
			dumpFile:   RedisDumpFile,
			codec:      "none",
			payload:    []byte("REDIS0012VALKEY-RDB"),
			meta:       DatabaseDumpMeta{Kind: DatabaseValkey, UncompressedBytes: 19, Validated: true},
			withReplay: false,
			expectDump: true,
		},
		{
			name:       "sqlite-meta-only",
			meta:       DatabaseDumpMeta{Kind: DatabaseSQLite, UncompressedBytes: 4096, Validated: true},
			withReplay: false,
			expectDump: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stageDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stageDir, "config.json"), []byte(`{"Name":"/`+tc.name+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.dumpFile != "" {
				writeCompressed(t, filepath.Join(stageDir, tc.dumpFile), tc.codec, tc.payload)
			}
			if err := WriteDatabaseDumpMeta(stageDir, tc.meta); err != nil {
				t.Fatal(err)
			}
			if tc.withReplay {
				if err := os.WriteFile(filepath.Join(stageDir, DatabaseReplayMarker), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			mid, err := ChunkStagedItem(ctx, BackupItem{Name: tc.name, Type: "container"}, stageDir, repo, nil, StagedChunkOptions{}, nil)
			if err != nil {
				t.Fatalf("ChunkStagedItem(%s): %v", tc.name, err)
			}
			if err := repo.Flush(); err != nil {
				t.Fatal(err)
			}
			m, err := repo.GetManifest(mid)
			if err != nil {
				t.Fatal(err)
			}

			dumpEntry, hasDump := m.Files[ContainerDBDumpKey]
			if hasDump != tc.expectDump {
				t.Fatalf("hasDump = %v, want %v", hasDump, tc.expectDump)
			}
			if tc.expectDump {
				var got bytes.Buffer
				for _, cid := range dumpEntry.Chunks {
					chunk, gErr := repo.Get(cid)
					if gErr != nil {
						t.Fatalf("repo.Get dump chunk: %v", gErr)
					}
					got.Write(chunk)
				}
				if !bytes.Equal(got.Bytes(), tc.payload) {
					t.Fatalf("decompressed dump payload = %q, want %q", got.Bytes(), tc.payload)
				}
			}

			gotMeta, ok, err := DatabaseDumpMetaFromManifest(repo, m)
			if err != nil || !ok || gotMeta != tc.meta {
				t.Fatalf("DatabaseDumpMetaFromManifest = %+v, ok=%v, err=%v; want %+v", gotMeta, ok, err, tc.meta)
			}

			_, hasReplay := m.Files[ContainerDBReplayKey]
			if hasReplay != tc.withReplay {
				t.Fatalf("hasReplay = %v, want %v", hasReplay, tc.withReplay)
			}
		})
	}
}

// TestChunkStagedIncrementalRequiresListing verifies Greptile Issue 3:
// incremental conversion MUST fail explicitly when .listing.json is missing or
// unreadable instead of silently dropping unchanged files.
func TestChunkStagedIncrementalRequiresListing(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	// Seed a full folder parent manifest with two files.
	fullSrc := t.TempDir()
	_ = os.WriteFile(filepath.Join(fullSrc, "unchanged.txt"), []byte("keep-me"), 0o600)
	_ = os.WriteFile(filepath.Join(fullSrc, "changed.txt"), []byte("v1"), 0o600)
	fullStage := t.TempDir()
	if err := tarDirectory(ctx, fullSrc, filepath.Join(fullStage, "data.tar"), nil, "none"); err != nil {
		t.Fatal(err)
	}
	midFull, err := ChunkStagedItem(ctx, BackupItem{Name: "docs", Type: "folder"}, fullStage, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	parent, err := repo.GetManifest(midFull)
	if err != nil {
		t.Fatal(err)
	}

	// Incremental stage contains ONLY changed.txt and NO .listing.json!
	incSrc := t.TempDir()
	_ = os.WriteFile(filepath.Join(incSrc, "changed.txt"), []byte("v2"), 0o600)
	incStage := t.TempDir()
	if err := tarDirectory(ctx, incSrc, filepath.Join(incStage, "data.tar"), nil, "none"); err != nil {
		t.Fatal(err)
	}

	// 1. Missing .listing.json with StagedChunkOptions{Incremental: true} MUST fail.
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "docs", Type: "folder"}, incStage, repo, &parent, StagedChunkOptions{Incremental: true}, nil); err == nil || !strings.Contains(err.Error(), "missing required listing sidecar") {
		t.Fatalf("expected missing listing sidecar error, got %v", err)
	}
	// 2. Missing .listing.json detected via changed_since in Settings MUST fail.
	itemCS := BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"changed_since": "2026-12-01T00:00:00Z"}}
	if _, err := ChunkStagedItem(ctx, itemCS, incStage, repo, &parent, StagedChunkOptions{}, nil); err == nil || !strings.Contains(err.Error(), "missing required listing sidecar") {
		t.Fatalf("expected missing listing sidecar error via changed_since, got %v", err)
	}
	// 3. Incremental with nil parent MUST fail.
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "docs", Type: "folder"}, incStage, repo, nil, StagedChunkOptions{Incremental: true}, nil); err == nil || !strings.Contains(err.Error(), "requires a parent manifest") {
		t.Fatalf("expected nil parent error for incremental capture, got %v", err)
	}
	// 4. Corrupt .listing.json on incremental MUST fail.
	_ = os.WriteFile(filepath.Join(incStage, "data.tar"+ListingSuffix), []byte("{corrupt"), 0o600)
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "docs", Type: "folder"}, incStage, repo, &parent, StagedChunkOptions{Incremental: true}, nil); err == nil || !strings.Contains(err.Error(), "read incremental listing") {
		t.Fatalf("expected read incremental listing error for corrupt JSON, got %v", err)
	}
	// 5. Incremental container volume with missing parent sub-manifest in repo MUST fail.
	contStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(contStage, "config.json"), []byte(`{"Name":"/c"}`), 0o600)
	volArch := volumeArchiveBase("/data") + ".tar"
	_ = tarDirectory(ctx, incSrc, filepath.Join(contStage, volArch), nil, "none")
	volListing, _ := json.Marshal(TarIndex{Version: 1, Files: []TarIndexEntry{{Path: "changed.txt"}}})
	_ = os.WriteFile(filepath.Join(contStage, volArch+ListingSuffix), volListing, 0o600)
	volsBytes, _ := json.Marshal([]volumeManifestEntry{{Source: "/data", Destination: "/data", BackedUp: true, Archive: volArch, RootMode: 0o755}})
	_ = os.WriteFile(filepath.Join(contStage, "volumes.json"), volsBytes, 0o600)
	brokenParent := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    "c",
		Files: map[string]dedup.ManifestEntry{
			containerVolPrefix + "/data": {Chunks: []dedup.ID{{0xde, 0xad, 0xbe, 0xef}}},
		},
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "c", Type: "container"}, contStage, repo, &brokenParent, StagedChunkOptions{Incremental: true}, nil); err == nil || !strings.Contains(err.Error(), "load parent volume") {
		t.Fatalf("expected load parent volume error, got %v", err)
	}
}

// TestChunkStagedContainerImageMetaCarryForwardAndCapturedRootMeta verifies
// Greptile Issue 4 (carrying forward __image_meta on incremental captures when
// image_meta.json is omitted) and Issue 7 (using volumes.json RootMode/RootUID/
// RootGID instead of re-statting live vol.Source after containers restart).
func TestChunkStagedContainerImageMetaCarryForwardAndCapturedRootMeta(t *testing.T) {
	ctx := context.Background()
	repo, cleanup := openTestDedupRepoForStaged(t)
	defer cleanup()

	// Create a real host directory with mode 0700 to prove ChunkStagedItem uses
	// volumes.json's captured RootMode (0751) / RootUID (99) / RootGID (100)
	// rather than live os.Stat(vol.Source)!
	liveDir := t.TempDir()
	if err := os.Chmod(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nonexistentSource := filepath.Join(t.TempDir(), "removed-after-capture")

	volSrc := t.TempDir()
	_ = os.WriteFile(filepath.Join(volSrc, "app.conf"), []byte("k=v\n"), 0o600)

	volLiveArch := volumeArchiveBase(liveDir) + ".tar"
	volGoneArch := volumeArchiveBase(nonexistentSource) + ".tar"

	stage1 := t.TempDir()
	_ = os.WriteFile(filepath.Join(stage1, "config.json"), []byte(`{"Name":"/web"}`), 0o600)
	origImageMeta := []byte(`{"image_tag":"nginx:1.27","repo_digests":["nginx@sha256:abcdef0123456789"]}`)
	_ = os.WriteFile(filepath.Join(stage1, "image_meta.json"), origImageMeta, 0o600)
	if err := tarDirectory(ctx, volSrc, filepath.Join(stage1, volLiveArch), nil, "none"); err != nil {
		t.Fatal(err)
	}
	if err := tarDirectory(ctx, volSrc, filepath.Join(stage1, volGoneArch), nil, "none"); err != nil {
		t.Fatal(err)
	}
	vols1, _ := json.Marshal([]volumeManifestEntry{
		{Source: liveDir, Destination: "/live", BackedUp: true, Archive: volLiveArch, RootMode: 0o751, RootUID: 99, RootGID: 100},
		{Source: nonexistentSource, Destination: "/gone", BackedUp: true, Archive: volGoneArch, RootMode: 0o775, RootUID: 1000, RootGID: 1000},
	})
	_ = os.WriteFile(filepath.Join(stage1, "volumes.json"), vols1, 0o600)

	mid1, err := ChunkStagedItem(ctx, BackupItem{Name: "web", Type: "container"}, stage1, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatalf("stage1 ChunkStagedItem: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m1, err := repo.GetManifest(mid1)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Issue 7: captured RootMode/RootUID/RootGID used for BOTH liveDir (0751 != live 0700) and nonexistentSource (0775)!
	liveEntry := m1.Files[containerVolPrefix+"/live"]
	if liveEntry.Mode != 0o751 || liveEntry.UID == nil || *liveEntry.UID != 99 || liveEntry.GID == nil || *liveEntry.GID != 100 {
		t.Fatalf("live vol entry = mode=%#o uid=%v gid=%v, want mode=0751 uid=99 gid=100", liveEntry.Mode, liveEntry.UID, liveEntry.GID)
	}
	goneEntry := m1.Files[containerVolPrefix+"/gone"]
	if goneEntry.Mode != 0o775 || goneEntry.UID == nil || *goneEntry.UID != 1000 || goneEntry.GID == nil || *goneEntry.GID != 1000 {
		t.Fatalf("gone vol entry = mode=%#o uid=%v gid=%v, want mode=0775 uid=1000 gid=1000", goneEntry.Mode, goneEntry.UID, goneEntry.GID)
	}

	// Stage 2 (incremental): omit image_meta.json just like classic incremental capture does.
	stage2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(stage2, "config.json"), []byte(`{"Name":"/web"}`), 0o600)
	_ = os.WriteFile(filepath.Join(stage2, "volumes.json"), []byte(`[{"source":"`+liveDir+`","destination":"/live","backed_up":false,"skip_reason":"unchanged"}]`), 0o600)

	mid2, err := ChunkStagedItem(ctx, BackupItem{Name: "web", Type: "container"}, stage2, repo, &m1, StagedChunkOptions{Incremental: true}, nil)
	if err != nil {
		t.Fatalf("stage2 incremental ChunkStagedItem: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m2, err := repo.GetManifest(mid2)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Issue 4: __image_meta carried forward from m1 with identical chunk ID and payload!
	metaEntry, ok := m2.Files[ContainerImageMetaKey]
	if !ok || len(metaEntry.Chunks) != 1 || metaEntry.Chunks[0] != m1.Files[ContainerImageMetaKey].Chunks[0] {
		t.Fatalf("expected %s carried forward from parent, got %+v vs parent %+v", ContainerImageMetaKey, metaEntry, m1.Files[ContainerImageMetaKey])
	}
	gotMetaBytes, err := repo.Get(metaEntry.Chunks[0])
	if err != nil || !bytes.Equal(gotMetaBytes, origImageMeta) {
		t.Fatalf("carried-forward image_meta payload = %q, %v; want %q", gotMetaBytes, err, origImageMeta)
	}
}
