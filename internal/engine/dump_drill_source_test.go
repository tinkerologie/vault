package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

// mapRepo is a ContainerRestoreRepository over an in-memory chunk map.
type mapRepo map[dedup.ID][]byte

func (r mapRepo) Get(id dedup.ID) ([]byte, error) {
	if b, ok := r[id]; ok {
		return b, nil
	}
	return nil, errors.New("chunk missing")
}

func (r mapRepo) GetManifest(dedup.ID) (dedup.Manifest, error) {
	return dedup.Manifest{}, errors.New("no manifests")
}

func TestDrillDumpFromManifestEdges(t *testing.T) {
	repo := mapRepo{{1}: []byte("dump"), {2}: []byte(`{"kind":"redis","uncompressed_bytes":4}`), {3}: []byte(`{"Image":"sha256:x","Config":{"Image":"redis:7"}}`)}
	dump := dedup.ManifestEntry{Size: 4, Chunks: []dedup.ID{{1}}}
	meta := dedup.ManifestEntry{Size: 40, Chunks: []dedup.ID{{2}}}

	if _, ok, err := DrillDumpFromManifest(repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{}}); ok || err != nil {
		t.Fatalf("no dump: %v %v", ok, err)
	}
	// Without image metadata the record still carries the inspect's image.
	info, ok, err := DrillDumpFromManifest(repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		ContainerDBDumpKey: dump, ContainerDBDumpMetaKey: meta, containerInspectKey: {Size: 40, Chunks: []dedup.ID{{3}}},
	}})
	if !ok || err != nil || info.Meta.Kind != DatabaseRedis || info.Image.Ref != "redis:7" || info.Image.ID != "sha256:x" || info.StoredBytes != 4 {
		t.Fatalf("info = %+v %v %v", info, ok, err)
	}
	for name, m := range map[string]map[string]dedup.ManifestEntry{
		"oversized inspect": {ContainerDBDumpKey: dump, containerInspectKey: {Size: maxDrillRecordBytes + 1, Chunks: []dedup.ID{{3}}}},
		"missing inspect":   {ContainerDBDumpKey: dump, containerInspectKey: {Size: 1, Chunks: []dedup.ID{{9}}}},
		"missing metadata":  {ContainerDBDumpKey: dump, ContainerDBDumpMetaKey: {Size: 1, Chunks: []dedup.ID{{9}}}},
	} {
		if _, _, err := DrillDumpFromManifest(repo, dedup.Manifest{Files: m}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	dir := t.TempDir()
	if _, err := WriteDrillDumpFromManifest(context.Background(), repo, dedup.Manifest{}, DatabaseRedis, dir); err == nil {
		t.Error("wrote a missing dump")
	}
	if _, err := WriteDrillDumpFromManifest(context.Background(), repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		ContainerDBDumpKey: {Size: 4, Chunks: []dedup.ID{{9}}},
	}}, DatabaseRedis, dir); err == nil || !strings.Contains(err.Error(), "chunk") {
		t.Errorf("missing chunk: %v", err)
	}
	// The file name is fixed and never overwritten.
	if _, err := WriteDrillDumpFromManifest(context.Background(), repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		ContainerDBDumpKey: dump,
	}}, DatabaseRedis, dir); err == nil {
		t.Error("overwrote an existing dump file")
	}
}

func TestWriteDrillDumpEdges(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte("SELECT 1;"))
	_ = zw.Close()
	dir := t.TempDir()
	p, err := WriteDrillDump(ctx, bytes.NewReader(buf.Bytes()), DatabaseMySQL, dir, 9)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != "SELECT 1;" || filepath.Base(p) != DatabaseDumpFile {
		t.Fatalf("got %q at %s", got, p)
	}
	if _, err := WriteDrillDump(ctx, bytes.NewReader([]byte("x")), DatabaseMySQL, dir, 1); err == nil {
		t.Error("overwrote an existing dump file")
	}
	if _, err := WriteDrillDump(ctx, bytes.NewReader([]byte("x")), DatabaseMySQL, t.TempDir(), 0); err == nil || !strings.Contains(err.Error(), "no size") {
		t.Errorf("no recorded size: %v", err)
	}
	if _, err := WriteDrillDump(ctx, bytes.NewReader([]byte{0x1f, 0x8b, 0, 0}), DatabaseMySQL, t.TempDir(), 4); err == nil {
		t.Error("accepted a damaged gzip header")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := WriteDrillDump(cancelled, bytes.NewReader(bytes.Repeat([]byte("y"), 1<<20)), DatabaseMySQL, t.TempDir(), 1<<20); err == nil {
		t.Error("cancelled write succeeded")
	}
}

func TestPlaceDrillDumpAndDisplayRef(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "database.rdb")
	if err := os.WriteFile(src, []byte("REDIS"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	if err := placeDrillDump(src, data, "redis"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(data, "dump.rdb")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("placed dump: %v %v", info, err)
	}
	if err := placeDrillDump(src, data, ""); err == nil {
		t.Error("placed a missing dump")
	}
	for img, want := range map[string]string{"ref": "redis:7", "id": "sha256:x", "none": "recorded by the backup"} {
		var d DrillImage
		switch img {
		case "ref":
			d = DrillImage{Ref: "redis:7", ID: "sha256:x"}
		case "id":
			d = DrillImage{ID: "sha256:x"}
		}
		if got := displayRef(d); got != want {
			t.Errorf("%s: %q", img, got)
		}
	}
}
