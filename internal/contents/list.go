package contents

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// Why a listing is missing or incomplete.
var (
	// ErrNoListing reports a backup that holds no file list for the item: one
	// made before Vault wrote them, or a type of item that has none.
	ErrNoListing = errors.New("the backup has no file list for this item")
	// ErrIncomplete reports a listing that may leave out files.
	ErrIncomplete = errors.New("part of the backup's file list is missing or unreadable")
	// ErrUnopened marks a list that is stored but could not be opened, as
	// opposed to one with damaged content.
	ErrUnopened = errors.New("the file list cannot be opened")
	// ErrAmbiguous reports an item with more file lists than archives.
	ErrAmbiguous = errors.New("the item has more than one file list")
	// ErrOutside reports a listed path that leaves its folder or volume. No
	// Vault backup has one.
	ErrOutside = errors.New("a listed path is outside the item")
)

// Step is one Restore Point of a Backup Chain, as far as one item goes.
type Step struct {
	// Dir is where the step stores the item.
	Dir string
	// Absent says that the step is known not to hold the item.
	Absent bool
	// Unused says that the step holds the item, but that a restore takes nothing
	// from it. Files that only this step holds are not listed, and are a gap when
	// a later step says that the item had them.
	Unused bool
	// Item is what the step stores, when the caller opened it. Dir is not used.
	Item *Item
	// Manifest is set when the step holds the item deduplicated.
	Manifest *dedup.ID
	// Err says why it is not known how the step holds the item.
	Err error
}

// Query says what to list.
type Query struct {
	Name, Type string // the item
	// Chain is what a restore of the last step replays, oldest first. It is
	// one step for a full backup.
	Chain []Step
	// FromArchives lists what the archives hold, with the sizes in them, and
	// needs a list from every step. Without it the listing that the backup
	// recorded of the item is used, with its SQLite marks, and an earlier step
	// is read only when the last one points to it or has no such listing. Both
	// give the same files for an undamaged backup.
	FromArchives bool
	// Archive lists one archive of a classic item, with paths relative to it.
	// Only the last step needs to hold it under exactly this name.
	Archive string
}

// Gap is a part of the item that could not be listed.
type Gap struct {
	Step   int    // position in the chain
	Volume string // container path, or empty when it is the whole step
	Err    error
}

// Listing is what an item holds at the last step of its chain.
type Listing struct {
	// Files are the files, folders and links. Paths are absolute container
	// paths for a container, and otherwise relative to the item. A folder and
	// a link have no size.
	Files []engine.TarIndexEntry
	// Archive names the only archive that Files was read from. Files then
	// keeps its order; otherwise it is sorted by path.
	Archive string
	// Stale holds the paths of SQLite sidecar files (-wal, -shm, -journal) that
	// come from an older step than their database. A chain without recorded
	// listings restores them, but they do not belong to that database.
	Stale map[string]bool
	// Gaps say what is missing from Files.
	Gaps []Gap
}

