package handlers

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// putManifests stores named manifests in a new dedup repository on dest. The
// last one may refer to the IDs of those before it.
func putManifests(t *testing.T, d *db.DB, dest db.StorageDestination, build func(put func(dedup.Manifest) dedup.ID) dedup.ID) string {
	t.Helper()
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(d, adapter, dest.ID, bytes.Repeat([]byte{0xab}, 32))
	if err != nil {
		t.Fatal(err)
	}
	id := build(func(m dedup.Manifest) dedup.ID {
		t.Helper()
		m.Version = 1
		id, err := repo.PutManifest(m.Item, m)
		if err != nil {
			t.Fatal(err)
		}
		return id
	})
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(id[:])
}

// listedKinds browses an item and describes each listed path as a link, a
// directory or a file.
func listedKinds(t *testing.T, h *JobHandler, jobID, rpID int64, item string) map[string]string {
	t.Helper()
	w := browseContents(t, h, jobID, rpID, item)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var idx engine.TarIndex
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range idx.Files {
		kind := "file"
		switch {
		case f.IsSymlink:
			kind = "link"
		case f.IsDir:
			kind = "dir"
		}
		out[f.Path] = kind
	}
	return out
}

func requireKinds(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("listing = %v\nwant %v", got, want)
	}
}

// A person picks a link from the listing of a real backup and gets that link
// back, and nothing else.
func TestRestorePointContents_DedupLinkCanBePickedAndRestored(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "conf", "real.txt"), []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"conf/current": "real.txt", "conf/other": "real.txt", "dir-link": "conf", "dangling": "/not/there"} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	jobID, err := d.CreateJob(db.Job{Name: "links", StorageDestID: dest.ID, BackupTypeChain: "full", RetentionCount: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": src})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	h.runner.RunJobManual(jobID)
	points, err := d.ListRestorePoints(jobID)
	if err != nil || len(points) != 1 {
		t.Fatalf("Restore Points = %v, %v; want one", points, err)
	}

	requireKinds(t, listedKinds(t, h, jobID, points[0].ID, "docs"), map[string]string{
		"conf": "dir", "conf/real.txt": "file", "conf/current": "link", "conf/other": "link",
		"dir-link": "link", "dangling": "link",
	})

	out := t.TempDir()
	h.runner.RunRestore(points[0], []runner.RestoreTarget{{Name: "docs", Type: "folder", FilePaths: []string{"conf/current"}}}, out, "")
	if target, err := os.Readlink(filepath.Join(out, "conf", "current")); err != nil || target != "real.txt" {
		t.Errorf("restored link = %q, %v; want real.txt", target, err)
	}
	for _, dir := range []struct{ path, only string }{{out, "conf"}, {filepath.Join(out, "conf"), "current"}} {
		entries, err := os.ReadDir(dir.path)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != dir.only {
			t.Errorf("%s holds %v, want only %s", dir.path, entries, dir.only)
		}
	}
}

func TestRestorePointContents_DedupPluginLinks(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	id := putManifests(t, d, dest, func(put func(dedup.Manifest) dedup.ID) dedup.ID {
		return put(dedup.Manifest{
			Item:  "unassigned.devices",
			Files: map[string]dedup.ManifestEntry{"a.cfg": {Size: 3, Mode: 0o644}},
			Links: map[string]dedup.ManifestLink{"b.cfg": {Target: "a.cfg", ModTime: "2026-10-01T02:00:00Z"}},
		})
	})
	jobID, rpID := seedDedupRestorePoint(t, d, dest, "unassigned.devices", "plugin", id)

	requireKinds(t, listedKinds(t, h, jobID, rpID, "unassigned.devices"), map[string]string{"a.cfg": "file", "b.cfg": "link"})
	// The listing never says where a link points: the target is untrusted.
	body := browseContents(t, h, jobID, rpID, "unassigned.devices").Body.String()
	if want := `{"path":"b.cfg","size":0,"mode":"0777","modtime":"2026-10-01T02:00:00Z","is_symlink":true}`; !strings.Contains(body, want) {
		t.Errorf("body = %s\nwant it to contain %s", body, want)
	}
}

func TestRestorePointContents_DedupContainerVolumeLinks(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	id := putManifests(t, d, dest, func(put func(dedup.Manifest) dedup.ID) dedup.ID {
		good := put(dedup.Manifest{
			Item:  "plex-config",
			Files: map[string]dedup.ManifestEntry{"logs": {Mode: 0o755, IsDir: true}, "logs/a.log": {Size: 1, Mode: 0o644}},
			Links: map[string]dedup.ManifestLink{
				"logs/latest": {Target: "a.log"}, "certs": {Target: "/etc/ssl"},
				// Other mounts cover these, so a pick restores the mounts.
				"app.conf": {Target: "x"}, "cache/old": {Target: "x"},
			},
		})
		// Restores refuse this record, so the volume is left out like one
		// that cannot be read.
		hostile := put(dedup.Manifest{
			Item:  "plex-bad",
			Files: map[string]dedup.ManifestEntry{"f": {Size: 1, Mode: 0o644}},
			Links: map[string]dedup.ManifestLink{"../../etc/cron.d": {Target: "/tmp"}},
		})
		cache := put(dedup.Manifest{Item: "plex-cache", Files: map[string]dedup.ManifestEntry{"new": {Size: 1, Mode: 0o644}}})
		return put(dedup.Manifest{Item: "plex", Files: map[string]dedup.ManifestEntry{
			"__inspect":                   {Size: 1, Mode: 0o644},
			"__vol__/config":              {Mode: 0o755, Chunks: []dedup.ID{good}},
			"__vol__/config/cache":        {Mode: 0o755, Chunks: []dedup.ID{cache}},
			"__volfile__/config/app.conf": {Size: 3, Mode: 0o644},
			"__vol__/bad":                 {Mode: 0o755, Chunks: []dedup.ID{hostile}},
		}})
	})
	jobID, rpID := seedDedupRestorePoint(t, d, dest, "plex", "container", id)

	requireKinds(t, listedKinds(t, h, jobID, rpID, "plex"), map[string]string{
		"/config/logs": "dir", "/config/logs/a.log": "file", "/config/logs/latest": "link", "/config/certs": "link",
		"/config/app.conf": "file", "/config/cache/new": "file",
	})
}

func TestRestorePointContents_DedupHostileLinkRecordIsRefused(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	id := putManifests(t, d, dest, func(put func(dedup.Manifest) dedup.ID) dedup.ID {
		return put(dedup.Manifest{
			Item:  "docs",
			Files: map[string]dedup.ManifestEntry{"a": {Size: 1, Mode: 0o644}},
			Links: map[string]dedup.ManifestLink{"a": {Target: "/etc"}},
		})
	})
	jobID, rpID := seedDedupRestorePoint(t, d, dest, "docs", "folder", id)

	if w := browseContents(t, h, jobID, rpID, "docs"); w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body: %s", w.Code, w.Body.String())
	}
}
