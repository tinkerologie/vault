package snapresume

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Review findings on #799: each test pins one safety rule.

func wantIneligible(t *testing.T, err error, reason string) {
	t.Helper()
	var inel *IneligibleError
	if !errors.As(err, &inel) || !strings.Contains(inel.Reason, reason) {
		t.Fatalf("err = %v, want IneligibleError containing %q", err, reason)
	}
}

// A bind mount of a dataset subdirectory (mountinfo Root != "/") has no
// .zfs at its mount point, and the snapshot's root is the dataset root,
// not the bind point: reading <snapshot>/<rel> would archive a different
// directory under the original keys. Such a source is declined.
func TestPlanDeclinesAZFSMountOfPartOfADataset(t *testing.T) {
	f := zfsHost()
	f.mounts = append(f.mounts, Mount{Root: "/sub", MountPoint: "/mnt/cache/elsewhere", FSType: "zfs", Source: "cache/appdata"})
	f.addPath("/mnt/cache/elsewhere/config")
	_, err := newTestManager(f).Plan([]string{"/mnt/cache/elsewhere/config"})
	wantIneligible(t, err, "mounts only /sub of dataset cache/appdata")
}

// btrfsTopLevelHost is the default Unraid btrfs layout: shares are plain
// directories in the pool's top-level subvolume.
func btrfsTopLevelHost() *fakeSystem {
	f := btrfsHost()
	delete(f.inodes, "/mnt/fast/appdata")
	f.btrfsLst = map[string]string{}
	return f
}

// Snapshotting the pool's top level would capture every share, docker.img
// and vdisks, inside a user share the mover can walk. Declined.
func TestPlanDeclinesABtrfsShareThatIsNotItsOwnSubvolume(t *testing.T) {
	_, err := newTestManager(btrfsTopLevelHost()).Plan([]string{"/mnt/user/appdata/plex/config"})
	wantIneligible(t, err, "appdata is not its own btrfs subvolume")
}

// Eligibility is read again after the stop, right before the snapshot: a
// share the mover spread to the array meanwhile is not snapshotted.
func TestTakeRechecksEligibilityImmediatelyBeforeSnapshotting(t *testing.T) {
	f := btrfsHost()
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config"})
	if err != nil {
		t.Fatal(err)
	}
	f.xattrs["/mnt/user/appdata/plex/config|system.LOCATIONS"] = "fast,disk1"
	_, err = plan.Take(context.Background())
	wantIneligible(t, err, "changed after the container stopped")
	for _, c := range f.commandLog() {
		if strings.Contains(c, "snapshot -r") {
			t.Fatalf("a snapshot was taken after eligibility changed: %q", c)
		}
	}

	g := zfsHost()
	m = newTestManager(g)
	plan, err = m.Plan([]string{"/mnt/user/appdata/plex/config"})
	if err != nil {
		t.Fatal(err)
	}
	g.links["/mnt/user/appdata"] = "/mnt/disk1/media"
	_, err = plan.Take(context.Background())
	wantIneligible(t, err, "changed after the container stopped")
	if len(g.commandLog()) != 0 {
		t.Fatalf("commands ran: %q", g.commandLog())
	}
}

