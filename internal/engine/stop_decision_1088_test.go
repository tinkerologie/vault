package engine

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/vault/internal/dedup"
)

// A volume that an incremental archives in full is a reason to stop the container,
// whatever its modification time says: one rule decides both (#1088).
func TestBackupStopsForAFileThatReplacedAFolder(t *testing.T) {
	old := time.Now().Add(-3 * time.Hour)
	app := filepath.Join(t.TempDir(), "app")
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFileAt(t, filepath.Join(app, "part.txt"), "part")
	listings := listedNow(t, app) // the parent held a folder there
	if err := os.RemoveAll(app); err != nil {
		t.Fatal(err)
	}
	writeTestFileAt(t, app, "file")
	if err := os.Chtimes(app, old, old); err != nil {
		t.Fatal(err)
	}
	mock := newClassicMock(t, true, app, "2020-01-01T00:00:00Z")
	dest := t.TempDir()
	if _, err := (&ContainerHandler{cli: mock}).Backup(t.Context(), BackupItem{Name: "test", Type: "container", Settings: map[string]any{
		"appdata_only": false, "id": "abc123", "changed_since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "prev_volume_listing_paths": listings,
	}}, dest, noopProgress); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, volumeArchiveBase(app))); err != nil {
		t.Fatalf("the file was not archived: %v", err)
	}
	if !mock.stopCalled {
		t.Error("the file was archived from the running container")
	}
}

// The same rule on a Deduplicated Destination, which chunks a single file on every
// run. An idle file that the parent holds as it is needs no stop.
func TestBackupChunkedStopsForAChangedFileMount(t *testing.T) {
	old := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	place := func(t *testing.T, path, content string, at time.Time) {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		writeTestFileAt(t, path, content)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		folder bool // the parent held a folder there
		change func(t *testing.T, app string)
		stop   bool
	}{
		{"the file as it was", false, func(*testing.T, string) {}, false},
		{"another file with an older time", false, func(t *testing.T, app string) { place(t, app, "conf", old.Add(-time.Hour)) }, true},
		{"another size", false, func(t *testing.T, app string) { place(t, app, "longer", old) }, true},
		{"a file that replaced a folder", true, func(t *testing.T, app string) { place(t, app, "conf", old) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, cleanup := dedup.NewTestRepoForEngine(t)
			defer cleanup()
			app := filepath.Join(t.TempDir(), "app")
			if tc.folder {
				if err := os.Mkdir(app, 0o755); err != nil {
					t.Fatal(err)
				}
				place(t, filepath.Join(app, "part.txt"), "part", old)
			} else {
				place(t, app, "conf", old)
			}
			settings := map[string]any{"appdata_only": false, "id": "abc123"}
			id, err := (&ContainerHandler{cli: newClassicMock(t, false, app, "2020-01-01T00:00:00Z")}).BackupChunked(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings}, repo, nil, noopProgress)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Flush(); err != nil {
				t.Fatal(err)
			}
			parent, err := repo.GetManifest(id)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, app)
			settings["changed_since"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			mock := newClassicMock(t, true, app, "2020-01-01T00:00:00Z")
			if _, err := (&ContainerHandler{cli: mock}).BackupChunked(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings}, repo, &parent, noopProgress); err != nil {
				t.Fatal(err)
			}
			if mock.stopCalled != tc.stop {
				t.Errorf("stopped = %v, want %v", mock.stopCalled, tc.stop)
			}
		})
	}
}

// The probe decides for a whole Container Group. A member that its own backup will
// stop anyway counts as changed, so that the group stops together; a new socket
// does not.
func TestProbeOfFileAndSocketMounts(t *testing.T) {
	dir, err := os.MkdirTemp("", "s") // a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket, conf := filepath.Join(dir, "app.sock"), filepath.Join(dir, "app.conf")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	writeTestFileAt(t, conf, "conf")
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(conf, old, old); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, source string
		streams      bool
		changed      bool
	}{
		{"socket", socket, false, false},
		{"single file", conf, false, true},
		{"single file, streamed", conf, true, false},
	} {
		mock := newClassicMock(t, true, dir, "2020-01-01T00:00:00Z")
		mock.inspectResp.Container.Mounts = []containertypes.MountPoint{bind1084(tc.source, "/x")}
		settings := map[string]any{"appdata_only": false, "id": "abc123", "changed_since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
		if tc.streams {
			settings[SettingStreamedCapture] = true
		}
		p, err := (&ContainerHandler{cli: mock}).ProbeContainer(context.Background(), BackupItem{Name: "test", Type: "container", Settings: settings})
		if err != nil || p.Changed != tc.changed {
			t.Errorf("%s: changed = %v (%v), want %v", tc.name, p.Changed, err, tc.changed)
		}
	}
}
