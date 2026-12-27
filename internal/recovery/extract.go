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
	Error   string   `json:"error,omitempty"`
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
		repo, err := s.dedupRepoContext(ctx)
		if err != nil {
			return err
		}
		x.say("extracting %s (%s, deduplicated) to %s", item.Name, item.Type, root)
		if err := s.extractDedup(x, repo, id, item); err != nil {
			return err
		}
	} else {
		chain, err := s.chain(p)
		if err != nil {
			return err
		}
		trees, err := s.treeArchives(ctx, chain, item)
		if err != nil {
			return err
		}
		if opts.Raw {
			trees = nil
		}
		if len(chain) > 1 && trees != nil {
			if err := s.readListings(x, chain, item, trees); err != nil {
				return err
			}
		}
		for i, step := range chain {
			x.older = i < len(chain)-1
			if _, ok := step.Item(item.Name); !ok {
				continue
			}
			if len(chain) > 1 {
				x.say("extracting %s from %s (%d of %d, %s)", item.Name, step.StoragePath, i+1, len(chain), step.BackupType)
			} else {
				x.say("extracting %s (%s) to %s", item.Name, item.Type, root)
			}
			// Files that are not unpacked keep their stored names, so in a
			// chain each step gets its own folder. Otherwise a later step
			// would replace the full backup's data.tar — or, for a VM, its
			// disk image with the incremental delta.
			rawDir := ""
			if trees == nil && len(chain) > 1 {
				rawDir = path.Base(step.StoragePath)
			}
			if id, deduplicated, err := step.manifestID(item.Name); err != nil {
				return err
			} else if deduplicated {
				repo, err := s.dedupRepoContext(ctx)
				if err != nil {
					return err
				}
				if err := s.extractDedup(x, repo, id, item); err != nil {
					return err
				}
				continue
			}
			var stepTrees map[string]treeArchive
			if trees != nil {
				stepTrees = trees.steps[i]
			}
			if err := s.extractClassicStep(x, step, item, stepTrees, opts.Raw, rawDir); err != nil {
				return err
			}
		}
		if len(chain) > 1 && trees == nil {
			x.say("note: %s is %s; each run's files are in their own folder, oldest first, and must be combined with the original tools (for example qemu-img for VM disks)", item.Name, p.BackupType)
		}
	}
	return x.finish()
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
	f, err := x.handle.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, &ctxReader{ctx: x.ctx, r: r})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("write %s: %w", full, err)
	}
	x.applyMeta(rel, mode, modTime)
	x.written[display] = full
	x.sizes[display] = n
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
// else needs to be written inside them.
func (x *extractor) finish() error {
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
	return x.ctx.Err()
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// extractDedup rebuilds a dedup item's files from their chunks.
func (s *Session) extractDedup(x *extractor, repo *dedup.Repo, id dedup.ID, item Item) error {
	m, err := repo.GetManifest(id)
	if err != nil {
		return fmt.Errorf("read dedup manifest: %w", err)
	}
	return walkDedup(repo, item.Type, m, func(display string, e dedup.ManifestEntry) error {
		if display == "" || !x.wanted(display) || x.stale(display, e.IsDir, false) {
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
		n, err := x.writeFile(display, &chunkReader{repo: repo, chunks: e.Chunks}, os.FileMode(e.Mode).Perm(), parseTime(e.ModTime))
		if err != nil {
			return err
		}
		if n != e.Size {
			return fmt.Errorf("%s: rebuilt %d bytes, backup recorded %d", display, n, e.Size)
		}
		return nil
	}, func(display string, l dedup.ManifestLink) error {
		if x.wanted(display) && !x.stale(display, false, true) {
			x.recreateLink(display, l.Target)
		}
		return x.ctx.Err()
	})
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
			return 0, fmt.Errorf("read chunk %s: %w", c.chunks[0], err)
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
func (s *Session) extractClassicStep(x *extractor, step Point, item Item, trees map[string]treeArchive, raw bool, rawDir string) error {
	stored, err := s.storedItem(step, item.Name)
	if err != nil {
		return err
	}
	files := stored.Files()
	if len(files) == 0 {
		x.skip(item.Name, "no data stored for this item in "+step.StoragePath)
		return nil
	}
	sums := step.checksums[item.Name]
	for _, f := range files {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		if !raw && isSidecar(f.Path) {
			continue
		}
		if err := s.extractStoredFile(x, f, sums[path.Base(f.Path)], trees, rawDir); err != nil {
			return fmt.Errorf("%s: %w", path.Base(f.Path), err)
		}
	}
	return nil
}

func (s *Session) extractStoredFile(x *extractor, f storage.FileInfo, wantSum string, trees map[string]treeArchive, rawDir string) error {
	rc, err := s.adapter.Read(f.Path)
	if err != nil {
		return err
	}
	defer rc.Close()
	hasher := sha256.New()
	stored := io.TeeReader(rc, hasher)
	plain, closeFn, localName, err := runner.OpenStoredStream(stored, path.Base(f.Path), s.passphrase)
	if err != nil {
		return err
	}
	defer closeFn() //nolint:errcheck // read-only stream

	if tree, ok := trees[archiveKey(localName)]; ok {
		if err := x.untar(plain, tree); err != nil {
			return err
		}
	} else {
		display := localName
		switch {
		case rawDir != "":
			display = path.Join(rawDir, localName)
		case trees != nil:
			display = path.Join(metadataDir, localName)
		}
		if x.wanted(display) {
			if _, err := x.writeFile(display, plain, 0o644, f.ModTime); err != nil {
				return err
			}
		}
	}
	// Drain what the reader did not need (tar padding, a skipped file) so
	// the checksum covers the whole stored object.
	if _, err := io.Copy(io.Discard, stored); err != nil {
		return err
	}
	if wantSum != "" {
		if got := hex.EncodeToString(hasher.Sum(nil)); got != wantSum {
			return fmt.Errorf("checksum mismatch: stored object is %s, backup recorded %s", got, wantSum)
		}
	}
	return nil
}

// untar extracts a classic tar archive under its tree prefix.
func (x *extractor) untar(r io.Reader, tree treeArchive) error {
	plain, closeFn, err := engine.DecompressingReader(r)
	if err != nil {
		return err
	}
	defer closeFn() //nolint:errcheck // read-only stream
	tr := tar.NewReader(plain)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		rel, err := cleanBackupPath(hdr.Name)
		if err != nil {
			x.skip(hdr.Name, err.Error())
			continue
		}
		display := path.Join(tree.prefix, rel)
		if tree.isFile {
			display = tree.prefix
		}
		if display == "" || !x.wanted(display) {
			continue
		}
		if isDir := hdr.Typeflag == tar.TypeDir; x.stale(display, isDir, hdr.Typeflag == tar.TypeSymlink) {
			if !isDir {
				x.report.Pruned++
			}
			continue
		}
		mode := os.FileMode(hdr.Mode).Perm() //nolint:gosec // tar modes are 12-bit
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := x.mkdir(display, mode, hdr.ModTime); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // TypeRegA appears in archives written by old tar versions
			if err := x.removeOwnLink(display); err != nil {
				return err
			}
			if _, err := x.writeFile(display, tr, mode, hdr.ModTime); err != nil {
				return err
			}
		case tar.TypeLink:
			linkRel, err := cleanBackupPath(hdr.Linkname)
			if err == nil && !filepath.IsLocal(filepath.FromSlash(linkRel)) {
				err = fmt.Errorf("target %q is outside the item", hdr.Linkname)
			}
			if err != nil {
				x.skip(display, "hard link: "+err.Error())
				continue
			}
			if err := x.copyHardlink(display, path.Join(tree.prefix, linkRel), mode, hdr.ModTime); err != nil {
				x.skip(display, "hard link: "+err.Error())
			}
		case tar.TypeSymlink:
			x.recreateLink(display, hdr.Linkname)
		default:
			x.skip(display, fmt.Sprintf("special file (tar type %q) not recreated", hdr.Typeflag))
		}
	}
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
	}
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
func (s *Session) readListings(x *extractor, chain []Point, item Item, trees *itemTrees) error {
	x.listed, x.covered = map[string]listedKind{}, map[string]bool{}
	for _, prefix := range trees.prefixes {
		x.covered[prefix] = false
	}
	listed, held := false, map[string]bool{} // the trees that a later step holds
	for i := len(chain) - 1; i >= 0; i-- {
		if _, holds := chain[i].Item(item.Name); !holds {
			continue
		}
		if _, deduplicated, _ := chain[i].manifestID(item.Name); deduplicated {
			continue // no lists beside its files
		}
		stored, err := s.storedItem(chain[i], item.Name)
		if err != nil {
			return err
		}
		inStep := map[string]bool{}
		for _, f := range stored.Files() {
			tree, ok := trees.steps[i][archiveKey(f.Path)]
			if !ok || held[tree.prefix] {
				continue
			}
			inStep[tree.prefix] = true
			if !contents.IsSidecar(f.Path, engine.ListingSuffix) {
				continue
			}
			listing, err := stored.Index(path.Base(f.Path))
			if err != nil {
				return fmt.Errorf("read listing in %s: %w", chain[i].StoragePath, err)
			}
			listed, x.covered[tree.prefix] = true, true
			for _, e := range listing.Files {
				if rel, err := cleanBackupPath(e.Path); err == nil {
					if tree.isFile {
						x.listed[tree.prefix] = listedKind{linkKnown: true}
					} else {
						x.listed[path.Join(tree.prefix, rel)] = listedKind{dir: e.IsDir, link: e.IsSymlink, linkKnown: e.IsSymlink || listing.LinksMarked}
					}
				}
			}
		}
		maps.Copy(held, inStep)
	}
	if !listed {
		x.say("note: %s has no file listing, so files deleted between backups may reappear", chain[len(chain)-1].StoragePath)
	}
	return nil
}

// listedKind is what the newest listing says an entry is. linkKnown is false
// for a listing of an earlier release, which does not say which are links.
type listedKind struct{ dir, link, linkKnown bool }

// stale reports whether an entry of an earlier chain step must not be written.
func (x *extractor) stale(display string, isDir, isLink bool) bool {
	if !x.older || !x.covered[deepestTree(display, x.covered)] {
		return false
	}
	kind, listed := x.listed[display]
	return !listed || kind.dir != isDir || kind.linkKnown && kind.link != isLink
}

// deepestTree returns the prefix of the tree that display belongs to. Volumes
// nest, and only the listing of its own tree says whether a path is stale.
func deepestTree(display string, trees map[string]bool) string {
	best := ""
	for prefix := range trees {
		if len(prefix) > len(best) && (display == prefix || strings.HasPrefix(display, prefix+"/")) {
			best = prefix
		}
	}
	return best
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
