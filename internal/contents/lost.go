package contents

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/engine"
)

// LostArchive is an archive that a step of a Backup Chain made and that is not
// stored any more.
type LostArchive struct {
	Loss   engine.VolumeLoss
	Step   int    // position in the chain
	Volume string // container path, or empty when it is not about one volume
	// Name is as the step recorded it, without the encryption suffix. For
	// engine.MapLost it is volumes.json. For engine.ArchiveUnknown it is the name
	// that Vault gives such an archive now, and for engine.NeverStored it is empty.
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
// archives there were, and without one its config.json, the names of its files and
// the other steps do; see engine.LostVolumes. ErrMissing means that the last step
// of a container has neither file, so that nothing is known.
func (r *Reader) LostArchives(ctx context.Context, q Query, selection []string) ([]LostArchive, error) {
	if len(q.Chain) == 0 {
		return nil, nil
	}
	c := newChain(ctx, r, q)
	switch q.Type {
	case "container":
		c.unmapped = true
		return c.lostVolumes(selection)
	case "folder", "plugin":
		return c.lostTrees(selection)
	}
	return nil, nil
}

func (c *chain) lostVolumes(selection []string) ([]LostArchive, error) {
	last := c.step(len(c.q.Chain) - 1)
	if last.err != nil {
		return nil, last.err
	}
	steps := c.volumeSteps(last)
	found, err := engine.LostVolumes(c.ctx, steps, func(step, entry int) bool { return c.steps[step].volumes[entry].stored })
	if err != nil {
		return nil, err
	}
	picked := engine.NewVolumeSelection(selection, last.chainStep().Destinations())
	lost := make([]LostArchive, len(found))
	later := map[int]*laterFiles{} // by volume
	// The losses of a volume are in the order of the steps. From the last one
	// back, the lists of the later steps are read once.
	for n, l := range slices.Backward(found) {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		lost[n] = LostArchive{Loss: l.Loss, Step: l.Step}
		if l.Loss == engine.MapLost {
			lost[n].Name, lost[n].Needed = volumesFile, true
			continue
		}
		v := last.volumes[l.Volume].Volume
		paths, wanted := picked.In(v.Destination)
		lost[n].Volume, lost[n].Needed = v.Destination, wanted
		switch l.Loss {
		case engine.ArchiveUnknown:
			lost[n].Name = engine.VolumeArchiveCandidates("", v.Source, -1)[0]
		case engine.ArchiveLost:
			held := c.steps[l.Step].volumes[l.Entry]
			if lost[n].Name = held.Archive; held.Archive == "" {
				lost[n].Name = fmt.Sprintf("volume_%d.tar", held.Index)
			}
			if !wanted {
				continue
			}
			if later[l.Volume] == nil {
				later[l.Volume] = c.laterFiles(paths, func(s *step) (stepVolume, bool) { return s.holds(v) })
			}
			lost[n].Needed = later[l.Volume].needs(l.Step)
		}
	}
	return lost, c.ctx.Err()
}

// volumeSteps returns the steps of a container's chain as the rules in engine take
// them.
func (c *chain) volumeSteps(last *step) []*engine.VolumeStep {
	steps := make([]*engine.VolumeStep, len(c.q.Chain))
	for i, st := range c.q.Chain {
		if st.Manifest != nil {
			steps[i] = &engine.VolumeStep{Unsure: true} // it has no archives
			continue
		}
		s := c.step(i)
		steps[i] = s.chainStep()
		steps[i].Unsure = steps[i].Unsure || s.fault(last) != nil
	}
	return steps
}

// DecidingListings returns, for each step of a container's chain, the names up to
// ".tar" of the volume archives whose listing says what a merge keeps of the older
// archives of the same volume (#1090). That is the newest archive of each volume,
// which the last step need not hold. A volume with one archive has nothing to merge.
func (r *Reader) DecidingListings(ctx context.Context, q Query) ([]map[string]bool, error) {
	if len(q.Chain) < 2 {
		return nil, ctx.Err()
	}
	c := newChain(ctx, r, q)
	c.unmapped = true
	last := c.step(len(q.Chain) - 1)
	if last.err != nil {
		return nil, last.err
	}
	steps := c.volumeSteps(last)
	out := make([]map[string]bool, len(q.Chain))
	for _, v := range last.chainStep().Volumes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if v.LeftOut() {
			continue
		}
		newest, archives := -1, 0
		read := engine.ArchivesRead(steps, v)
		for i, at := range read {
			if at >= 0 {
				newest, archives = i, archives+1
			}
		}
		if archives < 2 {
			continue
		}
		if out[newest] == nil {
			out[newest] = map[string]bool{}
		}
		out[newest][engine.TarBaseName(steps[newest].Volumes[read[newest]].Archive)] = true
	}
	return out, ctx.Err()
}

