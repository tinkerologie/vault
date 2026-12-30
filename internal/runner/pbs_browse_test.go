package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

func (f *pbsFixture) list(rp db.RestorePoint, item string) (contents.Listing, error) {
	return f.r.ItemContents(f.t.Context(), f.dest, []db.RestorePoint{rp}, contents.Query{Name: item, Type: "folder", FromArchives: true})
}

// countChunks counts the chunks that a fake server sends. It returns nil for a
// real server, which cannot tell.
func countChunks(srv *pbstest.Server) func() int64 {
	if os.Getenv("VAULT_PBS_TEST_ADDR") != "" {
		return nil
	}
	var n atomic.Int64
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/chunk" {
			n.Add(1)
		}
		return false
	})
	return func() int64 { return n.Swap(0) }
}

// The picker lists an item from its metadata, and a partial restore downloads
// only the files that were picked (#1120).
func TestPBSBrowseAndPartialRestore(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) { pbsBrowseAndPartialRestore(t, encrypted) })
	}
}

func pbsBrowseAndPartialRestore(t *testing.T, encrypted bool) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	if encrypted {
		file, _ := pbstest.Keyfile(t, "pbkdf2", "pass")
		f.setKeyfile(file, "pass")
		f.encryptJob()
	}
	big := make([]byte, 24<<20)
	_, _ = rand.NewChaCha8([32]byte{7}).Read(big)
	f.write("docs/huge.bin", string(big))
	f.write("docs/a/b/deep.txt", "deep")
	f.write("docs/a/b/other.txt", "other")
	f.write("docs/a/sibling.txt", "sibling")
	if err := os.Symlink("b/deep.txt", f.source("docs/a/link")); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]fs.FileMode{"docs/a/b/deep.txt": 0o640, "docs/a/b": 0o711, "docs/a": 0o750} {
		if err := os.Chmod(f.source(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		for _, name := range []string{"docs/a", "docs/a/b/deep.txt"} {
			if err := os.Chown(f.source(name), 1234, 2345); err != nil {
				t.Fatal(err)
			}
		}
	}
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	rp := f.points()[0]
	chunks := countChunks(f.srv)

	listing, err := f.list(rp, "docs")
	if err != nil || len(listing.Gaps) != 0 {
		t.Fatalf("listing: %v, gaps %v", err, listing.Gaps)
	}
	var got []string
	for _, e := range listing.Files {
		if e.ModTime == "" {
			t.Errorf("%s has no time", e.Path)
		}
		got = append(got, fmt.Sprintf("%s %d %s dir=%t link=%t", strings.TrimSuffix(e.Path, "/"), e.Size, e.Mode, e.IsDir, e.IsSymlink))
	}
	for _, want := range []string{
		"a 0 0750 dir=true link=false", "a/b 0 0711 dir=true link=false", "a/b/deep.txt 4 0640 dir=false link=false",
		"a/link 0 0777 dir=false link=true", "huge.bin 25165824 0644 dir=false link=false",
	} {
		if text := strings.Join(got, "\n"); !strings.Contains(strings.ReplaceAll(text, "a/link 0 0755", "a/link 0 0777"), want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if chunks != nil {
		if n := chunks(); n != 1 {
			t.Errorf("browsing downloaded %d chunks, want the one with the metadata", n)
		}
	}

	restore := func(paths ...string) string {
		t.Helper()
		dest := filepath.Join(t.TempDir(), "restored")
		if err := f.r.restoreItemWithReporter(t.Context(), rp, "docs", "folder", dest, "", paths, false, restoreProgressReporter{}); err != nil {
			t.Fatalf("restoring %v: %v", paths, err)
		}
		return dest
	}
	same := func(dest string, names ...string) {
		t.Helper()
		for _, name := range names {
			if got, want := tree(t, filepath.Join(dest, name)), tree(t, f.source("docs/"+name)); got != want {
				t.Errorf("%s restored as\n%swant\n%s", name, got, want)
			}
		}
	}
	dest := restore("a/b/deep.txt")
	if raw, err := os.ReadFile(filepath.Join(dest, "a/b/deep.txt")); err != nil || string(raw) != "deep" {
		t.Errorf("restored %q, %v", raw, err)
	}
	for _, name := range []string{"a", "a/b", "a/b/deep.txt"} {
		want, _ := os.Lstat(f.source("docs/" + name))
		if info, err := os.Lstat(filepath.Join(dest, name)); err != nil || info.Mode() != want.Mode() || linkTestOwner(info) != linkTestOwner(want) {
			t.Errorf("%s restored as %v, %v; want %v", name, info, err, want)
		}
	}
	for _, name := range []string{"huge.bin", "first.txt", "a/sibling.txt", "a/b/other.txt"} {
		if _, err := os.Lstat(filepath.Join(dest, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was restored too: %v", name, err)
		}
	}
	if chunks != nil {
		// Two passes over the metadata, and the chunks with the file and with
		// folder_meta.json. The whole archive has more than six of 4 MiB.
		if n := chunks(); n < 3 || n > 4 {
			t.Errorf("one small file took %d chunks", n)
		}
	}
	same(restore("a"), "a")
	same(restore(), "a", "huge.bin", "first.txt")

	if err := f.r.restoreItemWithReporter(t.Context(), rp, "docs", "folder", filepath.Join(t.TempDir(), "r"), "", []string{"not/there"}, false, restoreProgressReporter{}); err == nil || !strings.Contains(err.Error(), "not/there") {
		t.Errorf("restoring a file that is not there: %v", err)
	}
}

func TestPBSBrowseProblems(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs", "more")
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v", run)
	}
	rp := f.points()[0]
	fails := func(what string, rp db.RestorePoint, item string, gone bool, want string) {
		t.Helper()
		_, err := f.list(rp, item)
		problem, ok := errors.AsType[*ContentsError](err)
		if !ok || problem.Gone != gone || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q (gone %t)", what, err, want, gone)
		}
	}
	fails("an item that is not there", rp, "other", true, "does not hold")
	lost := rp
	lost.Metadata = strings.ReplaceAll(rp.Metadata, "folder-more", "folder-gone")
	fails("an archive that is not there", lost, "more", true, "folder-gone")
	broken := rp
	broken.Metadata = `{}`
	fails("no record", broken, "docs", false, "does not name a snapshot")

	f.srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/chunk" {
			return false
		}
		http.Error(w, "disk error", http.StatusBadRequest)
		return true
	})
	fails("a chunk that cannot be read", rp, "docs", false, "reading the archive")
	f.srv.SetHook(nil)

	list, _ := f.group()
	if err := f.client.Forget(t.Context(), list[0].Ref); err != nil {
		t.Fatal(err)
	}
	fails("a pruned snapshot", rp, "docs", true, "no longer exists on Proxmox Backup Server")
}

