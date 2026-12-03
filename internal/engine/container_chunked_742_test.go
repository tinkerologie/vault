package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// gitea742Settings are the job item settings issue #742 must survive: a job
// saved without appdata_only (legacy, API, MCP, import), and a user override
// that tries to force-include the host system files.
var gitea742Settings = []struct {
	name     string
	settings map[string]any
	// wantOther says whether the ordinary non-appdata mount /other is backed
	// up: only an explicit appdata_only false includes it.
	wantOther bool
}{
	{"appdata_only absent", map[string]any{}, false},
	{"appdata_only true", map[string]any{"appdata_only": true}, false},
	{"appdata_only explicitly false", map[string]any{"appdata_only": false}, true},
	{"system mounts force-included", map[string]any{"appdata_only": true, "included_mounts": []any{"/etc/localtime", "/etc/timezone", "/hostetc", "/etc/hosts", "/othertz"}}, false},
}

// gitea742Protected are the mounts whose host source is, or resolves into,
// a protected system tree.
var gitea742Protected = []string{"/etc/localtime", "/etc/timezone", "/hostetc", "/etc/hosts"}

// gitea742Mock is the reporter's gitea container: one appdata bind mount plus
// the /etc/localtime and /etc/timezone host files. The host paths are never
// touched — the skip must be decided before the engine reads the mount.
func gitea742Mock(t *testing.T) (*mockDockerClient, string) {
	t.Helper()
	appdata := t.TempDir()
	dataSrc := filepath.Join(appdata, "gitea")
	if err := os.MkdirAll(dataSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataSrc, "app.ini"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Appdata entries that are symlinks into protected trees: the mount
	// source looks like appdata, but what the backup would read is /etc.
	etcDirLink := filepath.Join(appdata, "etc-link")
	etcFileLink := filepath.Join(appdata, "hosts-link")
	if err := os.Symlink("/etc", etcDirLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", etcFileLink); err != nil {
		t.Fatal(err)
	}
	// An ordinary non-appdata mount, outside any protected tree.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "o.txt"), []byte("o"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A non-appdata symlink into a protected tree: the wizard would offer it
	// as an overridable non-appdata mount without the resolved-path check.
	otherLink := filepath.Join(t.TempDir(), "tz-link")
	if err := os.Symlink("/etc/hosts", otherLink); err != nil {
		t.Fatal(err)
	}
	return &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/gitea",
				Config: &containertypes.Config{Image: "gitea/gitea"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: dataSrc, Destination: "/data"},
					{Type: mounttypes.TypeBind, Source: "/etc/localtime", Destination: "/etc/localtime"},
					{Type: mounttypes.TypeBind, Source: "/etc/timezone", Destination: "/etc/timezone"},
					{Type: mounttypes.TypeBind, Source: etcDirLink, Destination: "/hostetc"},
					{Type: mounttypes.TypeBind, Source: etcFileLink, Destination: "/etc/hosts"},
					{Type: mounttypes.TypeBind, Source: other, Destination: "/other"},
					{Type: mounttypes.TypeBind, Source: otherLink, Destination: "/othertz"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"gitea/gitea@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}, appdata
}

func gitea742Item(settings map[string]any, appdata string) BackupItem {
	s := map[string]any{"id": "deadbeef", "appdata_path": appdata}
	for k, v := range settings {
		s[k] = v
	}
	return BackupItem{Name: "gitea", Type: "container", Settings: s}
}

// Issue #742: a container that bind-mounts host system files must still be
// backed up. The system mounts are skipped, whatever the item's settings say,
// instead of failing the whole container on the folder path policy.
func TestContainerChunkedBackupSkipsSystemPathMounts742(t *testing.T) {
	for _, tc := range gitea742Settings {
		t.Run(tc.name, func(t *testing.T) {
			mock, appdata := gitea742Mock(t)
			r, _, cleanup := dedup.NewTestRepoForEngine(t)
			t.Cleanup(cleanup)
			h := &ContainerHandler{cli: mock}

			mID, err := h.BackupChunked(context.Background(), gitea742Item(tc.settings, appdata), r, nil, nil)
			if err != nil {
				t.Fatalf("BackupChunked() error = %v", err)
			}
			if err := r.Flush(); err != nil {
				t.Fatal(err)
			}
			m, err := r.GetManifest(mID)
			if err != nil {
				t.Fatal(err)
			}
			if e, ok := m.Files[containerVolPrefix+"/data"]; !ok || e.Size == volumeSkippedSize {
				t.Errorf("appdata mount /data not backed up: %+v", e)
			}
			for _, dest := range gitea742Protected {
				if e, ok := m.Files[containerVolPrefix+dest]; !ok || e.Size != volumeSkippedSize {
					t.Errorf("system mount %s not recorded as skipped: %+v (present %v)", dest, e, ok)
				}
			}
			// A non-appdata symlink into /etc is skipped either as non-appdata
			// or, once ticked or in legacy mode, as a protected path.
			if _, ok := m.Files[containerVolFilePrefix+"/othertz"]; ok {
				t.Error("/othertz (symlink to /etc/hosts) was backed up")
			}
			if e, ok := m.Files[containerVolPrefix+"/othertz"]; !ok || e.Size != volumeSkippedSize {
				t.Errorf("/othertz not recorded as skipped: %+v (present %v)", e, ok)
			}
			if e := m.Files[containerVolPrefix+"/other"]; (e.Size != volumeSkippedSize) != tc.wantOther {
				t.Errorf("/other backed up = %v, want %v", e.Size != volumeSkippedSize, tc.wantOther)
			}
		})
	}
}

// The classic tar path applies the same rule (issue #742).
func TestContainerBackupSkipsSystemPathMounts742(t *testing.T) {
	for _, tc := range gitea742Settings {
		t.Run(tc.name, func(t *testing.T) {
			mock, appdata := gitea742Mock(t)
			h := &ContainerHandler{cli: mock}
			destDir := t.TempDir()

			result, err := h.Backup(context.Background(), gitea742Item(tc.settings, appdata), destDir, func(string, int, string) {})
			if err != nil {
				t.Fatalf("Backup() error = %v", err)
			}
			if !result.Success {
				t.Fatal("Backup() result.Success = false")
			}
			entries, present, err := readVolumeManifest(destDir)
			if err != nil || !present {
				t.Fatalf("readVolumeManifest error = %v, present = %v", err, present)
			}
			byDest := map[string]volumeManifestEntry{}
			for _, e := range entries {
				byDest[e.Destination] = e
			}
			if !byDest["/data"].BackedUp {
				t.Errorf("appdata mount /data not backed up: %#v", byDest["/data"])
			}
			for _, dest := range gitea742Protected {
				if e := byDest[dest]; e.BackedUp || e.SkipReason != systemPathSkipReason {
					t.Errorf("system mount %s = %#v, want skipped with %q", dest, e, systemPathSkipReason)
				}
			}
			if byDest["/othertz"].BackedUp {
				t.Errorf("/othertz (symlink to /etc/hosts) was backed up: %#v", byDest["/othertz"])
			}
			if byDest["/other"].BackedUp != tc.wantOther {
				t.Errorf("/other = %#v, want backed up %v", byDest["/other"], tc.wantOther)
			}
		})
	}
}

// The wizard shows the host system files as auto-excluded and not
// overridable, so a user cannot tick them into a failing backup (issue #742).
func TestListMountsSystemPathsNotOverridable742(t *testing.T) {
	mock, appdata := gitea742Mock(t)
	h := &ContainerHandler{cli: mock}
	mounts, err := h.ListMounts(context.Background(), "gitea", false, appdata)
	if err != nil {
		t.Fatalf("ListMounts() error = %v", err)
	}
	byDest := map[string]MountInfo{}
	for _, m := range mounts {
		byDest[m.Destination] = m
	}
	if m := byDest["/data"]; m.AutoSkip {
		t.Errorf("/data = %+v, want included", m)
	}
	for _, dest := range append(gitea742Protected, "/othertz") {
		if m := byDest[dest]; !m.AutoSkip || m.Overridable || m.SkipReason != systemPathSkipReason {
			t.Errorf("%s = %+v, want non-overridable %q skip", dest, m, systemPathSkipReason)
		}
	}
}

// A named volume's data lives under /var/lib/docker, a protected tree, so the
// resolved-path check must exempt it exactly as the classifier does — or every
// named volume would silently stop being backed up (issue #742).
func TestResolvesIntoProtectedTree742(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mnt      containertypes.MountPoint
		resolved string
		want     bool
	}{
		{containertypes.MountPoint{Type: mounttypes.TypeVolume, Source: "/var/lib/docker/volumes/db/_data"}, "/var/lib/docker/volumes/db/_data", false},
		{containertypes.MountPoint{Type: mounttypes.TypeVolume, Source: "/var/lib/docker/plugins/p/propagated-mount/v"}, "/var/lib/docker/plugins/p/propagated-mount/v", false},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes/db/_data"}, "/var/lib/docker/volumes/db/_data", false},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/app/etc"}, "/etc", true},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/app/tz"}, "/usr/share/zoneinfo/UTC", true},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/app"}, "/mnt/cache/appdata/app", false},
	} {
		if got := resolvesIntoProtectedTree(tc.mnt, tc.resolved); got != tc.want {
			t.Errorf("resolvesIntoProtectedTree(%s %s -> %s) = %v, want %v", tc.mnt.Type, tc.mnt.Source, tc.resolved, got, tc.want)
		}
	}
}

// A differential run of a running container pre-scans its volumes to decide
// whether to stop it. A mount resolving into a protected tree must be left
// out of that scan as well as the backup (issue #742).
func TestContainerChunkedDifferentialRunningSkipsSystemPathMounts742(t *testing.T) {
	mock, appdata := gitea742Mock(t)
	mock.inspectResp.Container.State = &containertypes.State{Running: true}
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	h := &ContainerHandler{cli: mock}

	item := gitea742Item(map[string]any{"appdata_only": false, "changed_since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}, appdata)
	mID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := r.GetManifest(mID)
	if err != nil {
		t.Fatal(err)
	}
	for _, dest := range append(gitea742Protected, "/othertz") {
		if e, ok := m.Files[containerVolPrefix+dest]; !ok || e.Size != volumeSkippedSize {
			t.Errorf("system mount %s not recorded as skipped: %+v (present %v)", dest, e, ok)
		}
	}
}
