package snapresume

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// checkNestedSubvolumes declines a btrfs plan when a subvolume other than
// a Vault snapshot sits below any source: a snapshot is not recursive and
// would archive it as an empty directory.
func (m *Manager) checkNestedSubvolumes(p *Plan, realBySource map[string]string, mounts []Mount) error {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	listed := map[string][]string{}
	for src, ref := range p.sources {
		t := p.targets[ref.target]
		mnt, _ := containingMount(t.subvol, mounts)
		subs, ok := listed[mnt.MountPoint]
		if !ok {
			var err error
			if subs, err = m.listSubvolumes(ctx, mnt); err != nil {
				return ineligible("cannot list btrfs subvolumes of %s: %v", mnt.MountPoint, err)
			}
			listed[mnt.MountPoint] = subs
		}
		real := realBySource[src]
		for _, sub := range subs {
			if sub != real && isUnder(sub, real) && !IsVaultSnapshotName(filepath.Base(sub)) {
				return ineligible("%s has a nested btrfs subvolume %s; a snapshot would miss its contents", src, sub)
			}
		}
	}
	return nil
}

// listSubvolumes returns the absolute paths, reachable through mnt, of
// every subvolume in mnt's filesystem. `btrfs subvolume list` prints paths
// relative to the filesystem's top level; mnt.Root says which subvolume is
// mounted at mnt.MountPoint.
func (m *Manager) listSubvolumes(ctx context.Context, mnt Mount) ([]string, error) {
	out, err := m.sys.Run(ctx, "btrfs", "subvolume", "list", mnt.MountPoint)
	if err != nil {
		return nil, err
	}
	rootRel := strings.Trim(mnt.Root, "/")
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		i := strings.Index(line, " path ")
		if !strings.HasPrefix(line, "ID ") || i < 0 {
			continue
		}
		rel := strings.Trim(line[i+len(" path "):], "/")
		rel = strings.TrimPrefix(rel, "<FS_TREE>/")
		switch {
		case rootRel == "":
		case rel == rootRel:
			rel = ""
		case strings.HasPrefix(rel, rootRel+"/"):
			rel = strings.TrimPrefix(rel, rootRel+"/")
		default:
			continue // not reachable through this mount
		}
		abs := filepath.Join(mnt.MountPoint, rel)
		if !isUnder(abs, mnt.MountPoint) {
			return nil, fmt.Errorf("unexpected subvolume path %q", line)
		}
		paths = append(paths, abs)
	}
	return paths, nil
}
