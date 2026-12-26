package recovery

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/dedup"
)

// readableNames gives every path of a dedup item a name that any recovery
// destination takes. A name that is not valid UTF-8 becomes its readable form,
// with "~" added when another path of the item already has that name.
type readableNames struct {
	shown map[string]string // stored path to recovered path
	used  map[string]bool   // recovered paths
}

func newReadableNames() *readableNames {
	return &readableNames{shown: map[string]string{}, used: map[string]bool{}}
}

// add takes the stored paths of one manifest. Valid names go first, so that
// they keep theirs.
func (n *readableNames) add(stored []string) {
	stored = slices.Sorted(slices.Values(stored))
	for _, valid := range []bool{true, false} {
		for _, p := range stored {
			if utf8.ValidString(p) == valid {
				n.show(p)
			}
		}
	}
}

// show returns the recovered path of a stored one.
func (n *readableNames) show(stored string) string {
	if s, ok := n.shown[stored]; ok || stored == "" {
		return s
	}
	parent, base := "", stored
	if i := strings.LastIndexByte(stored, '/'); i >= 0 {
		parent, base = n.show(stored[:i])+"/", stored[i+1:]
	}
	s := parent + dedup.ReadableName(base)
	for n.used[s] {
		s += "~"
	}
	n.shown[stored], n.used[s] = s, true
	return s
}

// target returns the link target that leads from the recovered link to the
// recovered path. One that needs no change, or leaves the item, stays as it is.
// So does one with ".." after a folder name: when that folder is a link, only the
// file system can say where it leads, and recovery does not create it.
func (n *readableNames) target(link, target string) string {
	if path.IsAbs(target) || climbsAfterName(target) {
		return target
	}
	dir := path.Dir(link)
	to := path.Join(dir, target)
	if to == ".." || strings.HasPrefix(to, "../") {
		return target
	}
	shownDir, shownTo := dir, to
	if dir != "." {
		shownDir = n.show(dir)
	}
	if to != "." {
		shownTo = n.show(to)
	}
	if shownDir == dir && shownTo == to {
		return target
	}
	rel, err := filepath.Rel(filepath.FromSlash(shownDir), filepath.FromSlash(shownTo))
	if err != nil {
		return target
	}
	return filepath.ToSlash(rel)
}

// climbsAfterName reports whether target has ".." after a normal segment.
func climbsAfterName(target string) bool {
	named := false
	for seg := range strings.SplitSeq(target, "/") {
		switch seg {
		case "..":
			if named {
				return true
			}
		case "", ".":
		default:
			named = true
		}
	}
	return false
}
