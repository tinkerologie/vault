package runner

import (
	"bytes"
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
)

// listingFixture is a local Destination whose Restore Points the test fills
// with sidecars by hand.
type listingFixture struct {
	t     *testing.T
	r     *Runner
	d     *db.DB
	root  string
	jobID int64
}

func newListingFixture(t *testing.T) *listingFixture {
	t.Helper()
	r, d := newTestRunner(t)
	root := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": root})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "list-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "list-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	return &listingFixture{t: t, r: r, d: d, root: root, jobID: jobID}
}

// point records a Restore Point stored at dir.
func (f *listingFixture) point(dir, backupType string, parent int64, meta string) db.RestorePoint {
	f.t.Helper()
	runID, err := f.d.CreateJobRun(db.JobRun{JobID: f.jobID, Status: "completed", RunType: "backup"})
	if err != nil {
		f.t.Fatal(err)
	}
	id, err := f.d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: f.jobID, BackupType: backupType, StoragePath: dir, ParentRestorePointID: parent, Metadata: meta})
	if err != nil {
		f.t.Fatal(err)
	}
	rp, err := f.d.GetRestorePoint(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return rp
}

// sidecar writes a tar index or listing for name under dir/item.
func (f *listingFixture) sidecar(dir, item, name string, files ...engine.TarIndexEntry) {
	f.t.Helper()
	data, err := json.Marshal(engine.TarIndex{Version: 1, Archive: item, Files: files})
	if err != nil {
		f.t.Fatal(err)
	}
	f.raw(dir, item, name, data)
}