// Incomplete returns nil when the listing has no gaps, and otherwise an
// ErrIncomplete that also wraps the cause of each.
func (l Listing) Incomplete() error {
	errs := make([]error, 0, len(l.Gaps))
	for _, g := range l.Gaps {
		if g.Volume != "" {
			errs = append(errs, fmt.Errorf("volume %s: %w", g.Volume, g.Err))
		} else {
			errs = append(errs, g.Err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrIncomplete, errors.Join(errs...))
}

// Reader lists what Backup Items hold. It needs no database. It lists each
// directory and reads each volume map once, however often it is asked, so use
// one Reader for one operation. It is not safe for concurrent use.
type Reader struct {
	Adapter    storage.Adapter
	Passphrase string
	// Manifests opens the deduplicated repository. It is called only when a
	// step is deduplicated, and may be nil when none can be.
	Manifests func() (Manifests, error)

	items map[string]openedItem
	get   Manifests
}

type openedItem struct {
	item *Item
	err  error
}

// Open is OpenItem for an item that List or Volumes may also read.
func (r *Reader) Open(dir string) (*Item, error) {
	opened, ok := r.items[dir]
	if !ok {
		opened.item, opened.err = OpenItem(r.Adapter, dir, r.Passphrase)
		if r.items == nil {
			r.items = map[string]openedItem{}
		}
		r.items[dir] = opened
	}
	return opened.item, opened.err
}

// List works out which files the item holds at the last step of the chain, and
// so what a restore of that step brings back: deleted files are left out, and a
// container volume that a step skipped as unchanged comes from the step that
// last stored it.
//
// What could not be read is in Gaps, for the caller to refuse or accept. The
// error is ErrNoListing when no step has any list, or the context's.
func (r *Reader) List(ctx context.Context, q Query) (Listing, error) {
	if len(q.Chain) == 0 {
		return Listing{}, ErrNoListing
	}
	c := newChain(ctx, r, q)
	l := c.list()
	if err := ctx.Err(); err != nil {
		return Listing{}, err
	}
	if c.found || len(l.Gaps) == 0 {
		return l, nil
	}
	for _, g := range l.Gaps {
		if !errors.Is(g.Err, ErrMissing) || g.Volume != "" {
			return l, nil
		}
	}
	return Listing{}, ErrNoListing
}

// Volumes returns which archives a restore of the last step of a container's
// chain reads. ErrMissing means that the last step has no volumes.json.
//
// An earlier step whose volumes.json cannot be read is a gap. Its archives with
// a name that Vault makes from the volume's source are still found. A volume
// whose archive is not stored is a gap too; Archives still has the name that the
// step recorded.
func (r *Reader) Volumes(ctx context.Context, q Query) (ChainVolumes, error) {
	return newChain(ctx, r, q).chainVolumes()
}

func (c *chain) chainVolumes() (ChainVolumes, error) {
	ctx, q := c.ctx, c.q
	last := len(q.Chain) - 1
	newest := c.step(last)
	if newest.err != nil {
		return ChainVolumes{}, newest.err
	}
	if !newest.mapped {
		return ChainVolumes{}, fmt.Errorf("%s: %w", volumesFile, ErrMissing)
	}
	var out ChainVolumes
	steps := make([]*engine.VolumeStep, len(q.Chain))
	for i, st := range q.Chain {
		if err := ctx.Err(); err != nil {
			return ChainVolumes{}, err
		}
		if st.Manifest != nil {
			steps[i] = &engine.VolumeStep{} // it has no archives
			continue
		}
		steps[i] = c.step(i).chainStep()
		if err := c.step(i).fault(newest); err != nil {
			out.Gaps = append(out.Gaps, Gap{Step: i, Err: err})
		}
	}
	lost := len(out.Gaps) // steps that may hold what no other does
	for _, v := range newest.volumes {
		if err := ctx.Err(); err != nil {
			return ChainVolumes{}, err
		}
		if v.Destination != "" {
			out.Mounts = append(out.Mounts, v.Destination)
		}
		if v.leftOut() {
			continue
		}
		cv := ChainVolume{Destination: v.Destination, Archives: make([]string, len(q.Chain))}
		found := false
		read := engine.ArchivesRead(steps, engine.VolumeManifestEntry(v.Volume))
		for i, st := range q.Chain {
			if st.Manifest != nil {
				found = true // in its manifest
				continue
			}
			held, ok := c.step(i).holds(v.Volume)
			if !ok {
				continue
			}
			found = true
			if !held.stored && read[i] >= 0 {
				out.Gaps = append(out.Gaps, Gap{Step: i, Volume: v.Destination, Err: errNoArchive})
			}
			if held.Archive != "" {
				cv.Archives[i], cv.IsFile = held.Archive, held.IsFile
			}
		}
		if !found && lost == 0 && v.SkipReason == engine.SkipReasonUnchanged {
			out.Gaps = append(out.Gaps, Gap{Step: last, Volume: v.Destination, Err: errNotHeld})
		}
		out.Volumes = append(out.Volumes, cv)
	}
	return out, nil
}

// ChainVolumes is what the archives of a container's Backup Chain hold.
type ChainVolumes struct {
	Volumes []ChainVolume
	// Mounts are the destinations of all mounts in the last step, also of those
	// that the backup left out.
	Mounts []string
	Gaps   []Gap
}

// ChainVolume is one volume of a container across a Backup Chain.
type ChainVolume struct {
	Destination string // in the last step
	IsFile      bool
	// Archives names the archive of the volume in each step. It is empty for a
	// step that does not hold the volume in an archive.
	Archives []string
}

var (
	// errAbsent marks a step that does not hold the item, which is not a fault.
	errAbsent    = errors.New("the item is not in this step")
	errNoArchive = fmt.Errorf("the volume's archive: %w", ErrMissing)
	errNotHeld   = fmt.Errorf("no earlier step holds it: %w", ErrMissing)
)

// chain reads the steps of one query, each at most once.
type chain struct {
	*Reader
	ctx    context.Context
	q      Query
	steps  []*step
	found  bool // a list was read
	unused bool // a step is Unused
	// unmapped takes the volumes of a step without a volumes.json from what else
	// it stores, to find what it lost.
	unmapped bool
}

func newChain(ctx context.Context, r *Reader, q Query) *chain {
	return &chain{
		Reader: r, ctx: ctx, q: q, steps: make([]*step, len(q.Chain)),
		unused: slices.ContainsFunc(q.Chain, func(s Step) bool { return s.Unused }),
	}
}

// step is what one Restore Point holds of the item, as one volume with an empty
// Destination unless the item is a container with a volume map.
type step struct {
	err     error
	volumes []stepVolume
	mapped  bool // the volumes come from a container's volume map
	noMap   bool // they come from engine.UnmappedStep instead; mapped is set too
	unsure  bool // see engine.VolumeStep
	// complete says that the step holds the whole item and not only what
	// changed: it is deduplicated.
	complete bool
	// empty says that the step stored the item without any files to list.
	empty bool
	of    *engine.VolumeStep // volumes, for the rules in engine
}

type stepVolume struct {
	Volume
	stored bool // its archive is there
	// read returns the list of one kind, relative to the volume.
	read func(kind string) (engine.TarIndex, error)
}

// leftOut reports whether the backup skipped the volume on purpose. Its data in
// an earlier step is then not restored either (#742).
func (v Volume) leftOut() bool {
	return v.Destination == "" || engine.VolumeManifestEntry(v).LeftOut()
}

// holds returns the step's own entry for the volume if the step stores it; see
// engine.VolumeStep.Find.
func (s *step) holds(v Volume) (stepVolume, bool) {
	at, ok := s.chainStep().Find(engine.VolumeManifestEntry(v))
	if !ok {
		return stepVolume{}, false
	}
	return s.volumes[at], true
}

// chainStep is the step as the rules in engine take it.
func (s *step) chainStep() *engine.VolumeStep {
	if s.of == nil {
		s.of = &engine.VolumeStep{Volumes: make([]engine.VolumeManifestEntry, len(s.volumes)), NoMap: s.noMap, Unsure: s.unsure}
		for i, v := range s.volumes {
			s.of.Volumes[i] = engine.VolumeManifestEntry(v.Volume)
		}
	}
	return s.of
}

// fault returns why the step cannot say what it holds, for a chain that ends in
// newest. Not holding the item is no fault. A container's step without a volume
// map is one: its volumes cannot be told apart, and storage without directories
// lists a step that was lost as empty.
func (s *step) fault(newest *step) error {
	switch {
	case errors.Is(s.err, errAbsent):
		return nil
	case s.err == nil && newest.mapped && !s.mapped:
		return fmt.Errorf("%s: %w", volumesFile, ErrMissing)
	}
	return s.err
}

func (c *chain) step(i int) *step {
	if c.steps[i] == nil {
		c.steps[i] = c.open(c.q.Chain[i], i == len(c.q.Chain)-1)
	}
	return c.steps[i]
}

func (c *chain) open(st Step, newest bool) *step {
	switch {
	case c.ctx.Err() != nil:
		return &step{err: c.ctx.Err()}
	case st.Absent, st.Unused:
		return &step{err: errAbsent}
	case st.Err != nil:
		return &step{err: st.Err}
	case st.Manifest != nil:
		return c.openDeduplicated(*st.Manifest)
	}
	it, err := st.Item, error(nil)
	if it == nil {
		it, err = c.Open(st.Dir)
	}
	if err != nil {
		if c.q.Archive != "" {
			err = fmt.Errorf("%w: %w", ErrUnopened, err)
		}
		return &step{err: fmt.Errorf("listing the item's files: %w", err)}
	}
	if c.q.Type == "container" && c.q.Archive == "" {
		volumes, err := it.Volumes()
		if err == nil {
			return &step{mapped: true, volumes: archivedVolumes(it, volumes)}
		}
		if c.unmapped && errors.Is(err, ErrMissing) {
			return c.openUnmapped(it, newest)
		}
		if !newest {
			if placed := c.placeByName(it); len(placed) > 0 {
				return &step{err: fmt.Errorf("%w: %w", ErrUnopened, err), volumes: placed}
			}
		}
		if !errors.Is(err, ErrMissing) {
			return &step{err: fmt.Errorf("%w: %w", ErrUnopened, err)}
		}
	}
	return &step{
		empty: !newest && c.q.Type == "plugin" && onlyInstaller(it.Files()),
		volumes: []stepVolume{{Volume: Volume{BackedUp: true}, read: func(kind string) (engine.TarIndex, error) {
			return c.readArchive(it, kind, newest)
		}}},
	}
}

// archivedVolumes returns the volumes with the way to read their lists. Two
// mounts of one source share an archive, whose lists are then read once.
func archivedVolumes(it *Item, volumes []Volume) []stepVolume {
	out := make([]stepVolume, len(volumes))
	users := make(map[string]int, len(volumes))
	for i, v := range volumes {
		if v.BackedUp {
			v.Archive, out[i].stored = it.volumeArchive(v)
			users[v.Archive]++
		}
		out[i].Volume = v
	}
	read := map[string]func() (engine.TarIndex, error){}
	for i, v := range out {
		out[i].read = func(kind string) (engine.TarIndex, error) {
			if v.Archive == "" {
				return engine.TarIndex{}, errNoArchive
			}
			name := it.volumeSidecar(v.Archive, kind)
			if users[v.Archive] < 2 {
				return it.Index(name)
			}
			if read[name] == nil {
				read[name] = sync.OnceValues(func() (engine.TarIndex, error) { return it.Index(name) })
			}
			idx, err := read[name]()
			idx.Files = slices.Clone(idx.Files) // the caller changes them
			return idx, err
		}
	}
	return out
}

// placeByName finds the volumes of the last step in an earlier one that lost its
// volume map. Only the name that Vault makes from the source is proof: an older
// name says no more than the position the mount had in that run (#352).
func (c *chain) placeByName(it *Item) []stepVolume {
	var placed []Volume
	for _, v := range c.unmappedVolumes(it, nil, c.step(len(c.q.Chain)-1).chainStep().Volumes).Volumes {
		if v.BackedUp && it.named("", engine.TarBaseName(v.Archive)) != "" {
			placed = append(placed, Volume(v))
		}
	}
	return archivedVolumes(it, placed)
}

// openUnmapped opens a container's step that has no volumes.json.
func (c *chain) openUnmapped(it *Item, newest bool) *step {
	config, err := it.config()
	if err != nil && (newest || !errors.Is(err, ErrMissing) && !errors.Is(err, ErrCorrupt)) {
		return &step{err: fmt.Errorf("%w: %w", ErrUnopened, err)}
	}
	var last []engine.VolumeManifestEntry
	if !newest {
		last = c.step(len(c.q.Chain) - 1).chainStep().Volumes
	}
	of := c.unmappedVolumes(it, config, last)
	volumes := make([]Volume, len(of.Volumes))
	for i, v := range of.Volumes {
		volumes[i] = Volume(v)
	}
	return &step{mapped: true, noMap: true, unsure: of.Unsure, volumes: archivedVolumes(it, volumes)}
}

func (c *chain) unmappedVolumes(it *Item, config []byte, newest []engine.VolumeManifestEntry) *engine.VolumeStep {
	names := make([]string, len(it.files))
	for i, f := range it.files {
		names[i] = strings.TrimSuffix(path.Base(f.Path), encryptedSuffix)
	}
	s := engine.UnmappedStep(config, newest, names)
	for i := range s.Volumes {
		if v := &s.Volumes[i]; v.BackedUp && !v.IsFile {
			listed := it.named(engine.ListingSuffix, engine.TarBaseName(v.Archive)) != ""
			v.IsFile = engine.HoldsSingleFile(v.Source, listed, func() (engine.TarIndex, error) {
				return it.Index(it.volumeSidecar(v.Archive, engine.IndexSuffix))
			})
		}
	}
	return s
}

// openDeduplicated reads a step whose manifest holds the whole item. Its files
// serve as both kinds of list.
func (c *chain) openDeduplicated(id dedup.ID) *step {
	if c.get == nil {
		if c.Manifests == nil {
			return &step{err: errors.New("the deduplicated repository is not available")}
		}
		get, err := c.Manifests()
		if err != nil {
			return &step{err: err}
		}
		c.get = get
	}
	m, err := c.get(id)
	if err != nil {
		return &step{err: fmt.Errorf("reading the item's manifest: %w", err)}
	}
	trees, err := Trees(c.q.Type, m, c.get)
	if err != nil {
		return &step{err: err}
	}
	s := &step{complete: true, mapped: c.q.Type == "container"}
	for tr := range trees {
		idx, err := engine.TarIndex{Files: tr.entries(), LinksMarked: true}, tr.Err
		s.volumes = append(s.volumes, stepVolume{
			Volume: Volume{Destination: tr.Destination, IsFile: tr.IsFile, BackedUp: true},
			read:   func(string) (engine.TarIndex, error) { return idx, err },
		})
	}
	return s
}

// readArchive reads the list of an item that has one archive.
func (c *chain) readArchive(it *Item, kind string, newest bool) (engine.TarIndex, error) {
	names := it.Sidecars(kind)
	if c.q.Archive != "" {
		archive := strings.TrimSuffix(c.q.Archive, encryptedSuffix)
		name := archive + kind
		if !newest {
			name = it.volumeSidecar(archive, kind)
		}
		names = []string{name}
	}
	var failed error
	for _, name := range names {
		if idx, ok := it.lists[name]; ok {
			if len(names) > 1 {
				return idx, fmt.Errorf("%w (%d)", ErrAmbiguous, len(names))
			}
			return idx, nil
		}
		rc, stored, err := it.open(name)
		if errors.Is(err, ErrNoPassphrase) || errors.Is(err, ErrMissing) {
			return engine.TarIndex{}, err
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		idx, err := engine.ReadTarIndex(rc)
		if err != nil {
			err = rc.src.fault(stored, err)
		} else {
			err = rc.src.finish(stored)
		}
		_ = rc.Close()
		if err != nil {
			return engine.TarIndex{}, err
		}
		if len(names) > 1 {
			err = fmt.Errorf("%w (%d)", ErrAmbiguous, len(names))
		}
		return idx, err
	}
	if failed != nil {
		return engine.TarIndex{}, fmt.Errorf("%w: %w", ErrUnopened, failed)
	}
	return engine.TarIndex{}, fmt.Errorf("file list: %w", ErrMissing)
}

// onlyInstaller reports whether a classic plugin backup holds only the
// installer. It then has no list because there is nothing to list, not because
// the list was lost (#1025).
func onlyInstaller(files []storage.FileInfo) bool {
	installer := false
	for _, f := range files {
		name := path.Base(f.Path)
		if strings.HasPrefix(name, "config.tar") {
			return false
		}
		installer = installer || strings.HasSuffix(strings.TrimSuffix(name, encryptedSuffix), ".plg")
	}
	return installer
}

func (c *chain) list() Listing {
	last := len(c.q.Chain) - 1
	var l Listing
	if c.q.FromArchives {
		for i := range c.q.Chain {
			if err := c.step(i).fault(c.step(last)); err != nil {
				l.Gaps = append(l.Gaps, Gap{Step: i, Err: err})
			}
		}
	}
	newest := c.step(last)
	if newest.err != nil {
		switch {
		case !errors.Is(newest.err, errAbsent) && !c.q.FromArchives:
			l.Gaps = append(l.Gaps, Gap{Step: last, Err: newest.err})
		case errors.Is(newest.err, errAbsent):
			// The caller asked about a point that does not hold the item.
			l.Gaps = append(l.Gaps, Gap{Step: last, Err: ErrMissing})
		}
		return l
	}

	if c.ctx.Err() != nil {
		return l
	}
	volumes := newest.volumes
	if !newest.mapped {
		volumes = []stepVolume{{}}
	}
	dests := make([]string, 0, len(volumes))
	for _, v := range volumes {
		if v.Destination != "" && (v.BackedUp || !newest.complete) {
			dests = append(dests, v.Destination)
		}
	}
	merged := make([]merge, 0, len(volumes))
	recorded := false
	for _, v := range volumes {
		if newest.mapped && !newest.complete && v.leftOut() {
			continue
		}
		m := c.merge(v.Volume, newest)
		if c.ctx.Err() != nil {
			return l
		}
		if len(m.held) == 0 && len(m.gaps) == 0 && v.SkipReason == engine.SkipReasonUnchanged {
			m.gaps = append(m.gaps, Gap{Step: last, Volume: v.Destination, Err: errNotHeld})
		}
		recorded = recorded || m.recorded
		merged = append(merged, m)
	}

	mounts := engine.NewContainerMounts(dests)
	sources := 0
	for _, m := range merged {
		l.Gaps = append(l.Gaps, m.gaps...)
		if recorded && !m.recorded && !m.isFile && len(m.held) > 0 && len(m.gaps) == 0 {
			// The other volumes have a recorded listing, so this one lost it,
			// and with it the marks of its SQLite snapshots.
			l.Gaps = append(l.Gaps, Gap{Step: last, Volume: m.volume.Destination, Err: fmt.Errorf("recorded listing: %w", ErrMissing)})
		}
		sources += m.sources
		l.Archive = m.archive
		c.place(&l, m, mounts)
	}
	if sources != 1 || newest.mapped || last > 0 {
		l.Archive = ""
		slices.SortFunc(l.Files, func(a, b engine.TarIndexEntry) int { return strings.Compare(a.Path, b.Path) })
	}
	if l.Files == nil {
		l.Files = []engine.TarIndexEntry{}
	}
	return l
}

// merge is one volume of the item, put together from the steps that hold it.
type merge struct {
	volume Volume
	isFile bool
	held   []int // the steps that hold it, oldest first
	union
	recorded bool // the effective listing decided which files there are
	sources  int
	archive  string
	gaps     []Gap
}

func (c *chain) merge(v Volume, newest *step) merge {
	m := merge{volume: v, isFile: v.IsFile}
	var volumes []stepVolume
	var steps []int // where each is
	// Walk back to a step that holds the whole volume, or only to the one that
	// says what it held when that is enough.
	for i := len(c.q.Chain) - 1; i >= 0 && c.ctx.Err() == nil; i-- {
		s := c.step(i)
		if err := s.fault(newest); err != nil {
			if !c.q.FromArchives { // list reports it once for all volumes
				m.gaps = append(m.gaps, Gap{Step: i, Volume: v.Destination, Err: err})
			}
			if len(s.volumes) == 0 || !newest.mapped {
				continue
			}
		} else if s.err != nil || s.empty {
			continue
		}
		held, ok := s.holds(v)
		if !newest.mapped {
			held, ok = s.whole(), true
		}
		if !ok {
			continue
		}
		if len(volumes) == 0 {
			m.isFile = held.IsFile
			if !c.q.FromArchives && c.useRecorded(&m, i, held) {
				if m.held = []int{i}; !c.unused {
					return m
				}
			}
		}
		volumes, steps = append(volumes, held), append(steps, i)
		// Vault records no effective listing for a single file: the file that
		// was stored last is all there is.
		if s.complete || held.IsFile {
			break
		}
	}
	slices.Reverse(steps)
	slices.Reverse(volumes)
	if !m.recorded {
		m.held = steps
	}

	var stored union
	for n, held := range volumes {
		if c.ctx.Err() != nil {
			return m
		}
		idx, err := held.read(engine.IndexSuffix)
		if err != nil {
			m.gaps = append(m.gaps, Gap{Step: steps[n], Volume: v.Destination, Err: err})
			if !errors.Is(err, ErrAmbiguous) {
				continue
			}
		}
		c.found = true
		if c.q.FromArchives {
			for i := range idx.Files {
				idx.Files[i].SQLiteSnapshot = false
			}
		}
		if len(volumes) == 1 && !c.unused {
			stored.files = idx.Files
		} else {
			stored.add(n, idx.Files)
		}
		if !m.recorded {
			m.sources++
			m.archive = idx.Archive
		}
	}
	if len(volumes) == 0 {
		return m
	}
	if m.recorded { // and a step is Unused
		if m.keep(stored.has) > 0 {
			m.gaps = append(m.gaps, Gap{Step: steps[len(steps)-1], Volume: v.Destination, Err: errNotRestored})
		}
		return m
	}
	m.union = stored
	if len(volumes) == 1 && !c.unused || m.isFile {
		return m
	}
	// Drop the files that the volume no longer held when the last step that
	// stores it was made (#231, #345). Without a listing that says so, a restore
	// brings them back too.
	listing, err := volumes[len(volumes)-1].read(engine.ListingSuffix)
	notRestored := err != nil
	if err == nil {
		slices.SortFunc(listing.Files, byPath)
		listed := union{files: listing.Files}
		notRestored = slices.ContainsFunc(listing.Files, func(f engine.TarIndexEntry) bool { return !f.IsDir && !m.has(f) })
		m.keep(listed.has)
	}
	if c.unused && notRestored {
		m.gaps = append(m.gaps, Gap{Step: steps[len(steps)-1], Volume: v.Destination, Err: errNotRestored})
	}
	return m
}

// errNotRestored is the gap of a volume with files that only an Unused step
// holds, or that may have some.
var errNotRestored = fmt.Errorf("files of a step that a restore does not read: %w", ErrMissing)

// union is the files that one or more steps stored, the last step winning. It
// needs no map of them, because an item can have millions.
type union struct {
	files []engine.TarIndexEntry // sorted by byPath when there was more than one step
	added []engine.TarIndexEntry // the same, for what later steps added
	// sidecars holds the step that last stored each SQLite sidecar file.
	sidecars map[string]int
	stale    map[string]bool // see Listing.Stale
}

// byPath orders entries by path. An archive can name a directory "a/" that a
// listing names "a".
func byPath(a, b engine.TarIndexEntry) int {
	return strings.Compare(strings.TrimSuffix(a.Path, "/"), strings.TrimSuffix(b.Path, "/"))
}

// add takes the files of the next step, and keeps the slice.
func (u *union) add(step int, files []engine.TarIndexEntry) {
	u.findStale(step, files)
	if !slices.IsSortedFunc(files, byPath) {
		slices.SortStableFunc(files, byPath)
	}
	slices.Reverse(files) // the last of equal paths wins
	files = slices.CompactFunc(files, func(a, b engine.TarIndexEntry) bool { return byPath(a, b) == 0 })
	slices.Reverse(files)
	if u.files == nil {
		u.files = files
		return
	}
	files = replace(u.files, files)
	files = replace(u.added, files)
	if len(files) > 0 {
		u.added = append(u.added, files...)
		slices.SortFunc(u.added, byPath)
	}
}

// replace overwrites the entries of into that files has too, and returns the
// other files. Both are sorted.
func replace(into, files []engine.TarIndexEntry) []engine.TarIndexEntry {
	rest := files[:0]
	for _, f := range files {
		at, found := slices.BinarySearchFunc(into, f, byPath)
		if into = into[at:]; found {
			into[0] = f
		} else {
			rest = append(rest, f)
		}
	}
	return rest
}

// has reports whether the path of f is in the union.
func (u *union) has(f engine.TarIndexEntry) bool {
	if _, ok := slices.BinarySearchFunc(u.files, f, byPath); ok {
		return true
	}
	_, ok := slices.BinarySearchFunc(u.added, f, byPath)
	return ok
}

// keep drops the entries that wanted refuses, and returns how many of them are
// not directories.
func (u *union) keep(wanted func(engine.TarIndexEntry) bool) int {
	dropped := 0
	drop := func(f engine.TarIndexEntry) bool {
		if wanted(f) {
			return false
		}
		if !f.IsDir {
			dropped++
		}
		return true
	}
	u.files = slices.DeleteFunc(u.files, drop)
	u.added = slices.DeleteFunc(u.added, drop)
	return dropped
}

// findStale finds the SQLite sidecar files that an older step stored than their
// database. They belong to the older database, and beside the newer one SQLite
// would replay them.
func (u *union) findStale(step int, files []engine.TarIndexEntry) {
	suffixes := []string{"-wal", "-shm", "-journal"}
	if u.sidecars == nil {
		u.sidecars, u.stale = map[string]int{}, map[string]bool{}
	}
	for _, f := range files {
		for _, suffix := range suffixes {
			if strings.HasSuffix(f.Path, suffix) {
				u.sidecars[f.Path] = step
				delete(u.stale, f.Path)
			}
		}
	}
	if step == 0 || len(u.sidecars) == 0 {
		return
	}
	for _, f := range files {
		for _, suffix := range suffixes {
			if older, ok := u.sidecars[f.Path+suffix]; ok && older < step {
				u.stale[f.Path+suffix] = true
			}
		}
	}
}

// useRecorded takes the files from the effective listing that step i recorded
// of the volume. It reports false when there is none, so that the archives'
// indexes have to do.
func (c *chain) useRecorded(m *merge, i int, held stepVolume) bool {
	idx, err := held.read(engine.ListingSuffix)
	if errors.Is(err, ErrMissing) {
		return false
	}
	if err != nil {
		m.gaps = append(m.gaps, Gap{Step: i, Volume: m.volume.Destination, Err: err})
		if !errors.Is(err, ErrAmbiguous) {
			m.recorded = true
			return true
		}
	}
	c.found = true
	m.recorded, m.sources, m.archive = true, 1, idx.Archive
	m.files = idx.Files
	for j, f := range m.files {
		if f.IsDir || f.IsSymlink {
			m.files[j].Size = 0 // Lstat's figure, which is not the size of a file
		}
	}
	return true
}

// whole is everything a step holds as one volume, for a chain whose last step
// has no volume map to tell the volumes apart.
func (s *step) whole() stepVolume {
	if !s.mapped {
		return s.volumes[0]
	}
	return stepVolume{Volume: Volume{BackedUp: true}, read: func(kind string) (engine.TarIndex, error) {
		var out engine.TarIndex
		for _, v := range s.volumes {
			if !v.BackedUp {
				continue
			}
			idx, err := v.read(kind)
			if err != nil {
				return engine.TarIndex{}, fmt.Errorf("volume %s: %w", v.Destination, err)
			}
			for _, f := range idx.Files {
				if v.Destination != "" {
					f.Path = v.at(f.Path)
				}
				out.Files = append(out.Files, f)
			}
		}
		return out, nil
	}}
}

// at is the container path of a file in the volume.
func (v Volume) at(rel string) string {
	if v.IsFile {
		rel = ""
	}
	return engine.ContainerVolumePath(v.Destination, rel)
}

// place adds a merged volume to the listing under its path in the container.
//
// What lies below a deeper mount is left out, because the container does not see
// it and a restore of that path takes it from the deeper mount.
func (c *chain) place(l *Listing, m merge, mounts engine.ContainerMounts) {
	v := m.volume
	v.IsFile = m.isFile
	var below func(p string, isDir bool) bool
	if v.Destination != "" {
		below = mounts.Below(v.Destination)
	}
	outside := false
	files := append(m.files, m.added...)
	out := files[:0]
	for _, f := range files {
		if escapes(f.Path) {
			outside = true
			continue
		}
		stale := m.stale[f.Path]
		if v.Destination != "" {
			f.Path = v.at(f.Path)
			if below != nil && below(f.Path, f.IsDir) {
				continue
			}
		}
		if stale {
			if l.Stale == nil {
				l.Stale = map[string]bool{}
			}
			l.Stale[f.Path] = true
		}
		out = append(out, f)
	}
	if l.Files == nil {
		l.Files = out
	} else {
		l.Files = append(l.Files, out...)
	}
	if outside {
		l.Gaps = append(l.Gaps, Gap{Step: len(c.q.Chain) - 1, Volume: v.Destination, Err: ErrOutside})
	}
}

// escapes reports whether a listed path leaves its folder or volume.
func escapes(p string) bool {
	if !strings.Contains(p, "..") {
		return false
	}
	clean := path.Clean(strings.TrimLeft(p, "/"))
	return clean == ".." || strings.HasPrefix(clean, "../")
}