// Files behind a link must not reach the folder that the link names, whether the
// whole item is restored or one file.
func TestPBSRestoreStaysInTheTarget(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.run()
	rp := f.points()[0]
	list, _ := f.group()
	ref := list[0].Ref
	if err := f.client.Forget(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	b, err := f.client.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.AddArchive(t.Context(), "folder-docs", func(_ context.Context, w *pbs.TreeWriter) error {
		for _, e := range []pbs.Entry{
			{Path: ".", Mode: fs.ModeDir | 0o755}, {Path: "data", Mode: fs.ModeDir | 0o755},
			{Path: "data/x", Mode: fs.ModeSymlink | 0o777, LinkTarget: outside},
			{Path: "data/x", Mode: fs.ModeDir | 0o755}, {Path: "data/x/evil", Mode: 0o644},
		} {
			if err := w.Add(e, strings.NewReader("")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{nil, {"x/evil"}, {"x"}, {"../evil"}} {
		dest := filepath.Join(t.TempDir(), "restored")
		err := f.r.restoreItemWithReporter(t.Context(), rp, "docs", "folder", dest, "", paths, false, restoreProgressReporter{})
		if left, _ := os.ReadDir(outside); len(left) != 0 {
			t.Fatalf("restoring %v wrote outside of the target (%v): %v", paths, err, left)
		}
		if refused := err != nil; len(paths) == 1 && paths[0] == "../evil" && !refused {
			t.Error("a selection outside of the item was accepted")
		}
	}
}

// A listing keeps a limit on memory, and shows a container by its volumes.
func TestListArchive(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t))
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "list"}, Time: 1_700_000_000}
	b, err := f.client.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	const volumes = `[{"destination":"/config","source":"/src","backed_up":true,"archive":"volume_0.tar"}]`
	add := func(name string, entries ...pbs.Entry) {
		t.Helper()
		if _, err := b.AddArchive(t.Context(), name, func(_ context.Context, w *pbs.TreeWriter) error {
			for _, e := range append([]pbs.Entry{{Path: ".", Mode: fs.ModeDir | 0o755}}, entries...) {
				text := ""
				if e.Path == "volumes.json" {
					text = volumes
					e.Size = int64(len(text))
				}
				if err := w.Add(e, strings.NewReader(text)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	dir := func(name string) pbs.Entry { return pbs.Entry{Path: name, Mode: fs.ModeDir | 0o755} }
	add("box", pbs.Entry{Path: "config.json", Mode: 0o600}, dir("volume_0"), pbs.Entry{Path: "volume_0/app.db", Mode: 0o600}, pbs.Entry{Path: "volumes.json", Mode: 0o600})
	add("odd", dir("data"), pbs.Entry{Path: "data/a", Mode: 0o600, Linked: true}, pbs.Entry{Path: "data/b", HardLink: true, LinkTarget: "data/a"})
	if err := b.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	snap, err := f.client.OpenSnapshot(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	open := func(name string) *pbs.Archive {
		a, err := snap.OpenArchive(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	item, err := listArchive(t.Context(), open("box"), true, pbsListingLimit)
	if err != nil {
		t.Fatal(err)
	}
	l, err := (&contents.Reader{}).List(t.Context(), contents.Query{Name: "box", Type: "container", FromArchives: true, Chain: []contents.Step{{Item: item}}})
	if err != nil || len(l.Files) != 1 || l.Files[0].Path != "/config/app.db" || len(l.Gaps) != 0 {
		t.Errorf("container = %+v, %v", l, err)
	}
	if _, err := listArchive(t.Context(), open("box"), true, 700); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("over the limit: %v", err)
	}
	if _, err := listArchive(t.Context(), open("odd"), false, pbsListingLimit); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Errorf("hard link: %v", err)
	}
}

// Staging takes exactly what was approved, also when the snapshot changes after
// the last check (#1120).
func TestPBSStagingComparesTheReviewedContent(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.run()
	rp := f.points()[0]
	status, objects := pbsEvidence(t.Context(), f.dest, rp, ItemSelection{ItemName: "docs", ItemType: "folder"})
	if status != Confirmed || len(objects) != 2 {
		t.Fatalf("evidence = %s %+v", status, objects)
	}
	stage := func() error {
		return f.r.stagePBSItem(t.Context(), f.dest, rp, "docs", t.TempDir(), 0, 40, restoreProgressReporter{ItemType: "folder"}, objects)
	}
	if err := stage(); err != nil {
		t.Error(err)
	}
	objects[1].Path += "0"
	if err := stage(); !errors.Is(err, ErrReviewedRestoreChanged) {
		t.Errorf("other content: %v", err)
	}

	for what, tc := range map[string]struct {
		metadata string
		item     ItemSelection
		want     Status
	}{
		"no record":    {`{}`, ItemSelection{ItemName: "docs", ItemType: "folder"}, Broken},
		"other item":   {rp.Metadata, ItemSelection{ItemName: "other", ItemType: "folder"}, Missing},
		"other type":   {rp.Metadata, ItemSelection{ItemName: "docs", ItemType: "vm"}, Missing},
		"lost archive": {strings.ReplaceAll(rp.Metadata, "folder-docs", "folder-gone"), ItemSelection{ItemName: "docs", ItemType: "folder"}, Missing},
		"container":    {rp.Metadata, ItemSelection{ItemName: "docs", ItemType: "container"}, Unknown},
	} {
		point := rp
		point.Metadata = tc.metadata
		if got, objects := pbsEvidence(t.Context(), f.dest, point, tc.item); got != tc.want || objects != nil {
			t.Errorf("%s: %s %v, want %s", what, got, objects, tc.want)
		}
	}
	f.srv.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return true
	})
	if got, _ := pbsEvidence(t.Context(), f.dest, rp, ItemSelection{ItemName: "docs", ItemType: "folder"}); got != Unknown {
		t.Errorf("a server that refuses the login: %s", got)
	}
}
