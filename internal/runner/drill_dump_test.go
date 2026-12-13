package runner

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

const drillImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// drillInspect is a recorded container config with a production secret in
// its environment: a drill must never carry it.
var drillInspect = []byte(`{"Id":"abc","Image":"` + drillImageID + `","Config":{"Image":"postgres:16","Env":["POSTGRES_PASSWORD=production-secret"]}}`)

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func seal(t *testing.T, pass string, b []byte) []byte {
	t.Helper()
	enc, err := crypto.EncryptReader(pass, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	out, err := io.ReadAll(enc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDrillDumpClassic(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	dump := []byte("CREATE TABLE t (id int);\n")
	meta, _ := json.Marshal(engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres, UncompressedBytes: int64(len(dump)), Validated: true})
	f.raw("c1", "pg", "database.sql.gz", gz(t, dump))
	f.raw("c1", "pg", engine.DatabaseDumpMetaFile, meta)
	f.raw("c1", "pg", "config.json", drillInspect)
	f.raw("c1", "pg", "image_meta.json", []byte(`{"image_tag":"postgres:16","repo_digests":["postgres@sha256:abcd"]}`))
	rp := f.point("c1", "full", 0, "")

	l, err := f.r.ListForDrill(ctx, rp, "pg", "container")
	if err != nil || l.Dump == nil {
		t.Fatalf("listing = %+v, %v", l, err)
	}
	d := *l.Dump
	if d.Kind != "postgres" || d.Bytes != int64(len(dump)) || d.Image.Ref != "postgres:16" || d.Image.ID != drillImageID || len(d.Image.RepoDigests) != 1 {
		t.Fatalf("dump record = %+v", d)
	}
	if strings.Contains(fmt.Sprintf("%+v", d), "production-secret") {
		t.Fatal("the drill record carries the container's environment")
	}
	dir := t.TempDir()
	p, err := f.r.ExtractDumpForDrill(ctx, rp, "pg", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, dump) || filepath.Dir(p) != dir || filepath.Base(p) != "database.sql" {
		t.Fatalf("restored %s = %q", p, got)
	}

	// A dump larger than its metadata records is refused.
	big := bytes.Repeat([]byte("x"), 3<<20)
	f.raw("c2", "pg", "database.sql.gz", gz(t, big))
	f.raw("c2", "pg", engine.DatabaseDumpMetaFile, meta)
	if _, err := f.r.ExtractDumpForDrill(ctx, f.point("c2", "full", 0, ""), "pg", t.TempDir()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized dump: %v", err)
	}

	// A dump cut short at a statement boundary replays cleanly, so it must
	// fail on its recorded size, plain or compressed (#794 review).
	full := []byte("CREATE TABLE a (id int);\nCREATE TABLE b (id int);\n")
	fullMeta, _ := json.Marshal(engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres, UncompressedBytes: int64(len(full))})
	short := full[:len("CREATE TABLE a (id int);\n")]
	f.raw("t1", "pg", "database.sql", short)
	f.raw("t1", "pg", engine.DatabaseDumpMetaFile, fullMeta)
	f.raw("t2", "pg", "database.sql.gz", gz(t, short))
	f.raw("t2", "pg", engine.DatabaseDumpMetaFile, fullMeta)
	for _, dir := range []string{"t1", "t2"} {
		if _, err := f.r.ExtractDumpForDrill(ctx, f.point(dir, "full", 0, ""), "pg", t.TempDir()); err == nil || !strings.Contains(err.Error(), "short of") {
			t.Errorf("%s: truncated dump extracted: %v", dir, err)
		}
	}

	// No dump: no record, and extraction refuses.
	f.raw("c3", "app", "config.json", drillInspect)
	rp3 := f.point("c3", "full", 0, "")
	if l, err := f.r.ListForDrill(ctx, rp3, "app", "container"); !errors.Is(err, drill.ErrNoListing) || l.Dump != nil {
		t.Fatalf("no dump = %+v, %v", l, err)
	}
	f.volumes("c3", "app")
	if l, err := f.r.ListForDrill(ctx, rp3, "app", "container"); err != nil || l.Dump != nil {
		t.Fatalf("no dump with a listing = %+v, %v", l, err)
	}
	if _, err := f.r.ExtractDumpForDrill(ctx, rp3, "app", t.TempDir()); err == nil {
		t.Fatal("extracted a missing dump")
	}

	// A dump without metadata is listed by its stored size but not drilled.
	f.raw("c4", "pg", "database.sql", dump)
	rp4 := f.point("c4", "full", 0, "")
	if l, err := f.r.ListForDrill(ctx, rp4, "pg", "container"); err != nil || l.Dump == nil || l.Dump.Kind != "" || l.Dump.Bytes != int64(len(dump)) {
		t.Fatalf("no metadata = %+v, %v", l.Dump, err)
	}
	if _, err := f.r.ExtractDumpForDrill(ctx, rp4, "pg", t.TempDir()); err == nil || !strings.Contains(err.Error(), "no metadata") {
		t.Fatalf("no metadata: %v", err)
	}

	// Two dump artefacts are ambiguous.
	f.raw("c5", "pg", "database.sql", dump)
	f.raw("c5", "pg", "database.rdb", dump)
	if _, err := f.r.ListForDrill(ctx, f.point("c5", "full", 0, ""), "pg", "container"); err == nil || !strings.Contains(err.Error(), "2 Database Dump files") {
		t.Fatalf("two dumps: %v", err)
	}

	// Damaged metadata is an error, not a guess.
	f.raw("c6", "pg", "database.sql", dump)
	f.raw("c6", "pg", engine.DatabaseDumpMetaFile, []byte("{"))
	if _, err := f.r.ListForDrill(ctx, f.point("c6", "full", 0, ""), "pg", "container"); err == nil {
		t.Fatal("damaged metadata listed")
	}

	if entries, _ := os.ReadDir(f.root); len(entries) != 8 {
		t.Fatalf("the drill wrote to the Destination: %v", entries)
	}
}

func TestDrillDumpClassicEncrypted(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	if err := f.d.SetSetting("encryption_passphrase", "correct horse"); err != nil {
		t.Fatal(err)
	}
	rdb := append([]byte("REDIS0011\xff"), make([]byte, 8)...)
	meta, _ := json.Marshal(engine.DatabaseDumpMeta{Kind: engine.DatabaseRedis, UncompressedBytes: int64(len(rdb))})
	f.raw("e1", "cache", "database.rdb.zst.age", seal(t, "correct horse", rdb))
	f.raw("e1", "cache", engine.DatabaseDumpMetaFile+".age", seal(t, "correct horse", meta))
	f.raw("e1", "cache", "config.json.age", seal(t, "correct horse", drillInspect))
	rp := f.point("e1", "full", 0, "")
	l, err := f.r.ListForDrill(ctx, rp, "cache", "container")
	if err != nil || l.Dump == nil || l.Dump.Kind != "redis" || l.Dump.Image.ID != drillImageID {
		t.Fatalf("listing = %+v, %v", l.Dump, err)
	}
	p, err := f.r.ExtractDumpForDrill(ctx, rp, "cache", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, rdb) || filepath.Base(p) != "database.rdb" {
		t.Fatalf("restored %q", got)
	}
	if err := f.d.SetSetting("encryption_passphrase", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.ListForDrill(ctx, rp, "cache", "container"); err == nil {
		t.Fatal("listed an encrypted dump without a passphrase")
	}
}

func TestDrillDumpDedup(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	job, _ := f.d.GetJob(f.jobID)
	if _, err := f.d.Exec(`UPDATE storage_destinations SET dedup_enabled = 1 WHERE id = ?`, job.StorageDestID); err != nil {
		t.Fatal(err)
	}
	dest, _ := f.d.GetStorageDestination(job.StorageDestID)
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	f.r.serverKey = testServerKey()
	repo, err := dedup.InitRepo(f.d, adapter, dest.ID, f.r.serverKey)
	if err != nil {
		t.Fatal(err)
	}
	put := func(b []byte) dedup.ManifestEntry {
		id, err := repo.Put(b)
		if err != nil {
			t.Fatal(err)
		}
		return dedup.ManifestEntry{Size: int64(len(b)), Chunks: []dedup.ID{id}}
	}
	part1, part2 := []byte("CREATE TABLE a (id int);\n"), []byte("CREATE TABLE b (id int);\n")
	e1, e2 := put(part1), put(part2)
	meta, _ := json.Marshal(engine.DatabaseDumpMeta{Kind: engine.DatabaseMySQL, UncompressedBytes: int64(len(part1) + len(part2))})
	m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		engine.ContainerDBDumpKey:     {Size: e1.Size + e2.Size, Chunks: append(e1.Chunks, e2.Chunks...)},
		engine.ContainerDBDumpMetaKey: put(meta),
		"__inspect":                   put(drillInspect),
		"__image_meta":                put([]byte(`{"repo_digests":["mysql@sha256:abcd"]}`)),
	}}
	mID, err := repo.PutManifest("db", m)
	if err != nil {
		t.Fatal(err)
	}
	// A second item whose manifest holds no dump.
	noDump, err := repo.PutManifest("web", dedup.Manifest{Files: map[string]dedup.ManifestEntry{"__inspect": put(drillInspect)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	rp := f.point("d1", "full", 0, fmt.Sprintf(`{"item_manifests":{"db":"%x","web":"%x"}}`, mID[:], noDump[:]))

	l, err := f.r.ListForDrill(ctx, rp, "db", "container")
	if err != nil || l.Dump == nil || l.Dump.Kind != "mysql" || l.Dump.Bytes != meta2Bytes(part1, part2) || l.Dump.Image.Ref != "postgres:16" || len(l.Dump.Image.RepoDigests) != 1 {
		t.Fatalf("listing = %+v, %v", l.Dump, err)
	}
	p, err := f.r.ExtractDumpForDrill(ctx, rp, "db", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(part1)+string(part2) {
		t.Fatalf("restored %q", got)
	}
	if l, err := f.r.ListForDrill(ctx, rp, "web", "container"); err != nil || l.Dump != nil {
		t.Fatalf("no dump = %+v, %v", l.Dump, err)
	}

	// A manifest whose size disagrees with its chunks is refused.
	if _, err := engine.WriteDrillDumpFromManifest(ctx, repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		engine.ContainerDBDumpKey: {Size: 1, Chunks: e1.Chunks},
	}}, engine.DatabaseMySQL, t.TempDir()); err == nil {
		t.Fatal("size mismatch accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.WriteDrillDumpFromManifest(cancelled, repo, m, engine.DatabaseMySQL, t.TempDir()); err == nil {
		t.Fatal("cancelled write succeeded")
	}
	if _, err := f.r.ExtractDumpForDrill(cancelled, rp, "db", t.TempDir()); err == nil {
		t.Fatal("cancelled extraction succeeded")
	}
}

func meta2Bytes(a, b []byte) int64 { return int64(len(a) + len(b)) }

func TestDrillDumpLookups(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	if _, err := f.r.ExtractDumpForDrill(ctx, db.RestorePoint{JobID: 999999}, "x", t.TempDir()); err == nil {
		t.Error("a missing job extracted")
	}
	// A classic point with no directory for the item holds no dump.
	if _, err := f.r.ExtractDumpForDrill(ctx, f.point("none", "full", 0, ""), "x", t.TempDir()); !errors.Is(err, errDrillDumpMissing) {
		t.Errorf("missing item directory: %v", err)
	}
	// A deduplicated point on a Destination with no repository: the drill
	// never creates one.
	id := fmt.Sprintf("%x", make([]byte, 32))
	rp := f.point("d1", "full", 0, `{"item_manifests":{"db":"`+id+`"}}`)
	if _, err := f.r.ExtractDumpForDrill(ctx, rp, "db", t.TempDir()); err == nil {
		t.Error("a deduplicated point without a repository extracted")
	}
	if entries, _ := os.ReadDir(f.root); len(entries) != 0 {
		t.Fatalf("the drill wrote to the Destination: %v", entries)
	}
}
