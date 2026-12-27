package engine

import (
	"context"
	"encoding/json"
	"path"
	"slices"
	"strings"
)

// This file holds the rules for finding a container's volumes in the steps of a
// Backup Chain: which archive of which step a restore reads, and which of them are
// lost. The check before a restore, Restore Drills, `vault recover` and the chain
// merge share them (#1088).

// volumesFile says what a container backup did with each mount.
const volumesFile = "volumes.json"

// VolumeStep is what one step of a container's Backup Chain says of its volumes.
type VolumeStep struct {
	Volumes []VolumeManifestEntry
	// NoMap says that the step has no volumes.json, and that Volumes come from
	// UnmappedStep.
	NoMap bool
	// Unsure says that the step can hold volumes that it does not name.
	Unsure bool

	index *volumeIndex
}

// volumeIndex finds a step's stored volumes. The values are positions.
type volumeIndex struct {
	mounts   map[[2]string]int // by source and destination, the last one
	sources  map[string]int    // by source, the first one
	dests    map[string]int    // by destination, the first one
	noSource map[string]int    // the same, of volumes without a source
	mounted  map[string]bool   // the sources of all volumes, stored or not
}

// Find returns the position of the step's own entry for v if the step stored it.
// The source identifies a volume; the destination does for a source mounted twice,
// and for a step that did not record its source.
func (s *VolumeStep) Find(v VolumeManifestEntry) (int, bool) {
	index := s.indexed()
	dest := path.Clean(v.Destination)
	at, ok := index.mounts[[2]string{v.Source, dest}]
	switch {
	case ok:
	case v.Source == "":
		at, ok = index.dests[dest]
	default:
		if at, ok = index.noSource[dest]; !ok {
			at, ok = index.sources[v.Source]
		}
	}
	return at, ok
}

func (s *VolumeStep) indexed() *volumeIndex {
	if s.index == nil {
		s.index = newVolumeIndex(s.Volumes)
	}
	return s.index
}

func newVolumeIndex(volumes []VolumeManifestEntry) *volumeIndex {
	x := &volumeIndex{mounts: map[[2]string]int{}, sources: map[string]int{}, dests: map[string]int{}, noSource: map[string]int{}, mounted: map[string]bool{}}
	first := func(m map[string]int, key string, i int) {
		if _, ok := m[key]; !ok {
			m[key] = i
		}
	}
	for i, v := range volumes {
		x.mounted[v.Source] = true
		if !v.BackedUp {
			continue
		}
		dest := path.Clean(v.Destination)
		x.mounts[[2]string{v.Source, dest}] = i
		first(x.dests, dest, i)
		if v.Source == "" {
			first(x.noSource, dest, i)
		} else {
			first(x.sources, v.Source, i)
		}
	}
	return x
}

// Readers maps each archive that the step recorded, by its name up to ".tar", to the
// destinations of the volumes of newest, the last step, that a restore reads from
// it. An archive that none of them needs has no destinations.
func (s *VolumeStep) Readers(newest *VolumeStep) map[string][]string {
	out := map[string][]string{}
	for _, v := range s.Volumes {
		if v.BackedUp {
			for _, base := range v.archiveBases() {
				out[base] = nil
			}
		}
	}
	for _, v := range newest.Volumes {
		if v.LeftOut() {
			continue
		}
		if at, ok := s.Find(v); ok {
			for _, base := range s.Volumes[at].archiveBases() {
				out[base] = append(out[base], v.Destination)
			}
		}
	}
	return out
}

// Destinations returns the container paths of all volumes, also of those that the
// backup left out.
func (s *VolumeStep) Destinations() []string {
	var out []string
	for _, v := range s.Volumes {
		if v.Destination != "" {
			out = append(out, v.Destination)
		}
	}
	return out
}

// archiveBases returns the names, up to ".tar", that the volume's archive can have:
// the recorded one, or every candidate when none was recorded.
func (me VolumeManifestEntry) archiveBases() []string {
	if me.Archive != "" {
		return []string{TarBaseName(me.Archive)}
	}
	return VolumeArchiveCandidates("", me.Source, me.Index)
}

// ArchivesRead returns, for each step, the position of its entry for v when a
// restore reads the archive of it, and otherwise -1. Of a single file only the
// newest archive counts, and what takes the place of one is stored in full (#1084).
func ArchivesRead(steps []*VolumeStep, v VolumeManifestEntry) []int {
	read := slices.Repeat([]int{-1}, len(steps))
	replaced := false // a later step holds it
	for i, s := range slices.Backward(steps) {
		at, ok := s.Find(v)
		if !ok {
			continue
		}
		file := s.Volumes[at].IsFile
		if !file || !replaced {
			read[i] = at
		}
		if file {
			break
		}
		replaced = true
	}
	return read
}

// VolumeLoss is why a LostVolume is one.
type VolumeLoss int

