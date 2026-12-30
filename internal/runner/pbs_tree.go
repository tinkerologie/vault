package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs"
)

// This file converts between the staged files of an item and its PXAR archive,
// for every item type alike. The root of the archive holds the staged files. A
// staged tar of a folder tree, such as data.tar.zst, becomes the folder "data"
// with the files themselves, so that PBS can show them and store each changed
// file only once. docs/pbs-snapshot-format.md describes the layout.

// treeTarFolder returns the archive folder for a staged tar of a folder tree.
// A container image is a tar too, but not of files that somebody looks for.
func treeTarFolder(name string) (folder string, ok bool) {
	folder, ok = strings.CutSuffix(engine.TarBaseName(name), ".tar")
	if strings.HasSuffix(name, engine.IndexSuffix) || strings.HasSuffix(name, engine.ListingSuffix) {
		return "", false
	}
	return folder, ok && folder != "" && folder != "image"
}

// stagedFiles is what an archive is made of.
type stagedFiles struct {
	dir string
	// imageRef is the content of an image_ref.json that takes the place of the
	// staged image. It is nil when the archive gets all files.
	imageRef []byte
}

// leavesOut reports whether the archive does not get a staged file.
func (s stagedFiles) leavesOut(name string) bool {
	return s.imageRef != nil && (engine.TarBaseName(name) == "image.tar" || name == "image_meta.json")
}

// size adds up the staged files.
func (s stagedFiles) size() int64 {
	var total int64
	list, _ := os.ReadDir(s.dir)
	for _, item := range list {
		if info, err := item.Info(); err == nil && info.Mode().IsRegular() && !s.leavesOut(item.Name()) {
			total += info.Size()
		}
	}
	return total
}

// tree is the archive of the staged files. onBytes is told how much of them was
// read.
func (s stagedFiles) tree(onBytes func(int64)) pbs.Tree {
	return func(ctx context.Context, w *pbs.TreeWriter) error {
		root, err := os.OpenRoot(s.dir)
		if err != nil {
			return fmt.Errorf("opening the staged files: %w", err)
		}
		defer root.Close()
		list, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return fmt.Errorf("listing the staged files: %w", err)
		}
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755, ModTime: time.Now()}, nil); err != nil {
			return err
		}
		if s.imageRef != nil {
			e := pbs.Entry{Path: engine.ContainerImageRefFile, Mode: 0o600, ModTime: time.Now(), Size: int64(len(s.imageRef))}
			if err := w.Add(e, bytes.NewReader(s.imageRef)); err != nil {
				return err
			}
		}
		for _, item := range list {
			name := item.Name()
			if s.leavesOut(name) {
				continue
			}
			// The archive lists its own files, so the lists of a tar are left out.
			if base := strings.TrimSuffix(strings.TrimSuffix(name, engine.IndexSuffix), engine.ListingSuffix); base != name {
				if _, tree := treeTarFolder(base); tree {
					continue
				}
			}
			if !item.Type().IsRegular() {
				continue
			}
			if err := addStagedFile(ctx, w, root, name, onBytes); err != nil {
				return err
			}
		}
		return nil
	}
}

func addStagedFile(ctx context.Context, w *pbs.TreeWriter, root *os.Root, name string, onBytes func(int64)) error {
	f, err := root.Open(name)
	if err != nil {
		return fmt.Errorf("opening staged file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("reading staged file: %w", err)
	}
	content := &countingReader{reader: f, onRead: onBytes}
	folder, tree := treeTarFolder(name)
	if plain, compressed := engine.PlainStagedName(name); compressed {
		return addUnpacked(ctx, w, plain, f, info.ModTime(), onBytes)
	}
	if !tree {
		return w.Add(pbs.Entry{Path: name, Mode: 0o600, ModTime: info.ModTime(), Size: info.Size()}, content)
	}
	top := treeRoot(root, folder)
	if top.ModTime.IsZero() {
		top.ModTime = info.ModTime()
	}
	if err := w.Add(top, nil); err != nil {
		return err
	}
	return addTar(ctx, w, folder, content)
}

// addUnpacked adds a compressed file without the compression, because PBS finds
// no unchanged data in a compressed file. An archive names the size of a file
// before its content, so the file is read twice.
func addUnpacked(ctx context.Context, w *pbs.TreeWriter, name string, f *os.File, modTime time.Time, onBytes func(int64)) error {
	read := func(onBytes func(int64), use func(io.Reader) error) error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		plain, closeReader, err := engine.DecompressingReader(&countingReader{reader: f, onRead: onBytes})
		if err != nil {
			return fmt.Errorf("unpacking %s: %w", name, err)
		}
		defer func() { _ = closeReader() }()
		return use(plain)
	}
	var size int64
	// The first pass only shows that the item is still being worked on.
	err := read(func(int64) { onBytes(0) }, func(r io.Reader) (err error) {
		size, err = io.Copy(io.Discard, bounded.WithContext(ctx, r))
		return err
	})
	if err != nil {
		return fmt.Errorf("unpacking %s: %w", name, err)
	}
	return read(onBytes, func(r io.Reader) error {
		return w.Add(pbs.Entry{Path: name, Mode: 0o600, ModTime: modTime, Size: size}, r)
	})
}

