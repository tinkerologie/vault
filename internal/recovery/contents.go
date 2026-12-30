package recovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// Entry is one path in an item's backup, relative to the item root and
// '/'-separated. Container volume files are prefixed with the volume's path
// inside the container, without the leading slash ("config/app.yml").
type Entry struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir,omitempty"`
	// IsSymlink marks a symbolic link, which has no size of its own.
	IsSymlink bool   `json:"is_symlink,omitempty"`
	Mode      uint32 `json:"mode,omitempty"`
	ModTime   string `json:"modtime,omitempty"`
}

// Listing is what an item's backup holds.
type Listing struct {
	Entries []Entry
	// Missing says what could not be read, so that Entries may lack files, or
	// name files that cannot be recovered as they were.
	Missing []error
}

// Contents lists the files of one item in a restore point. For a classic
// incremental or differential point it is the full set of files the point
// restores, not just what changed in that run. It lists what can be read and
// fails only when that is nothing.
func (s *Session) Contents(ctx context.Context, p Point, itemName string) (Listing, error) {
	item, ok := p.Item(itemName)
	if !ok {
		return Listing{}, fmt.Errorf("%s does not contain an item named %q", p.StoragePath, itemName)
	}
	id, deduplicated, err := p.manifestID(item.Name)
	if err != nil {
		return Listing{}, err
	}
	var out Listing
	if deduplicated {
		out, err = s.dedupContents(ctx, p, item, id)
	} else {
		out, err = s.classicContents(ctx, p, item)
	}
	if err != nil {
		return Listing{}, err
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Path < out.Entries[j].Path })
	return out, ctx.Err()
}

// reader lists what the storage holds, without Vault's database. It serves one
// operation, in which it reads nothing twice.
func (s *Session) reader(ctx context.Context) *contents.Reader {
	return &contents.Reader{Adapter: s.adapter, Passphrase: s.passphrase, Manifests: func() (contents.Manifests, error) {
		repo, err := s.dedupRepo(ctx)
		if err != nil {
			return nil, err
		}
		return repo.GetManifest, nil
	}}
}

// query asks for an item at the last point of chain.
func query(item Item, chain ...Point) contents.Query {
	q := contents.Query{Name: item.Name, Type: item.Type}
	for _, p := range chain {
		_, holds := p.Item(item.Name)
		step := contents.Step{Dir: itemDir(p, item), Absent: !holds}
		if id, deduplicated, err := p.manifestID(item.Name); err != nil {
			step.Err = err
		} else if deduplicated {
			step.Manifest = &id
		}
		q.Chain = append(q.Chain, step)
	}
	return q
}

func itemDir(p Point, item Item) string { return path.Join(p.StoragePath, item.Name) }

// list returns the files and links of an item under the names they are
// recovered under. What the lists leave out is in Missing; it is an error when
// nothing can be listed because of that.
func (s *Session) list(ctx context.Context, rd *contents.Reader, item Item, chain ...Point) (Listing, error) {
	listing, err := rd.List(ctx, query(item, chain...))
	if err != nil && !errors.Is(err, contents.ErrNoListing) {
		return Listing{}, err
	}
	var out Listing
	for _, gap := range listing.Gaps {
		if errors.Is(gap.Err, contents.ErrOutside) {
			continue // a path that leaves its volume is not something to recover
		}
		at := chain[gap.Step].StoragePath
		if gap.Volume != "" {
			at += ", volume " + gap.Volume
		}
		out.Missing = append(out.Missing, fmt.Errorf("read %s: %w", at, gap.Err))
	}
	if len(listing.Files) == 0 && len(out.Missing) > 0 {
		return Listing{}, errors.Join(out.Missing...)
	}
	stored := make([]string, len(listing.Files))
	for i, f := range listing.Files {
		if stored[i] = path.Clean(strings.TrimLeft(f.Path, "/")); stored[i] == "." {
			stored[i] = ""
		}
	}
	names := newReadableNames()
	names.add(stored)
	out.Entries = make([]Entry, 0, len(stored))
	for i, f := range listing.Files {
		if name := names.show(stored[i]); name != "" {
			out.Entries = append(out.Entries, Entry{Path: name, Size: f.Size, IsDir: f.IsDir, IsSymlink: f.IsSymlink, Mode: parseMode(f.Mode), ModTime: f.ModTime})
		}
	}
	return out, nil
}

