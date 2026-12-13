package snapresume

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestReapOrphansDestroysOnlyVaultSnapshotsNotInUse(t *testing.T) {
	f := zfsHost()
	f.mounts = append(f.mounts,
		Mount{Root: "/", MountPoint: "/mnt/fast", FSType: "btrfs", Source: "/dev/sdb1"},
		Mount{Root: "/", MountPoint: "/run/vault/snap/vault_appdata_20261212_010000_4_0", FSType: "zfs", Source: "cache/appdata@vault_appdata_20261212_010000_4"},
	)
	m := newTestManager(f)
	// In use by a running backup (registered, not yet released): must
	// survive. A live Session also keeps the reaper out entirely.
	m.track("cache/appdata@vault_appdata_20261213_104207_1", 1)
	f.snaps["cache/appdata@vault_appdata_20261213_104207_1"] = true
	for _, s := range []string{
		"cache/appdata@vault_appdata_20261212_010000_4", // orphan
		"cache/appdata@vault_backup_20261212_010000",    // ZFSHandler's own
		"cache/appdata@autosnap_2026-12-12_daily",       // Sanoid
		"cache@vault_appdata_manual",                    // close but not Vault's name
	} {
		f.snaps[s] = true
	}
	f.btrfsLst["/mnt/fast"] = "ID 256 gen 5 top level 5 path appdata/.vault_snap_20261212_010000_2\n" +
		"ID 257 gen 5 top level 5 path appdata/mydata\n" +
		"ID 258 gen 5 top level 5 path .vault_snap_bogus\n"
	f.addPath("/mnt/fast/appdata/.vault_snap_20261212_010000_2")
	f.inodes["/mnt/fast/appdata/.vault_snap_20261212_010000_2"] = btrfsSubvolumeRootIno
	f.snaps["/mnt/fast/appdata/.vault_snap_20261212_010000_2"] = true

	rep := m.ReapOrphans(context.Background())

	if f.snaps["cache/appdata@vault_appdata_20261212_010000_4"] || f.snaps["/mnt/fast/appdata/.vault_snap_20261212_010000_2"] {
		t.Fatalf("orphans survived: %v", f.snaps)
	}
	for _, keep := range []string{"cache/appdata@vault_backup_20261212_010000", "cache/appdata@autosnap_2026-12-12_daily", "cache@vault_appdata_manual", "cache/appdata@vault_appdata_20261213_104207_1"} {
		if !f.snaps[keep] {
			t.Errorf("%s was destroyed", keep)
		}
	}
	if len(rep.Removed) != 3 || len(rep.Errors) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	log := f.commandLog()
	if !slices.Contains(log, "umount /run/vault/snap/vault_appdata_20261212_010000_4_0") {
		t.Fatalf("stale temporary mount not unmounted: %q", log)
	}
	for _, c := range log {
		if strings.Contains(c, "delete") && !strings.HasSuffix(c, ".vault_snap_20261212_010000_2") {
			t.Fatalf("unexpected delete %q", c)
		}
	}
}

func TestReapOrphansSkipsFilesystemsThatAreAbsent(t *testing.T) {
	f := newFakeSystem()
	f.mounts = []Mount{{Root: "/", MountPoint: "/mnt/disk1", FSType: "xfs", Source: "/dev/md1"}}
	rep := newTestManager(f).ReapOrphans(context.Background())
	if len(f.commandLog()) != 0 || len(rep.Removed) != 0 {
		t.Fatalf("commands on a host without ZFS or btrfs: %q", f.commandLog())
	}
}

func TestProbeFilesystem(t *testing.T) {
	if got := newTestManager(zfsHost()).ProbeFilesystem("/mnt/user/appdata"); got != ZFS {
		t.Errorf("zfs appdata probe = %q", got)
	}
	if got := newTestManager(btrfsHost()).ProbeFilesystem("/mnt/user/appdata/plex/config"); got != Btrfs {
		t.Errorf("btrfs appdata probe = %q", got)
	}
	if got := newTestManager(zfsHost()).ProbeFilesystem("/mnt/disk1/media"); got != "" {
		t.Errorf("xfs probe = %q", got)
	}
	if got := New(DefaultSystem()).ProbeFilesystem("/definitely/not/here"); got != "" {
		t.Errorf("missing path probe = %q", got)
	}
}
