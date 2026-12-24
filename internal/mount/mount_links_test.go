//go:build linux

package mount

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tinkerologie/vault/internal/dedup"
)

// mountedTree answers requests as the kernel would send them to the mount.
type mountedTree struct {
	t        *testing.T
	raw      fuse.RawFileSystem
	root     *fs.Inode
	activity *atomic.Int32
}

func mountTree(t *testing.T, repo *dedup.Repo, manifests map[string]dedup.Manifest) mountedTree {
	t.Helper()
	tree := mountedTree{t: t, activity: &atomic.Int32{}}
	server := newFakeFuseServer()
	old := fuseMount
	fuseMount = func(_ string, root fs.InodeEmbedder, opts *fs.Options) (fuseServer, error) {
		tree.raw, tree.root = fs.NewNodeFS(root, opts), root.EmbeddedInode()
		return server, nil
	}
	t.Cleanup(func() { fuseMount = old })
	h, err := MountManifests(context.Background(), repo, manifests, filepath.Join(t.TempDir(), "mnt"), func() { tree.activity.Add(1) })
	if err != nil {
		t.Fatalf("MountManifests: %v", err)
	}
	t.Cleanup(func() { _ = h.Unmount() })
	return tree
}

// lookup walks path without following links, one component at a time.
func (m mountedTree) lookup(path string) (fuse.EntryOut, fuse.Status) {
	out := fuse.EntryOut{NodeId: fuse.FUSE_ROOT_ID}
	for part := range strings.SplitSeq(path, "/") {
		in := fuse.InHeader{NodeId: out.NodeId}
		out = fuse.EntryOut{}
		if status := m.raw.Lookup(nil, &in, part, &out); !status.Ok() {
			return out, status
		}
	}
	return out, fuse.OK
}

func (m mountedTree) requireLink(path, target string) {
	m.t.Helper()
	entry, status := m.lookup(path)
	if !status.Ok() {
		m.t.Errorf("%s: %v, want a link to %q", path, status, target)
		return
	}
	if entry.Mode&syscall.S_IFMT != syscall.S_IFLNK || entry.Size != uint64(len(target)) {
		m.t.Errorf("%s: mode %o, size %d, want a link of %d bytes", path, entry.Mode, entry.Size, len(target))
		return
	}
	before := m.activity.Load()
	got, status := m.raw.Readlink(nil, &fuse.InHeader{NodeId: entry.NodeId})
	if m.activity.Load() == before {
		m.t.Errorf("%s: reading the link did not keep the mount active", path)
	}
	if !status.Ok() || string(got) != target {
		m.t.Errorf("%s -> %q (%v), want %q", path, got, status, target)
	}
}

func (m mountedTree) requireType(path string, want uint32) {
	m.t.Helper()
	entry, status := m.lookup(path)
	if !status.Ok() || entry.Mode&syscall.S_IFMT != want {
		m.t.Errorf("%s: mode %o (%v), want type %o", path, entry.Mode, status, want)
	}
}

