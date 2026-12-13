package snapresume

import (
	"strings"
	"testing"
)

// Lines in the real /proc/self/mountinfo format (proc(5)): optional fields
// end at the "-" separator; spaces in a mount point are escaped as \040.
const sampleMountInfo = `22 1 0:21 / / rw,relatime - rootfs rootfs rw
45 22 0:40 / /mnt/cache rw,noatime shared:20 - zfs cache rw,xattr,posixacl
46 45 0:41 / /mnt/cache/appdata rw,noatime shared:21 - zfs cache/appdata rw,xattr,posixacl
47 22 0:42 / /mnt/user rw,nosuid,nodev,noatime shared:22 master:3 - fuse.shfs shfs rw,user_id=0,group_id=0
48 22 0:43 /@data /mnt/fast\040pool rw,noatime - btrfs /dev/nvme0n1p1 rw,ssd,space_cache=v2
bad line
`

func TestParseMountInfo(t *testing.T) {
	mounts, err := ParseMountInfo(strings.NewReader(sampleMountInfo))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 5 {
		t.Fatalf("got %d mounts, want 5 (malformed line skipped): %+v", len(mounts), mounts)
	}
	want := []Mount{
		{Root: "/", MountPoint: "/", FSType: "rootfs", Source: "rootfs"},
		{Root: "/", MountPoint: "/mnt/cache", FSType: "zfs", Source: "cache"},
		{Root: "/", MountPoint: "/mnt/cache/appdata", FSType: "zfs", Source: "cache/appdata"},
		{Root: "/", MountPoint: "/mnt/user", FSType: "fuse.shfs", Source: "shfs"},
		{Root: "/@data", MountPoint: "/mnt/fast pool", FSType: "btrfs", Source: "/dev/nvme0n1p1"},
	}
	for i, w := range want {
		if mounts[i] != w {
			t.Errorf("mount %d = %+v, want %+v", i, mounts[i], w)
		}
	}
}

func TestUnescapeMountField(t *testing.T) {
	cases := map[string]string{
		`/a\040b`:   "/a b",
		`/tab\011x`: "/tab\tx",
		`/back\134`: `/back\`,
		`/end\04`:   `/end\04`,
		`/plain`:    "/plain",
	}
	for in, want := range cases {
		if got := unescapeMountField(in); got != want {
			t.Errorf("unescapeMountField(%q) = %q, want %q", in, got, want)
		}
	}
}
