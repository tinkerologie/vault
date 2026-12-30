package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/storage"
)

// Browsing a PBS Destination, and picking single files from it. The metadata
// stream of an archive lists its files, so neither reads the contents of files
// that nobody asked for (#1120).

// missingPBSItem means that a snapshot does not hold an item, or lost it.
type missingPBSItem struct{ text string }

func (e *missingPBSItem) Error() string { return e.text }

// pbsGone reports whether err means that the backup is not on the server.
func pbsGone(err error) bool {
	_, item := errors.AsType[*missingPBSItem](err)
	return item || errors.Is(err, pbs.ErrSnapshotMissing)
}

// ContentsError is why the files of an item on a Proxmox Backup Server cannot be
// listed or downloaded. Its text is for the operator.
type ContentsError struct {
	Gone bool // the backup is not there any more, so a restore fails too
	err  error
}

func (e *ContentsError) Error() string { return redactStorageError(e.err.Error()) }
func (e *ContentsError) Unwrap() error { return e.err }

// pbsItem is the open archive of one item. The caller closes it.
type pbsItem struct {
	db.PBSItem
	server   *pbsdest.Destination
	snapshot *pbs.Snapshot
}

func (it *pbsItem) close() {
	it.snapshot.Close()
	_ = it.server.Close()
}

// openPBSItem finds an item of a Restore Point; see pbsGone for its errors.
// itemType may be empty.
func openPBSItem(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, name, itemType string) (*pbsItem, error) {
	server, snapshot, record, err := openPBSSnapshot(ctx, dest, rp)
	if err != nil {
		return nil, err
	}
	it := &pbsItem{server: server, snapshot: snapshot}
	var found bool
	if it.PBSItem, found = record.Item(name, itemType); !found {
		it.close()
		return nil, &missingPBSItem{fmt.Sprintf("the snapshot of restore point %d does not hold %q", rp.ID, name)}
	}
	if err := it.checkContent(); err != nil {
		it.close()
		return nil, err
	}
	return it, nil
}

func (it *pbsItem) open(ctx context.Context) (*pbs.Archive, error) {
	archive, err := it.snapshot.OpenArchive(ctx, it.Archive)
	if err != nil {
		return nil, it.explain("opening", err)
	}
	return archive, nil
}

func (it *pbsItem) explain(doing string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &missingPBSItem{fmt.Sprintf("the snapshot no longer holds the archive %s of %q", it.Archive, it.Name)}
	}
	return fmt.Errorf("%s the archive of %q: %w", doing, it.Name, it.server.Explain(err))
}

// objects names the content of the item for a Restore Request. The checksum is
// part of the path, so an operator's approval is for exactly this content.
func (it *pbsItem) objects() ([]storage.FileInfo, error) {
	files, err := it.snapshot.ArchiveFiles(it.Archive)
	if err != nil {
		return nil, it.explain("reading", err)
	}
	out := make([]storage.FileInfo, len(files))
	for i, f := range files {
		if f.Checksum == "" {
			return nil, fmt.Errorf("the snapshot has no checksum for %s", f.Name)
		}
		out[i] = storage.FileInfo{Path: f.Name + "#" + f.Checksum, Size: f.Size}
	}
	return out, nil
}

// checkContent compares the archive with what the Restore Point recorded. An
// encrypted snapshot is signed. Any other can be replaced by somebody who can
// write to the datastore, for example to get host access for a container.
func (it *pbsItem) checkContent() error {
	files, err := it.snapshot.ArchiveFiles(it.Archive)
	if err != nil {
		return it.explain("reading", err)
	}
	var stored int64
	for _, f := range files {
		stored += min(f.Size, math.MaxInt64-stored)
	}
	if stored != it.Size {
		return fmt.Errorf("the snapshot is not the one that Vault recorded: its archive of %q has %s, and the Restore Point says %s. Nothing was restored",
			it.Name, format.Bytes(float64(stored)), format.Bytes(float64(it.Size)))
	}
	if it.Checksum == "" {
		return nil // restorePointVouched does not trust it
	}
	if sum, err := it.snapshot.ArchiveChecksum(it.Archive); err != nil || sum != it.Checksum {
		return errors.Join(fmt.Errorf("the snapshot is not the one that Vault recorded: the content of its archive of %q is another. Nothing was restored", it.Name), err)
	}
	return nil
}

