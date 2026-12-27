package engine

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
)

// listedNow is the prev_volume_listing_paths setting of a parent that held the
// volumes as they are now.
func listedNow(t *testing.T, sources ...string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, source := range sources {
		archive := filepath.Join(t.TempDir(), "volume.tar")
		if err := WriteEffectiveListing(source, archive, nil); err != nil {
			t.Fatal(err)
		}
		listing, ok := readStagedListing(archive)
		if !ok {
			t.Fatalf("no listing of %s", source)
		}
		out[source] = ListingPaths(listing)
	}
	return out
}

func bind1084(source, destination string) containertypes.MountPoint {
	return containertypes.MountPoint{Type: mounttypes.TypeBind, Source: source, Destination: destination, RW: true}
}

// An incremental archives a volume that the parent has no listing of in full,
// and stops the container for it (#1084). A mounted socket is never archived, so
// it is no reason to stop anything.
func TestContainerBackupOfVolumesWithoutABaseline(t *testing.T) {
	old := time.Now().Add(-3 * time.Hour)
	idle, added := t.TempDir(), t.TempDir()
	for _, file := range []string{filepath.Join(idle, "idle.txt"), filepath.Join(added, "old.txt")} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{file, filepath.Dir(file)} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A socket path has a length limit that t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "app.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	for name, tt := range map[string]struct {
		mount    containertypes.MountPoint
		listings map[string][]string
		stopped  bool
		archived []string // of the mount, nil when it has no archive
		err      string
	}{
		"volume without a listing": {bind1084(added, "/more"), listedNow(t, idle), true, []string{"old.txt"}, ""},
		"no listing at all":        {bind1084(added, "/more"), nil, true, []string{"old.txt"}, ""},
		"socket":                   {bind1084(socket, "/run/app.sock"), listedNow(t, idle), false, nil, ""},
		"source that is gone":      {bind1084(filepath.Join(dir, "gone"), "/more"), listedNow(t, idle), false, nil, "stat volume"},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newClassicMock(t, true, idle, "2020-01-01T00:00:00Z")
			mock.inspectResp.Container.Mounts = append(mock.inspectResp.Container.Mounts, tt.mount)
			settings := map[string]any{"appdata_only": false, "id": "abc123", "changed_since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
			if tt.listings != nil {
				settings["prev_volume_listing_paths"] = tt.listings
			}
			dest := t.TempDir()
			_, err := (&ContainerHandler{cli: mock}).Backup(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings}, dest, noopProgress)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("Backup: %v, want %q", err, tt.err)
			}
			if mock.stopCalled != tt.stopped {
				t.Errorf("stopped = %v, want %v", mock.stopCalled, tt.stopped)
			}
			archive := filepath.Join(dest, volumeArchiveBase(tt.mount.Source))
			if _, err := os.Stat(archive); tt.archived == nil {
				if !os.IsNotExist(err) {
					t.Errorf("%s was archived: %v", tt.mount.Source, err)
				}
				return
			}
			if got := archivedNames(t, dest, tt.mount.Source); strings.Join(got, ",") != strings.Join(tt.archived, ",") {
				t.Errorf("archived %v, want %v", got, tt.archived)
			}
		})
	}
}

// A capture with full and incremental volumes in one step also gives a
// Deduplicated Destination a complete manifest (#1084).
func TestStagedChunkOfMixedVolumes(t *testing.T) {
	v := newStagedVolume(t, map[string]string{"keep.txt": "file keep", "gone.txt": "file gone"})
	full := v.backup(t, nil)
	added, conf := t.TempDir(), filepath.Join(t.TempDir(), "app.conf")
	linkFixture(t, added, map[string]string{"old.txt": "file old"})
	if err := os.WriteFile(conf, []byte("listen 80"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(v.src, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	v.mock.inspectResp.Container.Mounts = append(v.mock.inspectResp.Container.Mounts,
		bind1084(added, "/added"), bind1084(conf, "/etc/app.conf"))
	if err := os.WriteFile(filepath.Join(v.src, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(v.src, "new.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	m := v.backup(t, full)
	files := func(key string) string {
		t.Helper()
		id := m.Files[key].Chunks
		if len(id) != 1 {
			t.Fatalf("%s = %+v", key, m.Files[key])
		}
		var names []string
		sub := getManifest(t, v.repo, id[0])
		for _, name := range []string{"gone.txt", "keep.txt", "new.txt", "old.txt"} {
			if e, ok := sub.Files[name]; ok && len(e.Chunks) > 0 {
				names = append(names, name)
			}
		}
		return strings.Join(names, ",")
	}
	if got := files(containerVolPrefix + "/data"); got != "keep.txt,new.txt" {
		t.Errorf("/data = %s", got)
	}
	if got := files(containerVolPrefix + "/added"); got != "old.txt" {
		t.Errorf("/added = %s", got)
	}
	if e := m.Files[containerVolFilePrefix+"/etc/app.conf"]; e.Size != int64(len("listen 80")) || len(e.Chunks) == 0 {
		t.Errorf("/etc/app.conf = %+v", e)
	}
}