const (
	// ArchiveLost: the step recorded the archive, and it is not there.
	ArchiveLost VolumeLoss = iota
	// ArchiveUnknown: a later step calls the volume unchanged, and no step has
	// it. This one mounted it and has no volumes.json, so it lost both.
	ArchiveUnknown
	// MapLost: the step has mounts and no volumes.json, although an earlier step
	// has one. Nothing says any more what the step did with each volume.
	MapLost
	// NeverStored: the last step calls the volume unchanged, and every step says
	// that it did not store it. Releases up to 2026.08 made such backups (#320).
	NeverStored
)

// LostVolume is something of a container that a restore of the last step looks for
// and does not find.
type LostVolume struct {
	Loss   VolumeLoss
	Step   int // the step that lost it, or the last one for NeverStored
	Volume int // position in the last step's Volumes, not set for MapLost
	Entry  int // position in Step's own Volumes, only set for ArchiveLost
}

// LostVolumes finds what a restore of the last step misses. stored reports whether
// the archive of a step's volume is there. Whether the restore can do without the
// files in it is for the caller to say.
func LostVolumes(ctx context.Context, steps []*VolumeStep, stored func(step, entry int) bool) ([]LostVolume, error) {
	if len(steps) == 0 {
		return nil, ctx.Err()
	}
	var lost []LostVolume
	mapped, unsure := false, false
	for i, s := range steps {
		if s.NoMap && mapped && len(s.Volumes) > 0 {
			lost = append(lost, LostVolume{Loss: MapLost, Step: i})
		}
		mapped = mapped || !s.NoMap && len(s.Volumes) > 0
		unsure = unsure || s.Unsure
	}
	last := len(steps) - 1
	for n, v := range steps[last].Volumes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if v.LeftOut() {
			continue
		}
		held := false
		for i, at := range ArchivesRead(steps, v) {
			held = held || at >= 0
			if at >= 0 && !stored(i, at) {
				lost = append(lost, LostVolume{Loss: ArchiveLost, Step: i, Volume: n, Entry: at})
			}
		}
		if held || unsure || v.SkipReason != SkipReasonUnchanged {
			continue
		}
		loss := LostVolume{Loss: NeverStored, Step: last, Volume: n}
		if i := slices.IndexFunc(steps, func(s *VolumeStep) bool { return s.NoMap && s.mounts(v) }); i >= 0 {
			loss.Loss, loss.Step = ArchiveUnknown, i
		}
		lost = append(lost, loss)
	}
	return lost, nil
}

// mounts reports whether the container had v at this step, stored or not.
func (s *VolumeStep) mounts(v VolumeManifestEntry) bool {
	return v.Source != "" && s.indexed().mounted[v.Source]
}

// UnmappedStep works out the volumes of a step that has no volumes.json. config is
// its config.json, or nil when that is gone too. newest are the volumes of the last
// step, and names the files that the step stores, without an encryption suffix.
//
// An archive has the name that Vault makes from the volume's source, or before
// 2026.09.01 the position of the mount in the config.json of the same backup: every
// release that used such names wrote both from one inspection of the container
// (#352, #1086). A list whose archive is gone shows that there was one.
func UnmappedStep(config []byte, newest []VolumeManifestEntry, names []string) *VolumeStep {
	s := &VolumeStep{NoMap: true}
	if len(names) == 0 {
		s.Unsure = true // a deduplicated run, or one before the item was in the Job
		return s
	}
	var inspect struct {
		Mounts []struct{ Type, Source, Destination string }
	}
	configured := config != nil && json.Unmarshal(config, &inspect) == nil
	for i, m := range inspect.Mounts {
		if configured && (m.Type == "" || backupableMount(m.Type)) && m.Source != "" && m.Destination != "" {
			s.Volumes = append(s.Volumes, VolumeManifestEntry{Index: i, Source: m.Source, Destination: m.Destination})
		}
	}
	if !configured {
		// Only the name from the source is proof: a position says nothing here.
		for _, v := range newest {
			s.Volumes = append(s.Volumes, VolumeManifestEntry{Index: -1, Source: v.Source, Destination: v.Destination, IsFile: v.IsFile})
		}
	}

	archives := map[string]string{} // by the name up to ".tar"
	for _, name := range names {
		if !strings.HasPrefix(name, "volume_") || !strings.Contains(name, ".tar") {
			continue
		}
		archive := strings.TrimSuffix(strings.TrimSuffix(name, IndexSuffix), ListingSuffix)
		if base := TarBaseName(name); archives[base] == "" || archive == name {
			archives[base] = archive
		}
	}
	placed := map[string]bool{}
	for i := range s.Volumes {
		v := &s.Volumes[i]
		for _, base := range VolumeArchiveCandidates("", v.Source, v.Index) {
			if archives[base] != "" {
				v.BackedUp, v.Archive, placed[base] = true, archives[base], true
				break
			}
		}
	}
	s.Unsure = !configured && len(placed) < len(archives)
	return s
}

// HoldsSingleFile reports whether the lists beside an archive are those of a
// single-file mount: Vault writes no listing for one, and its index has only the
// file. It is for a step that lost the volumes.json that says so.
func HoldsSingleFile(source string, listed bool, index func() (TarIndex, error)) bool {
	if listed {
		return false
	}
	idx, err := index()
	return err == nil && len(idx.Files) == 1 && idx.Files[0].Path == path.Base(source)
}
