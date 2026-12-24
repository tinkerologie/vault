//go:build linux

package mount

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/safepath"
)

type fuseRoot struct {
	fs.Inode
	onActivity func()
}

var _ fs.NodeGetattrer = (*fuseRoot)(nil)
var _ fs.NodeAccesser = (*fuseRoot)(nil)
var _ fs.NodeOpendirer = (*fuseRoot)(nil)

func (r *fuseRoot) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if r.onActivity != nil {
		r.onActivity()
	}
	out.Mode = 0555 | syscall.S_IFDIR
	return fs.OK
}

func (r *fuseRoot) Access(ctx context.Context, mask uint32) syscall.Errno {
	if mask&2 != 0 {
		return syscall.EROFS
	}
	return fs.OK
}

func (r *fuseRoot) Opendir(ctx context.Context) syscall.Errno {
	if r.onActivity != nil {
		r.onActivity()
	}
	return fs.OK
}

type fuseDir struct {
	fs.Inode
	modTime    time.Time
	onActivity func()
}

var _ fs.NodeGetattrer = (*fuseDir)(nil)
var _ fs.NodeAccesser = (*fuseDir)(nil)
var _ fs.NodeOpendirer = (*fuseDir)(nil)

func (d *fuseDir) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if d.onActivity != nil {
		d.onActivity()
	}
	out.Mode = 0555 | syscall.S_IFDIR
	out.Mtime = uint64(d.modTime.Unix())
	out.Atime = out.Mtime
	out.Ctime = out.Mtime
	return fs.OK
}

func (d *fuseDir) Access(ctx context.Context, mask uint32) syscall.Errno {
	if mask&2 != 0 {
		return syscall.EROFS
	}
	return fs.OK
}

func (d *fuseDir) Opendir(ctx context.Context) syscall.Errno {
	if d.onActivity != nil {
		d.onActivity()
	}
	return fs.OK
}

type fuseFile struct {
	fs.Inode
	reader     *FileReader
	modTime    time.Time
	mode       uint32
	onActivity func()
}

var _ fs.NodeGetattrer = (*fuseFile)(nil)
var _ fs.NodeOpener = (*fuseFile)(nil)
var _ fs.NodeReader = (*fuseFile)(nil)
var _ fs.NodeAccesser = (*fuseFile)(nil)

func (f *fuseFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if f.onActivity != nil {
		f.onActivity()
	}
	m := (f.mode & 0777) | syscall.S_IFREG
	m &= ^uint32(0222) // read-only: clear write bits
	if m&0777 == 0 {
		m |= 0444
	}
	out.Mode = m
	out.Size = uint64(f.reader.Size())
	out.Mtime = uint64(f.modTime.Unix())
	out.Atime = out.Mtime
	out.Ctime = out.Mtime
	return fs.OK
}

func (f *fuseFile) Access(ctx context.Context, mask uint32) syscall.Errno {
	if mask&2 != 0 {
		return syscall.EROFS
	}
	return fs.OK
}

func (f *fuseFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if f.onActivity != nil {
		f.onActivity()
	}
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_APPEND|syscall.O_TRUNC) != 0 {
		return nil, 0, syscall.EROFS
	}
	return nil, 0, fs.OK
}

func (f *fuseFile) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if f.onActivity != nil {
		f.onActivity()
	}
	n, err := f.reader.ReadAt(dest, off)
	if err != nil && err != io.EOF {
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dest[:n]), fs.OK
}

// maxLinkTarget is Linux's limit for a link target (PATH_MAX less the NUL).
const maxLinkTarget = 4095

// fuseLink shows a symbolic link with its recorded target. Vault only hands
// the target out as text: resolving it is up to whoever reads the mount.
type fuseLink struct {
	fs.Inode
	target     string
	modTime    time.Time
	onActivity func()
}

var _ fs.NodeGetattrer = (*fuseLink)(nil)
var _ fs.NodeReadlinker = (*fuseLink)(nil)
var _ fs.NodeAccesser = (*fuseLink)(nil)

func (l *fuseLink) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if l.onActivity != nil {
		l.onActivity()
	}
	out.Mode = 0777 | syscall.S_IFLNK
	out.Size = uint64(len(l.target))
	out.Mtime = uint64(l.modTime.Unix())
	out.Atime = out.Mtime
	out.Ctime = out.Mtime
	return fs.OK
}