// A snapshot is registered as in use before its create command runs, so a
// concurrent reaper can never see it unprotected.
func TestSnapshotIsProtectedBeforeItsCreateCommandRuns(t *testing.T) {
	for name, host := range map[string]func() *fakeSystem{"zfs": zfsHost, "btrfs": btrfsHost} {
		t.Run(name, func(t *testing.T) {
			f := host()
			m := newTestManager(f)
			var protected, sawCreate bool
			f.failRun = func(bin string, args []string) error {
				if (bin == "zfs" && args[0] == "snapshot") || (bin == "btrfs" && len(args) > 1 && args[1] == "snapshot") {
					sawCreate = true
					protected = m.isActive(args[len(args)-1])
				}
				return nil
			}
			plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config"})
			if err != nil {
				t.Fatal(err)
			}
			sess, err := plan.Take(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			sess.Release()
			if !sawCreate || !protected {
				t.Fatalf("create ran = %v, protected during create = %v", sawCreate, protected)
			}
			if m.activeCount() != 0 {
				t.Fatalf("registry not empty after release")
			}
		})
	}
}

// A failed create leaves nothing registered.
func TestFailedCreateIsUnregistered(t *testing.T) {
	f := zfsHost()
	f.failRun = func(bin string, args []string) error {
		if bin == "zfs" && args[0] == "snapshot" {
			return &CommandError{Name: bin, Args: args, Stderr: "out of space", Err: errors.New("exit status 1")}
		}
		return nil
	}
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Take(context.Background()); err == nil {
		t.Fatal("Take succeeded")
	}
	if m.activeCount() != 0 {
		t.Fatal("a failed create stayed registered")
	}
}

// The daemon-start reaper waits for live sessions instead of racing them.
func TestReapWaitsForLiveSessions(t *testing.T) {
	f := zfsHost()
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan ReapReport, 1)
	go func() { done <- m.ReapOrphans(context.Background()) }()
	select {
	case <-done:
		t.Fatal("the reaper ran while a session was live")
	case <-time.After(100 * time.Millisecond):
	}
	sess.Release()
	select {
	case rep := <-done:
		if len(rep.Errors) != 0 || len(rep.Removed) != 0 {
			t.Fatalf("reap after release = %+v", rep)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reaper did not run after the session was released")
	}
}

// A reaper whose context ends while a session is live gives up cleanly.
func TestReapGivesUpWhileSessionsStayLive(t *testing.T) {
	m := newTestManager(zfsHost())
	plan, err := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rep := m.ReapOrphans(ctx)
	if len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0].Error(), "in use") {
		t.Fatalf("rep = %+v", rep)
	}
}

// btrfs snapshots are deleted through the held-directory call, never by
// re-resolving a path with the btrfs CLI.
func TestBtrfsDeleteGoesThroughTheHeldDirectoryCall(t *testing.T) {
	f := btrfsHost()
	m := newTestManager(f)
	const p = "/mnt/fast/appdata/.vault_snap_20261213_104207_9"
	f.addPath(p)
	f.inodes[p] = btrfsSubvolumeRootIno
	if err := m.deleteBtrfs(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got := f.commandLog(); len(got) != 1 || got[0] != "delete-subvolume /mnt/fast/appdata .vault_snap_20261213_104207_9" {
		t.Fatalf("commands = %q", got)
	}
}

// Every way the re-check can find a changed host is a decline.
func TestTakeRecheckDeclinesEveryKindOfChange(t *testing.T) {
	cases := map[string]struct {
		host   func() *fakeSystem
		src    string
		change func(f *fakeSystem)
		reason string
	}{
		"mount table unreadable": {zfsHost, "/mnt/cache/appdata/plex/db", func(f *fakeSystem) { f.mounts = nil }, "has no ZFS mount"},
		"now another dataset": {zfsHost, "/mnt/cache/appdata/plex/db", func(f *fakeSystem) {
			f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: "/mnt/cache/appdata/plex", FSType: "zfs", Source: "cache/appdata/plex"})
		}, "it now resolves to /mnt/cache/appdata/plex/db"},
		"nested subvolume appeared": {btrfsHost, "/mnt/fast/appdata/plex/config", func(f *fakeSystem) {
			f.btrfsLst["/mnt/fast"] += "ID 300 gen 9 top level 256 path appdata/plex/config/cache\n"
		}, "eligibility changed after the container stopped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := tc.host()
			m := newTestManager(f)
			plan, err := m.Plan([]string{tc.src})
			if err != nil {
				t.Fatal(err)
			}
			tc.change(f)
			_, err = plan.Take(context.Background())
			wantIneligible(t, err, tc.reason)
			if m.activeCount() != 0 {
				t.Fatal("registry not empty")
			}
		})
	}
}

// A mount table that cannot be read at all is a decline, and the reaper
// lock is released so later sessions and reaps still run.
func TestTakeRecheckWithoutAMountTable(t *testing.T) {
	f := zfsHost()
	m := newTestManager(&mountInfoFails{fakeSystem: f})
	plan, err := newTestManager(f).Plan([]string{"/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	plan.m = m
	_, err = plan.Take(context.Background())
	wantIneligible(t, err, "cannot read the mount table after the container stopped")
	if rep := m.ReapOrphans(context.Background()); len(rep.Errors) != 1 || strings.Contains(rep.Errors[0].Error(), "in use") {
		t.Fatalf("reaper after a declined Take = %+v", rep)
	}
	if reasonOf(errors.New("plain")) != "plain" {
		t.Fatal("reasonOf")
	}
}

type mountInfoFails struct{ *fakeSystem }

func (*mountInfoFails) MountInfo() ([]Mount, error) { return nil, errors.New("proc unavailable") }