func (s *Session) dedupContents(ctx context.Context, p Point, item Item, id dedup.ID) (Listing, error) {
	out, err := s.list(ctx, s.reader(ctx), item, p)
	if err != nil || item.Type != "container" {
		return out, err
	}
	repo, err := s.dedupRepo(ctx)
	if err != nil {
		return Listing{}, err
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		return Listing{}, fmt.Errorf("read dedup manifest for %s: %w", item.Name, err)
	}
	return out, walkMetadata(m, func(name string, e dedup.ManifestEntry) error {
		out.Entries = append(out.Entries, Entry{Path: name, Size: e.Size, Mode: e.Mode & 0o7777, ModTime: e.ModTime})
		return nil
	})
}

// walkMetadata visits what a container's manifest holds beside its volumes.
// That is worth having on a new host (the Unraid template recreates the
// container); markers without data are not.
func walkMetadata(m dedup.Manifest, entry func(string, dedup.ManifestEntry) error) error {
	for _, key := range slices.Sorted(maps.Keys(containerMetadataNames)) {
		if e, ok := m.Files[key]; ok && len(e.Chunks) > 0 {
			if err := entry(path.Join(metadataDir, containerMetadataNames[key]), e); err != nil {
				return err
			}
		}
	}
	return nil
}

// dedupVisitor receives what walkDedup finds. tree is the folder of the volume
// that a path belongs to, and empty for anything else.
type dedupVisitor struct {
	entry func(tree, name string, e dedup.ManifestEntry) error
	link  func(tree, name string, l dedup.ManifestLink) error
	// unreadable receives why a volume could not be read. The other volumes
	// are still visited unless it returns an error.
	unreadable func(tree string, err error) error
}

