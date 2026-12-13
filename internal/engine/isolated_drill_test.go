package engine

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

func writeSimpleVolumeTarGz(t *testing.T, tarPath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestContainerRestore_IsolatedDrillDoesNotTouchDocker(t *testing.T) {
	// A nil Docker client guarantees any ImageLoad, ContainerStop,
	// ContainerRemove, ContainerCreate, or ContainerStart call would panic.
	h := &ContainerHandler{cli: nil}

	tmp := t.TempDir()
	sourceDir := filepath.Join(tmp, "staged")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "image.tar"), []byte("not-loaded"), 0o644); err != nil {
		t.Fatal(err)
	}

	volTar := filepath.Join(sourceDir, "volume_0.tar.gz")
	writeSimpleVolumeTarGz(t, volTar, map[string]string{
		"config.ini": "port=8080\n",
	})

	inspectJSON := `{
		"Id": "prod-cid-123",
		"Name": "/plex",
		"Config": {"Image": "lscr.io/linuxserver/plex:latest"},
		"HostConfig": {"Binds": ["/mnt/user/appdata/plex:/config"]},
		"Mounts": [{"Type": "bind", "Source": "/mnt/user/appdata/plex", "Destination": "/config"}]
	}`
	if err := os.WriteFile(filepath.Join(sourceDir, "config.json"), []byte(inspectJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	drillDest := filepath.Join(tmp, "isolated-drill")
	ctx := WithIsolatedDrill(WithRestoreTrust(context.Background(), RestoreTrust{ArtifactTrusted: true}))

	// Empty destination must be refused for an isolated drill.
	emptyItem := BackupItem{Name: "plex", Type: "container", Settings: map[string]any{}}
	if err := h.Restore(ctx, emptyItem, sourceDir, func(string, int, string) {}); err == nil {
		t.Fatal("expected error when isolated drill has empty restore_destination")
	}

	item := BackupItem{
		Name: "plex",
		Type: "container",
		Settings: map[string]any{
			"restore_destination": drillDest,
		},
	}
	if err := h.Restore(ctx, item, sourceDir, func(string, int, string) {}); err != nil {
		t.Fatalf("Restore (isolated drill): %v", err)
	}

	got, err := os.ReadFile(filepath.Join(drillDest, "plex", "config.ini"))
	if err != nil {
		t.Fatalf("expected extracted drill volume file: %v", err)
	}
	if string(got) != "port=8080\n" {
		t.Fatalf("unexpected drill volume content: %q", string(got))
	}
}

type stubDrillRepo struct {
	blobs     map[dedup.ID][]byte
	manifests map[dedup.ID]dedup.Manifest
}

func (r *stubDrillRepo) Get(id dedup.ID) ([]byte, error) {
	b, ok := r.blobs[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (r *stubDrillRepo) GetManifest(id dedup.ID) (dedup.Manifest, error) {
	m, ok := r.manifests[id]
	if !ok {
		return dedup.Manifest{}, os.ErrNotExist
	}
	return m, nil
}

func TestContainerRestorePreparedChunked_IsolatedDrillDoesNotTouchDocker(t *testing.T) {
	// A nil Docker client proves chunked isolated drills never call Docker APIs.
	h := &ContainerHandler{cli: nil}
	tmp := t.TempDir()

	fileChunk := dedup.ID(sha256.Sum256([]byte("chunked-data=ok\n")))
	volManifestID := dedup.ID(sha256.Sum256([]byte("vol-manifest")))
	inspect := map[string]any{
		"Id":   "prod-cid-456",
		"Name": "/plex",
		"Config": map[string]any{
			"Image": "lscr.io/linuxserver/plex:latest",
		},
		"HostConfig": map[string]any{
			"Binds": []string{"/mnt/user/appdata/plex:/config"},
		},
		"Mounts": []map[string]any{
			{"Type": "bind", "Source": "/mnt/user/appdata/plex", "Destination": "/config"},
		},
	}
	inspectBytes, _ := json.Marshal(inspect)
	inspectChunk := dedup.ID(sha256.Sum256(inspectBytes))
	topID := dedup.ID(sha256.Sum256([]byte("top-manifest")))

	repo := &stubDrillRepo{
		blobs: map[dedup.ID][]byte{
			fileChunk:    []byte("chunked-data=ok\n"),
			inspectChunk: inspectBytes,
		},
		manifests: map[dedup.ID]dedup.Manifest{
			volManifestID: {
				Version: dedup.ManifestVersion,
				Item:    "plex",
				Files: map[string]dedup.ManifestEntry{
					"app.conf": {
						Mode:   0o644,
						Size:   int64(len("chunked-data=ok\n")),
						Chunks: []dedup.ID{fileChunk},
					},
				},
			},
			topID: {
				Version: dedup.ManifestVersion,
				Item:    "plex",
				Files: map[string]dedup.ManifestEntry{
					containerInspectKey: {
						Size:   int64(len(inspectBytes)),
						Chunks: []dedup.ID{inspectChunk},
					},
					containerVolPrefix + "/config": {
						Size:   0,
						Chunks: []dedup.ID{volManifestID},
					},
				},
			},
		},
	}

	drillDest := filepath.Join(tmp, "chunked-drill")
	ctx := WithIsolatedDrill(WithRestoreTrust(context.Background(), RestoreTrust{ArtifactTrusted: true}))
	item := BackupItem{Name: "plex", Type: "container"}

	if err := h.RestorePreparedChunked(ctx, item, repo, topID, "", nil); err == nil {
		t.Fatal("expected error when chunked isolated drill has empty destPath")
	}

	if err := h.RestorePreparedChunked(ctx, item, repo, topID, drillDest, nil); err != nil {
		t.Fatalf("RestorePreparedChunked (isolated drill): %v", err)
	}

	got, err := os.ReadFile(filepath.Join(drillDest, "plex", "app.conf"))
	if err != nil {
		t.Fatalf("expected extracted chunked drill file: %v", err)
	}
	if string(got) != "chunked-data=ok\n" {
		t.Fatalf("unexpected chunked drill file content: %q", string(got))
	}
}

func TestContainerRestore_IsolatedDrillPreservesDatabaseDumpClassicAndChunked(t *testing.T) {
	// A nil Docker client guarantees Docker APIs are never touched.
	h := &ContainerHandler{cli: nil}
	tmp := t.TempDir()

	// 1. Classic isolated drill with database.sql
	sourceDir := filepath.Join(tmp, "classic-staged")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "image.tar"), []byte("not-loaded"), 0o644); err != nil {
		t.Fatal(err)
	}
	volTar := filepath.Join(sourceDir, "volume_0.tar.gz")
	writeSimpleVolumeTarGz(t, volTar, map[string]string{
		"pg.conf": "listen_addresses='*'\n",
	})
	classicDumpContent := "-- PostgreSQL database dump\nCREATE TABLE items (id INT);\n"
	if err := os.WriteFile(filepath.Join(sourceDir, DatabaseDumpFile), []byte(classicDumpContent), 0o600); err != nil {
		t.Fatal(err)
	}
	inspectJSON := `{
		"Id": "prod-db-123",
		"Name": "/postgres",
		"Config": {"Image": "postgres:16"},
		"HostConfig": {"Binds": ["/mnt/user/appdata/postgres:/var/lib/postgresql/data"]},
		"Mounts": [{"Type": "bind", "Source": "/mnt/user/appdata/postgres", "Destination": "/var/lib/postgresql/data"}]
	}`
	if err := os.WriteFile(filepath.Join(sourceDir, "config.json"), []byte(inspectJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	classicDest := filepath.Join(tmp, "classic-drill-dest")
	ctx := WithIsolatedDrill(WithRestoreTrust(context.Background(), RestoreTrust{ArtifactTrusted: true}))
	classicItem := BackupItem{
		Name:     "postgres",
		Type:     "container",
		Settings: map[string]any{"restore_destination": classicDest},
	}
	if err := h.Restore(ctx, classicItem, sourceDir, func(string, int, string) {}); err != nil {
		t.Fatalf("classic Restore (isolated drill with db dump): %v", err)
	}
	gotClassicDump, err := os.ReadFile(filepath.Join(classicDest, "postgres-"+DatabaseDumpFile))
	if err != nil {
		t.Fatalf("expected preserved classic database dump: %v", err)
	}
	if string(gotClassicDump) != classicDumpContent {
		t.Fatalf("classic dump mismatch: got %q, want %q", string(gotClassicDump), classicDumpContent)
	}

	// 2. Chunked isolated drill with __dbdump__
	chunkedDumpContent := "-- MySQL dump\nCREATE TABLE users (id INT);\n"
	fileChunk := dedup.ID(sha256.Sum256([]byte("my.cnf\n")))
	dumpChunk := dedup.ID(sha256.Sum256([]byte(chunkedDumpContent)))
	volManifestID := dedup.ID(sha256.Sum256([]byte("db-vol-manifest")))
	inspectMap := map[string]any{
		"Id":   "prod-mysql-456",
		"Name": "/mariadb",
		"Config": map[string]any{
			"Image": "mariadb:11",
		},
		"HostConfig": map[string]any{
			"Binds": []string{"/mnt/user/appdata/mariadb:/config"},
		},
		"Mounts": []map[string]any{
			{"Type": "bind", "Source": "/mnt/user/appdata/mariadb", "Destination": "/config"},
		},
	}
	inspectBytes, _ := json.Marshal(inspectMap)
	inspectChunk := dedup.ID(sha256.Sum256(inspectBytes))
	topID := dedup.ID(sha256.Sum256([]byte("db-top-manifest")))

	repo := &stubDrillRepo{
		blobs: map[dedup.ID][]byte{
			fileChunk:    []byte("my.cnf\n"),
			dumpChunk:    []byte(chunkedDumpContent),
			inspectChunk: inspectBytes,
		},
		manifests: map[dedup.ID]dedup.Manifest{
			volManifestID: {
				Version: dedup.ManifestVersion,
				Item:    "mariadb",
				Files: map[string]dedup.ManifestEntry{
					"my.cnf": {Mode: 0o644, Size: int64(len("my.cnf\n")), Chunks: []dedup.ID{fileChunk}},
				},
			},
			topID: {
				Version: dedup.ManifestVersion,
				Item:    "mariadb",
				Files: map[string]dedup.ManifestEntry{
					containerInspectKey: {
						Size:   int64(len(inspectBytes)),
						Chunks: []dedup.ID{inspectChunk},
					},
					containerVolPrefix + "/config": {
						Size:   0,
						Chunks: []dedup.ID{volManifestID},
					},
					ContainerDBDumpKey: {
						Size:   int64(len(chunkedDumpContent)),
						Chunks: []dedup.ID{dumpChunk},
					},
				},
			},
		},
	}

	chunkedDest := filepath.Join(tmp, "chunked-drill-dest")
	chunkedItem := BackupItem{Name: "mariadb", Type: "container"}
	if err := h.RestorePreparedChunked(ctx, chunkedItem, repo, topID, chunkedDest, func(string, int, string) {}); err != nil {
		t.Fatalf("chunked RestorePreparedChunked (isolated drill with __dbdump__): %v", err)
	}
	gotChunkedDump, err := os.ReadFile(filepath.Join(chunkedDest, "mariadb-"+DatabaseDumpFile))
	if err != nil {
		t.Fatalf("expected preserved chunked database dump: %v", err)
	}
	if string(gotChunkedDump) != chunkedDumpContent {
		t.Fatalf("chunked dump mismatch: got %q, want %q", string(gotChunkedDump), chunkedDumpContent)
	}

	// 3. A Restore Drill's selective extraction never preserves the dump:
	// the drill fetches it into its own staging (#794).
	selCtx := WithRestoreSelection(ctx, []string{"/var/lib/postgresql/data/pg.conf"})
	selClassic := filepath.Join(tmp, "classic-selective")
	classicItem.Settings = map[string]any{"restore_destination": selClassic}
	if err := h.Restore(selCtx, classicItem, sourceDir, func(string, int, string) {}); err != nil {
		t.Fatalf("selective classic drill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(selClassic, "postgres-"+DatabaseDumpFile)); !os.IsNotExist(err) {
		t.Fatalf("selective classic drill preserved the dump: %v", err)
	}
	selChunked := filepath.Join(tmp, "chunked-selective")
	if err := h.RestorePreparedChunked(WithRestoreSelection(ctx, []string{"/config/my.cnf"}), chunkedItem, repo, topID, selChunked, func(string, int, string) {}); err != nil {
		t.Fatalf("selective chunked drill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(selChunked, "mariadb-"+DatabaseDumpFile)); !os.IsNotExist(err) {
		t.Fatalf("selective chunked drill preserved the dump: %v", err)
	}
}
