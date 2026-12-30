package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// snapEvents is the shared, ordered log of Docker and snapshot calls.
type snapEvents struct {
	mu sync.Mutex
	ev []string
}

func (e *snapEvents) add(s string) { e.mu.Lock(); e.ev = append(e.ev, s); e.mu.Unlock() }
func (e *snapEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ev...)
}

// orderedDocker records stop/start in the event log.
type orderedDocker struct {
	*mockDockerClient
	ev       *snapEvents
	startErr error
	// inspectErrFor makes inspecting this ID fail (a stale stored ID).
	inspectErrFor string
}

func (d *orderedDocker) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if d.inspectErrFor != "" && id == d.inspectErrFor {
		return client.ContainerInspectResult{}, errors.New("no such container")
	}
	return d.mockDockerClient.ContainerInspect(ctx, id, o)
}

func (d *orderedDocker) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	d.ev.add("stop")
	return d.mockDockerClient.ContainerStop(ctx, id, o)
}

func (d *orderedDocker) ContainerStart(ctx context.Context, id string, o client.ContainerStartOptions) (client.ContainerStartResult, error) {
	d.ev.add("start")
	if d.startErr != nil {
		return client.ContainerStartResult{}, d.startErr
	}
	return d.mockDockerClient.ContainerStart(ctx, id, o)
}

// fakeSnapshotter maps each planned source to a directory standing in for
// its read-only snapshot.
type fakeSnapshotter struct {
	ev       *snapEvents
	snapDirs map[string]string // source -> snapshot read path
	planErr  error
	takeErr  error
	fs       snapresume.Filesystem
	planned  [][]string
	released int
}

func (f *fakeSnapshotter) Plan(sources []string) (snapshotPlan, error) {
	f.ev.add("plan")
	f.planned = append(f.planned, sources)
	if f.planErr != nil {
		return nil, f.planErr
	}
	return fakePlan{f}, nil
}

type fakePlan struct{ f *fakeSnapshotter }

func (p fakePlan) Filesystem() snapresume.Filesystem { return p.f.fs }
func (p fakePlan) Take(context.Context) (snapshotSession, error) {
	p.f.ev.add("snapshot")
	if p.f.takeErr != nil {
		return nil, p.f.takeErr
	}
	return &fakeSession{f: p.f}, nil
}

type fakeSession struct{ f *fakeSnapshotter }

func (s *fakeSession) ReadPath(src string) (string, bool) {
	p, ok := s.f.snapDirs[src]
	return p, ok
}
func (s *fakeSession) Filesystem() snapresume.Filesystem { return s.f.fs }
func (s *fakeSession) Release()                          { s.f.ev.add("release"); s.f.released++ }

// snapFixture is a running container with one bind mount whose live tree
// and snapshot tree differ, so a test can tell which one was archived.
type snapFixture struct {
	h      *ContainerHandler
	docker *orderedDocker
	snaps  *fakeSnapshotter
	ev     *snapEvents
	live   string
	item   BackupItem
}

