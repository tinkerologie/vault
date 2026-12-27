package recovery

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// ExtractOptions controls an extraction.
type ExtractOptions struct {
	// Items to extract; empty means every item in the point.
	Items []string
	// Include limits extraction to these item-relative paths (as printed by
	// Contents) and everything beneath them. Empty extracts everything.
	Include []string
	// Dest is the local folder to extract into. Each item gets its own
	// subfolder.
	Dest string
	// Raw copies the stored archives as-is (decrypted and decompressed)
	// instead of unpacking them.
	Raw bool
	// SafeNames rewrites names Windows cannot store. Nil means "only on
	// Windows". It cannot be turned off on Windows, where an unsafe name
	// such as "a:b" would be written as an alternate data stream.
	SafeNames *bool
	// Overwrite allows extracting into an item folder that is not empty.
	Overwrite bool
	// Progress, when set, receives one line per milestone.
	Progress func(string)
}

// Skip is a backed-up path that was deliberately not recreated.
type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ItemReport summarises the extraction of one item.
type ItemReport struct {
	Item    string   `json:"item"`
	Type    string   `json:"type"`
	Dir     string   `json:"dir"`
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	Pruned  int      `json:"pruned,omitempty"`
	Renamed []Rename `json:"renamed,omitempty"`
	Skipped []Skip   `json:"skipped,omitempty"`
	// Missing says what could not be read or placed. Everything else was still
	// recovered, and Error is set too.
	Missing []string `json:"missing,omitempty"`
	// Outdated lists files that may be an older version than the one the
	// recovery point holds, because a run with a newer copy cannot be read.
	Outdated []string `json:"outdated,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Report summarises an extraction. An item that failed has Error set; the
// other items are still extracted.
type Report struct {
	Point string       `json:"point"`
	Items []ItemReport `json:"items"`
}

// Failed reports whether any item failed.
func (r Report) Failed() bool {
	for _, it := range r.Items {
		if it.Error != "" {
			return true
		}
	}
	return false
}

// Extract recovers items of a restore point into opts.Dest.
func (s *Session) Extract(ctx context.Context, p Point, opts ExtractOptions) (Report, error) {
	if p.Locked {
		return Report{}, p.lockedError()
	}
	if opts.Dest == "" {
		return Report{}, errors.New("a destination folder is required")
	}
	dest, err := filepath.Abs(opts.Dest)
	if err != nil {
		return Report{}, fmt.Errorf("resolve destination: %w", err)
	}
	// Recovery never writes onto a live boot drive. The DR tool cannot tell a
	// Flash Drive Backup from other items (it has no Job database), so the
	// rule covers every item: a recovered copy belongs in a staging folder.
	// An unresolvable location (a file in the path, a symlink loop) cannot
	// be created either; MkdirAll below reports the real cause.
	if err := refuseSystemFolder(dest); err != nil {
		return Report{}, fmt.Errorf("--to %s: %w", dest, err)
	}
	if err := checkBootDrive(dest); err != nil {
		return Report{}, fmt.Errorf("--to %s: %w", dest, err)
	}
	if err := os.MkdirAll(dest, 0o750); err != nil {
		return Report{}, fmt.Errorf("create destination %s: %w", dest, err)
	}
	safe := defaultSafeNames()
	if opts.SafeNames != nil && !safe {
		safe = *opts.SafeNames
	}
	items, err := selectItems(p, opts.Items)
	if err != nil {
		return Report{}, err
	}

	// Windows-safe names include keeping case twins apart, even on a
	// case-sensitive filesystem: the files may be copied to Windows later.
	rep := Report{Point: p.StoragePath}
	rootNames := newNamer(safe, safe || caseInsensitiveFS())
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		ir := ItemReport{Item: item.Name, Type: item.Type}
		local, err := rootNames.local(item.Name)
		if err == nil && strings.ContainsRune(filepath.ToSlash(local), '/') {
			err = fmt.Errorf("item name %q is not a single folder name", item.Name)
		}
		if err == nil {
			ir.Dir = filepath.Join(dest, local)
			// --to / with an item named "boot" would otherwise write into
			// /boot itself: each item's folder gets the same check.
			err = checkBootDrive(ir.Dir)
		}
		if err == nil {
			err = s.extractItem(ctx, p, item, ir.Dir, safe, opts, &ir)
		}
		if err != nil {
			ir.Error = err.Error()
		}
		rep.Items = append(rep.Items, ir)
	}
	return rep, nil
}

func selectItems(p Point, names []string) ([]Item, error) {
	if len(names) == 0 {
		return p.Items, nil
	}
	out := make([]Item, 0, len(names))
	for _, n := range names {
		it, ok := p.Item(n)
		if !ok {
			return nil, fmt.Errorf("%s does not contain an item named %q", p.StoragePath, n)
		}
		out = append(out, it)
	}
	return out, nil
}

// extractor writes one item's files under root.
type extractor struct {
	ctx      context.Context
	root     string
	handle   *os.Root // pinned to root; every write goes through it
	names    *namer
	include  []string
	report   *ItemReport
	progress func(string)

	written  map[string]string // display path -> local file path
	sizes    map[string]int64  // display path -> bytes written
	links    map[string]string // display path -> path below root of each link it created
	dirTimes map[string]dirMeta
	checked  map[string]bool // local dirs verified to have no symlink in their path

	// A chain only: what each tree held in the end (display path -> kind), the
	// trees by prefix and whether a listing covers them, and whether an earlier
	// step is written.
	listed  map[string]listedKind
	covered map[string]bool
	older   bool
	// listedAt is the step that each tree's listing comes from.
	listedAt map[string]int
	trees    *itemTrees // nil when nothing is unpacked, or outside a chain
	faults   []fault

	// Where in the chain recovery is, and the step that supplied each file, or
	// that had a reason to leave it out.
	step      int
	tree      string
	from      map[string]origin
	skippedAt map[string]int

	mounts engine.ContainerMounts // of a container
	hidden map[string]int         // tree -> its files below another volume's mount point
	filled map[string]bool        // the trees that something was recovered into
	// damaged holds, by display path, why a file has no whole copy that is as new
	// as it should be. A later step that supplies the file clears it.
	damaged map[string]error
}

// origin is the step and tree that a recovered file comes from, and what the
// archive says of it.
type origin struct {
	step    int
	tree    string
	size    int64
	modTime time.Time
}

// fault is a step of a chain that could not give all that it holds of a tree.
type fault struct {
	step int
	tree string
	held map[string]bool // display paths; nil when it is not known what it holds
	err  error
}

// damagedError marks a fault of the backup, not of the recovery destination.
// Recovery reports it and goes on with the rest.
type damagedError struct{ error }

func (e damagedError) Unwrap() error { return e.error }

// tolerate records a fault of the backup and returns any other error.
func (x *extractor) tolerate(where string, err error) error {
	var damaged damagedError
	if err == nil || x.ctx.Err() != nil || !errors.As(err, &damaged) {
		return err
	}
	x.miss("%s: %v", where, err)
	return nil
}

func (x *extractor) miss(format string, args ...any) {
	x.report.Missing = append(x.report.Missing, fmt.Sprintf(format, args...))
}

type dirMeta struct {
	mode    os.FileMode
	modTime time.Time
}

func (s *Session) extractItem(ctx context.Context, p Point, item Item, root string, safe bool, opts ExtractOptions, rep *ItemReport) error {
	if err := prepareRoot(root, opts.Overwrite); err != nil {
		return err
	}
	handle, err := openItemRoot(root)
	if err != nil {
		return err
	}
	defer handle.Close()
	x := &extractor{
		ctx:      ctx,
		root:     root,
		handle:   handle,
		names:    newNamer(safe, safe || caseInsensitiveFS()),
		report:   rep,
		progress: opts.Progress,
		written:  map[string]string{},
		sizes:    map[string]int64{},
		dirTimes: map[string]dirMeta{},
		checked:  map[string]bool{},
		hidden:   map[string]int{},
		filled:   map[string]bool{},
		damaged:  map[string]error{},
		from:     map[string]origin{}, skippedAt: map[string]int{},
	}
	for _, inc := range opts.Include {
		clean, err := cleanBackupPath(inc)
		if err != nil {
			return err
		}
		x.include = append(x.include, clean)
	}
	defer func() { rep.Renamed = x.names.renames }()

	id, deduplicated, err := p.manifestID(item.Name)
	if err != nil {
		return err
	}
	if deduplicated {
		if opts.Raw {
			return errors.New("--raw applies to classic backups only; dedup backups have no archives to copy")
		}
		repo, err := s.dedupRepo(ctx)
		if err != nil {
			return err
		}
		x.say("extracting %s (%s, deduplicated) to %s", item.Name, item.Type, root)
		return x.finish(x.tolerate(p.StoragePath, s.extractDedup(x, repo, id, item)))
	}

	chain, err := s.chain(p)
	if err != nil {
		return err
	}
	rd := s.reader(ctx)
	var trees *itemTrees
	if !opts.Raw { // which needs neither volume map nor listing
		trees, err = s.treeArchives(ctx, rd, chain, item)
		if errors.Is(err, contents.ErrCorrupt) {
			x.miss("%s: %v; its volumes are recovered as stored archives", p.StoragePath, err)
		} else if err != nil {
			return err
		}
	}
	if trees != nil {
		x.trees = trees
		x.mounts = trees.mounts
		if len(chain) > 1 {
			if err := s.readListings(x, rd, chain, item, trees); err != nil {
				return err
			}
		}
	}
	for i, step := range chain {
		x.step, x.older = i, i < len(chain)-1
		if _, ok := step.Item(item.Name); !ok {
			continue
		}
		if len(chain) > 1 {
			x.say("extracting %s from %s (%d of %d, %s)", item.Name, step.StoragePath, i+1, len(chain), step.BackupType)
		} else {
			x.say("extracting %s (%s) to %s", item.Name, item.Type, root)
		}
		if err := x.tolerate(step.StoragePath, s.extractStep(x, rd, chain, i, item, trees, opts.Raw)); err != nil {
			return err
		}
	}
	if trees != nil {
		x.checkComplete()
	} else if len(chain) > 1 {
		x.say("note: %s is %s; each run's files are in their own folder, oldest first, and must be combined with the original tools (for example qemu-img for VM disks)", item.Name, p.BackupType)
	}
	return x.finish(nil)
}

// extractStep extracts what one step of a classic item's chain holds.
func (s *Session) extractStep(x *extractor, rd *contents.Reader, chain []Point, i int, item Item, trees *itemTrees, raw bool) error {
	step := chain[i]
	id, deduplicated, err := step.manifestID(item.Name)
	if err != nil {
		return x.lose(step, err)
	}
	if deduplicated {
		repo, err := s.dedupRepo(x.ctx)
		if err != nil {
			if x.ctx.Err() != nil {
				return err
			}
			return x.lose(step, err)
		}
		err = s.extractDedup(x, repo, id, item)
		if damaged := (damagedError{}); errors.As(err, &damaged) {
			return x.lose(step, err)
		}
		return err
	}
	// Files that are not unpacked keep their stored names, so in a chain each
	// step gets its own folder. Otherwise a later step would replace the full
	// backup's data.tar, or for a VM its disk image with the incremental delta.
	place := storedPlace{}
	run := path.Base(step.StoragePath)
	if trees != nil {
		place = storedPlace{trees: trees.steps[i], dir: metadataDir, volumeDir: metadataDir, lost: trees.lostAt(i)}
		if place.unread = trees.unreadMap(i); place.unread != nil {
			place.volumeDir = path.Join(metadataDir, run)
		}
	} else if len(chain) > 1 {
		place = storedPlace{dir: run, volumeDir: run}
	}
	stored, err := openItem(rd, step, item)
	if err != nil {
		return x.lose(step, fmt.Errorf("list the files of %s: %w", item.Name, err))
	}
	return s.extractClassicStep(x, stored, step, item, place, raw)
}

// storedPlace says where the stored files of one step go.
type storedPlace struct {
	trees map[string][]treeArchive // the archives to unpack, by archiveKey
	dir   string                   // for the other files
	// volumeDir is for volume archives that trees does not have. unread is why
	// it may lack some: the step's volume map cannot be read.
	volumeDir string
	unread    error
	lost      map[string]error // the trees that the step may have held, but has no archive of
}

// lose records that a step could not be used. With trees, checkComplete finds
// out what is missing for that reason. Without, something is.
func (x *extractor) lose(step Point, err error) error {
	if x.trees == nil {
		return damagedError{err}
	}
	x.loseTrees(fmt.Errorf("%s: %w", step.StoragePath, err))
	return nil
}

// loseTrees records a fault of the current step for every tree.
func (x *extractor) loseTrees(err error) {
	for _, tree := range x.trees.all() {
		x.faults = append(x.faults, fault{step: x.step, tree: tree.prefix, err: err})
	}
}

// loseArchive records a fault of the archive that the current step has of trees.
// The index beside it, if it can be read, says which files that concerns.
func (x *extractor) loseArchive(stored *contents.Item, key string, trees []treeArchive, err error) {
	index := archiveIndex(stored, key)
	for _, tree := range trees {
		lost := fault{step: x.step, tree: tree.prefix, err: err}
		if index != nil {
			lost.held = map[string]bool{}
			x.eachListed(tree, *index, func(display string, e engine.TarIndexEntry) {
				if !e.IsDir {
					lost.held[display] = true
				}
			})
		}
		x.faults = append(x.faults, lost)
	}
}

// supplied records that the current step gave the file or link at display.
func (x *extractor) supplied(display string, size int64, modTime time.Time) {
	x.from[display] = origin{step: x.step, tree: x.tree, size: size, modTime: modTime}
	delete(x.damaged, display)
}

// checkComplete works out what the faults of the steps cost. A file counts as
// recovered only when it comes from the last step that holds it, or from a later
// one. An older copy stays, and is reported as one.
func (x *extractor) checkComplete() {
	for _, v := range x.trees.all() {
		if !x.concerns(v.prefix) {
			continue
		}
		var faults []fault
		for _, f := range x.faults {
			if f.tree == v.prefix {
				faults = append(faults, f)
			}
		}
		if !x.filled[v.prefix] {
			reasons := reasonsOf(faults)
			if len(reasons) > 0 { // else nothing says that the volume held anything
				x.miss("nothing of /%s was recovered (%s)", v.prefix, strings.Join(reasons, "; "))
			}
			continue
		}
		if len(faults) == 0 {
			continue
		}
		absent, outdated, unsure := x.judge(v, faults)
		reason := strings.Join(reasonsOf(faults), "; ")
		if len(outdated) > 0 {
			x.report.Outdated = append(x.report.Outdated, outdated...)
			x.miss("%d files of /%s, such as %s, may be an older version, because a run that may hold a newer one cannot be read (%s)", len(outdated), v.prefix, outdated[0], reason)
		}
		if len(absent) > 0 {
			x.miss("%d files of /%s, such as %s, are only in a run that cannot be read (%s)", len(absent), v.prefix, absent[0], reason)
		}
		if unsure && !v.isFile {
			x.miss("/%s may lack files: there is no listing to compare with, and a run cannot be read (%s)", v.prefix, reason)
		}
	}
}

// judge returns the files of a tree that were not recovered because of faults,
// and those that may be an older version. unsure says that there can be more
// files, which nothing names.
func (x *extractor) judge(tree treeArchive, faults []fault) (absent, outdated []string, unsure bool) {
	lost, old := map[string]bool{}, map[string]bool{}
	isListed := func(display string) bool {
		kind, ok := x.listed[display]
		return ok && !kind.dir
	}
	for _, f := range faults {
		// Only a listing made in or after the lost step knows what it changed.
		at, known := x.listedAt[tree.prefix]
		known = known && at >= f.step
		if f.held == nil {
			unsure = unsure || !known
			for display, o := range x.from {
				if o.tree != tree.prefix || o.step >= f.step || known && (!isListed(display) || x.listed[display].matches(o)) {
					continue
				}
				old[display] = true
			}
			continue
		}
		for display := range f.held {
			if !x.wanted(display) || known && !isListed(display) {
				continue
			}
			if at, skipped := x.skippedAt[display]; skipped && at >= f.step {
				continue
			}
			if o, ok := x.from[display]; !ok {
				lost[display] = true
			} else if o.step < f.step {
				old[display] = true
			}
		}
	}
	for display, kind := range x.listed {
		if kind.tree != tree.prefix || kind.dir || kind.link || !x.wanted(display) {
			continue
		}
		_, skipped := x.skippedAt[display]
		if _, ok := x.from[display]; !ok && !skipped {
			lost[display] = true
		}
	}
	for display := range x.damaged { // reported by itself
		delete(lost, display)
	}
	return slices.Sorted(maps.Keys(lost)), slices.Sorted(maps.Keys(old)), unsure
}

// reasonsOf returns why the steps failed, without repeats, and only the first few.
func reasonsOf(faults []fault) []string {
	const shown = 3
	var out []string
	more := 0
	for _, f := range faults {
		switch reason := f.err.Error(); {
		case slices.Contains(out, reason):
		case len(out) < shown:
			out = append(out, reason)
		default:
			more++
		}
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("and %d more", more))
	}
	return out
}

// concerns reports whether the --include filter takes anything of a tree.
func (x *extractor) concerns(tree string) bool {
	return x.wanted(tree) || slices.ContainsFunc(x.include, func(inc string) bool { return tree == "" || strings.HasPrefix(inc, tree+"/") })
}

// prepareRoot creates an item's folder, refusing to merge into a non-empty
// one unless overwrite is set.
func prepareRoot(root string, overwrite bool) error {
	if info, err := os.Lstat(root); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s exists and is not a folder", root)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		if len(entries) > 0 && !overwrite {
			return fmt.Errorf("%s is not empty (use --overwrite to extract into it anyway)", root)
		}
		return nil
	}
	return os.MkdirAll(root, 0o750)
}

// openItemRoot pins the item folder, confirming the handle is the real directory
// prepareRoot inspected. os.Root then keeps a raced symlink from leading a write
// outside the folder.
func openItemRoot(root string) (*os.Root, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a real folder", root)
	}
	handle, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	opened, err := handle.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = handle.Close()
		return nil, fmt.Errorf("%s changed while being opened", root)
	}
	return handle, nil
}

// rel converts a path produced by target() to one relative to the item folder.
func (x *extractor) rel(full string) (string, error) {
	return filepath.Rel(x.root, full)
}

func (x *extractor) say(format string, args ...any) {
	if x.progress != nil {
		x.progress(fmt.Sprintf(format, args...))
	}
}

func (x *extractor) skip(p, reason string) {
	x.report.Skipped = append(x.report.Skipped, Skip{Path: p, Reason: reason})
	x.skippedAt[p] = x.step
}

// wanted applies the --include filter to a display path.
func (x *extractor) wanted(display string) bool {
	if len(x.include) == 0 {
		return true
	}
	for _, inc := range x.include {
		if inc == "" || display == inc || strings.HasPrefix(display, inc+"/") {
			return true
		}
	}
	return false
}

// target maps a display path to a local path, ensuring every existing
// component between root and the path is a real directory (never a symlink),
// so a pre-existing link in an --overwrite target cannot redirect writes.
func (x *extractor) target(display string) (string, error) {
	rel, err := x.names.local(display)
	if err != nil {
		return "", err
	}
	// The namer already confines rel; this is the explicit barrier (CWE-22)
	// static analysis recognises, and a second line of defence.
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%q is not a path inside the item folder", display)
	}
	full := filepath.Join(x.root, rel)
	if !isWithin(x.root, full) {
		return "", fmt.Errorf("%q resolves outside the item folder", display)
	}
	if err := x.checkParents(filepath.Dir(full)); err != nil {
		return "", err
	}
	return full, nil
}

func (x *extractor) checkParents(dir string) error {
	if x.checked[dir] || dir == x.root || !isWithin(x.root, dir) {
		return nil
	}
	if err := x.checkParents(filepath.Dir(dir)); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("refusing to write through symlink %s", dir)
	case !info.IsDir():
		return fmt.Errorf("%s exists and is not a folder", dir)
	}
	x.checked[dir] = true
	return nil
}

func isWithin(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (x *extractor) mkdir(display string, mode os.FileMode, modTime time.Time) error {
	full, err := x.target(display)
	if err != nil {
		return err
	}
	rel, err := x.rel(full)
	if err != nil {
		return err
	}
	if err := x.handle.MkdirAll(rel, 0o750); err != nil {
		return err
	}
	x.dirTimes[full] = dirMeta{mode: mode, modTime: modTime}
	return nil
}

// writeFile creates display with the bytes from r.
func (x *extractor) writeFile(display string, r io.Reader, mode os.FileMode, modTime time.Time) (int64, error) {
	return x.writeSized(display, r, -1, mode, modTime)
}

// writeSized is writeFile for content that must have size bytes, unless size is
// negative. If the content cannot be read whole, a copy from an earlier step is
// kept. Without one, what could be read is left in place.
func (x *extractor) writeSized(display string, r io.Reader, size int64, mode os.FileMode, modTime time.Time) (int64, error) {
	full, err := x.target(display)
	if err != nil {
		return 0, err
	}
	rel, err := x.rel(full)
	if err != nil {
		return 0, err
	}
	if err := x.handle.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
		return 0, err
	}
	if info, err := x.handle.Lstat(rel); err == nil && !info.Mode().IsRegular() {
		return 0, fmt.Errorf("refusing to replace %s, which is not a regular file", full)
	}
	to, flags := rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY
	_, replaces := x.from[display]
	if replaces {
		to, flags = filepath.Join(filepath.Dir(rel), fmt.Sprintf(".vault-recover-%d.part", os.Getpid())), os.O_CREATE|os.O_EXCL|os.O_WRONLY
	}
	f, err := x.handle.OpenFile(to, flags, 0o600)
	if err != nil {
		return 0, err
	}
	src := &ctxReader{ctx: x.ctx, r: r}
	n, err := io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	var damaged error
	switch {
	case err != nil && src.err == nil:
		if replaces {
			_ = x.handle.Remove(to)
		}
		return n, fmt.Errorf("write %s: %w", full, err)
	case err != nil:
		damaged = fmt.Errorf("only the first %d bytes could be read: %w", n, err)
	case size >= 0 && n != size:
		damaged = fmt.Errorf("rebuilt %d bytes, backup recorded %d", n, size)
	}
	if damaged != nil && replaces {
		_ = x.handle.Remove(to)
		return n, damagedError{fmt.Errorf("%s: %w", display, damaged)}
	}
	if replaces {
		if err := x.handle.Rename(to, rel); err != nil {
			_ = x.handle.Remove(to)
			return n, err
		}
	}
	x.applyMeta(rel, mode, modTime)
	x.written[display] = full
	x.sizes[display] = n
	if damaged != nil {
		x.damaged[display] = damaged
		return n, damagedError{fmt.Errorf("%s: %w", display, damaged)}
	}
	x.supplied(display, n, modTime)
	return n, nil
}

// applyMeta restores permission bits (not on Windows, where they would only
// make recovered files read-only) and the modification time. A symlink swapped
// in at rel is left alone rather than followed.
func (x *extractor) applyMeta(rel string, mode os.FileMode, modTime time.Time) {
	info, err := x.handle.Lstat(rel)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if runtime.GOOS != "windows" && mode != 0 {
		_ = x.handle.Chmod(rel, mode.Perm()|0o200)
	}
	if !modTime.IsZero() {
		_ = x.handle.Chtimes(rel, modTime, modTime)
	}
}

// finish totals the files left in place (a later chain step may rewrite or
// prune a file) and applies directory metadata deepest first, once nothing
// else needs to be written inside them. It returns err, or else an error that
// sums up what is missing.
func (x *extractor) finish(err error) error {
	if err != nil {
		return err
	}
	for _, display := range slices.Sorted(maps.Keys(x.damaged)) {
		if _, ok := x.from[display]; ok {
			x.report.Outdated = append(x.report.Outdated, display)
			x.miss("%s: %v; it may be an older version", display, x.damaged[display])
			continue
		}
		x.miss("%s: %v", display, x.damaged[display])
	}
	for _, tree := range slices.Sorted(maps.Keys(x.hidden)) {
		x.skip(tree, fmt.Sprintf("%d files below the mount point of another volume, which the container cannot see, were not recovered", x.hidden[tree]))
	}
	x.report.Files = len(x.written)
	x.report.Bytes = 0
	for _, n := range x.sizes {
		x.report.Bytes += n
	}
	dirs := make([]string, 0, len(x.dirTimes))
	for d := range x.dirTimes {
		dirs = append(dirs, d)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		rel, err := x.rel(d)
		if err != nil {
			return err
		}
		x.applyMeta(rel, x.dirTimes[d].mode|0o700, x.dirTimes[d].modTime)
	}
	if err := x.ctx.Err(); err != nil {
		return err
	}
	const shown = 3
	switch missing := x.report.Missing; {
	case len(missing) == 0:
		return nil
	case len(missing) > shown:
		return fmt.Errorf("not everything could be recovered: %s; and %d more", strings.Join(missing[:shown], "; "), len(missing)-shown)
	default:
		return fmt.Errorf("not everything could be recovered: %s", strings.Join(missing, "; "))
	}
}

// ctxReader stops when the context ends, and keeps a failure to read.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
	err error
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// extractDedup rebuilds a dedup item's files from their chunks.
func (s *Session) extractDedup(x *extractor, repo *dedup.Repo, id dedup.ID, item Item) error {
	m, err := repo.GetManifest(id)
	if err != nil {
		return damagedError{fmt.Errorf("read dedup manifest: %w", err)}
	}
	if item.Type == "container" && x.covered == nil { // not a step of a classic chain
		x.mounts = engine.NewContainerMounts(contents.TreeMounts(m))
	}
	err = walkDedup(repo, item.Type, m, dedupVisitor{entry: func(tree, display string, e dedup.ManifestEntry) error {
		x.filled[tree], x.tree = true, tree
		if display == "" || !x.wanted(display) || x.hides(tree, display, e.IsDir) || x.stale(tree, display, e.IsDir, false) {
			return nil
		}
		// Same rule as the classic path: one name that cannot be mapped
		// (escaping, or not valid UTF-8) is reported, not fatal for the item.
		if _, err := x.names.local(display); err != nil {
			x.skip(display, err.Error())
			return nil
		}
		if e.IsDir {
			return x.mkdir(display, os.FileMode(e.Mode).Perm(), parseTime(e.ModTime))
		}
		_, err := x.writeSized(display, &chunkReader{repo: repo, chunks: e.Chunks}, e.Size, os.FileMode(e.Mode).Perm(), parseTime(e.ModTime))
		if damaged := (damagedError{}); x.ctx.Err() == nil && errors.As(err, &damaged) {
			x.faults = append(x.faults, fault{step: x.step, tree: tree, held: map[string]bool{display: true}, err: err})
			return nil
		}
		return err
	}, link: func(tree, display string, l dedup.ManifestLink) error {
		x.tree = tree
		if x.wanted(display) && !x.hides(tree, display, false) && !x.stale(tree, display, false, true) {
			x.recreateLink(display, l.Target)
		}
		return x.ctx.Err()
	}, unreadable: func(tree string, err error) error {
		if x.trees != nil { // a later step may hold all of it
			x.faults = append(x.faults, fault{step: x.step, tree: tree, err: err})
			return nil
		}
		return x.tolerate("deduplicated data", damagedError{err})
	}})
	if errors.Is(err, dedup.ErrInvalidLinks) {
		return damagedError{err}
	}
	return err
}

// chunkReader streams a file's chunks in order.
type chunkReader struct {
	repo   *dedup.Repo
	chunks []dedup.ID
	buf    []byte
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if len(c.chunks) == 0 {
			return 0, io.EOF
		}
		data, err := c.repo.Get(c.chunks[0])
		if err != nil {
			return 0, fmt.Errorf("read chunk %x: %w", c.chunks[0], err)
		}
		c.buf, c.chunks = data, c.chunks[1:]
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// extractClassicStep unpacks one restore point's stored files for an item.
// Tree archives are streamed straight from storage into the item folder;
// other files are copied as-is.
func (s *Session) extractClassicStep(x *extractor, stored *contents.Item, step Point, item Item, place storedPlace, raw bool) error {
	files := stored.Files()
	if len(files) == 0 {
		// Not x.skip, which takes the path of a file.
		x.report.Skipped = append(x.report.Skipped, Skip{Path: item.Name, Reason: "no data stored for this item in " + step.StoragePath})
		if place.trees != nil {
			return x.lose(step, errors.New("no data stored for this item"))
		} else if place.dir != "" { // one run of a chain, which needs them all
			x.miss("%s: no data stored for this item", step.StoragePath)
		}
		return nil
	}
	sums := step.checksums[item.Name]
	seen, sidecar := map[string]bool{}, map[string]bool{}
	unplaced := ""
	for _, f := range files {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		if !raw && isSidecar(f.Path) {
			sidecar[archiveKey(f.Path)] = true
			continue
		}
		seen[archiveKey(f.Path)] = true
		err := s.extractStoredFile(x, stored, f, sums[path.Base(f.Path)], place)
		if err = x.tolerate(f.Path, err); err != nil {
			return fmt.Errorf("%s: %w", path.Base(f.Path), err)
		}
		if key := archiveKey(f.Path); place.unread != nil && place.trees[key] == nil && strings.HasPrefix(key, "volume_") {
			unplaced = key
		}
	}
	for _, tree := range slices.Sorted(maps.Keys(place.lost)) {
		err := fmt.Errorf("%s: %w", step.StoragePath, place.lost[tree])
		if unplaced != "" {
			err = fmt.Errorf("%w, so archives such as %s are recovered as stored in %s", err, unplaced, place.volumeDir)
		}
		x.faults = append(x.faults, fault{step: x.step, tree: tree, err: err})
	}
	for _, key := range slices.Sorted(maps.Keys(place.trees)) {
		// A plugin that has only its installer has no archive (#1025).
		if !seen[key] && (item.Type != "plugin" || sidecar[key]) {
			x.loseArchive(stored, key, place.trees[key], fmt.Errorf("%s: %s is not there", step.StoragePath, key))
		}
	}
	return nil
}

func (s *Session) extractStoredFile(x *extractor, item *contents.Item, f storage.FileInfo, wantSum string, place storedPlace) error {
	key := archiveKey(f.Path)
	trees, dir := place.trees[key], place.dir
	if strings.HasPrefix(key, "volume_") {
		dir = place.volumeDir
	}
	if len(trees) == 0 && !x.wanted(path.Join(dir, rawName(f.Path))) {
		return nil
	}
	x.tree = metadataDir
	fail := func(err error) error {
		if x.ctx.Err() != nil {
			return x.ctx.Err()
		}
		if len(trees) > 0 {
			x.loseArchive(item, key, trees, fmt.Errorf("%s: %w", f.Path, err))
		} else {
			x.damaged[path.Join(dir, rawName(f.Path))] = err
		}
		return nil
	}
	rc, err := item.OpenStored(f)
	if err != nil {
		return fail(err)
	}
	defer rc.Close()
	hasher := sha256.New()
	stored := io.TeeReader(rc, hasher)
	plain, closeFn, localName, err := runner.OpenStoredStream(stored, path.Base(f.Path), s.passphrase)
	if err != nil {
		return fail(err)
	}
	defer closeFn() //nolint:errcheck // read-only stream

	if len(trees) > 0 {
		err = x.untar(plain, trees...)
	} else {
		_, err = x.writeFile(path.Join(dir, localName), plain, 0o644, f.ModTime)
	}
	if damaged := (damagedError{}); errors.As(err, &damaged) {
		return fail(damaged.error)
	}
	if err != nil {
		return err
	}
	// Drain what the reader did not need (tar padding, a skipped file) so
	// the checksum covers the whole stored object.
	if _, err := io.Copy(io.Discard, &ctxReader{ctx: x.ctx, r: stored}); err != nil {
		return damagedError{err}
	}
	if wantSum != "" {
		if got := hex.EncodeToString(hasher.Sum(nil)); got != wantSum {
			return damagedError{fmt.Errorf("checksum mismatch: stored object is %s, backup recorded %s", got, wantSum)}
		}
	}
	return nil
}

// untar extracts a classic tar archive into each of its trees.
func (x *extractor) untar(r io.Reader, trees ...treeArchive) error {
	for _, tree := range trees {
		x.filled[tree.prefix] = true
	}
	plain, closeFn, err := engine.DecompressingReader(r)
	if err != nil {
		return damagedError{err}
	}
	defer closeFn() //nolint:errcheck // read-only stream
	end := &tarEnd{r: plain}
	tr := tar.NewReader(end)
	for {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		// Zeros that end the last file are not the trailer. Next repeats an error.
		_, _ = io.Copy(io.Discard, tr)
		end.zeros = 0
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if end.zeros < tarTrailer {
				return damagedError{errors.New("read archive: it is cut off")}
			}
			return nil
		}
		if err != nil {
			return damagedError{fmt.Errorf("read archive: %w", err)}
		}
		rel, err := cleanBackupPath(hdr.Name)
		if err != nil {
			x.skip(hdr.Name, err.Error())
			continue
		}
		first := "" // where the content went that can be read only once
		for _, tree := range trees {
			if err := x.untarEntry(tr, hdr, rel, tree, &first); err != nil {
				return err
			}
		}
	}
}

// tarTrailer is how many zero bytes end a tar archive.
const tarTrailer = 1024

// tarEnd counts the zero bytes at the end of what was read. tar.Reader takes an
// archive that is cut off between two files for a whole one.
type tarEnd struct {
	r     io.Reader
	zeros int
}

func (e *tarEnd) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	i := n
	for i > 0 && p[i-1] == 0 {
		i--
	}
	if i > 0 {
		e.zeros = 0
	}
	e.zeros += n - i
	return n, err
}

// untarEntry extracts one entry of an archive into one tree. A file's content is
// copied from first when an earlier tree has it.
func (x *extractor) untarEntry(tr *tar.Reader, hdr *tar.Header, rel string, tree treeArchive, first *string) error {
	display := path.Join(tree.prefix, rel)
	if tree.isFile {
		display = tree.prefix
	}
	x.tree = tree.prefix
	isDir := hdr.Typeflag == tar.TypeDir
	if display == "" || !x.wanted(display) || x.hides(tree.prefix, display, isDir) {
		return nil
	}
	if x.stale(tree.prefix, display, isDir, hdr.Typeflag == tar.TypeSymlink) {
		if !isDir {
			x.report.Pruned++
		}
		return nil
	}
	mode := os.FileMode(hdr.Mode).Perm() //nolint:gosec // tar modes are 12-bit
	switch hdr.Typeflag {
	case tar.TypeDir:
		return x.mkdir(display, mode, hdr.ModTime)
	case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // TypeRegA appears in archives written by old tar versions
		if err := x.removeOwnLink(display); err != nil {
			return err
		}
		if *first != "" {
			return x.copyHardlink(display, *first, mode, hdr.ModTime)
		}
		*first = display
		_, err := x.writeFile(display, tr, mode, hdr.ModTime)
		return err
	case tar.TypeLink:
		linkRel, err := cleanBackupPath(hdr.Linkname)
		if err == nil && !filepath.IsLocal(filepath.FromSlash(linkRel)) {
			err = fmt.Errorf("target %q is outside the item", hdr.Linkname)
		}
		if err == nil {
			err = x.copyHardlink(display, path.Join(tree.prefix, linkRel), mode, hdr.ModTime)
		}
		if err != nil {
			x.skip(display, "hard link: "+err.Error())
		}
	case tar.TypeSymlink:
		x.recreateLink(display, hdr.Linkname)
	default:
		x.skip(display, fmt.Sprintf("special file (tar type %q) not recreated", hdr.Typeflag))
	}
	return nil
}

// hides reports whether a path of a tree lies below the mount point of another
// volume. All volumes share the item's folder, so it would replace, or be taken
// for, a file of that volume.
func (x *extractor) hides(tree, display string, isDir bool) bool {
	below := x.mounts.Below("/" + tree)
	if below == nil || strings.HasPrefix(display, metadataDir+"/") || !below("/"+display, isDir) {
		return false
	}
	switch {
	case isDir:
	case !below("/"+display, true):
		x.skip(display, "another volume of the container is mounted here")
	default:
		x.hidden[tree]++
	}
	return true
}

// removeOwnLink removes the link an earlier chain step recreated at display, so
// the file that replaced it can be written. Any other link is left alone, and
// writeFile refuses it.
func (x *extractor) removeOwnLink(display string) error {
	rel, ok := x.links[display]
	if !ok {
		return nil
	}
	delete(x.links, display)
	info, err := x.handle.Lstat(rel)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	return x.handle.Remove(rel)
}

// recreateLink applies the link rules to one backed-up symbolic link, classic
// or deduplicated, and reports the link when it is not recreated.
func (x *extractor) recreateLink(display, linkname string) {
	if reason := x.symlink(display, linkname); reason != "" {
		x.skip(display, "symbolic link to "+linkname+": "+reason)
		return
	}
	x.supplied(display, 0, time.Time{})
}

// symlink recreates a relative symbolic link that stays inside the item
// folder, returning why it did not when it cannot. Windows needs elevated
// rights to create links, and an absolute or escaping link would point at the
// recovering machine's own files, so those are reported instead.
func (x *extractor) symlink(display, linkname string) string {
	if runtime.GOOS == "windows" {
		return "not recreated on Windows"
	}
	if linkname == "" || path.IsAbs(linkname) || filepath.IsAbs(linkname) {
		return "absolute links are not recreated"
	}
	// ".." is only allowed as a leading run ("../../x"). After a normal
	// segment ("a/../.."), the lexical check below and the real resolution
	// can disagree once "a" is itself a link extracted earlier.
	if climbsAfterName(linkname) {
		return `".." after a folder name is not recreated`
	}
	// Where the link points, relative to the item root.
	resolved := filepath.FromSlash(path.Join(path.Dir(display), linkname))
	if !filepath.IsLocal(resolved) {
		return "points outside the item, not recreated"
	}
	full, err := x.target(display)
	if err != nil {
		return err.Error()
	}
	rel, err := x.rel(full)
	if err != nil {
		return err.Error()
	}
	if err := x.handle.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
		return err.Error()
	}
	// The link is created in a real directory inside the item: resolve any
	// links already on disk so an earlier entry cannot redirect this one.
	realRoot, err := filepath.EvalSymlinks(x.root)
	if err != nil {
		return err.Error()
	}
	realDir, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil || !isWithin(realRoot, realDir) {
		return "its folder resolves outside the item, not recreated"
	}
	// A target that already exists may itself be reached through links
	// extracted earlier: it has to resolve inside the item as well.
	if realTarget, err := filepath.EvalSymlinks(filepath.Join(realDir, filepath.FromSlash(linkname))); err == nil && !isWithin(realRoot, realTarget) {
		return "resolves outside the item, not recreated"
	}
	if info, err := x.handle.Lstat(rel); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return "a file already exists at this path"
		}
		if err := x.handle.Remove(rel); err != nil {
			return err.Error()
		}
	}
	if err := x.handle.Symlink(filepath.FromSlash(linkname), rel); err != nil {
		return err.Error()
	}
	if x.links == nil {
		x.links = map[string]string{}
	}
	x.links[display] = rel
	return ""
}

// copyHardlink recreates a hard link as an independent copy of the file it
// points at, which must already have been extracted.
func (x *extractor) copyHardlink(display, linkTarget string, mode os.FileMode, modTime time.Time) error {
	src, ok := x.written[linkTarget]
	if !ok {
		return fmt.Errorf("target %s was not extracted", linkTarget)
	}
	srcRel, err := x.rel(src)
	if err != nil {
		return err
	}
	f, err := x.handle.Open(srcRel)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = x.writeFile(display, f, mode, modTime)
	return err
}

// readListings reads the effective listing of each tree from the last step that
// holds it, so that earlier steps do not write what was deleted, or became
// another type, before that step: the same rule a daemon restore applies. A tree
// without a listing is written in full from every step.
func (s *Session) readListings(x *extractor, rd *contents.Reader, chain []Point, item Item, trees *itemTrees) error {
	x.listed, x.covered, x.listedAt = map[string]listedKind{}, map[string]bool{}, map[string]int{}
	held := map[string]bool{} // the trees that a later step holds
	for i := len(chain) - 1; i >= 0; i-- {
		if _, holds := chain[i].Item(item.Name); !holds {
			continue
		}
		if _, deduplicated, err := chain[i].manifestID(item.Name); deduplicated || err != nil {
			continue // no lists beside its files
		}
		stored, err := openItem(rd, chain[i], item)
		if err != nil {
			continue // extracting the step reports it
		}
		inStep := map[string]bool{}
		for _, f := range stored.Files() {
			if err := x.ctx.Err(); err != nil {
				return err
			}
			var into []treeArchive
			for _, tree := range trees.steps[i][archiveKey(f.Path)] {
				if !held[tree.prefix] {
					into = append(into, tree)
					inStep[tree.prefix] = true
				}
			}
			if len(into) == 0 || !contents.IsSidecar(f.Path, engine.ListingSuffix) {
				continue
			}
			listing, err := stored.Index(path.Base(f.Path))
			if err != nil {
				x.miss("%s: read listing: %v; files deleted between backups may reappear", chain[i].StoragePath, err)
				continue
			}
			for _, tree := range into {
				x.takeListing(tree, listing)
				x.listedAt[tree.prefix] = i
			}
		}
		maps.Copy(held, inStep)
	}
	if len(x.covered) == 0 {
		x.say("note: %s has no file listing, so files deleted between backups may reappear", chain[len(chain)-1].StoragePath)
	}
	return nil
}

func (x *extractor) takeListing(tree treeArchive, listing engine.TarIndex) {
	x.covered[tree.prefix] = true
	x.eachListed(tree, listing, func(display string, e engine.TarIndexEntry) {
		x.listed[display] = listedKind{
			tree: tree.prefix, dir: e.IsDir && !tree.isFile, link: e.IsSymlink && !tree.isFile, linkKnown: e.IsSymlink || listing.LinksMarked || tree.isFile,
			size: e.Size, modTime: parseTime(e.ModTime),
		}
	})
}

// eachListed visits the entries of a tree's list under their display paths,
// without those that another volume hides.
func (x *extractor) eachListed(tree treeArchive, list engine.TarIndex, visit func(display string, e engine.TarIndexEntry)) {
	below := x.mounts.Below("/" + tree.prefix)
	for _, e := range list.Files {
		rel, err := cleanBackupPath(e.Path)
		if err != nil {
			continue
		}
		display := path.Join(tree.prefix, rel)
		if tree.isFile {
			display = tree.prefix
		}
		if below == nil || !below("/"+display, e.IsDir) {
			visit(display, e)
		}
	}
}

// listedKind is what the newest listing says an entry is. linkKnown is false
// for a listing of an earlier release, which does not say which are links.
type listedKind struct {
	tree                 string
	dir, link, linkKnown bool
	size                 int64
	modTime              time.Time // zero when not recorded
}

// matches reports whether a recovered file has the size and time in the listing.
func (k listedKind) matches(o origin) bool {
	return !k.link && !k.modTime.IsZero() && k.size == o.size && k.modTime.Equal(o.modTime.Truncate(time.Second))
}

// stale reports whether an entry of an earlier chain step must not be written.
// Only the listing of its own tree says so.
func (x *extractor) stale(tree, display string, isDir, isLink bool) bool {
	if !x.older || !x.covered[tree] {
		return false
	}
	kind, listed := x.listed[display]
	return !listed || kind.dir != isDir || kind.linkKnown && kind.link != isLink
}

// checkBootDrive applies flash.CheckRestoreTarget to a recovery folder. An
// unresolvable location (a file in the path, a symlink loop) cannot be
// created either; the write reports the real cause.
func checkBootDrive(dir string) error {
	if err := flash.CheckRestoreTarget(dir); err != nil && !errors.Is(err, flash.ErrUnresolvedTarget) {
		return err
	}
	return nil
}

// systemFolders are kernel pseudo-filesystems. /proc also holds magic links
// (/proc/<pid>/root) into other mount namespaces, which no path check can
// follow, so recovery never writes under any of them.
var systemFolders = []string{"/proc", "/sys", "/dev"}

// refuseSystemFolder refuses a destination in a kernel pseudo-filesystem, as
// written, cleaned or with its links resolved.
func refuseSystemFolder(dest string) error {
	readings := []string{filepath.Clean(dest)}
	if resolved, err := safepath.ResolveExistingPrefix(dest); err == nil {
		readings = append(readings, resolved)
	}
	for _, p := range readings {
		for _, sys := range systemFolders {
			if p == sys || strings.HasPrefix(p, sys+"/") {
				return fmt.Errorf("%s is a system folder (%s); recover into a folder under /mnt or /tmp", p, sys)
			}
		}
	}
	return nil
}
