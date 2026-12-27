package contents

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/engine"
)

// LostArchive is an archive that a step of a Backup Chain made and that is not
// stored any more.
type LostArchive struct {
	Step   int    // position in the chain
	Volume string // container path, or empty when the item is not a container
	// Name is as the step recorded it, without the encryption suffix. It is empty
	// for a volume that the last step left out as unchanged although no earlier
	// step stored it, so that no archive of it is known.
	Name string
	// Needed says that a restore of the last step takes something from it. It is
	// false only when the backup's own file lists show that it does not.
	Needed bool
}

// LostArchives finds the archives that a restore of the last step would look for
// and not find. selection is what a partial restore picks, as Listing.Files
// names it, and nil for all of the item.
//
// A folder always has an archive. A plugin can have none (#1025), so a missing
// one is reported whenever a step holds the plugin, and the caller has to know
// whether there was one. For a container the volumes.json of each step says which
// archives there were; a step without a readable one is left out. ErrMissing means
// that the last step of a container has none, so that nothing is known.
func (r *Reader) LostArchives(ctx context.Context, q Query, selection []string) ([]LostArchive, error) {
	if len(q.Chain) == 0 {
		return nil, nil
	}
	c := newChain(ctx, r, q)
	var lost []LostArchive
	switch q.Type {
	case "container":
		volumes, err := c.chainVolumes()
		if err != nil {
			return nil, err
		}
		last := c.step(len(q.Chain) - 1)
		for _, g := range volumes.Gaps {
			if g.Volume == "" {
				continue
			}
			at := slices.IndexFunc(last.volumes, func(v stepVolume) bool { return v.Destination == g.Volume })
			v := last.volumes[at].Volume
			paths, wanted := engine.ContainerVolumeSelection(selection, v.Destination, volumes.Mounts)
			if errors.Is(g.Err, errNotHeld) {
				lost = append(lost, LostArchive{Step: g.Step, Volume: v.Destination, Needed: wanted})
				continue
			}
			held, _ := c.step(g.Step).holds(v)
			lost = append(lost, LostArchive{
				Step: g.Step, Volume: v.Destination, Name: held.Archive,
				Needed: wanted && !c.replacedFile(g.Step, v) && c.needs(g.Step, paths, func(s *step) (stepVolume, bool) { return s.holds(v) }),
			})
		}
	case "folder", "plugin":
		base := "data.tar"
		if q.Type == "plugin" {
			base = "config.tar"
		}
		for i, st := range q.Chain {
			if st.Absent || st.Unused || st.Manifest != nil || st.Err != nil {
				continue
			}
			if s := c.step(i); s.err != nil {
				return nil, s.err
			}
			it, err := c.Open(st.Dir)
			if err != nil {
				return nil, err
			}
			if it.named("", base) != "" {
				continue
			}
			lost = append(lost, LostArchive{Step: i, Name: base, Needed: c.needs(i, selection, func(s *step) (stepVolume, bool) {
				if s.err != nil {
					return stepVolume{}, false
				}
				return s.whole(), true
			})})
		}
	}
	return lost, ctx.Err()
}

// replacedFile reports whether step at stored v as a single file and a later step
// stored it again. A single file has no baseline, so whatever took its place is
// stored in full (#1084).
func (c *chain) replacedFile(at int, v Volume) bool {
	held, _ := c.step(at).holds(v)
	return held.IsFile && slices.ContainsFunc(c.steps[at+1:], func(s *step) bool {
		if s == nil {
			return false
		}
		_, ok := s.holds(v)
		return ok
	})
}

// needs reports whether a restore takes something from the lost archive of step
// at. volume returns what a step holds of the same tree, and paths are the picked
// ones in it, nil for all.
//
// The archive is needed unless the lists show that it is not: a later step stored
// each of its picked files again, or the tree no longer had them. Without the
// archive's own list, only later steps with every picked path show that.
func (c *chain) needs(at int, paths []string, volume func(*step) (stepVolume, bool)) bool {
	picked := engine.SelectedEntries(paths)
	pending := map[string]bool{} // picked paths that no later step stores as a file
	for _, p := range paths {
		pending[strings.Trim(p, "/")] = true
	}
	newer := map[string]bool{} // what later steps store
	var listing map[string]bool
	read := func(i int, kind string) ([]engine.TarIndexEntry, bool) {
		held, ok := volume(c.step(i))
		if !ok {
			return nil, false
		}
		idx, err := held.read(kind)
		return idx.Files, err == nil
	}
	for i := len(c.q.Chain) - 1; i > at; i-- {
		if _, ok := volume(c.step(i)); !ok {
			continue
		}
		// The listing of the last step that stores the tree says what a restore
		// keeps of the earlier ones.
		if files, ok := read(i, engine.ListingSuffix); ok {
			listing = map[string]bool{}
			for _, f := range files {
				listing[trimmed(f)] = true
			}
		}
		break
	}
	for i := at + 1; i < len(c.q.Chain); i++ {
		files, ok := read(i, engine.IndexSuffix)
		if !ok {
			continue
		}
		for _, f := range files {
			newer[trimmed(f)] = true
			if !f.IsDir {
				delete(pending, engine.ListedName(trimmed(f)))
			}
		}
	}
	if len(paths) > 0 && len(pending) == 0 {
		return false
	}
	files, ok := read(at, engine.IndexSuffix)
	if !ok {
		return true
	}
	return slices.ContainsFunc(files, func(f engine.TarIndexEntry) bool {
		name := trimmed(f)
		return picked(name) && !newer[name] && (listing == nil || listing[name])
	})
}

func trimmed(f engine.TarIndexEntry) string { return strings.Trim(f.Path, "/") }