// walkDedup visits every restorable path of a dedup item: all files and
// directories with entry, then all symbolic links with link, so that nothing
// is written after the first link exists. A container's files come under their
// volume's path and its metadata under metadataDir. A manifest with an invalid
// link record is refused before any of its paths are visited.
func walkDedup(repo *dedup.Repo, itemType string, m dedup.Manifest, visit dedupVisitor) error {
	type pendingLink struct {
		tree, path string
		link       dedup.ManifestLink
	}
	// A recovery destination, and Windows in particular, may not take a name
	// that is not valid UTF-8, so its files come back under a readable one.
	names := newReadableNames()
	entry := func(tree, name string, e dedup.ManifestEntry) error {
		return visit.entry(tree, names.show(name), e)
	}
	link := func(tree, name string, l dedup.ManifestLink) error {
		l.Target = names.target(name, l.Target)
		return visit.link(tree, names.show(name), l)
	}
	trees, err := contents.Trees(itemType, m, repo.GetManifest)
	if err != nil {
		return err
	}
	if itemType == "container" {
		if err := walkMetadata(m, func(name string, e dedup.ManifestEntry) error { return entry("", name, e) }); err != nil {
			return err
		}
	}
	var links []pendingLink
	for tr := range trees {
		root := strings.TrimPrefix(tr.Destination, "/")
		if tr.Err != nil {
			if err := visit.unreadable(root, tr.Err); err != nil {
				return err
			}
			continue
		}
		if tr.IsFile {
			if err := entry(root, root, tr.Root); err != nil {
				return err
			}
			continue
		}
		at := func(p string) string {
			if root == "" {
				return strings.TrimPrefix(p, "/")
			}
			return path.Join(root, p)
		}
		stored := make([]string, 0, len(tr.Files)+len(tr.Links))
		for p := range tr.Files {
			stored = append(stored, at(p))
		}
		for p, l := range tr.Links {
			links = append(links, pendingLink{root, at(p), l})
			stored = append(stored, at(p))
		}
		names.add(stored)
		if tr.Destination != "" {
			if err := entry(root, root, dedup.ManifestEntry{IsDir: true, Mode: tr.Root.Mode, ModTime: tr.Root.ModTime}); err != nil {
				return err
			}
		}
		for _, p := range slices.Sorted(maps.Keys(tr.Files)) {
			if err := entry(root, at(p), tr.Files[p]); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(links, func(a, b pendingLink) int {
		return dedup.CompareLinkPaths(a.path, b.path)
	})
	for _, l := range links {
		if err := link(l.tree, l.path, l.link); err != nil {
			return err
		}
	}
	return nil
}

// containerMetadataNames maps a dedup container's synthetic metadata keys to
// the file names they are recovered under, inside metadataDir.
var containerMetadataNames = map[string]string{
	engine.ContainerInspectKey:    "inspect.json",
	engine.ContainerImageMetaKey:  "image_meta.json",
	engine.ContainerImageKey:      "image.tar",
	engine.ContainerTemplateKey:   "template.xml",
	engine.ContainerDBDumpKey:     "database-dump",
	engine.ContainerDBDumpMetaKey: engine.DatabaseDumpMetaFile,
}

// treeArchive says where a classic archive's contents belong in the item.
type treeArchive struct {
	prefix string // item-relative directory (or file, when isFile) to unpack into
	isFile bool   // single-file bind mount: the archive holds one file
}

// archiveKey reduces a stored archive or sidecar name to the archive's base
// name ("data.tar.zst.age" -> "data.tar"), so names from listings, indexes,
// volumes.json and storage all compare equal.
func archiveKey(name string) string {
	base := path.Base(name)
	if i := strings.Index(base, ".tar"); i >= 0 {
		return base[:i+len(".tar")]
	}
	return base
}

// isSidecar reports whether a stored file is a tar index or listing sidecar.
func isSidecar(name string) bool {
	return contents.IsSidecar(name, engine.IndexSuffix) || contents.IsSidecar(name, engine.ListingSuffix)
}

// treeArchives returns, for each step of the chain, the classic archives that
// hold a file tree, keyed by archiveKey. Other files (container images, VM
// disks, metadata) are recovered as-is. A container's volumes come from the last
// step's volume map, and each step names its own archives of them: a volume that
// a step skipped as unchanged is in an earlier one. The result is nil when the
// item holds no tree. A deduplicated step has no archives; its trees are in its
// manifest.
//
// A damaged map in the last step gives no trees and an error that wraps
// contents.ErrCorrupt: the volume archives can still be recovered as stored.
func (s *Session) treeArchives(ctx context.Context, rd *contents.Reader, chain []Point, item Item) (*itemTrees, error) {
	trees := &itemTrees{steps: make([]map[string][]treeArchive, len(chain))}
	switch item.Type {
	case "folder", "plugin":
		archive := treeArchiveOf(item.Type)
		for i := range trees.steps {
			trees.steps[i] = map[string][]treeArchive{archive: {{}}}
		}
		return trees, nil
	case "container":
	default:
		return nil, nil
	}
	volumes, err := rd.Volumes(ctx, query(item, chain...))
	if errors.Is(err, contents.ErrMissing) || storage.IsNotExist(err) {
		// No volume map recorded: the volume archives are recovered as stored
		// files rather than unpacked.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s volume map: %w", item.Name, err)
	}
	if len(volumes.Volumes) == 0 {
		return nil, nil
	}
	trees.mounts = engine.NewContainerMounts(volumes.Mounts)
	trees.gaps = volumes.Gaps
	for i := range trees.steps {
		trees.steps[i] = map[string][]treeArchive{}
	}
	for _, v := range volumes.Volumes {
		tree := treeArchive{prefix: strings.TrimPrefix(v.Destination, "/"), isFile: v.IsFile}
		trees.volumes = append(trees.volumes, tree)
		for i, archive := range v.Archives {
			if archive != "" {
				// One source mounted twice has one archive.
				trees.steps[i][archiveKey(archive)] = append(trees.steps[i][archiveKey(archive)], tree)
			}
		}
	}
	return trees, nil
}

// itemTrees says which classic archives of a chain hold the file trees of an
// item, and where every tree goes.
type itemTrees struct {
	steps   []map[string][]treeArchive // by step, then by archiveKey
	volumes []treeArchive              // of a container
	mounts  engine.ContainerMounts     // of a container, left out ones included
	gaps    []contents.Gap
}

// all returns the trees of the item: its volumes, or the one of a folder.
func (t *itemTrees) all() []treeArchive {
	if t.volumes == nil {
		return []treeArchive{{}}
	}
	return t.volumes
}

// of returns the tree that a path of the item belongs to: the innermost one.
func (t *itemTrees) of(display string) string {
	in := ""
	for _, tree := range t.all() {
		if len(tree.prefix) > len(in) && (display == tree.prefix || strings.HasPrefix(display, tree.prefix+"/")) {
			in = tree.prefix
		}
	}
	return in
}

// lostAt returns, by prefix, the trees that a step has no known archive of
// although it can have held them, with the reason.
func (t *itemTrees) lostAt(step int) map[string]error {
	placed := map[string]bool{}
	for _, trees := range t.steps[step] {
		for _, tree := range trees {
			placed[tree.prefix] = true
		}
	}
	lost := map[string]error{}
	for _, g := range t.gaps {
		for _, tree := range t.all() {
			if g.Step == step && !placed[tree.prefix] && (g.Volume == "" || strings.TrimPrefix(g.Volume, "/") == tree.prefix) {
				lost[tree.prefix] = g.Err
			}
		}
	}
	return lost
}

// unreadMap returns why the volume map of a step cannot be read, if so.
func (t *itemTrees) unreadMap(step int) error {
	for _, g := range t.gaps {
		if g.Step == step && g.Volume == "" {
			return g.Err
		}
	}
	return nil
}

// openItem opens what one restore point stores for one item. An item without a
// directory holds nothing.
func openItem(rd *contents.Reader, p Point, item Item) (*contents.Item, error) {
	stored, err := rd.Open(itemDir(p, item))
	if storage.IsNotExist(err) {
		return &contents.Item{}, nil
	}
	return stored, err
}

// checkArchives adds to Missing the archives of a chain that are gone and that
// hold the newest copy of a listed file, or may do so. The lists do not show
// that.
func (s *Session) checkArchives(ctx context.Context, rd *contents.Reader, chain []Point, item Item, out *Listing) error {
	trees, err := s.treeArchives(ctx, rd, chain, item)
	if err != nil || trees == nil {
		return err
	}
	known := map[string]bool{}
	for _, err := range out.Missing {
		known[err.Error()] = true
	}
	files := map[string]string{} // display path -> tree
	for _, e := range out.Entries {
		if !e.IsDir {
			files[e.Path] = trees.of(e.Path)
		}
	}
	x := &extractor{mounts: trees.mounts}
	pathsOf := func(tree treeArchive, index *engine.TarIndex) map[string]bool {
		if index == nil {
			return nil
		}
		held := map[string]bool{}
		x.eachListed(tree, *index, func(display string, e engine.TarIndexEntry) { held[display] = !e.IsDir })
		return held
	}
	later := map[string]bool{} // the files that a later step has
	lose := func(p Point, tree treeArchive, held map[string]bool, cause error) {
		for display, in := range files {
			if in != tree.prefix || later[display] || held != nil && !held[display] {
				continue
			}
			at := p.StoragePath
			if item.Type == "container" {
				at += ", volume /" + tree.prefix
			}
			if err := fmt.Errorf("read %s: %w", at, cause); !known[err.Error()] {
				known[err.Error()] = true
				out.Missing = append(out.Missing, err)
			}
			return
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := chain[i]
		if _, holds := p.Item(item.Name); !holds {
			continue
		}
		id, deduplicated, err := p.manifestID(item.Name)
		var stored *contents.Item
		switch {
		case err != nil:
		case deduplicated:
			var repo *dedup.Repo
			if repo, err = s.dedupRepo(ctx); err == nil {
				_, err = repo.GetManifest(id)
			}
			if err == nil {
				return nil // it has every file, so no earlier step counts
			}
			err = fmt.Errorf("read dedup manifest: %w", err)
		default:
			stored, err = openItem(rd, p, item)
		}
		if err != nil {
			for _, tree := range trees.all() {
				lose(p, tree, nil, err)
			}
			continue
		}
		here := map[string]bool{}
		for _, key := range slices.Sorted(maps.Keys(trees.steps[i])) {
			there, sidecar := false, false
			for _, f := range stored.Files() {
				if archiveKey(f.Path) == key {
					there = there || !isSidecar(f.Path)
					sidecar = sidecar || isSidecar(f.Path)
				}
			}
			index := archiveIndex(stored, key)
			for _, tree := range trees.steps[i][key] {
				held := pathsOf(tree, index)
				if there {
					maps.Copy(here, held)
				} else if sidecar || item.Type != "plugin" { // one with only its installer has no archive (#1025)
					lose(p, tree, held, fmt.Errorf("%s: %w", key, contents.ErrMissing))
				}
			}
		}
		lost := trees.lostAt(i)
		for _, tree := range trees.all() {
			if err := lost[tree.prefix]; err != nil {
				lose(p, tree, nil, err)
			}
		}
		maps.Copy(later, here)
	}
	return nil
}

// archiveIndex returns the list of what an archive holds, or nil when the list
// cannot be read. The archive itself may be gone.
func archiveIndex(stored *contents.Item, key string) *engine.TarIndex {
	for _, f := range stored.Files() {
		if archiveKey(f.Path) == key && contents.IsSidecar(f.Path, engine.IndexSuffix) {
			if index, err := stored.Index(path.Base(f.Path)); err == nil {
				return &index
			}
		}
	}
	return nil
}

// treeArchiveOf names the archive of a folder or plugin.
func treeArchiveOf(itemType string) string {
	if itemType == "plugin" {
		return "config.tar"
	}
	return "data.tar"
}

// classicContents lists a classic item as extracting it would leave it: its
// files, and what else is stored beside its archives.
func (s *Session) classicContents(ctx context.Context, p Point, item Item) (Listing, error) {
	chain, err := s.chain(p)
	if err != nil {
		return Listing{}, err
	}
	rd := s.reader(ctx)
	newest := chain[len(chain)-1]
	trees, damaged := s.treeArchives(ctx, rd, []Point{newest}, item)
	if damaged != nil && !errors.Is(damaged, contents.ErrCorrupt) {
		return Listing{}, damaged
	}
	var out Listing
	if trees != nil {
		if out, err = s.list(ctx, rd, item, chain...); err != nil {
			return Listing{}, err
		}
		if len(out.Entries) == 0 {
			return Listing{}, errors.New("this backup has no file index; use `vault recover extract` to unpack it")
		}
		if err := s.checkArchives(ctx, rd, chain, item, &out); err != nil {
			return Listing{}, err
		}
	} else if damaged != nil {
		out.Missing = append(out.Missing, damaged)
	}
	// Files that are not tree archives (VM disks, container images, metadata)
	// are listed as stored, under their recovered name.
	stored, err := openItem(rd, newest, item)
	if err != nil {
		return Listing{}, err
	}
	for _, f := range stored.Files() {
		if isSidecar(f.Path) {
			continue
		}
		dir := ""
		if trees != nil {
			if _, isTree := trees.steps[0][archiveKey(f.Path)]; isTree {
				continue
			}
			dir = metadataDir
		}
		out.Entries = append(out.Entries, Entry{Path: path.Join(dir, rawName(f.Path)), Size: f.Size})
	}
	return out, nil
}

// metadataDir holds an item's non-tree files (container config, image,
// templates) when the item also has a file tree, so they never collide with
// the user's own files.
const metadataDir = "_vault-metadata"

// rawName is the local name a stored object is recovered under: the name
// OpenStoredStream reports once ".age" and one compression suffix are
// removed (engine-written objects only carry those suffixes when the content
// really is encrypted or compressed).
func rawName(stored string) string {
	name := strings.TrimSuffix(path.Base(stored), ".age")
	if trimmed, ok := strings.CutSuffix(name, ".gz"); ok {
		return trimmed
	}
	return strings.TrimSuffix(name, ".zst")
}

func parseMode(s string) uint32 {
	var m uint32
	if _, err := fmt.Sscanf(s, "%o", &m); err != nil {
		return 0
	}
	return m
}