func putSubManifest(t *testing.T, repo *dedup.Repo, m dedup.Manifest) dedup.ManifestEntry {
	t.Helper()
	id, err := repo.PutManifest("volume", m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	return dedup.ManifestEntry{IsDir: true, Chunks: []dedup.ID{id}}
}

func linkTo(target string) dedup.ManifestLink {
	return dedup.ManifestLink{Target: target, ModTime: "2024-01-02T03:04:05Z"}
}

func TestMountShowsLinks(t *testing.T) {
	repo, cleanup := newTestDedupRepo(t)
	defer cleanup()

	// A directory on this host that an absolute link points to. Vault must
	// show the link and nothing of what is behind it.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"file-link":     "data/real.txt",
		"data/dir-link": "../data",
		"abs-link":      outside,
		"dangling":      "not/there",
		"escaping":      "../../../../etc/passwd",
		"raw-bytes":     "x\xe9",
		" spaced ":      " x ",
		"only/link":     "a",
	}
	withLinks := func() dedup.Manifest {
		m := dedup.Manifest{
			Files: map[string]dedup.ManifestEntry{"data": {IsDir: true}, "data/real.txt": putFile(t, repo, "real")},
			Links: map[string]dedup.ManifestLink{},
		}
		for p, target := range links {
			m.Links[p] = linkTo(target)
		}
		return m
	}

	t.Run("folder", func(t *testing.T) {
		tree := mountTree(t, repo, map[string]dedup.Manifest{"": withLinks()})
		for p, target := range links {
			tree.requireLink(p, target)
		}
		tree.requireType("data/real.txt", syscall.S_IFREG)
		if _, status := tree.lookup("abs-link/secret"); status.Ok() {
			t.Error("Vault followed an absolute link to a directory on this host")
		}
		entry, _ := tree.lookup("file-link")
		if entry.Mtime != 1_704_164_645 {
			t.Errorf("link mtime = %d, want the recorded time", entry.Mtime)
		}
	})

	t.Run("container volume", func(t *testing.T) {
		tree := mountTree(t, repo, map[string]dedup.Manifest{"web": {Files: map[string]dedup.ManifestEntry{
			"__vol__/config": putSubManifest(t, repo, withLinks()),
		}}})
		for p, target := range links {
			tree.requireLink("web/config/"+p, target)
		}
	})

	t.Run("read-only", func(t *testing.T) {
		tree := mountTree(t, repo, map[string]dedup.Manifest{"": withLinks()})
		link := tree.root.GetChild("file-link")
		if link == nil {
			t.Fatal("file-link is not in the tree")
		}
		access := link.Operations().(fs.NodeAccesser)
		if errno := access.Access(context.Background(), 2); errno != syscall.EROFS {
			t.Errorf("write access to a link = %v, want EROFS", errno)
		}
		if errno := access.Access(context.Background(), 4); errno != fs.OK {
			t.Errorf("read access to a link = %v", errno)
		}
		var out fuse.EntryOut
		if status := tree.raw.Symlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "x", "new", &out); status.Ok() {
			t.Error("a link was created in a read-only mount")
		}
	})
}

// A volume can have a link where another volume or a file is mounted. The
// container sees the mount, so the tree must show that, whatever the order.
func TestMountLinkNeverHidesAnotherMount(t *testing.T) {
	repo, cleanup := newTestDedupRepo(t)
	defer cleanup()
	outer := putSubManifest(t, repo, dedup.Manifest{Links: map[string]dedup.ManifestLink{
		"nested":      linkTo("/elsewhere"),
		"app.conf":    linkTo("/elsewhere/app.conf"),
		"app.conf2/x": linkTo("y"),
		"kept":        linkTo("nested"),
	}})
	inner := putSubManifest(t, repo, dedup.Manifest{Files: map[string]dedup.ManifestEntry{"f.txt": putFile(t, repo, "inner")}})
	manifest := dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"__vol__/data":               outer,
		"__vol__/data/nested":        inner,
		"__volfile__/data/app.conf":  putFile(t, repo, "conf"),
		"__volfile__/data/app.conf2": putFile(t, repo, "conf"),
	}}
	for range 20 { // map order differs between runs
		tree := mountTree(t, repo, map[string]dedup.Manifest{"": manifest})
		tree.requireType("data/nested", syscall.S_IFDIR)
		tree.requireType("data/nested/f.txt", syscall.S_IFREG)
		tree.requireType("data/app.conf", syscall.S_IFREG)
		tree.requireType("data/app.conf2", syscall.S_IFREG)
		tree.requireLink("data/kept", "nested")
	}
}

// No filesystem can hold these targets, so only a damaged or tampered backup
// has them. The link is there, and reading it is an error.
func TestMountRefusesUnusableLinkTargets(t *testing.T) {
	repo, cleanup := newTestDedupRepo(t)
	defer cleanup()
	for name, target := range map[string]string{"empty": "", "nul": "a\x00b", "long": strings.Repeat("a", 4096)} {
		t.Run(name, func(t *testing.T) {
			tree := mountTree(t, repo, map[string]dedup.Manifest{"": {Links: map[string]dedup.ManifestLink{"l": linkTo(target)}}})
			tree.requireType("l", syscall.S_IFLNK)
			entry, status := tree.lookup("l")
			if !status.Ok() {
				t.Fatalf("lookup: %v", status)
			}
			if _, status := tree.raw.Readlink(nil, &fuse.InHeader{NodeId: entry.NodeId}); status != fuse.EIO {
				t.Errorf("Readlink = %v, want EIO", status)
			}
		})
	}
}