// pbsEvidence is what a Restore Request learns about an item. It reads the
// manifest of the snapshot and nothing of the backup itself.
func pbsEvidence(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, item ItemSelection) (Status, []storage.FileInfo) {
	if _, found, err := rp.PBSSnapshot(); err != nil || !found {
		return Broken, nil
	}
	it, err := openPBSItem(ctx, dest, rp, item.ItemName, item.ItemType)
	var objects []storage.FileInfo
	if err == nil {
		defer it.close()
		objects, err = it.objects()
	}
	switch {
	case pbsGone(err):
		return Missing, nil
	case err != nil:
		return Unknown, nil
	case item.ItemType == "container":
		return Unknown, objects // confirmed by the review of its saved configuration
	}
	return Confirmed, objects
}

// pbsItemContents is ItemContents for a PBS Destination. Every snapshot is
// complete, so there is no chain.
func pbsItemContents(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, q contents.Query) (contents.Listing, error) {
	if err := dest.Check(destsupport.Browse); err != nil {
		return contents.Listing{}, err
	}
	item, err := readPBSItem(ctx, dest, rp, q)
	if err != nil {
		return contents.Listing{}, &ContentsError{Gone: pbsGone(err), err: err}
	}
	q.Chain = []contents.Step{{Item: item}}
	return (&contents.Reader{}).List(ctx, q)
}

func readPBSItem(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, q contents.Query) (*contents.Item, error) {
	it, err := openPBSItem(ctx, dest, rp, q.Name, q.Type)
	if err != nil {
		return nil, err
	}
	defer it.close()
	archive, err := it.open(ctx)
	if err != nil {
		return nil, err
	}
	item, err := listArchive(ctx, archive, q.Type == "container", pbsListingLimit)
	if err != nil {
		return nil, it.explain("reading", err)
	}
	return item, nil
}

// pbsListingLimit bounds the memory for one listing: some millions of files.
const pbsListingLimit = bounded.IndexBytes / 4

// pbsEntryCost is about what an entry of a listing takes beside its path.
const pbsEntryCost = 200

