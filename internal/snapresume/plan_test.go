package snapresume

import (
	"errors"
	"strings"
	"testing"
)

func TestPlanSharesOneZFSSnapshotAcrossMountsOfADataset(t *testing.T) {
	m := newTestManager(zfsHost())
	plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config", "/mnt/cache/appdata/plex/db"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.Filesystem() != ZFS {
		t.Fatalf("filesystem = %q, want zfs", plan.Filesystem())
	}
	if got := plan.Targets(); len(got) != 1 || got[0] != "cache/appdata" {
		t.Fatalf("targets = %v, want one snapshot of cache/appdata", got)
	}
}

func TestPlanDeclinesIneligibleContainersWithAReason(t *testing.T) {
	cases := []struct {
		name    string
		host    func() *fakeSystem
		sources []string
		reason  string
	}{
		{"array share on xfs", zfsHost, []string{"/mnt/cache/appdata/plex/config", "/mnt/disk1/media"}, "/mnt/disk1/media is on a filesystem that is not ZFS or btrfs"},
		{"multi-disk shfs share", func() *fakeSystem {
			f := zfsHost()
			f.xattrs["/mnt/user/media|system.LOCATIONS"] = "disk1,disk2"
			return f
		}, []string{"/mnt/user/media"}, "spans 2 disks or pools (disk1, disk2)"},
		{"shfs without locations", zfsHost, []string{"/mnt/user/media"}, "cannot read system.LOCATIONS"},
		{"nested mount", func() *fakeSystem {
			f := zfsHost()
			f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: "/mnt/cache/appdata/plex/db/transcode", FSType: "tmpfs", Source: "tmpfs"})
			return f
		}, []string{"/mnt/cache/appdata/plex/db"}, "nested mount /mnt/cache/appdata/plex/db/transcode"},
		{"outside Unraid storage", func() *fakeSystem {
			f := zfsHost()
			f.addPath("/var/lib/docker/volumes/x/_data")
			f.magic["/var/lib/docker"] = btrfsSuperMagic
			return f
		}, []string{"/var/lib/docker/volumes/x/_data"}, "is not on an Unraid pool"},
		{"unresolvable", zfsHost, []string{"/mnt/cache/appdata/missing"}, "cannot resolve /mnt/cache/appdata/missing"},
		{"pool root", zfsHost, []string{"/mnt/cache"}, "is a pool root"},
		{"zfs without mount entry", func() *fakeSystem {
			f := zfsHost()
			f.mounts = f.mounts[:1]
			return f
		}, []string{"/mnt/cache/appdata/plex/db"}, "no ZFS mount"},
		{"mixed filesystems", func() *fakeSystem {
			f := zfsHost()
			f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: "/mnt/fast", FSType: "btrfs", Source: "/dev/sdb1"})
			f.magic["/mnt/fast"] = btrfsSuperMagic
			f.inodes["/mnt/fast"] = btrfsSubvolumeRootIno
			f.inodes["/mnt/fast/appdata"] = btrfsSubvolumeRootIno
			f.addPath("/mnt/fast/appdata/x")
			return f
		}, []string{"/mnt/cache/appdata/plex/db", "/mnt/fast/appdata/x"}, "span ZFS and btrfs"},
		{"inside a vault snapshot", func() *fakeSystem {
			f := zfsHost()
			f.addPath("/mnt/cache/appdata/.vault_snap_20261213_104207_1/x")
			return f
		}, []string{"/mnt/cache/appdata/.vault_snap_20261213_104207_1/x"}, "inside a snapshot"},
		{"no volumes", zfsHost, nil, "no volumes to snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTestManager(tc.host()).Plan(tc.sources)
			var inel *IneligibleError
			if !errors.As(err, &inel) {
				t.Fatalf("Plan error = %v, want IneligibleError", err)
			}
			if !strings.Contains(inel.Reason, tc.reason) {
				t.Fatalf("reason = %q, want it to contain %q", inel.Reason, tc.reason)
			}
		})
	}
}

func TestPlanAcceptsSingleLocationShfsShare(t *testing.T) {
	m := newTestManager(btrfsHost())
	plan, err := m.Plan([]string{"/mnt/user/appdata/plex/config", "/mnt/user/appdata/sonarr"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.Filesystem() != Btrfs {
		t.Fatalf("filesystem = %q, want btrfs", plan.Filesystem())
	}
	if got := plan.Targets(); len(got) != 1 || got[0] != "/mnt/fast/appdata" {
		t.Fatalf("targets = %v, want the share's subvolume once", got)
	}
}

func TestPlanDeclinesNestedBtrfsSubvolume(t *testing.T) {
	f := btrfsHost()
	f.btrfsLst["/mnt/fast"] = "ID 257 gen 9 top level 5 path appdata/plex/config/cache\n" +
		"ID 258 gen 9 top level 5 path appdata/.vault_snap_20261212_010000_3\n"
	_, err := newTestManager(f).Plan([]string{"/mnt/fast/appdata/plex/config"})
	var inel *IneligibleError
	if !errors.As(err, &inel) || !strings.Contains(inel.Reason, "nested btrfs subvolume /mnt/fast/appdata/plex/config/cache") {
		t.Fatalf("Plan error = %v, want nested subvolume decline", err)
	}
	// A Vault snapshot elsewhere in the share is not a nested subvolume of
	// the container's data.
	f.btrfsLst["/mnt/fast"] = "ID 258 gen 9 top level 5 path appdata/.vault_snap_20261212_010000_3\n"
	if _, err := newTestManager(f).Plan([]string{"/mnt/fast/appdata"}); err != nil {
		t.Fatalf("Plan with only a Vault snapshot below: %v", err)
	}
}

func TestPlanIgnoresZFSSnapshotAutomounts(t *testing.T) {
	f := zfsHost()
	f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: "/mnt/cache/appdata/.zfs/snapshot/daily", FSType: "zfs", Source: "cache/appdata@daily"})
	if _, err := newTestManager(f).Plan([]string{"/mnt/cache/appdata"}); err != nil {
		t.Fatalf("Plan: %v", err)
	}
}

func TestParseLocations(t *testing.T) {
	cases := map[string][]string{
		"cache":            {"cache"},
		"cache\x00":        {"cache"},
		"disk1,disk2":      {"disk1", "disk2"},
		" disk1 , cache ,": {"disk1", "cache"},
		"":                 nil,
	}
	for in, want := range cases {
		got := parseLocations([]byte(in))
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("parseLocations(%q) = %v, want %v", in, got, want)
		}
	}
}
