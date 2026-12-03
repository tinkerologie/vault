package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
}{
	{"appdata_only absent", map[string]any{}},
	{"appdata_only true", map[string]any{"appdata_only": true}},
	{"appdata_only explicitly false", map[string]any{"appdata_only": false}},
	{"system mounts force-included", map[string]any{"appdata_only": true, "included_mounts": []any{"/etc/localtime", "/etc/timezone"}}},
}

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
			for _, dest := range []string{"/etc/localtime", "/etc/timezone"} {
				if e, ok := m.Files[containerVolPrefix+dest]; !ok || e.Size != volumeSkippedSize {
					t.Errorf("system mount %s not recorded as skipped: %+v (present %v)", dest, e, ok)
				}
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
			for _, dest := range []string{"/etc/localtime", "/etc/timezone"} {
				if e := byDest[dest]; e.BackedUp || e.SkipReason != systemPathSkipReason {
					t.Errorf("system mount %s = %#v, want skipped with %q", dest, e, systemPathSkipReason)
				}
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
	for _, dest := range []string{"/etc/localtime", "/etc/timezone"} {
		if m := byDest[dest]; !m.AutoSkip || m.Overridable || m.SkipReason != systemPathSkipReason {
			t.Errorf("%s = %+v, want non-overridable %q skip", dest, m, systemPathSkipReason)
		}
	}
}
