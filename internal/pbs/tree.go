package pbs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	pxar "github.com/pbs-plus/pxar"
	"github.com/pbs-plus/pxar/encoder"
	"github.com/pbs-plus/pxar/format"
	"github.com/tinkerologie/vault/internal/bufpool"
)

// Entry is one file, folder or link of an archive.
type Entry struct {
	// Path is relative to the root of the archive, with slashes. The root is
	// ".". It never contains "..", an empty part or a NUL byte.
	Path string
	// Mode holds the type and the permissions. A hard link has no mode.
	Mode     fs.FileMode
	UID, GID uint32
	ModTime  time.Time
	Size     int64 // regular files only
	// LinkTarget is the text of a symbolic link, which can point anywhere, or
	// for a hard link the Path of an earlier file.
	LinkTarget string
	HardLink   bool
	// Linked marks a regular file that later hard links point to. Sources set
	// it; Walk does not.
	Linked bool
}

// Tree is a source of entries for [Backup.AddArchive]. It adds the root first,
// and each folder before its contents.
type Tree func(ctx context.Context, w *TreeWriter) error

// checkPath reports whether p can be an Entry.Path. Names need not be UTF-8.
func checkPath(p string) error {
	if p == "." {
		return nil
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return fmt.Errorf("unsafe path %q in the archive", p)
		}
	}
	return nil
}

// TreeWriter writes the entries of one archive.
type TreeWriter struct {
	meta, payload io.Writer
	enc           *encoder.Encoder
	open          []string // paths of the folders that can still get entries
	linked        map[string]encoder.LinkOffset
	skipped       []string
}

// Add writes one entry. content must supply exactly e.Size bytes for a regular
// file, and is ignored for anything else. The entries of a folder must come
// together: leaving a folder closes it.
func (w *TreeWriter) Add(e Entry, content io.Reader) error {
	if err := checkPath(e.Path); err != nil {
		return err
	}
	if w.enc == nil {
		if e.Path != "." || !e.Mode.IsDir() {
			return errors.New("the first entry of an archive must be its root folder")
		}
		w.enc = encoder.NewEncoder(w.meta, w.payload, metadata(e), nil)
		w.open = []string{"."}
		return nil
	}
	if e.Path == "." {
		return errors.New("the archive already has a root folder")
	}
	parent, name := path.Dir(e.Path), path.Base(e.Path)
	depth := len(w.open)
	for depth > 0 && w.open[depth-1] != parent {
		depth--
	}
	if depth == 0 {
		return fmt.Errorf("the folder of %q is not open", e.Path)
	}
	for len(w.open) > depth {
		if err := w.enc.Finish(); err != nil {
			return err
		}
		w.open = w.open[:len(w.open)-1]
	}

	switch {
	case e.HardLink:
		target, ok := w.linked[e.LinkTarget]
		if !ok {
			return fmt.Errorf("the target of hard link %q is not in the archive", e.Path)
		}
		return w.enc.AddHardlink(name, e.LinkTarget, target)
	case e.Mode.IsDir():
		if err := w.enc.CreateDirectory(name, metadata(e)); err != nil {
			return err
		}
		w.open = append(w.open, e.Path)
		return nil
	case e.Mode.Type() == fs.ModeSymlink:
		return w.enc.AddSymlink(metadata(e), name, e.LinkTarget)
	case e.Mode.IsRegular():
		return w.addFile(e, name, content)
	default:
		return fmt.Errorf("%q has a type that Vault does not back up", e.Path)
	}
}

func (w *TreeWriter) addFile(e Entry, name string, content io.Reader) error {
	if e.Size < 0 {
		return fmt.Errorf("%q has a negative size", e.Path)
	}
	fw, err := w.enc.CreateFile(metadata(e), name, uint64(e.Size))
	if err != nil {
		return err
	}
	if e.Size > 0 {
		buf := bufpool.Copy32K.Get()
		defer bufpool.Copy32K.Put(buf)
		n, err := io.CopyBuffer(fw, io.LimitReader(content, e.Size), *buf)
		if err != nil {
			return fmt.Errorf("reading %q: %w", e.Path, err)
		}
		if n != e.Size {
			return fmt.Errorf("%q changed while it was read: got %d of %d bytes", e.Path, n, e.Size)
		}
	}
	if err := fw.Close(); err != nil {
		return err
	}
	if e.Linked {
		if w.linked == nil {
			w.linked = map[string]encoder.LinkOffset{}
		}
		w.linked[e.Path] = fw.FileOffset()
	}
	return nil
}