func newSnapFixture(t *testing.T) *snapFixture {
	t.Helper()
	live := t.TempDir()
	snap := t.TempDir()
	if err := os.WriteFile(filepath.Join(live, "live-only.txt"), []byte("written after the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "snapshot.txt"), []byte("consistent"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, _ = filepath.EvalSymlinks(live)
	ev := &snapEvents{}
	docker := &orderedDocker{ev: ev, mockDockerClient: &mockDockerClient{inspectResp: client.ContainerInspectResult{
		Container: containertypes.InspectResponse{
			ID: "plex-id", Name: "/plex", Created: "2020-01-01T00:00:00Z",
			Config: &containertypes.Config{Image: "plex:latest"},
			State:  &containertypes.State{Running: true},
			Mounts: []containertypes.MountPoint{{Type: mounttypes.TypeBind, Source: live, Destination: "/config"}},
		},
	}}}
	snaps := &fakeSnapshotter{ev: ev, fs: snapresume.ZFS, snapDirs: map[string]string{live: snap}}
	return &snapFixture{
		h: &ContainerHandler{cli: docker, snapshots: snaps}, docker: docker, snaps: snaps, ev: ev, live: live,
		item: BackupItem{Name: "plex", Type: "container", Settings: map[string]any{
			"id": "plex-id", "appdata_only": false, "snapshot_resume": true,
		}},
	}
}

func (f *snapFixture) progress() ProgressFunc {
	return func(_ string, _ int, msg string) {
		if msg == "backing up volumes" {
			f.ev.add("archive")
		}
	}
}

// archivedNames untars the classic volume archive and lists its files.
func archivedNames(t *testing.T, destDir, source string) []string {
	t.Helper()
	out := t.TempDir()
	if err := untarDirectory(context.Background(), filepath.Join(destDir, volumeArchiveBase(source)+archiveExt("")), out); err != nil {
		t.Fatalf("untar: %v", err)
	}
	entries, _ := os.ReadDir(out)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestBackupSnapshotAndResumeArchivesFromTheSnapshotAfterRestarting(t *testing.T) {
	f := newSnapFixture(t)
	dest := t.TempDir()
	res, err := f.h.Backup(context.Background(), f.item, dest, f.progress())
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	want := []string{"plan", "stop", "snapshot", "start", "archive", "release"}
	if got := f.ev.list(); !slices.Equal(got, want) {
		t.Fatalf("sequence = %v, want %v", got, want)
	}
	if names := archivedNames(t, dest, f.live); !slices.Equal(names, []string{"snapshot.txt"}) {
		t.Fatalf("archived %v, want the snapshot's contents", names)
	}
	rep, ok := SnapshotResumeReportFrom(res)
	if !ok || rep.Mode != SnapshotModeZFS || rep.FallbackReason != "" || rep.Downtime <= 0 {
		t.Fatalf("report = %+v", rep)
	}
	if !slices.Equal(f.snaps.planned[0], []string{f.live}) {
		t.Fatalf("planned sources = %v", f.snaps.planned)
	}
	// The manifest keeps the original host path, not the snapshot path.
	manifest, _, err := readVolumeManifest(dest)
	if err != nil || len(manifest) != 1 || manifest[0].Source != f.live || manifest[0].ResolvedSource != f.live {
		t.Fatalf("manifest = %+v, %v", manifest, err)
	}
}

func TestBackupFallsBackToStopAndArchiveWhenIneligible(t *testing.T) {
	f := newSnapFixture(t)
	f.snaps.planErr = &snapresume.IneligibleError{Reason: "/mnt/disk1/media is on a filesystem that is not ZFS or btrfs"}
	dest := t.TempDir()
	res, err := f.h.Backup(context.Background(), f.item, dest, f.progress())
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if got, want := f.ev.list(), []string{"plan", "stop", "archive", "start"}; !slices.Equal(got, want) {
		t.Fatalf("sequence = %v, want %v", got, want)
	}
	if names := archivedNames(t, dest, f.live); !slices.Equal(names, []string{"live-only.txt"}) {
		t.Fatalf("archived %v, want the live tree", names)
	}
	rep, _ := SnapshotResumeReportFrom(res)
	if rep.Mode != SnapshotModeFallback || rep.CreateFailed || !strings.Contains(rep.FallbackReason, "not ZFS or btrfs") || rep.Downtime <= 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestBackupFallsBackWhenTheSnapshotCannotBeCreated(t *testing.T) {
	f := newSnapFixture(t)
	f.snaps.takeErr = errors.New("out of space")
	res, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err != nil {
		t.Fatalf("a snapshot failure must not fail the backup: %v", err)
	}
	if got, want := f.ev.list(), []string{"plan", "stop", "snapshot", "archive", "start"}; !slices.Equal(got, want) {
		t.Fatalf("sequence = %v, want %v", got, want)
	}
	rep, _ := SnapshotResumeReportFrom(res)
	if rep.Mode != SnapshotModeFallback || !rep.CreateFailed || !strings.Contains(rep.FallbackReason, "out of space") {
		t.Fatalf("report = %+v", rep)
	}
}

func TestBackupNeverSnapshotsWhenOffOrKeepRunning(t *testing.T) {
	for name, settings := range map[string]map[string]any{
		"off":          {"snapshot_resume": false},
		"keep running": {"no_stop": true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSnapFixture(t)
			for k, v := range settings {
				f.item.Settings[k] = v
			}
			res, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(f.ev.list(), "plan") || slices.Contains(f.ev.list(), "snapshot") {
				t.Fatalf("snapshot planned: %v", f.ev.list())
			}
			if rep, _ := SnapshotResumeReportFrom(res); rep.Mode != SnapshotModeDisabled {
				t.Fatalf("mode = %q", rep.Mode)
			}
		})
	}
}

func TestBackupRestartFailureAfterSnapshotFailsTheItemButStillReleases(t *testing.T) {
	f := newSnapFixture(t)
	f.docker.startErr = errors.New("port in use")
	_, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err == nil || !strings.Contains(err.Error(), "restarting container") {
		t.Fatalf("err = %v, want the restart failure", err)
	}
	if got := f.ev.list(); !slices.Equal(got, []string{"plan", "stop", "snapshot", "start", "archive", "release"}) {
		t.Fatalf("sequence = %v (one start only, snapshot released)", got)
	}
}

func TestBackupPanicStillRestartsAndReleases(t *testing.T) {
	for _, snapshot := range []bool{true, false} {
		f := newSnapFixture(t)
		if !snapshot {
			f.snaps.planErr = &snapresume.IneligibleError{Reason: "xfs"}
		}
		panicky := func(_ string, _ int, msg string) {
			if msg == "backing up volumes" {
				panic("boom")
			}
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected the panic to propagate")
				}
			}()
			_, _ = f.h.Backup(context.Background(), f.item, t.TempDir(), panicky)
		}()
		ev := f.ev.list()
		if !slices.Contains(ev, "start") {
			t.Fatalf("snapshot=%v: container left stopped after a panic: %v", snapshot, ev)
		}
		if snapshot && f.snaps.released != 1 {
			t.Fatalf("snapshot not released after a panic: %v", ev)
		}
	}
}

func TestBackupCancelledDuringArchiveStillRestartsAndReleases(t *testing.T) {
	f := newSnapFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelling := func(_ string, _ int, msg string) {
		if msg == "backing up volumes" {
			cancel()
		}
	}
	f.snaps.planErr = &snapresume.IneligibleError{Reason: "xfs"} // stays stopped while archiving
	_, _ = f.h.Backup(ctx, f.item, t.TempDir(), cancelling)
	if ev := f.ev.list(); ev[len(ev)-1] != "start" {
		t.Fatalf("cancelled backup did not restart the container: %v", ev)
	}
}

func TestBackupChunkedSnapshotAndResume(t *testing.T) {
	f := newSnapFixture(t)
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	var got []SnapshotResumeReport
	ctx := WithSnapshotResumeReporter(context.Background(), func(r SnapshotResumeReport) { got = append(got, r) })
	id, err := f.h.BackupChunked(ctx, f.item, repo, nil, f.progress())
	if err != nil {
		t.Fatalf("BackupChunked: %v", err)
	}
	if ev, want := f.ev.list(), []string{"plan", "stop", "snapshot", "start", "archive", "release"}; !slices.Equal(ev, want) {
		t.Fatalf("sequence = %v, want %v", ev, want)
	}
	if len(got) != 1 || got[0].Mode != SnapshotModeZFS {
		t.Fatalf("reports = %+v", got)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := m.Files[containerVolPrefix+"/config"]
	if !ok || len(entry.Chunks) == 0 {
		t.Fatalf("volume entry missing: %+v", m.Files)
	}
	sub, err := repo.GetManifest(entry.Chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sub.Files["snapshot.txt"]; !ok {
		t.Fatalf("chunked the live tree, not the snapshot: %v", sub.Files)
	}
	if _, ok := sub.Files["live-only.txt"]; ok {
		t.Fatal("live file captured despite the snapshot")
	}
}

func TestBackupUsesASharedSnapshotView(t *testing.T) {
	f := newSnapFixture(t)
	f.item.Settings["no_stop"] = true // a stop_all batch already stopped it
	view := &fakeSession{f: f.snaps}
	res, err := f.h.Backup(WithSnapshotView(context.Background(), view, time.Now()), f.item, t.TempDir(), f.progress())
	if err != nil {
		t.Fatal(err)
	}
	if ev := f.ev.list(); slices.Contains(ev, "stop") || slices.Contains(ev, "release") {
		t.Fatalf("a shared view must not stop the container or be released by it: %v", ev)
	}
	if rep, _ := SnapshotResumeReportFrom(res); rep.Mode != SnapshotModeZFS {
		t.Fatalf("mode = %q", rep.Mode)
	}
	// A view that does not cover the container is ignored.
	f2 := newSnapFixture(t)
	f2.item.Settings["no_stop"] = true
	res, _ = f2.h.Backup(WithSnapshotView(context.Background(), &fakeSession{f: &fakeSnapshotter{ev: f2.ev}}, time.Now()), f2.item, t.TempDir(), f2.progress())
	if rep, _ := SnapshotResumeReportFrom(res); rep.Mode != SnapshotModeDisabled {
		t.Fatalf("uncovered view mode = %q", rep.Mode)
	}
}

func TestVaultBtrfsSnapshotsAreNeverArchived(t *testing.T) {
	if !shouldExcludePath("plex/.vault_snap_20261213_104207_1", nil) {
		t.Fatal("a Vault snapshot directory must be excluded")
	}
	if shouldExcludePath("plex/.vault_snap_mine", nil) || shouldExcludePath("plex/data", nil) {
		t.Fatal("ordinary directories must not be excluded")
	}
}

func TestSnapshotSourcesMirrorsTheArchiveFilters(t *testing.T) {
	dir := t.TempDir()
	mounts := []containertypes.MountPoint{
		{Type: mounttypes.TypeBind, Source: filepath.Join(dir, "a"), Destination: "/a"},
		{Type: mounttypes.TypeBind, Source: filepath.Join(dir, "b"), Destination: "/excluded"},
		{Type: mounttypes.TypeTmpfs, Destination: "/tmp"},
		{Type: mounttypes.TypeVolume, Source: "/var/lib/docker/volumes/abc/_data", Name: strings.Repeat("a", 64), Destination: "/anon"},
		{Type: mounttypes.TypeBind, Source: "/etc/passwd", Destination: "/passwd"},
	}
	got := snapshotSources(mounts, []string{"/excluded"}, nil, false, nil)
	if !slices.Equal(got, []string{filepath.Join(dir, "a")}) {
		t.Fatalf("sources = %v", got)
	}
}

func TestManagerSnapshotterAdaptsSnapresume(t *testing.T) {
	h := &ContainerHandler{}
	if _, ok := h.snapshotter().(managerSnapshotter); !ok {
		t.Fatal("nil snapshots must default to snapresume.Default")
	}
	// On a path that is not an Unraid pool the real planner declines.
	_, err := managerSnapshotter{snapresume.New(snapresume.DefaultSystem())}.Plan([]string{t.TempDir()})
	var inel *snapresume.IneligibleError
	if !errors.As(err, &inel) || ineligibleReason(err) == "" {
		t.Fatalf("err = %v", err)
	}
	if ineligibleReason(errors.New("plain")) != "plain" || fsLabel(snapresume.Btrfs) != "btrfs" || fsLabel(snapresume.ZFS) != "ZFS" {
		t.Fatal("labels")
	}
}

// zfsOnlySystem is a minimal snapresume.System: one ZFS dataset
// cache/appdata mounted at /mnt/cache/appdata, every command succeeding.
type zfsOnlySystem struct{ cmds []string }

func (*zfsOnlySystem) EvalSymlinks(p string) (string, error) { return p, nil }
func (*zfsOnlySystem) Stat(string) (snapresume.FileID, error) {
	return snapresume.FileID{IsDir: true}, nil
}
func (*zfsOnlySystem) FSMagic(string) (int64, error)           { return 0x2fc12fc1, nil }
func (*zfsOnlySystem) Getxattr(string, string) ([]byte, error) { return nil, errors.New("none") }
func (*zfsOnlySystem) MountInfo() ([]snapresume.Mount, error) {
	return []snapresume.Mount{{Root: "/", MountPoint: "/mnt/cache/appdata", FSType: "zfs", Source: "cache/appdata"}}, nil
}
func (s *zfsOnlySystem) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	s.cmds = append(s.cmds, name+" "+strings.Join(args, " "))
	return nil, nil
}
func (*zfsOnlySystem) MkdirAll(string, os.FileMode) error   { return nil }
func (*zfsOnlySystem) Remove(string) error                  { return nil }
func (*zfsOnlySystem) DeleteSubvolume(string, string) error { return nil }

func TestManagerSnapshotterTakesAndReleasesRealPlans(t *testing.T) {
	sys := &zfsOnlySystem{}
	plan, err := managerSnapshotter{snapresume.New(sys)}.Plan([]string{"/mnt/cache/appdata/plex"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Filesystem() != snapresume.ZFS {
		t.Fatalf("filesystem = %q", plan.Filesystem())
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := sess.ReadPath("/mnt/cache/appdata/plex"); !ok || !strings.Contains(p, "/.zfs/snapshot/vault_appdata_") {
		t.Fatalf("ReadPath = %q", p)
	}
	sess.Release()
	if len(sys.cmds) != 2 || !strings.HasPrefix(sys.cmds[0], "zfs snapshot cache/appdata@vault_appdata_") || !strings.HasPrefix(sys.cmds[1], "zfs destroy cache/appdata@vault_appdata_") {
		t.Fatalf("commands = %q", sys.cmds)
	}
	// A failing Take surfaces its error.
	failing := &failingRunSystem{zfsOnlySystem: &zfsOnlySystem{}}
	plan, _ = managerSnapshotter{snapresume.New(failing)}.Plan([]string{"/mnt/cache/appdata/plex"})
	if _, err := plan.Take(context.Background()); err == nil {
		t.Fatal("Take must fail when zfs snapshot fails")
	}
}

type failingRunSystem struct{ *zfsOnlySystem }

func (*failingRunSystem) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("exit status 1")
}

// Restarted tells the post-backup auto-update (#801) that this backup took
// the container down and brought it back; Keep running never sets it.
func TestBackupReportsWhetherItRestartedTheContainer(t *testing.T) {
	f := newSnapFixture(t)
	res, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err != nil {
		t.Fatal(err)
	}
	if rep, _ := SnapshotResumeReportFrom(res); !rep.Restarted {
		t.Fatalf("report = %+v, want Restarted", rep)
	}

	f = newSnapFixture(t)
	f.item.Settings["no_stop"] = true
	res, err = f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err != nil {
		t.Fatal(err)
	}
	if rep, _ := SnapshotResumeReportFrom(res); rep.Restarted {
		t.Fatalf("report = %+v, Keep running must not report a restart", rep)
	}
}