func (f *listingFixture) raw(dir, item, name string, data []byte) {
	f.t.Helper()
	p := filepath.Join(f.root, dir, item, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *listingFixture) volumes(dir, item string, vols ...map[string]any) {
	f.t.Helper()
	data, _ := json.Marshal(vols)
	f.raw(dir, item, "volumes.json", data)
}

func paths(l drill.Listing) string {
	var out []string
	for _, e := range l.Files {
		p := e.Path
		if e.SQLiteSnapshot {
			p += "*"
		}
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

func TestListForDrillFolder(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	db1 := engine.TarIndexEntry{Path: "app.db", Size: 10}
	marked := engine.TarIndexEntry{Path: "app.db", Size: 10, SQLiteSnapshot: true}

	// The effective listing wins, with its SQLite marks.
	f.sidecar("p1", "data", "data.tar"+engine.IndexSuffix, db1)
	f.sidecar("p1", "data", "data.tar"+engine.ListingSuffix, marked)
	l, err := f.r.ListForDrill(ctx, f.point("p1", "full", 0, `{"item_sizes":{"data":42}}`), "data", "folder")
	if err != nil || paths(l) != "app.db*" || l.DownloadBytes != 42 {
		t.Fatalf("listing = %+v, %v", l, err)
	}

	// A backup made before listings: its tar index.
	f.sidecar("p2", "data", "data.tar"+engine.IndexSuffix, db1)
	if l, err := f.r.ListForDrill(ctx, f.point("p2", "full", 0, ""), "data", "folder"); err != nil || paths(l) != "app.db" {
		t.Fatalf("index listing = %+v, %v", l, err)
	}

	// No list at all.
	f.raw("p3", "data", "data.tar", []byte("archive"))
	if _, err := f.r.ListForDrill(ctx, f.point("p3", "full", 0, ""), "data", "folder"); !errors.Is(err, drill.ErrNoListing) {
		t.Fatalf("no list = %v", err)
	}
	// The item is not in the point.
	if _, err := f.r.ListForDrill(ctx, f.point("p3", "full", 0, `{"backed_up_items":["other"]}`), "data", "folder"); !errors.Is(err, drill.ErrNoListing) {
		t.Fatalf("item not in point = %v", err)
	}

	// Two lists for one folder, an unreadable list, and an encrypted list
	// with no passphrase all fail.
	f.sidecar("p4", "data", "a.tar"+engine.IndexSuffix, db1)
	f.sidecar("p4", "data", "b.tar"+engine.IndexSuffix, db1)
	f.raw("p5", "data", "data.tar"+engine.IndexSuffix, []byte("{not json"))
	f.raw("p6", "data", "data.tar"+engine.IndexSuffix+".age", []byte("age-encrypted"))
	for _, dir := range []string{"p4", "p5", "p6"} {
		if _, err := f.r.ListForDrill(ctx, f.point(dir, "full", 0, ""), "data", "folder"); err == nil || errors.Is(err, drill.ErrNoListing) {
			t.Errorf("%s: want a failure, got %v", dir, err)
		}
	}
	// An item directory that cannot be listed.
	if _, err := f.r.ListForDrill(ctx, f.point("missing", "full", 0, ""), "data", "folder"); err == nil {
		t.Error("an unlistable item directory listed")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.r.ListForDrill(cancelled, f.point("p1", "full", 0, ""), "data", "folder"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled = %v", err)
	}
}

func TestListForDrillContainerVolumes(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	f.volumes("c1", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
		map[string]any{"destination": "/etc/app.conf", "backed_up": true, "archive": "volume_1.tar", "is_file": true},
		map[string]any{"destination": "/media", "backed_up": false},
	)
	f.sidecar("c1", "plex", "volume_0.tar"+engine.ListingSuffix, engine.TarIndexEntry{Path: "db/app.db", SQLiteSnapshot: true})
	f.sidecar("c1", "plex", "volume_1.tar"+engine.ListingSuffix, engine.TarIndexEntry{Path: "app.conf"})
	l, err := f.r.ListForDrill(ctx, f.point("c1", "full", 0, ""), "plex", "container")
	if err != nil || paths(l) != "/config/db/app.db*,/etc/app.conf" {
		t.Fatalf("listing = %+v, %v", l, err)
	}

	// One backed-up volume with a listing and one without: the list would
	// under-report, so it fails.
	f.volumes("c2", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
		map[string]any{"destination": "/data", "backed_up": true, "archive": "volume_1.tar"},
	)
	f.sidecar("c2", "plex", "volume_0.tar"+engine.ListingSuffix, engine.TarIndexEntry{Path: "app.db"})
	f.sidecar("c2", "plex", "volume_1.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "x.db"})
	if _, err := f.r.ListForDrill(ctx, f.point("c2", "full", 0, ""), "plex", "container"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("partial listing = %v", err)
	}

	// No listings: every volume's tar index.
	f.volumes("c3", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
	)
	f.sidecar("c3", "plex", "volume_0.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "app.db"})
	if l, err := f.r.ListForDrill(ctx, f.point("c3", "full", 0, ""), "plex", "container"); err != nil || paths(l) != "/config/app.db" {
		t.Fatalf("index listing = %+v, %v", l, err)
	}

	// A volume with no list at all in a single point fails.
	f.volumes("c4", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
	)
	if _, err := f.r.ListForDrill(ctx, f.point("c4", "full", 0, ""), "plex", "container"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("volume with no list = %v", err)
	}

	// Unreadable volumes.json and an unreadable volume list fail.
	f.raw("c5", "plex", "volumes.json", []byte("{"))
	f.volumes("c6", "plex", map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"})
	f.raw("c6", "plex", "volume_0.tar"+engine.ListingSuffix, []byte("{"))
	f.raw("c7", "plex", "volumes.json.age", []byte("age-encrypted"))
	for _, dir := range []string{"c5", "c6", "c7"} {
		if _, err := f.r.ListForDrill(ctx, f.point(dir, "full", 0, ""), "plex", "container"); !errors.Is(err, errDrillListingIncomplete) {
			t.Errorf("%s = %v", dir, err)
		}
	}
}

func TestListForDrillChains(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	// A pre-listing incremental chain: /config archived in the full only,
	// /data in both. Every step's index is merged, later steps winning.
	// DownloadBytes excludes image.tar and sidecars, and DownloadBytesFor
	// excludes unselected volume archives (#858).
	f.volumes("full", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
		map[string]any{"destination": "/data", "backed_up": true, "archive": "volume_1.tar"},
	)
	f.raw("full", "plex", "config.json", make([]byte, 20))
	f.raw("full", "plex", "image.tar", make([]byte, 5000))
	f.raw("full", "plex", "volume_0.tar", make([]byte, 60))
	f.raw("full", "plex", "volume_1.tar", make([]byte, 40))
	f.sidecar("full", "plex", "volume_0.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "app.db", Size: 1})
	f.sidecar("full", "plex", "volume_1.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "x.db", Size: 1})
	full := f.point("full", "full", 0, `{"item_sizes":{"plex":5255}}`)
	f.volumes("inc", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
		map[string]any{"destination": "/data", "backed_up": true, "archive": "volume_1.tar"},
	)
	f.raw("inc", "plex", "config.json", make([]byte, 20))
	f.raw("inc", "plex", "image.tar", make([]byte, 5000))
	f.raw("inc", "plex", "volume_1.tar", make([]byte, 5))
	f.sidecar("inc", "plex", "volume_1.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "x.db", Size: 7})
	inc := f.point("inc", "incremental", full.ID, `{"item_sizes":{"plex":5160}}`)
	l, err := f.r.ListForDrill(ctx, inc, "plex", "container")
	volInfoFull, _ := os.Stat(filepath.Join(f.root, "full", "plex", "volumes.json"))
	volInfoInc, _ := os.Stat(filepath.Join(f.root, "inc", "plex", "volumes.json"))
	wantBase := volInfoFull.Size() + 20 + volInfoInc.Size() + 20
	wantAll := wantBase + 60 + 40 + 5
	if err != nil || paths(l) != "/config/app.db,/data/x.db" || l.DownloadBytes != wantAll || l.Files[1].Size != 7 {
		t.Fatalf("chain listing = %+v, %v (want DownloadBytes=%d)", l, err, wantAll)
	}
	if got := l.DownloadBytesFor([]string{"/config/app.db"}); got != wantBase+60 {
		t.Fatalf("DownloadBytesFor(/config/app.db) = %d, want %d (excludes image.tar and volume_1.tar)", got, wantBase+60)
	}
	if got := l.DownloadBytesFor([]string{"/data/x.db"}); got != wantBase+40+5 {
		t.Fatalf("DownloadBytesFor(/data/x.db) = %d, want %d (excludes image.tar and volume_0.tar)", got, wantBase+40+5)
	}

	// A volume no step lists fails.
	f.volumes("full2", "plex", map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"})
	f.sidecar("full2", "plex", "volume_9.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "other"})
	full2 := f.point("full2", "full", 0, "")
	f.volumes("inc2", "plex", map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"})
	if _, err := f.r.ListForDrill(ctx, f.point("inc2", "incremental", full2.ID, ""), "plex", "container"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("unlisted volume = %v", err)
	}

	// A folder chain step with no index fails; a broken chain fails.
	f.sidecar("ffull", "data", "data.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "a.db"})
	ffull := f.point("ffull", "full", 0, "")
	f.raw("finc", "data", "data.tar", []byte("x"))
	if _, err := f.r.ListForDrill(ctx, f.point("finc", "incremental", ffull.ID, ""), "data", "folder"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("step without an index = %v", err)
	}
	if _, err := f.r.ListForDrill(ctx, f.point("orphan", "incremental", 0, ""), "data", "folder"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("broken chain = %v", err)
	}
}

func TestListForDrillLookupsAndDedup(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	if _, err := f.r.ListForDrill(ctx, db.RestorePoint{JobID: 999999}, "x", "folder"); err == nil {
		t.Error("a missing job listed")
	}
	// A deduplicated point on a Destination with no repository: the drill
	// never creates one.
	id := fmt.Sprintf("%x", make([]byte, 32))
	rp := f.point("d1", "full", 0, `{"item_manifests":{"data":"`+id+`"}}`)
	if _, err := f.r.ListForDrill(ctx, rp, "data", "folder"); err == nil {
		t.Error("a deduplicated point without a repository listed")
	}
	if entries, _ := os.ReadDir(f.root); len(entries) != 0 {
		t.Fatalf("the drill wrote to the Destination: %v", entries)
	}
}

func TestDrillManifestFiles(t *testing.T) {
	sub := dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"app.db": {Size: 4, SQLiteSnapshot: true},
		"logs":   {IsDir: true},
	}}
	subID := dedup.ID{1}
	get := func(id dedup.ID) (dedup.Manifest, error) {
		if id == subID {
			return sub, nil
		}
		return dedup.Manifest{}, errors.New("chunk missing")
	}
	m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"__inspect":            {Size: 9, Chunks: []dedup.ID{{9}}},
		"__vol__/config":       {Size: 1, Chunks: []dedup.ID{subID}},
		"__vol__/media":        {Size: -1},
		"__volfile__/etc/a.db": {Size: 3},
	}}
	files, err := drillManifestFiles("container", m, get)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(drill.Listing{Files: files}); got != "/config/app.db*,/config/logs,/etc/a.db" {
		t.Fatalf("container files = %s", got)
	}
	// A folder's keys pass through, synthetic-looking or not.
	if files, _ := drillManifestFiles("folder", m, get); len(files) != 4 {
		t.Fatalf("folder files = %+v", files)
	}
	m.Files["__vol__/data"] = dedup.ManifestEntry{Size: 1, Chunks: []dedup.ID{{2}}}
	if _, err := drillManifestFiles("container", m, get); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("unreadable sub-manifest = %v", err)
	}
}

// An encrypted file list is read with the configured passphrase; a wrong
// one fails the item.
func TestListForDrillEncryptedList(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	if err := f.d.SetSetting("encryption_passphrase", "correct horse"); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(engine.TarIndex{Version: 1, Archive: "data", Files: []engine.TarIndexEntry{{Path: "app.db", SQLiteSnapshot: true}}})
	enc, err := crypto.EncryptReader("correct horse", bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := io.ReadAll(enc)
	_ = enc.Close()
	if err != nil {
		t.Fatal(err)
	}
	f.raw("e1", "data", "data.tar"+engine.ListingSuffix+".age", sealed)
	l, err := f.r.ListForDrill(ctx, f.point("e1", "full", 0, ""), "data", "folder")
	if err != nil || paths(l) != "app.db*" {
		t.Fatalf("encrypted listing = %+v, %v", l, err)
	}
	if err := f.d.SetSetting("encryption_passphrase", "wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.ListForDrill(ctx, f.point("e1", "full", 0, ""), "data", "folder"); !errors.Is(err, errDrillListingIncomplete) {
		t.Fatalf("wrong passphrase = %v", err)
	}
}

// In a pre-listing chain a sidecar from an older step than its database
// belonged to the older database: it is left out of the list, so a stale
// -wal is never replayed over a newer database (#793 R2-3).
func TestListForDrillDropsSidecarsOlderThanTheirDatabase(t *testing.T) {
	f := newListingFixture(t)
	f.sidecar("full", "data", "data.tar"+engine.IndexSuffix,
		engine.TarIndexEntry{Path: "a.db"}, engine.TarIndexEntry{Path: "a.db-wal"},
		engine.TarIndexEntry{Path: "b.db"}, engine.TarIndexEntry{Path: "b.db-wal"})
	full := f.point("full", "full", 0, "")
	f.sidecar("inc", "data", "data.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "a.db"}, engine.TarIndexEntry{Path: "c.db-shm"})
	l, err := f.r.ListForDrill(context.Background(), f.point("inc", "incremental", full.ID, ""), "data", "folder")
	if err != nil || paths(l) != "a.db,b.db,b.db-wal,c.db-shm" {
		t.Fatalf("listing = %s, %v", paths(l), err)
	}
}
