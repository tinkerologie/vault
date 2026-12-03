package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// namedVolume746Mock is a stopped container with one Docker named volume. The
// volume's data directory is a temp dir standing in for
// /var/lib/docker/volumes/<name>/_data, which a test cannot create.
func namedVolume746Mock(t *testing.T) (*mockDockerClient, string) {
	t.Helper()
	volSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(volSrc, "db.sqlite"), []byte("rows"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{filepath.Join(volSrc, "db.sqlite"), volSrc} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	return &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/demo",
				Config: &containertypes.Config{Image: "alpine"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeVolume, Name: "demo", Source: volSrc, Destination: "/vol"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"alpine@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}, volSrc
}

// recordMountSourceChecks swaps the container mount source policy for one that
// records each path and returns refuse (nil allows).
func recordMountSourceChecks(t *testing.T, refuse error) *[]string {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []string
	)
	orig := checkContainerMountSource
	checkContainerMountSource = func(p string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p)
		return p, refuse
	}
	t.Cleanup(func() { checkContainerMountSource = orig })
	return &seen
}

// Issue #746: the dedup path authorizes a container's volume with the
// container mount source policy (which admits a named volume's _data
// directory), not the folder item policy (which refuses all of /var/lib). A
// full run, a differential run with a parent, and one without a parent all
// go through it.
func TestContainerChunkedBackupUsesMountSourcePolicy746(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name         string
		changedSince string
		withParent   bool
	}{
		{"full", "", false},
		{"differential without parent", future, false},
		{"differential with parent", future, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, volSrc := namedVolume746Mock(t)
			r, _, cleanup := dedup.NewTestRepoForEngine(t)
			t.Cleanup(cleanup)
			h := &ContainerHandler{cli: mock}
			item := BackupItem{Name: "demo", Type: "container", Settings: map[string]any{"id": "deadbeef"}}

			var parent *dedup.Manifest
			if tc.withParent {
				pID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
				if err != nil {
					t.Fatalf("parent BackupChunked() error = %v", err)
				}
				if err := r.Flush(); err != nil {
					t.Fatal(err)
				}
				pm, err := r.GetManifest(pID)
				if err != nil {
					t.Fatal(err)
				}
				parent = &pm
			}
			if tc.changedSince != "" {
				item.Settings["changed_since"] = tc.changedSince
			}

			seen := recordMountSourceChecks(t, nil)
			mID, err := h.BackupChunked(context.Background(), item, r, parent, nil)
			if err != nil {
				t.Fatalf("BackupChunked() error = %v", err)
			}
			want := resolveMountSource(volSrc)
			if len(*seen) != 1 || (*seen)[0] != want {
				t.Fatalf("mount source checks = %v, want [%s]", *seen, want)
			}
			if err := r.Flush(); err != nil {
				t.Fatal(err)
			}

			m, err := r.GetManifest(mID)
			if err != nil {
				t.Fatal(err)
			}
			entry, ok := m.Files[containerVolPrefix+"/vol"]
			if !ok || len(entry.Chunks) == 0 {
				t.Fatalf("volume entry = %+v (present %v), want a sub-manifest pointer", entry, ok)
			}
			sub, err := r.GetManifest(entry.Chunks[0])
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := sub.Files["db.sqlite"]; !ok {
				t.Fatalf("volume sub-manifest files = %v, want db.sqlite", sub.Files)
			}
		})
	}
}

// The mount source policy gates the volume: a refusal fails the run with the
// policy's error instead of being bypassed.
func TestContainerChunkedBackupMountSourceRefusal746(t *testing.T) {
	mock, _ := namedVolume746Mock(t)
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	h := &ContainerHandler{cli: mock}
	refusal := errors.New("refused by mount source policy")
	recordMountSourceChecks(t, refusal)

	_, err := h.BackupChunked(context.Background(), BackupItem{Name: "demo", Type: "container", Settings: map[string]any{"id": "deadbeef"}}, r, nil, nil)
	if !errors.Is(err, refusal) {
		t.Fatalf("BackupChunked() error = %v, want the policy refusal", err)
	}
}

