package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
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

// pbsEvidence is what a Restore Request learns about an item. It reads the
// manifest of the snapshot and nothing of the backup itself.
func pbsEvidence(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, item ItemSelection) (Status, []storage.FileInfo) {
	if _, found, err := rp.PBSSnapshot(); err != nil || !found {
		return Broken, nil
	}
	if item.ItemType == "container" {
		return Unknown, nil // its review reads files that this does not offer yet (#1124)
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

// listArchive lists an archive. It reads only metadata, and a container's
// volumes.json when volumes is set.
func listArchive(ctx context.Context, archive *pbs.Archive, volumes bool, limit int64) (*contents.Item, error) {
	var files []string
	var volumesJSON []byte
	trees := map[string]engine.TarIndex{}
	err := archive.WalkSome(ctx, func(e pbs.Entry, content io.Reader) error {
		const entrySize = 200 // about what an entry takes beside its path
		if limit -= entrySize + int64(len(e.Path)); limit < 0 {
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
	if len(paths) == 0 || it.Type == "container" { // its paths are those of its volumes (#1124)
		return nil, it.Size, nil
	}
	selected := engine.SelectedEntries(paths)
	pick = func(p string) bool {
		_, name, below := strings.Cut(p, "/")
		return !below || selected(name)
	}
	err = archive.WalkSome(ctx, func(e pbs.Entry, _ io.Reader) error {
		if e.Mode.IsRegular() && pick(e.Path) {
			size += e.Size
		}
		return nil
	})
	return pick, size, err
}
