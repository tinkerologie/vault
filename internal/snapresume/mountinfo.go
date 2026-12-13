package snapresume

import (
	"bufio"
	"io"
	"strings"
)

// Mount is one line of /proc/self/mountinfo, reduced to the fields
// Snapshot-and-Resume needs.
type Mount struct {
	// Root is the path inside the filesystem that is mounted (field 4); for
	// btrfs it names the mounted subvolume ("/" for the top level).
	Root string
	// MountPoint is where it is mounted (field 5).
	MountPoint string
	// FSType is the filesystem type after the "-" separator ("zfs",
	// "btrfs", "fuse.shfs").
	FSType string
	// Source is the mount source: the dataset name for ZFS, the device for
	// btrfs.
	Source string
}

// maxMountInfoLine bounds one mountinfo line; real lines are far shorter.
const maxMountInfoLine = 64 << 10

// ParseMountInfo parses the proc(5) mountinfo format. Malformed lines are
// skipped rather than failing the whole read.
func ParseMountInfo(r io.Reader) ([]Mount, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxMountInfoLine)
	var out []Mount
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		// id parent major:minor root mountpoint options [optional...] - fstype source superoptions
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if len(fields) < 7 || sep < 0 || sep+2 >= len(fields) {
			continue
		}
		out = append(out, Mount{
			Root:       unescapeMountField(fields[3]),
			MountPoint: unescapeMountField(fields[4]),
			FSType:     fields[sep+1],
			Source:     unescapeMountField(fields[sep+2]),
		})
	}
	return out, sc.Err()
}

// unescapeMountField decodes the kernel's octal escapes (\040 space, \011
// tab, \012 newline, \134 backslash).
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }
