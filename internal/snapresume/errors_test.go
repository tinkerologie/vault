package snapresume

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func failing(match func(name string, args []string) bool, stderr string) func(string, []string) error {
	return func(name string, args []string) error {
		if match(name, args) {
			return &CommandError{Name: name, Args: args, Stderr: stderr, Err: errors.New("exit status 1")}
		}
		return nil
	}
}

func TestReapOrphansReportsFailuresAndKeepsGoing(t *testing.T) {
	f := zfsHost()
	f.mounts = append(f.mounts,
		Mount{Root: "/", MountPoint: "/mnt/fast", FSType: "btrfs", Source: "/dev/sdb1"},
		Mount{Root: "/", MountPoint: "/run/vault/snap/vault_appdata_20261212_010000_4_0", FSType: "zfs", Source: "cache/appdata@vault_appdata_20261212_010000_4"},
		Mount{Root: "/", MountPoint: "/run/vault/snap/not-ours", FSType: "tmpfs", Source: "tmpfs"},
	)
	f.snaps["cache/appdata@vault_appdata_20261212_010000_4"] = true
	f.failRun = func(name string, args []string) error {
		switch {
		case name == "umount", name == "btrfs":
			return &CommandError{Name: name, Args: args, Stderr: "boom", Err: errors.New("exit status 32")}
		case name == "zfs" && args[0] == "destroy":
			return &CommandError{Name: name, Args: args, Stderr: "snapshot is cloned", Err: errors.New("exit status 1")}
		}
		return nil
	}
	rep := newTestManager(f).ReapOrphans(context.Background())
	if len(rep.Removed) != 0 || len(rep.Errors) != 3 {
		t.Fatalf("report = %+v, want 3 errors (umount, destroy, btrfs list)", rep)
	}
	for _, c := range f.commandLog() {
		if strings.Contains(c, "not-ours") {
			t.Fatalf("touched a mount that is not Vault's: %q", c)
		}
	}
	// zfs list itself failing.
	f2 := zfsHost()
	f2.failRun = failing(func(n string, a []string) bool { return n == "zfs" }, "no pools")
	if rep := newTestManager(f2).ReapOrphans(context.Background()); len(rep.Errors) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	// Mount table unreadable on this platform: nothing to do, no error.
	if rep := New(stubMountInfo{fakeSystem: newFakeSystem(), err: ErrUnsupported}).ReapOrphans(context.Background()); len(rep.Errors) != 0 {
		t.Fatalf("unsupported platform report = %+v", rep)
	}
	if rep := New(stubMountInfo{fakeSystem: newFakeSystem(), err: errors.New("eio")}).ReapOrphans(context.Background()); len(rep.Errors) != 1 {
		t.Fatalf("unreadable mount table report = %+v", rep)
	}
}

type stubMountInfo struct {
	*fakeSystem
	err error
}

func (s stubMountInfo) MountInfo() ([]Mount, error) { return nil, s.err }

func TestPlanFailsWhenTheMountTableIsUnreadable(t *testing.T) {
	_, err := New(stubMountInfo{fakeSystem: zfsHost(), err: ErrUnsupported}).Plan([]string{"/mnt/cache/appdata/plex"})
	var inel *IneligibleError
	if !errors.As(err, &inel) || !strings.Contains(inel.Reason, "mount table") {
		t.Fatalf("err = %v", err)
	}
	if got := New(stubMountInfo{fakeSystem: zfsHost(), err: ErrUnsupported}).ProbeFilesystem("/mnt/cache/appdata"); got != "" {
		t.Fatalf("probe = %q", got)
	}
}

func TestPlanDeclinesMoreEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		host   func() *fakeSystem
		src    string
		reason string
	}{
		{"relative", zfsHost, "appdata/plex", "not an absolute path"},
		{"shfs on a fuse-less host", func() *fakeSystem {
			f := zfsHost()
			delete(f.magic, "/mnt/user")
			return f
		}, "/mnt/user/media", "not an Unraid user share"},
		{"shfs bad location", func() *fakeSystem {
			f := zfsHost()
			f.xattrs["/mnt/user/media|system.LOCATIONS"] = "user"
			return f
		}, "/mnt/user/media", "unexpected location"},
		{"shfs location without the path", func() *fakeSystem {
			f := zfsHost()
			f.xattrs["/mnt/user/media|system.LOCATIONS"] = "cache"
			return f
		}, "/mnt/user/media", "does not resolve"},
		{"unknown filesystem", func() *fakeSystem {
			f := zfsHost()
			f.addPath("/mnt/nvme/appdata/x")
			return f
		}, "/mnt/nvme/appdata/x", "cannot identify the filesystem"},
		{"odd dataset name", func() *fakeSystem {
			f := zfsHost()
			f.mounts[2].Source = "-rf"
			return f
		}, "/mnt/cache/appdata/plex", "unexpected dataset name"},
		{"btrfs without subvolume root", func() *fakeSystem {
			f := btrfsHost()
			delete(f.inodes, "/mnt/fast")
			delete(f.inodes, "/mnt/fast/appdata")
			return f
		}, "/mnt/fast/appdata/sonarr", "cannot find the btrfs subvolume"},
		{"btrfs stat failure", func() *fakeSystem {
			f := btrfsHost()
			f.statErr["/mnt/fast/appdata/sonarr"] = errors.New("eio")
			return f
		}, "/mnt/fast/appdata/sonarr", "cannot find the btrfs subvolume"},
		{"btrfs pool root", btrfsHost, "/mnt/fast", "is a pool root"},
		{"btrfs list fails", func() *fakeSystem {
			f := btrfsHost()
			f.failRun = failing(func(n string, _ []string) bool { return n == "btrfs" }, "perm")
			return f
		}, "/mnt/fast/appdata/sonarr", "cannot list btrfs subvolumes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTestManager(tc.host()).Plan([]string{tc.src})
			var inel *IneligibleError
			if !errors.As(err, &inel) || !strings.Contains(inel.Reason, tc.reason) {
				t.Fatalf("err = %v, want %q", err, tc.reason)
			}
		})
	}
}