// A folder item still may not name a named volume's data directory: the
// container mount source policy is reachable only from the container engine.
func TestFolderItemRefusesNamedVolumeData746(t *testing.T) {
	recordMountSourceChecks(t, nil) // allowing everything must not leak into folder items
	const volData = "/var/lib/docker/volumes/db/_data"
	fh := &FolderHandler{}
	item := BackupItem{Name: "db", Type: "folder", Settings: map[string]any{"path": volData}}

	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	if _, err := fh.BackupChunked(context.Background(), item, r, nil, nil); err == nil || !strings.Contains(err.Error(), "refusing to back up") {
		t.Fatalf("chunked folder backup of %s: error = %v, want a policy refusal", volData, err)
	}
	if _, err := fh.Backup(context.Background(), item, t.TempDir(), nil); err == nil {
		t.Fatalf("classic folder backup of %s succeeded, want a refusal", volData)
	}
}

// Only a real named volume may skip the protected-path rule: a bind mount of
// Docker's volume tree, or of a volume's parent directory, is a host system
// path like any other (issue #746).
func TestNamedVolumeExemptionRequiresVolumeData746(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		source, mountType string
		wantSkip          bool
	}{
		{"/var/lib/docker/volumes/db/_data", "volume", false},
		{"/var/lib/docker/volumes/db/_data", "bind", false},
		{"/var/lib/docker/volumes/db/_data/sub", "bind", false},
		{"/var/lib/docker/volumes/db", "bind", true},
		{"/var/lib/docker/volumes/db/other", "bind", true},
		{"/var/lib/docker/volumes/db/other/_data", "bind", true},
		{"/var/lib/docker/volumes", "bind", true},
		{"/var/lib/docker", "bind", true},
	} {
		for _, appdataOnly := range []bool{true, false} {
			skip, reason, overridable := shouldSkipVolumeFiltered(tc.source, tc.mountType, appdataOnly, nil)
			if skip != tc.wantSkip {
				t.Errorf("shouldSkipVolumeFiltered(%s %s, appdataOnly=%v) skip = %v, want %v", tc.mountType, tc.source, appdataOnly, skip, tc.wantSkip)
				continue
			}
			if tc.wantSkip && (reason != systemPathSkipReason || overridable) {
				t.Errorf("shouldSkipVolumeFiltered(%s %s) = %q overridable=%v, want %q non-overridable", tc.mountType, tc.source, reason, overridable, systemPathSkipReason)
			}
		}
	}
}

// The resolved-path check exempts a mount only when what it actually reads
// is named volume data: a bind mount inside a volume that is a symlink out
// to /etc is skipped like any other link into a protected tree.
func TestResolvesIntoProtectedTreeVolumeData746(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mnt      containertypes.MountPoint
		resolved string
		want     bool
	}{
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes/db/_data/link"}, "/etc", true},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes/db/_data/sub"}, "/var/lib/docker/volumes/db/_data/sub", false},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/app/vol"}, "/var/lib/docker/volumes/db/_data", false},
		{containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/app/vols"}, "/var/lib/docker/volumes/db", true},
	} {
		if got := resolvesIntoProtectedTree(tc.mnt, tc.resolved); got != tc.want {
			t.Errorf("resolvesIntoProtectedTree(%s %s -> %s) = %v, want %v", tc.mnt.Type, tc.mnt.Source, tc.resolved, got, tc.want)
		}
	}
}

