package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

func getManifest(t *testing.T, repo *dedup.Repo, id dedup.ID) *dedup.Manifest {
	t.Helper()
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	return &m
}

// stagedVolume is a container with one volume that is captured by the classic
// handler and then chunked from the staged capture.
type stagedVolume struct {
	repo *dedup.Repo
	src  string
	mock *mockDockerClient
}

func newStagedVolume(t *testing.T, tree map[string]string) *stagedVolume {
	t.Helper()
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	src := t.TempDir()
	linkFixture(t, src, tree)
	return &stagedVolume{repo: repo, src: src, mock: chunkedMockWithVolume(t, src)}
}

// backup makes a Restore Point. With a parent it is an incremental one whose
// reference is in the future, so a file or link is only new or changed when
// the parent's listing does not know its path.
func (v *stagedVolume) backup(t *testing.T, parent *dedup.Manifest, exclude ...any) *dedup.Manifest {
	t.Helper()
	settings := map[string]any{"appdata_only": false, "id": "abc123", "exclude_paths": exclude}
	if parent != nil {
		settings["changed_since"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		settings[SettingUnchangedVolumeLinks] = true
		settings["prev_volume_listing_paths"] = listedNow(t, v.src)
	}
	item := BackupItem{Name: "test", Type: "container", Settings: settings}
	stage := t.TempDir()
	result, err := (&ContainerHandler{cli: v.mock}).Backup(t.Context(), item, stage, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ChunkStagedItem(t.Context(), item, stage, v.repo, parent, StagedChunkOptions{VolumeLinks: result.VolumeLinks}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return getManifest(t, v.repo, id)
}

func (v *stagedVolume) requireRestore(t *testing.T, label string, m *dedup.Manifest, want map[string]string) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "volume")
	inspect := inspectFromJSON(t, fmt.Sprintf(`{"Mounts":[{"Type":"bind","Source":%q,"Destination":"/data"}]}`, target))
	if err := restoreChunkedVolumes(t.Context(), *m, v.repo, inspect, "", nil, false, nil); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if got := linkTree(t, target); !maps.Equal(got, want) {
		t.Fatalf("%s = %v\nwant %v", label, got, want)
	}
}

// withoutVolumeLinks is m as a release that did not record links wrote it.
func (v *stagedVolume) withoutVolumeLinks(t *testing.T, m *dedup.Manifest) *dedup.Manifest {
	t.Helper()
	key := containerVolPrefix + "/data"
	entry := m.Files[key]
	sub := getManifest(t, v.repo, entry.Chunks[0])
	sub.Links = nil
	id, err := v.repo.PutManifest("/data", *sub)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.repo.Flush(); err != nil {
		t.Fatal(err)
	}
	old := *m
	old.Files = maps.Clone(m.Files)
	entry.Chunks = []dedup.ID{id}
	old.Files[key] = entry
	return &old
}

func TestStagedContainerVolumeKeepsLinks(t *testing.T) {
	v := newStagedVolume(t, linkSource)
	want := maps.Clone(linkSource)
	delete(want, "dangling")
	v.requireRestore(t, "volume with an excluded link", v.backup(t, nil, "/data/dangling"), want)

	full := v.backup(t, nil)
	v.requireRestore(t, "full", full, linkSource)

	same := v.backup(t, full)
	v.requireRestore(t, "unchanged volume", same, linkSource)
	if !ChunkedManifestUnchanged(same, full) {
		t.Error("a volume with the same links was reported as changed")
	}
}

// The classic capture leaves an unchanged volume out, so no archive holds its
// links. They must still reach a Restore Point whose parent has none.
func TestStagedUnchangedVolumeOnParentWithoutLinkRecord(t *testing.T) {
	v := newStagedVolume(t, linkSource)
	old := v.withoutVolumeLinks(t, v.backup(t, nil))

	got := v.backup(t, old, "/data/dangling")
	want := maps.Clone(linkSource)
	delete(want, "dangling")
	v.requireRestore(t, "restore", got, want)
	if ChunkedManifestUnchanged(got, old) {
		t.Error("the first run that records links was reported as unchanged")
	}
}

// Modification times can hide a change from the classic capture. The links
// are still those of this run, and nothing of the parent is kept below one.
func TestStagedUnchangedVolumeTakesLinksOfThisRun(t *testing.T) {
	v := newStagedVolume(t, map[string]string{
		"kept": "file k", "file": "file f", "dir/old": "file o", "gone": "link kept", "moved": "link kept",
	})
	full := v.backup(t, nil)
	for _, p := range []string{"file", "dir", "gone", "moved"} {
		if err := os.RemoveAll(filepath.Join(v.src, p)); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"kept": "file k", "file": "link kept", "dir": "link .", "moved": "link file"}
	delete(want, "kept")
	linkFixture(t, v.src, want)
	want["kept"] = "file k"
	v.requireRestore(t, "restore", v.backup(t, full), want)
}

func TestStagedPluginKeepsLinks(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	src, stage := t.TempDir(), t.TempDir()
	linkFixture(t, src, linkSource)
	if err := tarDirectory(t.Context(), src, filepath.Join(stage, "config.tar"), []string{"dangling"}, "none"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "p.plg"), []byte("<PLUGIN/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := ChunkStagedItem(t.Context(), BackupItem{Name: "p", Type: "plugin"}, stage, repo, nil, StagedChunkOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	// A plugin's folder is restored by the folder handler.
	dest := t.TempDir()
	if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(linkSource)
	delete(want, "dangling")
	requireLinkTree(t, dest, want)
}

// A path that became a link, or went below one, between the archive walk and
// the listing walk must not take the parent's entry with it: the manifest
// would hold both and could not be restored.
func TestStagedCarryForwardStopsAtLinks(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	parent, _ := linkManifest(t, repo, map[string]string{"a": "file a", "d": "dir", "d/x": "file x"})
	src, stage := t.TempDir(), t.TempDir()
	archive := filepath.Join(stage, "data.tar")
	linkFixture(t, src, map[string]string{"d": "link ."})
	if err := tarDirectory(t.Context(), src, archive, nil, "none"); err != nil {
		t.Fatal(err)
	}
	listed := t.TempDir()
	linkFixture(t, listed, map[string]string{"a": "file a", "d/x": "file x"})
	if err := WriteEffectiveListing(listed, archive, nil); err != nil {
		t.Fatal(err)
	}
	id, err := ChunkStagedItem(t.Context(), BackupItem{Name: "f", Type: "folder"}, stage, repo, &parent, StagedChunkOptions{Incremental: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
		t.Fatal(err)
	}
	requireLinkTree(t, dest, map[string]string{"a": "file a", "d": "link ."})
}

func TestStagedUnchangedVolumeWithUnreadableParentFails(t *testing.T) {
	v := newStagedVolume(t, linkSource)
	full := v.backup(t, nil)
	key := containerVolPrefix + "/data"
	entry := full.Files[key]
	entry.Chunks = []dedup.ID{{1}}
	full.Files[key] = entry

	settings := map[string]any{
		"appdata_only": false, "id": "abc123", SettingUnchangedVolumeLinks: true,
		"changed_since":             time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"prev_volume_listing_paths": listedNow(t, v.src),
	}
	item := BackupItem{Name: "test", Type: "container", Settings: settings}
	stage := t.TempDir()
	result, err := (&ContainerHandler{cli: v.mock}).Backup(t.Context(), item, stage, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ChunkStagedItem(t.Context(), item, stage, v.repo, full, StagedChunkOptions{VolumeLinks: result.VolumeLinks}, nil); err == nil {
		t.Fatal("a volume whose parent manifest cannot be read was carried forward")
	}
}

// stopHookClient runs onStop when the container is stopped.
type stopHookClient struct {
	*mockDockerClient
	onStop func()
}

func (c stopHookClient) ContainerStop(ctx context.Context, id string, opts client.ContainerStopOptions) (client.ContainerStopResult, error) {
	c.onStop()
	return c.mockDockerClient.ContainerStop(ctx, id, opts)
}

// A large volume that did not change is not walked again for its links while
// the container is stopped for another volume. The link disappears at the stop,
// so only the walk before it can have seen the link.
func TestUnchangedVolumeLinksAreReadBeforeTheStop(t *testing.T) {
	media, config := t.TempDir(), t.TempDir()
	linkFixture(t, media, map[string]string{"movies/latest": "link ./new"})
	since := time.Now().Add(time.Minute)
	linkFixture(t, config, map[string]string{"app.conf": "file changed"})
	if err := os.Chtimes(filepath.Join(config, "app.conf"), since.Add(time.Hour), since.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	mock := chunkedMockWithVolume(t, media)
	mock.inspectResp.Container.State.Running = true
	mock.inspectResp.Container.Mounts = append(mock.inspectResp.Container.Mounts,
		containertypes.MountPoint{Type: mounttypes.TypeBind, Source: config, Destination: "/config"})
	docker := stopHookClient{mock, func() {
		if err := os.Remove(filepath.Join(media, "movies/latest")); err != nil {
			t.Error(err)
		}
	}}
	item := BackupItem{Name: "test", Type: "container", Settings: map[string]any{
		"appdata_only": false, "id": "abc123", SettingUnchangedVolumeLinks: true,
		"changed_since":             since.UTC().Format(time.RFC3339),
		"prev_volume_listing_paths": listedNow(t, media, config),
	}}
	result, err := (&ContainerHandler{cli: docker}).Backup(t.Context(), item, t.TempDir(), noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if !mock.stopCalled {
		t.Fatal("the container was not stopped for its changed volume")
	}
	if got := result.VolumeLinks["/data"].Links["movies/latest"].Target; got != "./new" || len(result.VolumeLinks) != 1 {
		t.Errorf("VolumeLinks = %v, want the link of the unchanged volume", result.VolumeLinks)
	}
}

func TestVolumeLinkCollectorSkipsWhatItCannotRead(t *testing.T) {
	src := t.TempDir()
	linkFixture(t, src, map[string]string{"good": "link x", "bad": "link y", "skip/deep/inner": "link z"})
	orig := readSourceLink
	readSourceLink = func(root *os.Root, name string) (string, error) {
		if name == "bad" {
			return "", os.ErrPermission
		}
		return orig(root, name)
	}
	t.Cleanup(func() { readSourceLink = orig })
	since := time.Now().Add(time.Minute)
	collect := func(ctx context.Context, dir string) (volumeLinkCollector, bool, error) {
		c := volumeLinkCollector{exclusions: []string{"dee*"}, links: map[string]UnchangedVolume{}}
		changed, err := c.pathChanged(ctx, "/data", dir, since, nil)
		return c, changed, err
	}
	c, changed, err := collect(t.Context(), src)
	if err != nil || changed {
		t.Fatalf("changed = %v, %v", changed, err)
	}
	if links := c.links["/data"].Links; len(links) != 1 || links["good"].Target != "x" {
		t.Errorf("links = %v, want only good", links)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := collect(ctx, src); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want cancelled", err)
	}
	if _, _, err := collect(t.Context(), filepath.Join(src, "none")); err == nil {
		t.Error("a missing volume gave no error")
	}
	// A changed volume is archived with its links, and a file has none.
	if err := os.Chtimes(src, since.Add(time.Hour), since.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if c, changed, err := collect(t.Context(), src); err != nil || !changed || len(c.links) != 0 {
		t.Errorf("changed volume: %v, %v, %v", c.links, changed, err)
	}
}