func (l *fuseLink) Access(ctx context.Context, mask uint32) syscall.Errno {
	if mask&2 != 0 {
		return syscall.EROFS
	}
	return fs.OK
}

// Readlink fails for a target that no filesystem can hold. Only a damaged or
// tampered backup has one, and the kernel could show a different target.
func (l *fuseLink) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	if l.onActivity != nil {
		l.onActivity()
	}
	if l.target == "" || len(l.target) > maxLinkTarget || strings.ContainsRune(l.target, 0) {
		return nil, syscall.EIO
	}
	return []byte(l.target), fs.OK
}

func getOrCreateDir(ctx context.Context, parent *fs.Inode, dirName string, modTime time.Time, onActivity func()) *fs.Inode {
	if ch := parent.GetChild(dirName); ch != nil {
		return ch
	}
	dirNode := &fuseDir{modTime: modTime, onActivity: onActivity}
	ch := parent.NewPersistentInode(ctx, dirNode, fs.StableAttr{Mode: syscall.S_IFDIR})
	parent.AddChild(dirName, ch, true)
	return ch
}

func addDirToTree(ctx context.Context, parent *fs.Inode, relPath string, modTime time.Time, onActivity func()) *fs.Inode {
	cleaned, err := safepath.NormalizeRelative(relPath, false)
	if err != nil || cleaned == "" || cleaned == "." {
		return parent
	}
	parts := strings.Split(cleaned, "/")
	curr := parent
	for _, part := range parts {
		curr = getOrCreateDir(ctx, curr, part, modTime, onActivity)
	}
	return curr
}

func addFileToTree(ctx context.Context, parent *fs.Inode, relPath string, reader *FileReader, modTime time.Time, mode uint32, onActivity func()) {
	cleaned, err := safepath.NormalizeRelative(relPath, false)
	if err != nil || cleaned == "" || cleaned == "." {
		return
	}
	parts := strings.Split(cleaned, "/")
	curr := parent
	for i := 0; i < len(parts)-1; i++ {
		curr = getOrCreateDir(ctx, curr, parts[i], modTime, onActivity)
	}
	fileName := parts[len(parts)-1]
	fileNode := &fuseFile{
		reader:     reader,
		modTime:    modTime,
		mode:       mode,
		onActivity: onActivity,
	}
	ch := curr.NewPersistentInode(ctx, fileNode, fs.StableAttr{Mode: syscall.S_IFREG})
	curr.AddChild(fileName, ch, true)
}

// pendingLink is a manifest link that waits until all files and directories
// of its item are in the tree.
type pendingLink struct {
	root *fs.Inode // the item or volume the path is relative to
	path string    // accepted by ValidateLinks
	link dedup.ManifestLink
}

// addLinkToTree adds a link unless something is already at its path. In a
// container that is another volume or file mounted over the link, and the
// container sees the mount.
func addLinkToTree(ctx context.Context, l pendingLink, onActivity func()) {
	modTime := parseModTime(l.link.ModTime)
	parts := strings.Split(l.path, "/")
	curr := l.root
	for _, part := range parts[:len(parts)-1] {
		if curr = getOrCreateDir(ctx, curr, part, modTime, onActivity); !curr.IsDir() {
			return
		}
	}
	node := &fuseLink{target: l.link.Target, modTime: modTime, onActivity: onActivity}
	ch := curr.NewPersistentInode(ctx, node, fs.StableAttr{Mode: syscall.S_IFLNK})
	curr.AddChild(parts[len(parts)-1], ch, false)
}

// parseModTime reads a manifest time, or returns now when it has none.
func parseModTime(recorded string) time.Time {
	if t, err := time.Parse(time.RFC3339, recorded); err == nil && !t.IsZero() {
		return t
	}
	return time.Now()
}

// populateManifestTree maps a manifest and its sub-manifests under rootDir.
// Links come last, so nothing is ever placed below one.
func populateManifestTree(ctx context.Context, repo *dedup.Repo, cache *ChunkCache, rootDir *fs.Inode, m dedup.Manifest, onActivity func()) error {
	links, err := populateManifestFiles(ctx, repo, cache, rootDir, m, onActivity)
	if err != nil {
		return err
	}
	for _, l := range links {
		addLinkToTree(ctx, l, onActivity)
	}
	return nil
}