func TestMountRefusesHostileLinkRecords(t *testing.T) {
	repo, cleanup := newTestDedupRepo(t)
	defer cleanup()
	file := putFile(t, repo, "x")
	for name, m := range map[string]dedup.Manifest{
		"escapes":    {Links: map[string]dedup.ManifestLink{"../up": linkTo("x")}},
		"also file":  {Files: map[string]dedup.ManifestEntry{"a": file}, Links: map[string]dedup.ManifestLink{"a": linkTo("x")}},
		"below link": {Files: map[string]dedup.ManifestEntry{"a/b": file}, Links: map[string]dedup.ManifestLink{"a": linkTo("x")}},
	} {
		for _, place := range []string{"folder", "volume"} {
			t.Run(name+" in "+place, func(t *testing.T) {
				manifest := m
				if place == "volume" {
					manifest = dedup.Manifest{Files: map[string]dedup.ManifestEntry{"__vol__/data": putSubManifest(t, repo, m)}}
				}
				srv := newFakeFuseServer()
				withFakeMounter(t, &fakeMounter{server: srv, build: true})
				_, err := MountManifests(context.Background(), repo, map[string]dedup.Manifest{"": manifest}, filepath.Join(t.TempDir(), "mnt"), nil)
				if !errors.Is(err, dedup.ErrInvalidLinks) || srv.unmounts.Load() != 1 {
					t.Fatalf("err = %v, unmounts = %d, want the mount refused and detached", err, srv.unmounts.Load())
				}
			})
		}
	}
}

// TestKernelMountShowsLinks mounts through the real kernel. It needs root and
// /dev/fuse, so it runs only on request:
//
//	VAULT_FUSE_MOUNT_TEST=1 go test ./internal/mount -run TestKernelMountShowsLinks
func TestKernelMountShowsLinks(t *testing.T) {
	if os.Getenv("VAULT_FUSE_MOUNT_TEST") == "" {
		t.Skip("set VAULT_FUSE_MOUNT_TEST=1 to mount through the kernel")
	}
	repo, cleanup := newTestDedupRepo(t)
	defer cleanup()
	dir := filepath.Join(t.TempDir(), "mnt")
	h, err := MountManifests(context.Background(), repo, map[string]dedup.Manifest{"": {
		Files: map[string]dedup.ManifestEntry{"data": {IsDir: true}, "data/real.txt": putFile(t, repo, "real")},
		Links: map[string]dedup.ManifestLink{
			"rel":      linkTo("data/real.txt"),
			"dir":      linkTo("data"),
			"abs":      linkTo("/nowhere/file"),
			"unusable": linkTo("a\x00b"),
		},
	}}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Unmount(); err != nil {
			t.Errorf("Unmount: %v", err)
		}
	})
	for name, want := range map[string]string{"rel": "data/real.txt", "dir": "data", "abs": "/nowhere/file"} {
		if got, err := os.Readlink(filepath.Join(dir, name)); err != nil || got != want {
			t.Errorf("readlink %s = %q, %v, want %q", name, got, err, want)
		}
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("lstat %s = %v, %v, want a link", name, info, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 5 {
		t.Errorf("ReadDir = %v, %v, want 5 entries", entries, err)
	}
	for _, e := range entries {
		if isLink := e.Type() == os.ModeSymlink; isLink != (e.Name() != "data") {
			t.Errorf("ReadDir: %s has type %v", e.Name(), e.Type())
		}
	}
	for _, p := range []string{"rel", "dir/real.txt"} {
		if body, err := os.ReadFile(filepath.Join(dir, p)); err != nil || string(body) != "real" {
			t.Errorf("reading through %s = %q, %v", p, body, err)
		}
	}
	if _, err := os.Readlink(filepath.Join(dir, "unusable")); !errors.Is(err, syscall.EIO) {
		t.Errorf("readlink of an unusable target = %v, want EIO", err)
	}
	for what, err := range map[string]error{
		"create a link":        os.Symlink("x", filepath.Join(dir, "new")),
		"remove a link":        os.Remove(filepath.Join(dir, "rel")),
		"change a link owner":  os.Lchown(filepath.Join(dir, "rel"), 1, 1),
		"write through a link": os.WriteFile(filepath.Join(dir, "rel"), []byte("x"), 0o600),
	} {
		if !errors.Is(err, syscall.EROFS) {
			t.Errorf("%s = %v, want EROFS", what, err)
		}
	}
}