func (w *TreeWriter) finish() error {
	if w.enc == nil {
		return errors.New("the archive has no root folder")
	}
	for range w.open[1:] {
		if err := w.enc.Finish(); err != nil {
			return err
		}
	}
	return w.enc.Close()
}

// specialBits pairs the mode bits that Go and Unix number differently.
var specialBits = []struct {
	mode fs.FileMode
	unix uint64
}{
	{fs.ModeSetuid, format.ModeISUID},
	{fs.ModeSetgid, format.ModeISGID},
	{fs.ModeSticky, format.ModeISVTX},
}

func metadata(e Entry) *pxar.Metadata {
	mode := uint64(e.Mode.Perm())
	for _, b := range specialBits {
		if e.Mode&b.mode != 0 {
			mode |= b.unix
		}
	}
	builder := pxar.FileMetadata
	switch {
	case e.Mode.IsDir():
		builder = pxar.DirMetadata
	case e.Mode.Type() == fs.ModeSymlink:
		builder = pxar.SymlinkMetadata
	}
	m := builder(mode).Owner(e.UID, e.GID).MtimeTime(e.ModTime).Build()
	return &m
}

// Dir is the tree below a local folder, with its links, modes, owners and
// times. Sockets, devices and pipes are left out and listed in
// [ArchiveStats].Skipped. Extended attributes and ACLs are not stored. Anything
// that cannot be read fails the archive.
func Dir(dir string) Tree {
	return func(ctx context.Context, w *TreeWriter) error {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("opening the folder: %w", err)
		}
		defer root.Close()
		info, err := root.Stat(".")
		if err != nil {
			return fmt.Errorf("opening the folder: %w", err)
		}
		if err := w.Add(entryFor(".", info), nil); err != nil {
			return err
		}
		return addDir(ctx, w, root, ".", map[inode]string{})
	}
}

func entryFor(p string, info fs.FileInfo) Entry {
	e := Entry{Path: p, Mode: info.Mode(), ModTime: info.ModTime()}
	e.UID, e.GID, _, _ = unixStat(info)
	return e
}

// addDir adds the contents of the open folder dir, whose archive path is base.
func addDir(ctx context.Context, w *TreeWriter, dir *os.Root, base string, links map[inode]string) error {
	list, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return fmt.Errorf("listing %q: %w", base, err)
	}
	for _, item := range list {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		name := item.Name()
		p := path.Join(base, name)
		info, err := dir.Lstat(name)
		if err != nil {
			return fmt.Errorf("reading %q: %w", p, err)
		}
		switch {
		case info.IsDir():
			if err := w.Add(entryFor(p, info), nil); err != nil {
				return err
			}
			sub, err := dir.OpenRoot(name)
			if err != nil {
				return fmt.Errorf("opening %q: %w", p, err)
			}
			err = addDir(ctx, w, sub, p, links)
			_ = sub.Close()
			if err != nil {
				return err
			}
		case info.Mode().Type() == fs.ModeSymlink:
			e := entryFor(p, info)
			if e.LinkTarget, err = dir.Readlink(name); err != nil {
				return fmt.Errorf("reading link %q: %w", p, err)
			}
			if err := w.Add(e, nil); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := addRegular(ctx, w, dir, name, p, links); err != nil {
				return err
			}
		default:
			w.skipped = append(w.skipped, p)
		}
	}
	return nil
}

func addRegular(ctx context.Context, w *TreeWriter, dir *os.Root, name, p string, links map[inode]string) error {
	f, err := dir.Open(name)
	if err != nil {
		return fmt.Errorf("opening %q: %w", p, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("reading %q: %w", p, err)
	}
	e := entryFor(p, info)
	e.Size = info.Size()
	if _, _, id, count := unixStat(info); count > 1 {
		if first, ok := links[id]; ok {
			return w.Add(Entry{Path: p, HardLink: true, LinkTarget: first}, nil)
		}
		links[id] = p
		e.Linked = true
	}
	return w.Add(e, &contextReader{ctx, f})
}

// contextReader stops a long copy when ctx ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := context.Cause(c.ctx); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