// treeRoot is the entry of an unpacked folder itself. The tar does not have it,
// but the metadata of a folder item and of a container does. ModTime is zero
// when it is not known.
func treeRoot(staged *os.Root, folder string) pbs.Entry {
	e := pbs.Entry{Path: folder, Mode: fs.ModeDir | 0o755}
	if raw, err := staged.ReadFile("volumes.json"); err == nil {
		var volumes []engine.VolumeManifestEntry
		if json.Unmarshal(raw, &volumes) != nil {
			return e
		}
		for _, v := range volumes {
			if name, ok := treeTarFolder(v.Archive); !ok || name != folder {
				continue
			}
			e.ModTime = v.RootModTime
			if v.RootMode != 0 {
				e.Mode = unixDirMode(v.RootMode)
				e.UID, e.GID = pbsOwner(v.RootUID), pbsOwner(v.RootGID)
			}
			break
		}
		return e
	}
	raw, err := staged.ReadFile("folder_meta.json")
	var meta struct {
		Root *dedup.ManifestEntry `json:"root"`
	}
	if err != nil || folder != "data" || json.Unmarshal(raw, &meta) != nil || meta.Root == nil {
		return e
	}
	e.Mode = unixDirMode(meta.Root.Mode)
	if uid, gid := meta.Root.Owner(); uid >= 0 && gid >= 0 {
		e.UID, e.GID = pbsOwner(uid), pbsOwner(gid)
	}
	return e
}

// unixDirMode converts a recorded mode, which has setgid and sticky as Unix
// numbers them.
func unixDirMode(mode uint32) fs.FileMode {
	return (&tar.Header{Typeflag: tar.TypeDir, Mode: int64(mode)}).FileInfo().Mode()
}

// pbsOwner converts a numeric owner of the local system.
func pbsOwner(id int) uint32 { return uint32(max(id, 0)) } // #nosec G115 -- it came from one

func addTar(ctx context.Context, w *pbs.TreeWriter, folder string, r io.Reader) error {
	plain, closeReader, err := engine.DecompressingReader(r)
	if err != nil {
		return fmt.Errorf("reading the staged archive: %w", err)
	}
	defer func() { _ = closeReader() }()
	tr := engine.NewTarReader(plain)
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the staged archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		e := pbs.Entry{
			Path:    folder + "/" + strings.TrimSuffix(hdr.Name, "/"),
			Mode:    hdr.FileInfo().Mode(),
			UID:     pbsOwner(hdr.Uid),
			GID:     pbsOwner(hdr.Gid),
			ModTime: hdr.ModTime,
			Size:    hdr.Size,
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		case tar.TypeSymlink:
			e.LinkTarget, e.Size = hdr.Linkname, 0
		default:
			return fmt.Errorf("the staged archive has an entry of an unexpected type: %q", hdr.Name)
		}
		if err := w.Add(e, tr); err != nil {
			return err
		}
	}
}

