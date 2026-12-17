package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

	mid1, err := ChunkStagedItem(ctx, item, stage1, repo, nil, nil)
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
	mid2, err := ChunkStagedItem(ctx, item, stage2, repo, &parent, nil)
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
	mid, err := ChunkStagedItem(ctx, item, stageDir, repo, nil, nil)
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
	mid, err := ChunkStagedItem(ctx, BackupItem{Name: "myplug", Type: "plugin"}, stageDir, repo, nil, nil)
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
	mid2, err := ChunkStagedItem(ctx, BackupItem{Name: "myplug", Type: "plugin"}, incStage, repo, &m, nil)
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
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "x", Type: "folder"}, stageDir, nil, nil, nil); err == nil {
		t.Errorf("expected error for nil repo")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "x", Type: "vm"}, stageDir, repo, nil, nil); err == nil {
		t.Errorf("expected error for unsupported type vm")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "empty", Type: "folder"}, t.TempDir(), repo, nil, nil); err == nil {
		t.Errorf("expected error for folder stageDir with no data.tar*")
	}
	if _, err := ChunkStagedItem(ctx, BackupItem{Name: "missing", Type: "folder"}, filepath.Join(t.TempDir(), "does-not-exist"), repo, nil, nil); err == nil {
		t.Errorf("expected error for nonexistent stageDir")
	}
	if SupportsStagedChunking("vm") || SupportsStagedChunking("zfs") || !SupportsStagedChunking("folder") || !SupportsStagedChunking("container") || !SupportsStagedChunking("plugin") {
		t.Errorf("SupportsStagedChunking returned unexpected results")
	}
	if cleanStagedTarRel("../escape") != "" || cleanStagedTarRel("./a/b") != "a/b" || cleanStagedTarRel(".") != "" {
		t.Errorf("cleanStagedTarRel returned unexpected results")
	}
}