// populateManifestFiles adds the files and directories of a manifest and its
// sub-manifests, and returns their links.
func populateManifestFiles(ctx context.Context, repo *dedup.Repo, cache *ChunkCache, rootDir *fs.Inode, m dedup.Manifest, onActivity func()) ([]pendingLink, error) {
	if err := m.ValidateLinks(); err != nil {
		return nil, fmt.Errorf("mount: %w", err)
	}
	links := make([]pendingLink, 0, len(m.Links))
	for p, link := range m.Links {
		links = append(links, pendingLink{root: rootDir, path: p, link: link})
	}
	for key, entry := range m.Files {
		modTime := parseModTime(entry.ModTime)

		// Check for container volume mount points: __vol__<dest>
		if after, ok := strings.CutPrefix(key, "__vol__"); ok {
			dest := after
			dest = strings.TrimPrefix(dest, "/")
			volDir := addDirToTree(ctx, rootDir, dest, modTime, onActivity)
			if len(entry.Chunks) > 0 {
				subM, err := repo.GetManifest(entry.Chunks[0])
				if err != nil {
					return nil, fmt.Errorf("mount: get sub-manifest for %s: %w", dest, err)
				}
				subLinks, err := populateManifestFiles(ctx, repo, cache, volDir, subM, onActivity)
				if err != nil {
					return nil, fmt.Errorf("volume %s: %w", dest, err)
				}
				links = append(links, subLinks...)
			}
			continue
		}

		// Check for container single-file bind mounts: __volfile__<dest>
		if after, ok := strings.CutPrefix(key, "__volfile__"); ok {
			dest := after
			dest = strings.TrimPrefix(dest, "/")
			reader, err := NewFileReader(repo, entry, cache)
			if err != nil {
				return nil, err
			}
			addFileToTree(ctx, rootDir, dest, reader, modTime, entry.Mode, onActivity)
			continue
		}

		// Ordinary directory or file
		if entry.IsDir {
			addDirToTree(ctx, rootDir, key, modTime, onActivity)
		} else {
			reader, err := NewFileReader(repo, entry, cache)
			if err != nil {
				return nil, err
			}
			addFileToTree(ctx, rootDir, key, reader, modTime, entry.Mode, onActivity)
		}
	}
	return links, nil
}

// fuseServer is the subset of *fuse.Server this package drives. It exists only
// so tests can stand in for a kernel FUSE mount.
type fuseServer interface {
	Unmount() error
	WaitMount() error
	Done() <-chan struct{}
}

type ownedFuseServer struct {
	*fuse.Server
	done <-chan struct{}
}

func (s *ownedFuseServer) Done() <-chan struct{} { return s.done }

var _ fuseServer = (*ownedFuseServer)(nil)

// fuseMount, runFusermount and sysUnmount are the package's only contact with
// the kernel and external binaries. Production always uses the real
// implementations below; they are variables solely so tests can substitute
// fakes and never mount, unmount or exec anything.
var (
	fuseMount = func(dir string, root fs.InodeEmbedder, opts *fs.Options) (fuseServer, error) {
		// Keep the server handle if WaitMount later fails. fs.Mount
		// discards it before the caller can detach or join the serve loop.
		server, err := fuse.NewServer(fs.NewNodeFS(root, opts), dir, &opts.MountOptions)
		if err != nil {
			return nil, err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			server.Serve()
		}()
		return &ownedFuseServer{Server: server, done: done}, nil
	}
	runFusermount = func(bin, path string) error {
		return exec.Command(bin, "-u", path).Run()
	}
	sysUnmount = syscall.Unmount
)

type linuxMountHandle struct {
	server    fuseServer
	mountPath string
	done      <-chan struct{}

	unmountMu sync.Mutex
	unmounted bool
}

func (h *linuxMountHandle) MountPath() string {
	return h.mountPath
}

func (h *linuxMountHandle) Unmount() error {
	h.unmountMu.Lock()
	defer h.unmountMu.Unlock()
	if h.unmounted {
		return nil
	}
	if h.server != nil {
		if err := h.server.Unmount(); err != nil {
			// Best effort fallback via fusermount.
			if runFusermount("fusermount3", h.mountPath) != nil &&
				runFusermount("fusermount", h.mountPath) != nil {
				return err
			}
		}
	}
	h.wait()
	h.unmounted = true
	return nil
}

