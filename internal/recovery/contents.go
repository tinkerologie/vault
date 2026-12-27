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

// Contents lists the files of one item in a restore point. For a classic
// incremental or differential point it is the full set of files the point
// restores, not just what changed in that run.
func (s *Session) Contents(p Point, itemName string) ([]Entry, error) {
	item, ok := p.Item(itemName)
	if !ok {
		return nil, fmt.Errorf("%s does not contain an item named %q", p.StoragePath, itemName)
	}
	id, deduplicated, err := p.manifestID(item.Name)
	if err != nil {
		return nil, err
	}
	var out []Entry
	if deduplicated {
		out, err = s.dedupContents(p, item, id)
	} else {
		out, err = s.classicContents(p, item)
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// reader lists what the storage holds, without Vault's database.
func (s *Session) reader(ctx context.Context) contents.Reader {
	return contents.Reader{Adapter: s.adapter, Passphrase: s.passphrase, Manifests: func() (contents.Manifests, error) {
		repo, err := s.dedupRepoContext(ctx)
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
		step := contents.Step{Dir: path.Join(p.StoragePath, item.Name), Absent: !holds}
		if id, deduplicated, err := p.manifestID(item.Name); err != nil {
			step.Err = err
		} else if deduplicated {
			step.Manifest = &id
		}
		q.Chain = append(q.Chain, step)
	}
	return q
}

// list returns the files and links of an item under the names they are
// recovered under. A list that the backup does not hold is left out: recovery
// shows what there is. One that is damaged or cannot be decrypted is an error.
func (s *Session) list(q contents.Query, chain []Point) ([]Entry, error) {
	listing, err := s.reader(context.Background()).List(context.Background(), q)
	if err != nil && !errors.Is(err, contents.ErrNoListing) {
		return nil, err
	}
	for _, gap := range listing.Gaps {
		// A path that leaves its volume is not something to recover.
		if errors.Is(gap.Err, contents.ErrMissing) || errors.Is(gap.Err, contents.ErrOutside) || storage.IsNotExist(gap.Err) {
			continue
		}
		return nil, fmt.Errorf("read %s: %w", chain[gap.Step].StoragePath, gap.Err)
	}
	stored := make([]string, len(listing.Files))
	for i, f := range listing.Files {
		if stored[i] = path.Clean(strings.TrimLeft(f.Path, "/")); stored[i] == "." {
			stored[i] = ""
		}
	}
	names := newReadableNames()
	names.add(stored)
	out := make([]Entry, 0, len(stored))
	for i, f := range listing.Files {
		if name := names.show(stored[i]); name != "" {
			out = append(out, Entry{Path: name, Size: f.Size, IsDir: f.IsDir, IsSymlink: f.IsSymlink, Mode: parseMode(f.Mode), ModTime: f.ModTime})
		}
	}
	return out, nil
}

func (s *Session) dedupContents(p Point, item Item, id dedup.ID) ([]Entry, error) {
	out, err := s.list(query(item, p), []Point{p})
	if err != nil || item.Type != "container" {
		return out, err
	}
	repo, err := s.dedupRepo()
	if err != nil {
		return nil, err
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		return nil, fmt.Errorf("read dedup manifest for %s: %w", item.Name, err)
	}
	return out, walkMetadata(m, func(name string, e dedup.ManifestEntry) error {
		out = append(out, Entry{Path: name, Size: e.Size, Mode: e.Mode & 0o7777, ModTime: e.ModTime})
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

// walkDedup visits every restorable path of a dedup item: all files and
// directories with entry, then all symbolic links with link, so that nothing
// is written after the first link exists. A container's files come under their
// volume's path and its metadata under metadataDir. A manifest with an invalid
// link record is refused before any of its paths are visited.
func walkDedup(repo *dedup.Repo, itemType string, m dedup.Manifest, entry func(string, dedup.ManifestEntry) error, link func(string, dedup.ManifestLink) error) error {
	type pendingLink struct {
		path string
		link dedup.ManifestLink
	}
	// A recovery destination, and Windows in particular, may not take a name
	// that is not valid UTF-8, so its files come back under a readable one.
	names := newReadableNames()
	writeEntry, writeLink := entry, link
	entry = func(name string, e dedup.ManifestEntry) error { return writeEntry(names.show(name), e) }
	link = func(name string, l dedup.ManifestLink) error {
		l.Target = names.target(name, l.Target)
		return writeLink(names.show(name), l)
	}
	trees, err := contents.Trees(itemType, m, repo.GetManifest)
	if err != nil {
		return err
	}
	if itemType == "container" {
		if err := walkMetadata(m, entry); err != nil {
			return err
		}
	}
	var links []pendingLink
	for tr := range trees {
		if tr.Err != nil {
			return tr.Err
		}
		root := strings.TrimPrefix(tr.Destination, "/")
		if tr.IsFile {
			if err := entry(root, tr.Root); err != nil {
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
			links = append(links, pendingLink{at(p), l})
			stored = append(stored, at(p))
		}
		names.add(stored)
		if tr.Destination != "" {
			if err := entry(root, dedup.ManifestEntry{IsDir: true, Mode: tr.Root.Mode, ModTime: tr.Root.ModTime}); err != nil {
				return err
			}
		}
		for _, p := range slices.Sorted(maps.Keys(tr.Files)) {
			if err := entry(at(p), tr.Files[p]); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(links, func(a, b pendingLink) int {
		return dedup.CompareLinkPaths(a.path, b.path)
	})
	for _, l := range links {
		if err := link(l.path, l.link); err != nil {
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
// a step skipped as unchanged is in an earlier one. A map that exists but cannot
// be read (or decrypted) is an error, rather than silently recovering the volume
// archives as opaque files. The result is nil when the item holds no tree. A
// deduplicated step has no archives; its trees are in its manifest.
func (s *Session) treeArchives(ctx context.Context, chain []Point, item Item) (*itemTrees, error) {
	steps := make([]map[string]treeArchive, len(chain))
	switch item.Type {
	case "folder", "plugin":
		archive := "data.tar"
		if item.Type == "plugin" {
			archive = "config.tar"
		}
		for i := range steps {
			steps[i] = map[string]treeArchive{archive: {}}
		}
		return &itemTrees{steps: steps, prefixes: []string{""}}, nil
	case "container":
	default:
		return nil, nil
	}
	volumes, err := s.reader(ctx).Volumes(ctx, query(item, chain...))
	if errors.Is(err, contents.ErrMissing) || storage.IsNotExist(err) {
		// No volume map recorded: the volume archives are recovered as stored
		// files rather than unpacked.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s volume map: %w", item.Name, err)
	}
	trees := &itemTrees{steps: steps}
	for _, v := range volumes {
		trees.prefixes = append(trees.prefixes, strings.TrimPrefix(v.Destination, "/"))
	}
	found := false
	for i := range steps {
		if _, deduplicated, _ := chain[i].manifestID(item.Name); deduplicated {
			found = true
		}
		steps[i] = map[string]treeArchive{}
		for _, v := range volumes {
			if v.Archives[i] != "" {
				steps[i][archiveKey(v.Archives[i])] = treeArchive{prefix: strings.TrimPrefix(v.Destination, "/"), isFile: v.IsFile}
				found = true
			}
		}
	}
	if !found {
		return nil, nil
	}
	return trees, nil
}

// itemTrees says which classic archives of a chain hold the file trees of an
// item, and where every tree goes.
type itemTrees struct {
	steps    []map[string]treeArchive // by step, then by archiveKey
	prefixes []string
}

// storedItem opens what one restore point stores for one item. An item without
// a directory holds nothing.
func (s *Session) storedItem(p Point, item string) (*contents.Item, error) {
	stored, err := contents.OpenItem(s.adapter, path.Join(p.StoragePath, item), s.passphrase)
	if storage.IsNotExist(err) {
		return &contents.Item{}, nil
	}
	return stored, err
}

// classicContents lists a classic item as extracting it would leave it: its
// files, and what else is stored beside its archives.
func (s *Session) classicContents(p Point, item Item) ([]Entry, error) {
	chain, err := s.chain(p)
	if err != nil {
		return nil, err
	}
	trees, err := s.treeArchives(context.Background(), chain, item)
	if err != nil {
		return nil, err
	}
	var out []Entry
	if trees != nil {
		if out, err = s.list(query(item, chain...), chain); err != nil {
			return nil, err
		}
		if len(out) == 0 {
			return nil, errors.New("this backup has no file index; use `vault recover extract` to unpack it")
		}
	}
	// Files that are not tree archives (VM disks, container images, metadata)
	// are listed as stored, under their recovered name.
	last := len(chain) - 1
	stored, err := s.storedItem(chain[last], item.Name)
	if err != nil {
		return nil, err
	}
	for _, f := range stored.Files() {
		if isSidecar(f.Path) {
			continue
		}
		dir := ""
		if trees != nil {
			if _, isTree := trees.steps[last][archiveKey(f.Path)]; isTree {
				continue
			}
			dir = metadataDir
		}
		out = append(out, Entry{Path: path.Join(dir, rawName(f.Path)), Size: f.Size})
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