func TestBtrfsSubvolumeOfItsOwnIsSnapshotInPlace(t *testing.T) {
	f := btrfsHost()
	f.inodes["/mnt/fast/appdata/plex"] = btrfsSubvolumeRootIno
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/fast/appdata/plex/config"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Release()
	const snap = "/mnt/fast/appdata/plex/.vault_snap_20261213_104207_1"
	if got, _ := sess.ReadPath("/mnt/fast/appdata/plex/config"); got != snap+"/config" {
		t.Fatalf("ReadPath = %q", got)
	}
}

func TestListSubvolumesMapsAMountedSubvolume(t *testing.T) {
	f := newFakeSystem()
	f.btrfsLst["/mnt/pool"] = "ID 256 gen 1 top level 5 path @data\n" +
		"ID 257 gen 1 top level 256 path @data/appdata/x\n" +
		"ID 258 gen 1 top level 5 path @other/y\n" +
		"garbage\n"
	got, err := newTestManager(f).listSubvolumes(context.Background(), Mount{Root: "/@data", MountPoint: "/mnt/pool", FSType: "btrfs"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "/mnt/pool,/mnt/pool/appdata/x" {
		t.Fatalf("paths = %v", got)
	}
	f.btrfsLst["/mnt/pool"] = "ID 257 gen 1 top level 5 path ../../etc\n"
	if _, err := newTestManager(f).listSubvolumes(context.Background(), Mount{Root: "/", MountPoint: "/mnt/pool"}); err == nil {
		t.Fatal("a path escaping the mount must be an error")
	}
}

func TestTakeFailures(t *testing.T) {
	t.Run("btrfs snapshot fails but leaves a subvolume", func(t *testing.T) {
		f := btrfsHost()
		f.failRun = func(name string, args []string) error {
			if name == "btrfs" && args[1] == "snapshot" {
				dst := args[len(args)-1]
				f.exists[dst] = true
				f.inodes[dst] = btrfsSubvolumeRootIno
				return &CommandError{Name: name, Args: args, Stderr: "no space", Err: errors.New("exit status 1")}
			}
			return nil
		}
		m := newTestManager(f)
		plan, err := m.Plan([]string{"/mnt/fast/appdata/sonarr"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plan.Take(context.Background()); err == nil {
			t.Fatal("Take must fail")
		}
		log := f.commandLog()
		if last := log[len(log)-1]; !strings.HasPrefix(last, "delete-subvolume /mnt/fast/appdata .vault_snap_") {
			t.Fatalf("partial snapshot not deleted: %q", log)
		}
	})
	t.Run("zfs mount fails", func(t *testing.T) {
		f := zfsHost()
		f.snapdirDisabled = true
		f.failRun = failing(func(n string, _ []string) bool { return n == "mount" }, "permission denied")
		m := newTestManager(f)
		plan, _ := m.Plan([]string{"/mnt/cache/appdata/plex"})
		if _, err := plan.Take(context.Background()); err == nil || !strings.Contains(err.Error(), "mounting ZFS snapshot") {
			t.Fatalf("err = %v", err)
		}
		if len(f.snaps) != 0 {
			t.Fatalf("snapshot leaked: %v", f.snaps)
		}
	})
	t.Run("release logs failures", func(t *testing.T) {
		f := zfsHost()
		f.snapdirDisabled = true
		m := newTestManager(f)
		plan, _ := m.Plan([]string{"/mnt/cache/appdata/plex"})
		sess, err := plan.Take(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		f.failRun = failing(func(n string, _ []string) bool { return n == "umount" || n == "zfs" }, "dataset is busy")
		busyRetryDelay = 0
		sess.Release() // must not panic or block; the reaper gets it later
		if m.activeCount() != 0 {
			t.Fatal("released snapshots must no longer count as active")
		}
	})
}

func TestDeleteBtrfsReportsCommandAndStatFailures(t *testing.T) {
	f := btrfsHost()
	p := "/mnt/fast/appdata/.vault_snap_20261213_104207_9"
	m := newTestManager(f)
	if err := m.deleteBtrfs(context.Background(), p); err == nil {
		t.Fatal("missing path must fail")
	}
	f.addPath(p)
	f.inodes[p] = btrfsSubvolumeRootIno
	f.statErr[p] = errors.New("eio")
	if err := m.deleteBtrfs(context.Background(), p); err == nil {
		t.Fatal("stat failure must fail")
	}
	delete(f.statErr, p)
	f.deleteErr = errors.New("device or resource busy")
	if err := m.deleteBtrfs(context.Background(), p); err == nil || !strings.Contains(err.Error(), "deleting btrfs snapshot") {
		t.Fatalf("err = %v", err)
	}
}

func TestDestroyZFSTreatsAGoneSnapshotAsDestroyed(t *testing.T) {
	f := zfsHost()
	if err := newTestManager(f).destroyZFS(context.Background(), "cache/appdata", "vault_appdata_20261213_104207_1"); err != nil {
		t.Fatalf("destroy of a missing snapshot: %v", err)
	}
	f.failRun = failing(func(n string, _ []string) bool { return true }, "permission denied")
	if err := newTestManager(f).destroyZFS(context.Background(), "cache/appdata", "vault_appdata_20261213_104207_1"); err == nil {
		t.Fatal("a plain failure must be reported")
	}
}
