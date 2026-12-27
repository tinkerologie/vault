package contents

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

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

// Reader lists what Backup Items hold. It needs no database.
type Reader struct {
	Adapter    storage.Adapter
	Passphrase string
	// Manifests opens the deduplicated repository. It is called only when a
	// step is deduplicated, and may be nil when none can be.
	Manifests func() (Manifests, error)
}

// List works out which files the item holds at the last step of the chain, and
// so what a restore of that step brings back: deleted files are left out, and a
// container volume that a step skipped as unchanged comes from the step that
// last stored it.
//
// What could not be read is in Gaps, for the caller to refuse or accept. The
// error is ErrNoListing when no step has any list, or the context's.
func (r Reader) List(ctx context.Context, q Query) (Listing, error) {
	if len(q.Chain) == 0 {
		return Listing{}, ErrNoListing
	}
	c := &chain{Reader: r, ctx: ctx, q: q, steps: make([]*step, len(q.Chain))}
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

// Volumes returns the volumes that a restore of the last step of a container's
// chain brings back, each with the archives that hold it. ErrMissing means that
// the last step has no volumes.json.
func (r Reader) Volumes(ctx context.Context, q Query) ([]ChainVolume, error) {
	c := &chain{Reader: r, ctx: ctx, q: q, steps: make([]*step, len(q.Chain))}
	newest := c.step(len(q.Chain) - 1)
	if newest.err != nil {
		return nil, newest.err
	}
	if !newest.mapped {
		return nil, fmt.Errorf("%s: %w", volumesFile, ErrMissing)
	}
	var out []ChainVolume
	for _, v := range newest.volumes {
		if v.leftOut() {
			continue
		}
		cv := ChainVolume{Destination: v.Destination, Archives: make([]string, len(q.Chain))}
		for i := range q.Chain {
			s := c.step(i)
			if s.err != nil && !errors.Is(s.err, errAbsent) && !storage.IsNotExist(s.err) {
				return nil, s.err
			}
			if held, ok := s.holds(v.Volume); ok {
				cv.Archives[i], cv.IsFile = held.Archive, held.IsFile
			}
		}
		out = append(out, cv)
	}
	return out, ctx.Err()
}

// ChainVolume is one volume of a container across a Backup Chain.
type ChainVolume struct {
	Destination string // in the last step
	IsFile      bool
	// Archives names the archive of the volume in each step. It is empty for a
	// step that does not hold the volume in an archive.
	Archives []string
}

// errAbsent marks a step that does not hold the item, which is not a fault.
var errAbsent = errors.New("the item is not in this step")

// chain reads the steps of one query, each at most once.
type chain struct {
	Reader
	ctx   context.Context
	q     Query
	steps []*step
	found bool // a list was read
	get   Manifests
}

// step is what one Restore Point holds of the item, as one volume with an empty
// Destination unless the item is a container with a volume map.
type step struct {
	err     error
	volumes []stepVolume
	mapped  bool // the volumes come from a container's volume map
	// complete says that the step holds the whole item and not only what
	// changed: it is deduplicated.
	complete bool
	// empty says that the step stored the item without any files to list.
	empty bool
}

type stepVolume struct {
	Volume
	// read returns the list of one kind, relative to the volume.
	read func(kind string) (engine.TarIndex, error)
}

// leftOut reports whether the backup skipped the volume on purpose. Its data in
// an earlier step is then not restored either (#742).
func (v Volume) leftOut() bool {
	return v.Destination == "" || !v.BackedUp && v.SkipReason != "" && v.SkipReason != engine.SkipReasonUnchanged
}

// same reports whether two steps' entries are the same volume. The source
// identifies it; the destination does for a source mounted twice, and for a
// step that did not record its source.
func (v Volume) same(o Volume) bool {
	if v.Source == "" || o.Source == "" {
		return path.Clean(v.Destination) == path.Clean(o.Destination)
	}
	return v.Source == o.Source
}

// holds returns the step's own entry for the volume if the step stores it.
func (s *step) holds(v Volume) (stepVolume, bool) {
	best := -1
	for i, o := range s.volumes {
		if !o.BackedUp || !v.same(o.Volume) {
			continue
		}
		if best < 0 || o.Destination == v.Destination {
			best = i
		}
	}
	if best < 0 {
		return stepVolume{}, false
	}
	return s.volumes[best], true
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
	case st.Absent:
		return &step{err: errAbsent}
	case st.Err != nil:
		return &step{err: st.Err}
	case st.Manifest != nil:
		return c.openDeduplicated(*st.Manifest)
	}
	it, err := OpenItem(c.Adapter, st.Dir, c.Passphrase)
	if err != nil {
		if c.q.Archive != "" {
			err = fmt.Errorf("%w: %w", ErrUnopened, err)
		}
		return &step{err: fmt.Errorf("listing the item's files: %w", err)}
	}
	if c.q.Type == "container" && c.q.Archive == "" {
		volumes, err := it.Volumes()
		if err == nil {
			s := &step{mapped: true}
			for _, v := range volumes {
				v.BackedUp = v.BackedUp && v.Archive != ""
				s.volumes = append(s.volumes, stepVolume{Volume: v, read: func(kind string) (engine.TarIndex, error) {
					return it.Index(it.volumeSidecar(v.Archive, kind))
				}})
			}
			return s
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
		rc, stored, err := it.open(name)
		if errors.Is(err, ErrNoPassphrase) || errors.Is(err, ErrMissing) {
			return engine.TarIndex{}, err
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		idx, err := engine.ReadTarIndex(rc)
		_ = rc.Close()
		if err != nil {
			return engine.TarIndex{}, rc.src.fault(stored, err)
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

	volumes := newest.volumes
	if !newest.mapped {
		volumes = []stepVolume{{}}
	}
	mounts := make([]string, 0, len(volumes))
	for _, v := range volumes {
		if v.Destination != "" && (v.BackedUp || !newest.complete) {
			mounts = append(mounts, v.Destination)
		}
	}
	merged := make([]merge, 0, len(volumes))
	recorded := false
	for _, v := range volumes {
		if newest.mapped && !newest.complete && v.leftOut() {
			continue
		}
		m := c.merge(v.Volume, newest)
		if len(m.held) == 0 && len(m.gaps) == 0 && v.SkipReason == engine.SkipReasonUnchanged {
			m.gaps = append(m.gaps, Gap{Step: last, Volume: v.Destination, Err: fmt.Errorf("no earlier step holds it: %w", ErrMissing)})
		}
		recorded = recorded || m.recorded
		merged = append(merged, m)
	}

	sources := 0
	for _, m := range merged {
		l.Gaps = append(l.Gaps, m.gaps...)
		if recorded && !m.recorded && !m.isFile && len(m.held) > 0 {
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
	volume   Volume
	isFile   bool
	held     []int // the steps that hold it, oldest first
	files    []engine.TarIndexEntry
	stale    map[string]bool
	recorded bool // the effective listing decided which files there are
	sources  int
	archive  string
	gaps     []Gap
}

func (c *chain) merge(v Volume, newest *step) merge {
	m := merge{volume: v, isFile: v.IsFile}
	var volumes []stepVolume
	// Walk back to a step that holds the whole volume, or only to the one that
	// says what it held when that is enough.
	for i := len(c.q.Chain) - 1; i >= 0; i-- {
		s := c.step(i)
		if err := s.fault(newest); err != nil {
			if !c.q.FromArchives { // list reports it once for all volumes
				m.gaps = append(m.gaps, Gap{Step: i, Volume: v.Destination, Err: err})
			}
			continue
		}
		if s.err != nil || s.empty {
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
				m.held = []int{i}
				return m
			}
		}
		m.held = append(m.held, i)
		volumes = append(volumes, held)
		// Vault records no effective listing for a single file: the file that
		// was stored last is all there is.
		if s.complete || held.IsFile {
			break
		}
	}
	slices.Reverse(m.held)
	slices.Reverse(volumes)

	byPath := map[string]int{} // position in m.files
	from := map[string]int{}   // step that last stored the path
	for n, held := range volumes {
		idx, err := held.read(engine.IndexSuffix)
		if err != nil {
			m.gaps = append(m.gaps, Gap{Step: m.held[n], Volume: v.Destination, Err: err})
			if !errors.Is(err, ErrAmbiguous) {
				continue
			}
		}
		c.found = true
		m.sources++
		m.archive = idx.Archive
		for _, f := range idx.Files {
			f.SQLiteSnapshot = f.SQLiteSnapshot && !c.q.FromArchives
			at, again := byPath[f.Path]
			if len(volumes) == 1 || !again {
				byPath[f.Path] = len(m.files)
				m.files = append(m.files, f)
			} else {
				m.files[at] = f
			}
			from[f.Path] = n
		}
	}
	if len(volumes) > 1 {
		m.prune(volumes[len(volumes)-1])
	}
	m.stale = staleSidecars(from)
	return m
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

// prune drops the files that the volume no longer held when the last step that
// stores it was made (#231, #345). Without a listing that says so, a restore
// brings them back too.
func (m *merge) prune(newest stepVolume) {
	listing, err := newest.read(engine.ListingSuffix)
	if err != nil {
		return
	}
	keep := make(map[string]bool, len(listing.Files))
	for _, f := range listing.Files {
		keep[strings.TrimSuffix(f.Path, "/")] = true
	}
	m.files = slices.DeleteFunc(m.files, func(f engine.TarIndexEntry) bool { return !keep[strings.TrimSuffix(f.Path, "/")] })
}

// staleSidecars finds the SQLite sidecar files that an older step stored than
// their database. They belong to the older database, and beside the newer one
// SQLite would replay them.
func staleSidecars(from map[string]int) map[string]bool {
	stale := map[string]bool{}
	for p, n := range from {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if base, ok := strings.CutSuffix(p, suffix); ok {
				if database, listed := from[base]; listed && n < database {
					stale[p] = true
				}
			}
		}
	}
	return stale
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
// A link that a deeper mount covers is left out, because a restore of that path
// takes it from the deeper mount.
func (c *chain) place(l *Listing, m merge, mounts []string) {
	v := m.volume
	v.IsFile = m.isFile
	outside := false
	for _, f := range m.files {
		stale := m.stale[f.Path]
		if clean := path.Clean(strings.TrimLeft(f.Path, "/")); clean == ".." || strings.HasPrefix(clean, "../") {
			outside = true
			continue
		}
		if v.Destination != "" {
			f.Path = v.at(f.Path)
			if f.IsSymlink && !engine.ContainerVolumeOwns(v.Destination, f.Path, mounts) {
				continue
			}
		}
		if stale {
			if l.Stale == nil {
				l.Stale = map[string]bool{}
			}
			l.Stale[f.Path] = true
		}
		l.Files = append(l.Files, f)
	}
	if outside {
		l.Gaps = append(l.Gaps, Gap{Step: len(c.q.Chain) - 1, Volume: v.Destination, Err: ErrOutside})
	}
}