// listArchive lists an archive. It reads only metadata, and a container's
// volumes.json when volumes is set.
func listArchive(ctx context.Context, archive *pbs.Archive, volumes bool, limit int64) (*contents.Item, error) {
	var files []string
	var volumesJSON []byte
	trees := map[string]engine.TarIndex{}
	err := archive.WalkSome(ctx, func(e pbs.Entry, content io.Reader) error {
		if limit -= pbsEntryCost + int64(len(e.Path)); limit < 0 {
			return errors.New("it has too many files to show them. Restore the whole item instead")
		}
		folder, name, below := strings.Cut(e.Path, "/")
		switch {
		case e.Path == ".":
		case below:
			tree, ok := trees[folder]
			if !ok {
				return fmt.Errorf("the archive has %q outside its folder", e.Path)
			}
			hdr, err := stagedHeader(e, name)
			if err != nil {
				return err
			}
			tree.Files = append(tree.Files, engine.TarIndexEntry{
				Path: hdr.Name, Size: hdr.Size, Mode: fmt.Sprintf("%04o", hdr.Mode),
				ModTime: hdr.ModTime.UTC().Format("2006-01-02T15:04:05Z"),
				IsDir:   e.Mode.IsDir(), IsSymlink: e.Mode.Type() == fs.ModeSymlink,
			})
			trees[folder] = tree
		case e.Mode.IsDir():
			trees[folder] = engine.TarIndex{Version: 1}
		case volumes && e.Path == "volumes.json" && content != nil:
			var err error
			volumesJSON, err = bounded.ReadAll(content, engine.ContainerReviewMetadataLimit)
			return err
		default:
			files = append(files, e.Path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return contents.UnpackedItem(files, volumesJSON, trees), nil
}

type pbsSelectionKey struct{}

// withPBSSelection makes staging from a PBS Destination leave out the files that
// a partial restore does not need. The engine applies the same selection again.
func withPBSSelection(ctx context.Context, paths []string) context.Context {
	return context.WithValue(ctx, pbsSelectionKey{}, paths)
}

// pickFiles returns the rule for the files that a restore of paths needs, as
// paths in the archive, and their size. Folders, and the files beside them that
// describe the item, are always needed. Without paths the rule is nil.
func (it *pbsItem) pickFiles(ctx context.Context, archive *pbs.Archive) (pick func(string) bool, size int64, err error) {
	paths, _ := ctx.Value(pbsSelectionKey{}).([]string)
	if len(paths) == 0 {
		return nil, it.Size, nil
	}
	if it.Type != "container" {
		matches := engine.SelectedEntries(paths)
		pick = func(p string) bool {
			_, name, below := strings.Cut(p, "/")
			return !below || matches(name)
		}
		err = archive.WalkSome(ctx, func(e pbs.Entry, _ io.Reader) error {
			if e.Mode.IsRegular() && pick(e.Path) {
				size += e.Size
			}
			return nil
		})
		return pick, size, err
	}

	// What a container needs depends on volumes.json, which comes after most of
	// the files. Remembering them saves reading the whole list again.
	type file struct {
		path string
		size int64
	}
	var files []file
	var volumesJSON []byte
	left := pbsListingLimit
	err = archive.WalkSome(ctx, func(e pbs.Entry, content io.Reader) (err error) {
		if !e.Mode.IsRegular() {
			return nil
		}
		if left -= pbsEntryCost + int64(len(e.Path)); left < 0 {
			return errors.New("it has too many files to pick some of them. Restore the whole item instead")
		}
		files = append(files, file{e.Path, e.Size})
		if e.Path == "volumes.json" && content != nil {
			if volumesJSON, err = bounded.ReadAll(content, engine.ContainerReviewMetadataLimit); err != nil {
				return fmt.Errorf("reading volumes.json: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if pick, err = pickVolumeFiles(volumesJSON, paths); err != nil {
		return nil, 0, err
	}
	for _, f := range files {
		if pick(f.path) {
			size += f.size
		}
	}
	return pick, size, nil
}

// pickVolumeFiles returns the rule for a container, whose paths are those inside
// the container. The files of a folder that volumes.json does not name are all
// needed, because the engine decides what they are.
func pickVolumeFiles(volumesJSON []byte, paths []string) (func(string) bool, error) {
	var volumes []engine.VolumeManifestEntry
	if volumesJSON != nil {
		if err := json.Unmarshal(volumesJSON, &volumes); err != nil {
			return nil, fmt.Errorf("reading volumes.json: %w", err)
		}
	}
	destinations := make([]string, len(volumes))
	for i, v := range volumes {
		destinations[i] = v.Destination
	}
	selection := engine.NewVolumeSelection(paths, destinations)
	rules := map[string][]func(string) bool{} // more than one when two mounts show one folder
	for _, v := range volumes {
		folder, ok := treeTarFolder(v.Archive)
		if !ok {
			continue
		}
		rule := func(string) bool { return false }
		if inside, wanted := selection.In(v.Destination); wanted {
			rule = engine.SelectedEntries(inside) // everything when inside is empty
		}
		rules[folder] = append(rules[folder], rule)
	}
	return func(p string) bool {
		folder, name, below := strings.Cut(p, "/")
		known, ok := rules[folder]
		return !below || !ok || slices.ContainsFunc(known, func(rule func(string) bool) bool { return rule(name) })
	}, nil
}

// pbsRootFiles is what the root of an archive holds: the names of its staged
// files, and the content of those that were asked for.
type pbsRootFiles struct {
	names   []string
	content map[string][]byte
}

// readPBSRootFiles reads small files in the root of an archive. limits has the
// largest size of each.
func readPBSRootFiles(ctx context.Context, archive *pbs.Archive, limits map[string]int64) (pbsRootFiles, error) {
	out := pbsRootFiles{content: map[string][]byte{}}
	left := engine.ContainerReviewMetadataLimit // for the names
	err := archive.WalkSome(ctx, func(e pbs.Entry, content io.Reader) error {
		if e.Path == "." || strings.Contains(e.Path, "/") {
			return nil
		}
		if left -= pbsEntryCost + int64(len(e.Path)); left < 0 {
			return errors.New("it has too many files beside the folders")
		}
		if e.Mode.IsDir() {
			out.names = append(out.names, e.Path+".tar")
			return nil
		}
		out.names = append(out.names, e.Path)
		limit, wanted := limits[e.Path]
		if !wanted || content == nil {
			return nil
		}
		data, err := bounded.ReadAll(content, limit)
		if err != nil {
			return fmt.Errorf("reading %s: %w", e.Path, err)
		}
		if data == nil {
			data = []byte{} // there, but empty
		}
		out.content[e.Path] = data
		return nil
	})
	return out, err
}