// The wizard lists a bind mount of a volume's parent directory as a host
// system path the user cannot tick, not as an included named volume.
func TestListMountsNamedVolumeLookalikes746(t *testing.T) {
	t.Parallel()
	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/demo",
				Config: &containertypes.Config{Image: "alpine"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeVolume, Name: "demo", Source: "/var/lib/docker/volumes/demo/_data", Destination: "/vol"},
					{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes/demo", Destination: "/volparent"},
					{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes", Destination: "/volumes"},
				},
			},
		},
	}
	h := &ContainerHandler{cli: mock}
	mounts, err := h.ListMounts(context.Background(), "deadbeef", true)
	if err != nil {
		t.Fatalf("ListMounts() error = %v", err)
	}
	got := map[string]MountInfo{}
	for _, m := range mounts {
		got[m.Destination] = m
	}
	if m := got["/vol"]; m.AutoSkip {
		t.Errorf("/vol (named volume) = %+v, want included", m)
	}
	for _, dest := range []string{"/volparent", "/volumes"} {
		if m := got[dest]; !m.AutoSkip || m.Overridable || m.SkipReason != systemPathSkipReason {
			t.Errorf("%s = %+v, want a non-overridable %q skip", dest, m, systemPathSkipReason)
		}
	}
}

// volumeLookalikes746 are bind mounts of Docker's volume tree that are not a
// volume's data: they must be skipped as host system paths even when the
// user force-includes them. The host paths are never touched.
var volumeLookalikes746 = []containertypes.MountPoint{
	{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes/demo", Destination: "/volparent"},
	{Type: mounttypes.TypeBind, Source: "/var/lib/docker/volumes", Destination: "/volumes"},
}

func lookalike746Item() BackupItem {
	return BackupItem{Name: "demo", Type: "container", Settings: map[string]any{
		"id": "deadbeef", "appdata_only": false, "included_mounts": []any{"/volparent", "/volumes"},
	}}
}

// A backup run, not just the classifier, leaves the lookalike binds out while
// still backing up the named volume (issue #746).
func TestContainerChunkedBackupSkipsVolumeLookalikes746(t *testing.T) {
	mock, _ := namedVolume746Mock(t)
	c := &mock.inspectResp.Container
	c.Mounts = append(c.Mounts, volumeLookalikes746...)
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	h := &ContainerHandler{cli: mock}

	mID, err := h.BackupChunked(context.Background(), lookalike746Item(), r, nil, nil)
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
	if e, ok := m.Files[containerVolPrefix+"/vol"]; !ok || e.Size == volumeSkippedSize {
		t.Errorf("named volume /vol not backed up: %+v (present %v)", e, ok)
	}
	for _, mnt := range volumeLookalikes746 {
		if e, ok := m.Files[containerVolPrefix+mnt.Destination]; !ok || e.Size != volumeSkippedSize {
			t.Errorf("lookalike bind %s not recorded as skipped: %+v (present %v)", mnt.Destination, e, ok)
		}
	}
}

func TestContainerBackupSkipsVolumeLookalikes746(t *testing.T) {
	mock, _ := namedVolume746Mock(t)
	c := &mock.inspectResp.Container
	c.Mounts = append(c.Mounts, volumeLookalikes746...)
	h := &ContainerHandler{cli: mock}
	destDir := t.TempDir()

	result, err := h.Backup(context.Background(), lookalike746Item(), destDir, func(string, int, string) {})
	if err != nil || !result.Success {
		t.Fatalf("Backup() = %+v, %v", result, err)
	}
	entries, present, err := readVolumeManifest(destDir)
	if err != nil || !present {
		t.Fatalf("readVolumeManifest error = %v, present = %v", err, present)
	}
	byDest := map[string]volumeManifestEntry{}
	for _, e := range entries {
		byDest[e.Destination] = e
	}
	if !byDest["/vol"].BackedUp {
		t.Errorf("named volume /vol not backed up: %#v", byDest["/vol"])
	}
	for _, mnt := range volumeLookalikes746 {
		if e := byDest[mnt.Destination]; e.BackedUp || e.SkipReason != systemPathSkipReason {
			t.Errorf("lookalike bind %s = %#v, want skipped with %q", mnt.Destination, e, systemPathSkipReason)
		}
	}
}