// stageArchive is the reverse of stagedFiles.tree: it writes the staged files of an
// archive to the empty folder dir. pick says which files are needed, by their
// path in the archive; nil is all of them. The files may have at most limit bytes
// together: an archive can name the same contents many times. onBytes is told
// about each part of a file that arrived.
//
// The snapshot can come from anywhere. Only names in the root of the archive
// become file names here. Everything below becomes entries of a tar, which the
// restore checks like that of any other Destination.
func stageArchive(ctx context.Context, archive *pbs.Archive, dir string, pick func(string) bool, limit int64, onBytes func(int64)) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("opening the staging folder: %w", err)
	}
	defer root.Close()
	var open *stagedTar
	defer func() { open.abandon() }()
	var names []string // in the staging folder
	create := func(name string) (*os.File, error) {
		// A folder "data" and a file "data.tar" would be the same staged file.
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("the archive has two entries for %q", name)
		}
		names = append(names, name)
		return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	walk := archive.Walk
	if pick != nil {
		walk = archive.WalkSome
	}
	// take refuses a file before anything of it is written.
	take := func(e pbs.Entry) error {
		if limit -= e.Size; limit < 0 {
			return errors.New("the archive has more data than the Restore Point recorded")
		}
		return nil
	}
	err = walk(ctx, func(e pbs.Entry, content io.Reader) error {
		if content != nil {
			content = &countingReader{reader: content, onRead: onBytes}
		}
		if e.Path == "." {
			return nil
		}
		folder, name, below := strings.Cut(e.Path, "/")
		if below {
			if open == nil || open.folder != folder {
				return fmt.Errorf("the archive has %q outside its folder", e.Path)
			}
			if pick != nil && !e.Mode.IsDir() && !pick(e.Path) {
				return nil
			}
			if err := take(e); err != nil {
				return err
			}
			return open.add(e, name, content)
		}
		if err := open.close(); err != nil {
			return err
		}
		open = nil
		switch {
		case e.HardLink || e.Mode.Type() != 0 && !e.Mode.IsDir():
			return fmt.Errorf("the archive has an unexpected entry %q", e.Path)
		case e.Mode.IsDir():
			f, err := create(folder + ".tar")
			if err != nil {
				return err
			}
			open = &stagedTar{folder: folder, file: f, w: tar.NewWriter(f)}
			return nil
		}
		if err := take(e); err != nil {
			return err
		}
		f, err := create(e.Path)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, content)
		return errors.Join(err, f.Close())
	})
	if err != nil {
		return err
	}
	err = open.close()
	open = nil
	return err
}

// stagedTar collects one folder of an archive in a tar.
type stagedTar struct {
	folder string
	file   *os.File
	w      *tar.Writer
}

// specialModes pairs the mode bits that Go and tar number differently.
var specialModes = [...]struct {
	mode fs.FileMode
	bit  int64
}{{fs.ModeSetuid, 0o4000}, {fs.ModeSetgid, 0o2000}, {fs.ModeSticky, 0o1000}}

// stagedHeader is the entry of a staged tar for e, or an error for an entry that
// Vault never stores.
func stagedHeader(e pbs.Entry, name string) (*tar.Header, error) {
	hdr := &tar.Header{Name: name, ModTime: e.ModTime.Truncate(time.Second), Uid: int(e.UID), Gid: int(e.GID), Mode: int64(e.Mode.Perm())}
	for _, b := range specialModes {
		if e.Mode&b.mode != 0 {
			hdr.Mode |= b.bit
		}
	}
	switch {
	case e.HardLink: // Vault stores each name as a file of its own
		return nil, fmt.Errorf("the archive has an unexpected hard link %q", e.Path)
	case e.Mode.IsDir():
		hdr.Typeflag, hdr.Name = tar.TypeDir, name+"/"
	case e.Mode.Type() == fs.ModeSymlink:
		hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.LinkTarget
	case e.Mode.IsRegular():
		hdr.Typeflag, hdr.Size = tar.TypeReg, e.Size
	default:
		return nil, fmt.Errorf("the archive has an unexpected entry %q", e.Path)
	}
	return hdr, nil
}

func (t *stagedTar) add(e pbs.Entry, name string, content io.Reader) error {
	hdr, err := stagedHeader(e, name)
	if err != nil {
		return err
	}
	if err := t.w.WriteHeader(hdr); err != nil {
		return fmt.Errorf("staging %q: %w", e.Path, err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil
	}
	if _, err := io.Copy(t.w, content); err != nil {
		return fmt.Errorf("staging %q: %w", e.Path, err)
	}
	return nil
}

func (t *stagedTar) close() error {
	if t == nil {
		return nil
	}
	return errors.Join(t.w.Close(), t.file.Close())
}

func (t *stagedTar) abandon() {
	if t != nil {
		_ = t.file.Close()
	}
}
