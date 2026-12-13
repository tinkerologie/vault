package snapresume

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestTakeZFSReadsThroughDotZFSAndDestroysOnRelease(t *testing.T) {
	f := zfsHost()
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config", "/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	const snap = "cache/appdata@vault_appdata_20261213_104207_1"
	if !f.snaps[snap] {
		t.Fatalf("snapshots = %v, want %s", f.snaps, snap)
	}
	got, ok := sess.ReadPath("/mnt/user/appdata/plex/config")
	if want := "/mnt/cache/appdata/.zfs/snapshot/vault_appdata_20261213_104207_1/plex/config"; !ok || got != want {
		t.Fatalf("ReadPath = %q, %v; want %q", got, ok, want)
	}
	if _, ok := sess.ReadPath("/mnt/cache/appdata/other"); ok {
		t.Fatal("ReadPath of an unplanned source must report false")
	}
	if sess.Filesystem() != ZFS {
		t.Fatalf("Filesystem = %q", sess.Filesystem())
	}
	sess.Release()
	sess.Release() // idempotent
	if len(f.snaps) != 0 {
		t.Fatalf("snapshots left after Release: %v", f.snaps)
	}
	want := []string{
		"zfs snapshot " + snap,
		"zfs destroy " + snap,
	}
	if got := f.commandLog(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestTakeZFSMountsTheSnapshotWhenSnapdirIsDisabled(t *testing.T) {
	f := zfsHost()
	f.snapdirDisabled = true
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	const name = "vault_appdata_20261213_104207_1"
	dir := "/run/vault/snap/" + name + "_0"
	if got, _ := sess.ReadPath("/mnt/cache/appdata/plex/db"); got != dir+"/plex/db" {
		t.Fatalf("ReadPath = %q, want under %s", got, dir)
	}
	sess.Release()
	want := []string{
		"zfs snapshot cache/appdata@" + name,
		"mount -t zfs -o ro cache/appdata@" + name + " " + dir,
		"umount " + dir,
		"zfs destroy cache/appdata@" + name,
	}
	if got := f.commandLog(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if !slices.Contains(f.removed, dir) {
		t.Fatalf("temporary mount point %s not removed: %v", dir, f.removed)
	}
}

func TestTakeCleansUpPartialSnapshotsWhenOneFails(t *testing.T) {
	f := zfsHost()
	f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: "/mnt/cache/system", FSType: "zfs", Source: "cache/system"})
	f.addPath("/mnt/cache/system/x")
	f.failRun = func(name string, args []string) error {
		if name == "zfs" && args[0] == "snapshot" && strings.HasPrefix(args[1], "cache/system@") {
			return &CommandError{Name: name, Args: args, Stderr: "out of space", Err: errors.New("exit status 1")}
		}
		return nil
	}
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/cache/appdata/plex/db", "/mnt/cache/system/x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Take(context.Background()); err == nil || !strings.Contains(err.Error(), "out of space") {
		t.Fatalf("Take error = %v, want the snapshot failure", err)
	}
	if len(f.snaps) != 0 {
		t.Fatalf("partial snapshots left behind: %v", f.snaps)
	}
	if m.activeCount() != 0 {
		t.Fatal("failed Take left snapshots registered as active")
	}
}

func TestReleaseIsCancellationImmune(t *testing.T) {
	f := zfsHost()
	m := newTestManager(f)
	plan, _ := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	ctx, cancel := context.WithCancel(context.Background())
	sess, err := plan.Take(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the Backup Run is cancelled while archiving
	sess.Release()
	if len(f.snaps) != 0 {
		t.Fatalf("cancelled run leaked snapshots: %v", f.snaps)
	}
}

func TestReleaseFallsBackToDeferredDestroyWhenBusy(t *testing.T) {
	f := zfsHost()
	busyRetryDelay = 0
	f.failRun = func(name string, args []string) error {
		if name == "zfs" && args[0] == "destroy" && args[1] != "-d" {
			return &CommandError{Name: name, Args: args, Stderr: "cannot destroy snapshot cache/appdata@x: dataset is busy", Err: errors.New("exit status 1")}
		}
		return nil
	}
	m := newTestManager(f)
	plan, _ := m.Plan([]string{"/mnt/cache/appdata/plex/db"})
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sess.Release()
	log := f.commandLog()
	if last := log[len(log)-1]; last != "zfs destroy -d cache/appdata@vault_appdata_20261213_104207_1" {
		t.Fatalf("last command = %q, want the deferred destroy", last)
	}
	for _, c := range log {
		if strings.Contains(c, " -r") || strings.Contains(c, " -R") {
			t.Fatalf("recursive destroy issued: %q", c)
		}
	}
}

func TestTakeBtrfsSnapshotsInsideTheShareSubvolume(t *testing.T) {
	f := btrfsHost()
	m := newTestManager(f)
	plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config", "/mnt/user/appdata/sonarr"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	const snap = "/mnt/fast/appdata/.vault_snap_20261213_104207_1"
	if got, _ := sess.ReadPath("/mnt/user/appdata/sonarr"); got != snap+"/sonarr" {
		t.Fatalf("ReadPath = %q", got)
	}
	sess.Release()
	want := []string{
		"btrfs subvolume list /mnt/fast", // Plan
		"btrfs subvolume list /mnt/fast", // re-check after the stop
		"btrfs subvolume snapshot -r /mnt/fast/appdata " + snap,
		"delete-subvolume /mnt/fast/appdata .vault_snap_20261213_104207_1",
	}
	if got := f.commandLog(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestBtrfsDeleteRefusesAnythingButAVaultSnapshot(t *testing.T) {
	f := btrfsHost()
	m := newTestManager(f)
	f.addPath("/mnt/fast/appdata/.vault_snap_20261213_104207_9")
	f.inodes["/mnt/fast/appdata/.vault_snap_20261213_104207_9"] = btrfsSubvolumeRootIno
	f.addPath("/mnt/fast/appdata/.vault_snap_20261213_104207_8") // a plain directory
	f.addPath("/mnt/fast/appdata/link-target")
	f.inodes["/mnt/fast/appdata/link-target"] = btrfsSubvolumeRootIno
	f.links["/mnt/fast/appdata/.vault_snap_20261213_104207_7"] = "/mnt/fast/appdata/link-target"
	f.addPath("/mnt/fast/appdata/.vault_snap_20261213_104207_7")
	cases := map[string]string{
		"/mnt/fast/appdata/plex":                                     "not a Vault snapshot name",
		"/mnt/fast/appdata/.vault_snap_x":                            "not a Vault snapshot name",
		"relative/.vault_snap_20261213_104207_9":                     "not a clean absolute path",
		"/mnt/fast/appdata/.vault_snap_20261213_104207_8":            "not a btrfs subvolume",
		"/mnt/fast/appdata/.vault_snap_20261213_104207_7":            "resolves elsewhere",
		"/mnt/fast/appdata/../appdata/.vault_snap_20261213_104207_9": "not a clean absolute path",
	}
	for p, want := range cases {
		if err := m.deleteBtrfs(context.Background(), p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("deleteBtrfs(%q) = %v, want %q", p, err, want)
		}
	}
	if err := m.deleteBtrfs(context.Background(), "/mnt/fast/appdata/.vault_snap_20261213_104207_9"); err != nil {
		t.Fatalf("deleteBtrfs of a real Vault snapshot: %v", err)
	}
	for _, c := range f.commandLog() {
		if c != "delete-subvolume /mnt/fast/appdata .vault_snap_20261213_104207_9" {
			t.Fatalf("unexpected command %q", c)
		}
	}
}

func TestDestroyZFSRefusesAnythingButAVaultSnapshot(t *testing.T) {
	f := zfsHost()
	m := newTestManager(f)
	for _, bad := range [][2]string{
		{"cache/appdata", "vault_backup_20261213_104207_1"},
		{"cache/appdata", "autosnap_2026"},
		{"cache/appdata", ""},
		{"-r", "vault_appdata_20261213_104207_1"},
		{"cache/appdata@x", "vault_appdata_20261213_104207_1"},
	} {
		if err := m.destroyZFS(context.Background(), bad[0], bad[1]); err == nil {
			t.Errorf("destroyZFS(%q, %q) succeeded", bad[0], bad[1])
		}
	}
	if got := f.commandLog(); len(got) != 0 {
		t.Fatalf("commands ran for refused destroys: %q", got)
	}
}

func TestSnapshotNamesAreUniqueWithinASecond(t *testing.T) {
	m := newTestManager(zfsHost())
	a, b := m.nextName(), m.nextName()
	if a == b || !zfsSnapRE.MatchString(ZFSPrefix+a) || !btrfsSnapRE.MatchString(BtrfsPrefix+b) {
		t.Fatalf("names %q, %q", a, b)
	}
}