func (h *linuxMountHandle) wait() { <-h.done }

// finishUnmount retries a busy detach during daemon shutdown. If the
// server stops on its own, the caller can close the adapter and retain
// the failed session record for cleanup at the next startup.
func (h *linuxMountHandle) finishUnmount(err error) error {
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		select {
		case <-h.done:
			return err
		case <-retry.C:
			err = h.Unmount()
			if err == nil {
				return nil
			}
		}
	}
}

func buildTree(ctx context.Context, repo *dedup.Repo, cache *ChunkCache, rootInode *fs.Inode, manifests map[string]dedup.Manifest, onActivity func()) error {
	if len(manifests) == 1 {
		for key, m := range manifests {
			if key == "" || key == "." {
				if err := populateManifestTree(ctx, repo, cache, rootInode, m, onActivity); err != nil {
					return err
				}
				break
			}
			// Single named item (e.g. container name)
			itemDir := getOrCreateDir(ctx, rootInode, key, time.Now(), onActivity)
			if err := populateManifestTree(ctx, repo, cache, itemDir, m, onActivity); err != nil {
				return err
			}
		}
	} else {
		// Multi-item backup (multiple containers / folders)
		for itemName, m := range manifests {
			itemDir := getOrCreateDir(ctx, rootInode, itemName, time.Now(), onActivity)
			if err := populateManifestTree(ctx, repo, cache, itemDir, m, onActivity); err != nil {
				return err
			}
		}
	}
	return nil
}

// MountManifests constructs a FUSE read-only tree and mounts it at mountPath.
func MountManifests(ctx context.Context, repo *dedup.Repo, manifests map[string]dedup.Manifest, mountPath string, onActivity func()) (MountHandle, error) {
	if err := os.MkdirAll(mountPath, 0755); err != nil {
		return nil, fmt.Errorf("mount: create mountpoint %s: %w", mountPath, err)
	}

	rootNode := &fuseRoot{onActivity: onActivity}
	cache := NewChunkCache(DefaultCacheSizeBytes)

	type buildState struct {
		once sync.Once
		err  error
		done chan struct{}
	}
	state := &buildState{done: make(chan struct{})}

	mountOpts := fuse.MountOptions{
		FsName:     "vault-backup",
		Name:       "vault",
		Options:    []string{"ro", "default_permissions"},
		AllowOther: true,
	}

	fsOpts := &fs.Options{
		MountOptions: mountOpts,
		OnAdd: func(ctx context.Context) {
			state.once.Do(func() {
				state.err = buildTree(ctx, repo, cache, &rootNode.Inode, manifests, onActivity)
				close(state.done)
			})
		},
	}

	server, err := fuseMount(mountPath, rootNode, fsOpts)
	if err != nil {
		// If AllowOther fails (e.g. non-root without user_allow_other in /etc/fuse.conf), retry without AllowOther
		mountOpts.AllowOther = false
		fsOpts.MountOptions = mountOpts
		server, err = fuseMount(mountPath, rootNode, fsOpts)
		if err != nil {
			return nil, fmt.Errorf("mount: fs.Mount on %s failed: %w", mountPath, err)
		}
	}

	handle := &linuxMountHandle{
		server:    server,
		mountPath: mountPath,
		done:      server.Done(),
	}

	cleanup := func() {
		if err := handle.Unmount(); err != nil {
			_ = handle.finishUnmount(err)
		}
	}

	if err := server.WaitMount(); err != nil {
		cleanup()
		return nil, fmt.Errorf("mount: server.WaitMount on %s: %w", mountPath, err)
	}

	select {
	case <-state.done:
	case <-ctx.Done():
		cleanup()
		return nil, fmt.Errorf("mount: context cancelled while building tree: %w", ctx.Err())
	}

	if state.err != nil {
		cleanup()
		return nil, fmt.Errorf("mount: build tree: %w", state.err)
	}

	return handle, nil
}

func unmountPlatform(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	if uerr := runFusermount("fusermount3", path); uerr == nil {
		return nil
	}
	if uerr := runFusermount("fusermount", path); uerr == nil {
		return nil
	}
	err := sysUnmount(path, 0)
	if err == nil || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	return err
}