// UnpickedArchives returns, for each step of a container's chain, the names up to
// ".tar" of the volume archives that a restore of selection takes nothing from. An
// archive that no step can tell the volume of is not among them.
func (r *Reader) UnpickedArchives(ctx context.Context, q Query, selection []string) ([]map[string]bool, error) {
	if len(q.Chain) == 0 {
		return nil, nil
	}
	c := newChain(ctx, r, q)
	c.unmapped = true
	last := c.step(len(q.Chain) - 1)
	if last.err != nil {
		return nil, last.err
	}
	newest := last.chainStep()
	picked := engine.NewVolumeSelection(selection, newest.Destinations())
	// A step without a volumes.json can call an archive by position, while the
	// merge looks for the name that Vault makes from the source.
	bySource := map[string][]string{}
	for _, v := range newest.Volumes {
		if v.Source != "" {
			bySource[v.Source] = append(bySource[v.Source], v.Destination)
		}
	}
	out := make([]map[string]bool, len(q.Chain))
	for i, st := range q.Chain {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if st.Manifest != nil {
			continue
		}
		out[i] = map[string]bool{}
		for source, dests := range bySource {
			if !picked.Any(dests) {
				out[i][engine.VolumeArchiveCandidates("", source, -1)[0]] = true
			}
		}
		for archive, dests := range c.step(i).chainStep().Readers(newest) {
			if !picked.Any(dests) {
				out[i][archive] = true
			}
		}
	}
	return out, ctx.Err()
}

func (c *chain) lostTrees(selection []string) ([]LostArchive, error) {
	base := "data.tar"
	if c.q.Type == "plugin" {
		base = "config.tar"
	}
	var lost []LostArchive
	for i, st := range c.q.Chain {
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
		if it.named("", base) == "" {
			lost = append(lost, LostArchive{Step: i, Name: base})
		}
	}
	later := c.laterFiles(selection, func(s *step) (stepVolume, bool) {
		if s.err != nil {
			return stepVolume{}, false
		}
		return s.whole(), true
	})
	for n := range slices.Backward(lost) {
		lost[n].Needed = later.needs(lost[n].Step)
	}
	return lost, c.ctx.Err()
}

// laterFiles is what the steps after one hold of a tree. It reads each list once,
// so ask for the last step first.
type laterFiles struct {
	c      *chain
	volume func(*step) (stepVolume, bool) // what a step holds of the tree
	next   int                            // the steps after it are read
	picked func(string) bool
	some   bool            // only some paths are picked
	left   map[string]bool // the picked paths that no later step stores as a file
	stored map[string]bool // what later steps store
	// listing is what the last step that stores the tree says a restore keeps of
	// the earlier ones, nil when it does not say.
	listing map[string]bool
	held    bool // a later step stores the tree
}

// laterFiles starts at the end of the chain. paths are the picked ones in the tree,
// nil for all.
func (c *chain) laterFiles(paths []string, volume func(*step) (stepVolume, bool)) *laterFiles {
	l := &laterFiles{
		c: c, volume: volume, next: len(c.q.Chain) - 1, picked: engine.SelectedEntries(paths),
		some: len(paths) > 0, left: map[string]bool{}, stored: map[string]bool{},
	}
	for _, p := range paths {
		l.left[strings.Trim(p, "/")] = true
	}
	return l
}

// needs reports whether a restore takes something from the lost archive of step at.
//
// The archive is needed unless the lists show that it is not: a later step stored
// each of its picked files again, or the tree no longer had them. Without the
// archive's own list, only later steps with every picked path show that.
func (l *laterFiles) needs(at int) bool {
	for ; l.next > at; l.next-- {
		l.add(l.next)
	}
	if l.some && len(l.left) == 0 {
		return false
	}
	held, ok := l.volume(l.c.step(at))
	if !ok {
		return true
	}
	idx, err := held.read(engine.IndexSuffix)
	return err != nil || slices.ContainsFunc(idx.Files, func(f engine.TarIndexEntry) bool {
		name := trimmed(f)
		return l.picked(name) && !l.stored[name] && (l.listing == nil || l.listing[name])
	})
}

func (l *laterFiles) add(i int) {
	held, ok := l.volume(l.c.step(i))
	if !ok {
		return
	}
	if !l.held {
		l.held = true
		if idx, err := held.read(engine.ListingSuffix); err == nil {
			l.listing = make(map[string]bool, len(idx.Files))
			for _, f := range idx.Files {
				l.listing[trimmed(f)] = true
			}
		}
	}
	idx, err := held.read(engine.IndexSuffix)
	if err != nil {
		return
	}
	for _, f := range idx.Files {
		l.stored[trimmed(f)] = true
		if !f.IsDir {
			delete(l.left, engine.ListedName(trimmed(f)))
		}
	}
}

func trimmed(f engine.TarIndexEntry) string { return strings.Trim(f.Path, "/") }
