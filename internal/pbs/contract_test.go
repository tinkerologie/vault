package pbs_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// The contract tests run against the fake server here, and against a real
// Proxmox Backup Server in live_test.go. That keeps the fake honest.
var contract = map[string]func(*testing.T, *target){
	"RoundTrip":          testRoundTrip,
	"UnchangedData":      testUnchangedData,
	"FailedArchive":      testFailedArchive,
	"CancelledArchive":   testCancelledArchive,
	"CloseWithoutCommit": testCloseWithoutCommit,
	"NothingToCommit":    testNothingToCommit,
	"Snapshots":          testSnapshots,
	"MissingThings":      testMissingThings,
	"running snapshot":   testRunningSnapshot,
	"LoginErrors":        testLoginErrors,
	"Fingerprint":        testFingerprint,
	"Encryption":         testEncryption,
	"PasswordLogin":      testPasswordLogin,
	"CertificateChecks":  testCertificateChecks,
}

// target is a server to test against.
type target struct {
	cfg pbs.Config
	// other is a token that may back up, but owns none of the groups.
	other pbs.Config
	// none is a token without any right.
	none pbs.Config
	// user logs in with a password. The token of cfg is one of its tokens.
	user pbs.Config
	// caCert is the PEM of an authority that signed the certificate.
	caCert string
}

func TestContract(t *testing.T) {
	for name, test := range contract {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, tgt := newFake(t)
			t.Cleanup(func() {
				if n := waitSessions(srv); n != 0 {
					t.Errorf("%d sessions are still open", n)
				}
			})
			test(t, tgt)
		})
	}
}

func newFake(t *testing.T) (*pbstest.Server, *target) {
	t.Helper()
	srv := pbstest.New(t)
	srv.AddToken("vault@pbs!other", "other-secret", pbstest.Backup)
	srv.AddToken("vault@pbs!none", "none-secret", pbstest.NoAccess)
	cfg := pbs.Config{
		Host: srv.Host, Port: srv.Port, Datastore: srv.Datastore,
		TokenID: srv.TokenID, TokenSecret: srv.TokenSecret, Fingerprint: srv.Fingerprint,
	}
	srv.AddUser("vault@pbs", "pass word/with%signs;", pbstest.PowerUser, false)
	tgt := &target{cfg: cfg, other: cfg, none: cfg, user: withPassword(cfg, "vault@pbs", "pass word/with%signs;"), caCert: srv.CACert}
	tgt.other.TokenID, tgt.other.TokenSecret = "vault@pbs!other", "other-secret"
	tgt.none.TokenID, tgt.none.TokenSecret = "vault@pbs!none", "none-secret"
	return srv, tgt
}

// withPassword returns cfg with another login.
func withPassword(cfg pbs.Config, user, password string) pbs.Config {
	cfg.TokenID, cfg.TokenSecret = "", ""
	cfg.Username, cfg.Password = user, password
	return cfg
}

// waitSessions gives the server a moment to see closed connections.
func waitSessions(srv *pbstest.Server) int {
	for range 200 {
		if srv.Sessions() == 0 {
			return 0
		}
		time.Sleep(10 * time.Millisecond)
	}
	return srv.Sessions()
}

func connect(t *testing.T, cfg pbs.Config) *pbs.Client {
	t.Helper()
	c, err := pbs.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

var lastTime atomic.Int64

// newRef returns a snapshot name that is later than all earlier ones.
func newRef(t *testing.T) pbs.Ref {
	id := strings.NewReplacer("/", "-", "#", "-").Replace(t.Name())
	now := time.Now().Unix() - 100_000
	for {
		last := lastTime.Load()
		if next := max(now, last+1); lastTime.CompareAndSwap(last, next) {
			return pbs.Ref{Group: pbs.Group{ID: id}, Time: next}
		}
	}
}

// begin starts a backup, and removes its snapshot after the test.
func begin(t *testing.T, c *pbs.Client, ref pbs.Ref) *pbs.Backup {
	t.Helper()
	b, err := c.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// PBS releases the lock of a closed reader session a moment later.
		for err := c.Forget(ctx, ref); err != nil && !errors.Is(err, pbs.ErrSnapshotMissing) && ctx.Err() == nil; err = c.Forget(ctx, ref) {
			time.Sleep(200 * time.Millisecond)
		}
	})
	return b
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("got error %v, want %v", err, want)
	}
}

// write creates a file with its folders.
func write(t *testing.T, name string, data []byte, mode fs.FileMode) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(name), 0o755))
	must(t, os.WriteFile(name, data, 0o600))
	must(t, os.Chmod(name, mode))
}

func random(seed byte, n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(b)
	return b
}

// makeTree creates a folder with every kind of item that Vault backs up.
func makeTree(t *testing.T, seed byte) string {
	t.Helper()
	dir := t.TempDir()
	at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
	write(t, at("empty"), nil, 0o644)
	write(t, at("notes ü.txt"), []byte("hello"), 0o640)
	write(t, at("big.bin"), random(seed, 11<<20), 0o600)
	write(t, at("a/b/c/deep"), random(seed+1, 70_000), 0o755)
	write(t, at("a-sibling"), []byte("sorted around a/"), 0o444)
	must(t, os.MkdirAll(at("emptydir"), 0o755))
	if runtime.GOOS != "windows" {
		must(t, os.Symlink("a/b/c/deep", at("link")))
		must(t, os.Symlink("/nowhere/at all", at("a/dangling")))
		must(t, os.Link(at("a/b/c/deep"), at("a/hard")))
		must(t, os.Link(at("a/b/c/deep"), at("zz-hard")))
		must(t, os.Chmod(at("empty"), 0o755|fs.ModeSetuid|fs.ModeSetgid))
		must(t, os.Chmod(at("emptydir"), 0o777|fs.ModeSticky))
		if os.Geteuid() == 0 {
			must(t, os.Lchown(at("notes ü.txt"), 99, 100))
			must(t, os.Lchown(at("link"), 1000, 1001))
			must(t, os.Lchown(at("a/b"), 65534, 12345))
			write(t, at("bad\xffname"), []byte("not UTF-8"), 0o600)
		}
	}
	old := time.Date(1999, 12, 31, 23, 59, 58, 123456789, time.UTC)
	must(t, os.Chtimes(at("notes ü.txt"), old, old))
	must(t, os.Chtimes(at("emptydir"), old, old.Add(-40*365*24*time.Hour))) // before 1970
	must(t, os.Chtimes(at("a/b"), old, old))
	must(t, os.Chmod(at("a/b"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(at("a/b"), 0o700) })
	return dir
}

// describe lists everything that a restore must bring back.
func describe(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	first := map[any]string{}
	must(t, filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		line := fmt.Sprintf("%q %v %d %s", rel, info.Mode(), info.ModTime().UnixNano(), owner(info))
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %x", sha256.Sum256(data))
			if id, links := fileID(info); links > 1 {
				if first[id] == "" {
					first[id] = rel
				}
				line += " same file as " + first[id]
			}
		case info.Mode().Type() == fs.ModeSymlink:
			to, err := os.Readlink(p)
			if err != nil {
				return err
			}
			line += " -> " + to
		}
		out = append(out, line)
		return nil
	}))
	return out
}

func sameTree(t *testing.T, got, want string) {
	t.Helper()
	g, w := describe(t, got), describe(t, want)
	for _, line := range w {
		if !slices.Contains(g, line) {
			t.Errorf("missing: %s", line)
		}
	}
	for _, line := range g {
		if !slices.Contains(w, line) {
			t.Errorf("unexpected: %s", line)
		}
	}
}

// extract restores one archive into a new folder.
func extract(t *testing.T, s *pbs.Snapshot, name string) string {
	t.Helper()
	a, err := s.OpenArchive(t.Context(), name)
	must(t, err)
	dir := filepath.Join(t.TempDir(), "restored")
	skipped, err := a.Extract(t.Context(), dir)
	must(t, err)
	if len(skipped) > 0 {
		t.Errorf("skipped %q", skipped)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "a", "b"), 0o700) })
	return dir
}

func open(t *testing.T, c *pbs.Client, ref pbs.Ref) *pbs.Snapshot {
	t.Helper()
	s, err := c.OpenSnapshot(t.Context(), ref)
	must(t, err)
	t.Cleanup(s.Close)
	return s
}

func testRoundTrip(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	one, two := makeTree(t, 1), makeTree(t, 50)
	ref := newRef(t)
	b := begin(t, c, ref)
	stats, err := b.AddArchive(t.Context(), "one", pbs.Dir(one))
	must(t, err)
	if stats.Size < 11<<20 || stats.Sent < 11<<20 {
		t.Errorf("stats of a new archive: %+v", stats)
	}
	must(t, b.AddBlob(t.Context(), "vault.json", []byte(`{"a":1}`)))
	_, err = b.AddArchive(t.Context(), "two", pbs.Dir(two))
	must(t, err)
	if _, err := b.AddArchive(t.Context(), "two", pbs.Dir(two)); err == nil {
		t.Error("an archive name was accepted twice")
	}
	must(t, b.Commit(t.Context()))
	if err := b.Commit(t.Context()); err == nil {
		t.Error("a second commit was accepted")
	}

	s := open(t, c, ref)
	if got := s.Archives(); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("archives %q", got)
	}
	sameTree(t, extract(t, s, "one"), one)
	sameTree(t, extract(t, s, "two"), two)
	blob, err := s.ReadBlob(t.Context(), "vault.json", 1<<20)
	must(t, err)
	if string(blob) != `{"a":1}` {
		t.Errorf("blob %q", blob)
	}
	_, err = s.ReadBlob(t.Context(), "nothing", 1<<20)
	wantErr(t, err, fs.ErrNotExist)
	_, err = s.OpenArchive(t.Context(), "nothing")
	wantErr(t, err, fs.ErrNotExist)
}

func testUnchangedData(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	trees := map[string]string{"one": makeTree(t, 2), "two": makeTree(t, 60), "three": makeTree(t, 120)}
	for round := range 2 {
		b := begin(t, c, newRef(t))
		for name, dir := range trees {
			stats, err := b.AddArchive(t.Context(), name, pbs.Dir(dir))
			must(t, err)
			if round == 1 && stats.Sent > 0 {
				t.Errorf("archive %s sent %d bytes of unchanged data", name, stats.Sent)
			}
		}
		must(t, b.Commit(t.Context()))
	}
}

var errSource = errors.New("the source failed")

// brokenTree sends some data and then fails.
func brokenTree(fail func() error) pbs.Tree {
	return func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		data := random(9, 20<<20)
		if err := w.Add(pbs.Entry{Path: "big", Mode: 0o644, Size: int64(len(data))}, bytes.NewReader(data)); err != nil {
			return err
		}
		return fail()
	}
}

func testFailedArchive(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	good := makeTree(t, 3)
	ref := newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "early", brokenTree(func() error { return errSource }))
	wantErr(t, err, errSource)
	_, err = b.AddArchive(t.Context(), "empty", func(context.Context, *pbs.TreeWriter) error { return errSource })
	wantErr(t, err, errSource)
	_, err = b.AddArchive(t.Context(), "good", pbs.Dir(good))
	must(t, err)
	must(t, b.Commit(t.Context()))
	s := open(t, c, ref)
	if got := s.Archives(); !slices.Equal(got, []string{"good"}) {
		t.Errorf("archives %q", got)
	}
	sameTree(t, extract(t, s, "good"), good)
}

func testCancelledArchive(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	good := makeTree(t, 4)
	ref := newRef(t)
	b := begin(t, c, ref)
	reason := errors.New("the user cancelled the item")
	ctx, cancel := context.WithCancelCause(t.Context())
	var cancelled time.Time
	_, err := b.AddArchive(ctx, "cancelled", brokenTree(func() error {
		cancelled = time.Now()
		cancel(reason)
		return nil
	}))
	wantErr(t, err, reason)
	if took := time.Since(cancelled); took > 10*time.Second {
		t.Errorf("the cancel took %v", took)
	}
	_, err = b.AddArchive(t.Context(), "good", pbs.Dir(good))
	must(t, err)
	must(t, b.Commit(t.Context()))
	s := open(t, c, ref)
	if got := s.Archives(); !slices.Equal(got, []string{"good"}) {
		t.Errorf("archives %q", got)
	}
	sameTree(t, extract(t, s, "good"), good)

	a, err := s.OpenArchive(t.Context(), "good")
	must(t, err)
	ctx, cancel = context.WithCancelCause(t.Context())
	cancel(reason)
	wantErr(t, a.Walk(ctx, func(pbs.Entry, io.Reader) error { return nil }), reason)
}

func testCloseWithoutCommit(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	ref := newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "one", pbs.Dir(makeTree(t, 5)))
	must(t, err)
	b.Close()
	b.Close()
	if _, err := b.AddArchive(t.Context(), "two", pbs.Dir(t.TempDir())); err == nil {
		t.Error("a closed session accepted an archive")
	}
	if err := b.Commit(t.Context()); err == nil {
		t.Error("a closed session was committed")
	}
	// PBS removes the files when it sees that the connection closed.
	deadline := time.Now().Add(10 * time.Second)
	for {
		list, err := c.ListSnapshots(t.Context(), ref.Group)
		must(t, err)
		if len(list) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the snapshot exists: %+v", list)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func testNothingToCommit(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	b := begin(t, c, newRef(t))
	must(t, b.AddBlob(t.Context(), "vault.json", []byte("{}")))
	wantErr(t, b.Commit(t.Context()), pbs.ErrNoArchive)
}

func small(ctx context.Context, w *pbs.TreeWriter) error {
	if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
		return err
	}
	return w.Add(pbs.Entry{Path: "f", Mode: 0o644, Size: 5}, strings.NewReader("hello"))
}

// commitSmall makes a snapshot with one tiny archive.
func commitSmall(t *testing.T, c *pbs.Client, ref pbs.Ref) {
	t.Helper()
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "data", small)
	must(t, err)
	must(t, b.Commit(t.Context()))
}

func testSnapshots(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	status, err := c.Status(t.Context())
	must(t, err)
	if status.Total == 0 || status.Avail == 0 {
		t.Errorf("status %+v", status)
	}
	must(t, c.CheckNamespace(t.Context(), ""))

	first, second := newRef(t), newRef(t)
	commitSmall(t, c, first)
	commitSmall(t, c, second)
	must(t, c.SetNotes(t.Context(), second, "job: nightly\nsecond line"))
	list, err := c.ListSnapshots(t.Context(), first.Group)
	must(t, err)
	if len(list) != 2 {
		t.Fatalf("snapshots %+v", list)
	}
	slices.SortFunc(list, func(a, b pbs.SnapshotInfo) int { return cmp.Compare(a.Ref.Time, b.Ref.Time) })
	got := list[1]
	if got.Ref.Time != second.Time || got.Ref.Type != "host" || got.Owner != tgt.cfg.TokenID ||
		got.Notes != "job: nightly" || got.Protected || got.Size == 0 {
		t.Errorf("snapshot %+v", got)
	}
	files, err := c.Files(t.Context(), second)
	must(t, err)
	for _, list := range [][]pbs.File{files, got.Files} {
		var names []string
		for _, f := range list {
			names = append(names, f.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"data.mpxar.didx", "data.ppxar.didx", "index.json.blob"}) {
			t.Errorf("files %q", names)
		}
	}
	all, err := c.ListSnapshots(t.Context(), pbs.Group{})
	must(t, err)
	if len(all) < 2 {
		t.Errorf("the whole namespace has %d snapshots", len(all))
	}

	// A new snapshot must be the newest one.
	if _, err := c.StartBackup(t.Context(), first); err == nil {
		t.Error("a snapshot that exists was started again")
	}

	must(t, c.Forget(t.Context(), first))
	list, err = c.ListSnapshots(t.Context(), first.Group)
	must(t, err)
	if len(list) != 1 || list[0].Ref.Time != second.Time {
		t.Errorf("after forget: %+v", list)
	}
}

// A snapshot is listed while its backup runs. Only its files show that.
func testRunningSnapshot(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	ref := newRef(t)
	b := begin(t, c, ref)
	finished := func() bool {
		t.Helper()
		list, err := c.ListSnapshots(t.Context(), ref.Group)
		must(t, err)
		if len(list) != 1 || list[0].Ref.Time != ref.Time {
			t.Fatalf("snapshots %+v", list)
		}
		return list[0].Finished()
	}
	if finished() {
		t.Error("a running snapshot is finished")
	}
	if err := c.Forget(t.Context(), ref); err == nil || errors.Is(err, pbs.ErrSnapshotMissing) {
		t.Errorf("removing a running snapshot: %v", err)
	}
	_, err := b.AddArchive(t.Context(), "data", small)
	must(t, err)
	if finished() {
		t.Error("a snapshot without its manifest is finished")
	}
	must(t, b.Commit(t.Context()))
	if !finished() {
		t.Error("a committed snapshot is not finished")
	}
}

func testMissingThings(t *testing.T, tgt *target) {
	c := connect(t, tgt.cfg)
	ctx := t.Context()
	ref := newRef(t)
	commitSmall(t, c, ref)
	gone, noGroup := ref, ref
	gone.Time -= 1000
	noGroup.ID += "-none"
	for name, ref := range map[string]pbs.Ref{"snapshot": gone, "group": noGroup} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Files(ctx, ref)
			wantErr(t, err, pbs.ErrSnapshotMissing)
			wantErr(t, c.Forget(ctx, ref), pbs.ErrSnapshotMissing)
			wantErr(t, c.SetNotes(ctx, ref, "x"), pbs.ErrSnapshotMissing)
			_, err = c.OpenSnapshot(ctx, ref)
			wantErr(t, err, pbs.ErrSnapshotMissing)
		})
	}
	ref.Namespace = "no/such"
	wantErr(t, c.CheckNamespace(ctx, ref.Namespace), pbs.ErrNamespaceMissing)
	_, err := c.ListSnapshots(ctx, pbs.Group{Namespace: ref.Namespace})
	wantErr(t, err, pbs.ErrNamespaceMissing)
	_, err = c.StartBackup(ctx, ref)
	wantErr(t, err, pbs.ErrNamespaceMissing)
}

func testLoginErrors(t *testing.T, tgt *target) {
	ref := newRef(t)
	commitSmall(t, connect(t, tgt.cfg), ref)
	next := newRef(t)
	next.ID = ref.ID

	// check runs every kind of call and wants the same cause from each.
	check := func(cfg pbs.Config, want error) {
		t.Helper()
		c, ctx := connect(t, cfg), t.Context()
		_, status := c.Status(ctx)
		_, list := c.ListSnapshots(ctx, ref.Group)
		_, backup := c.StartBackup(ctx, next)
		_, reader := c.OpenSnapshot(ctx, ref)
		for call, err := range map[string]error{
			"status": status, "list": list, "backup": backup, "reader": reader, "namespace": c.CheckNamespace(ctx, ""),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s with %s: got %v, want %v", call, cfg.TokenID, err, want)
			}
			if err != nil && strings.Contains(err.Error(), cfg.TokenSecret) {
				t.Errorf("%s: the error holds the secret", call)
			}
		}
	}
	wrong := tgt.cfg
	wrong.TokenSecret = "not-the-secret"
	check(wrong, pbs.ErrLogin)
	check(tgt.none, pbs.ErrPermission)
	store := tgt.cfg
	store.Datastore = "nosuch"
	check(store, pbs.ErrPermission)

	// A token with rights that owns nothing sees an empty list, not an error.
	other, ctx := connect(t, tgt.other), t.Context()
	list, err := other.ListSnapshots(ctx, ref.Group)
	must(t, err)
	if len(list) != 0 {
		t.Errorf("another login sees %+v", list)
	}
	_, err = other.Files(ctx, ref)
	wantErr(t, err, pbs.ErrOwner)
	_, err = other.StartBackup(ctx, next)
	wantErr(t, err, pbs.ErrOwner)
	_, err = other.OpenSnapshot(ctx, ref)
	wantErr(t, err, pbs.ErrOwner)
	wantErr(t, other.Forget(ctx, ref), pbs.ErrPermission)
}

func testFingerprint(t *testing.T, tgt *target) {
	ref := newRef(t)
	commitSmall(t, connect(t, tgt.cfg), ref)
	next := newRef(t)
	wrong, system := tgt.cfg, tgt.cfg
	wrong.Fingerprint = strings.Repeat("ab:", 31) + "ab"
	system.Fingerprint = "" // the test certificate is self-signed
	for name, cfg := range map[string]pbs.Config{"wrong": wrong, "system": system} {
		c := connect(t, cfg)
		_, rest := c.Status(t.Context())
		_, backup := c.StartBackup(t.Context(), next)
		_, reader := c.OpenSnapshot(t.Context(), ref)
		for call, err := range map[string]error{"rest": rest, "backup": backup, "reader": reader} {
			wantErr(t, err, pbs.ErrCertificate)
			var cert *pbs.CertificateError
			if !errors.As(err, &cert) || !strings.EqualFold(cert.Presented, tgt.cfg.Fingerprint) {
				t.Errorf("%s, %s: the error does not hold the presented fingerprint: %v", name, call, err)
			}
		}
	}
	// The form without colons works too.
	plain := tgt.cfg
	plain.Fingerprint = strings.ToUpper(strings.ReplaceAll(plain.Fingerprint, ":", ""))
	_, err := connect(t, plain).Status(t.Context())
	must(t, err)
}

// Every kind of call works with a user and a password (#1130).
func testPasswordLogin(t *testing.T, tgt *target) {
	if tgt.user.Username == "" {
		t.Skip("no user with a password")
	}
	c, ref, ctx := connect(t, tgt.user), newRef(t), t.Context()
	commitSmall(t, c, ref)
	extract(t, open(t, c, ref), "data")
	must(t, c.CheckNamespace(ctx, ""))
	must(t, c.SetNotes(ctx, ref, "a note"))
	list, err := c.ListSnapshots(ctx, ref.Group)
	must(t, err)
	if len(list) != 1 || list[0].Notes != "a note" || list[0].Owner != tgt.user.Username {
		t.Errorf("list = %+v", list)
	}
	gone := newRef(t) // PBS keeps the lock of a snapshot that was just read
	gone.ID += "-gone"
	commitSmall(t, c, gone)
	must(t, c.Forget(ctx, gone))

	// A user may use the groups of its own tokens. A token may not use the ones
	// of its user.
	token := connect(t, tgt.cfg)
	byUser, byToken := newRef(t), newRef(t)
	byUser.ID, byToken.ID = byUser.ID+"-user", byToken.ID+"-token"
	commitSmall(t, c, byUser)
	commitSmall(t, token, byToken)
	open(t, c, byToken)
	_, err = token.OpenSnapshot(ctx, byUser)
	wantErr(t, err, pbs.ErrOwner)
	again := newRef(t)
	again.ID = byToken.ID
	commitSmall(t, c, again)
	again = newRef(t)
	again.ID = byUser.ID
	_, err = token.StartBackup(ctx, again)
	wantErr(t, err, pbs.ErrOwner)

	wrong := tgt.user
	wrong.Password = "not-the-password"
	c = connect(t, wrong)
	_, status := c.Status(ctx)
	_, backup := c.StartBackup(ctx, newRef(t))
	_, reader := c.OpenSnapshot(ctx, ref)
	for call, err := range map[string]error{"status": status, "backup": backup, "reader": reader} {
		wantErr(t, err, pbs.ErrLogin)
		if err != nil && strings.Contains(err.Error(), wrong.Password) {
			t.Errorf("%s: the error holds the password", call)
		}
	}
}

// Each way to check the certificate counts for all three connections (#1130).
func testCertificateChecks(t *testing.T, tgt *target) {
	if tgt.user.Username == "" {
		t.Skip("no user with a password")
	}
	ref := newRef(t)
	commitSmall(t, connect(t, tgt.cfg), ref)
	system := tgt.cfg
	system.Fingerprint = ""
	ca, wrongCA, skip := system, system, system
	ca.CACert = tgt.caCert
	wrongCA.CACert = otherCA(t)
	skip.SkipVerify = true
	for name, tc := range map[string]struct {
		cfg     pbs.Config
		refused bool
	}{"system": {system, true}, "CA": {ca, false}, "wrong CA": {wrongCA, true}, "skip": {skip, false}} {
		for _, cfg := range []pbs.Config{tc.cfg, withPassword(tc.cfg, tgt.user.Username, tgt.user.Password)} {
			c := connect(t, cfg)
			_, rest := c.Status(t.Context())
			next := newRef(t)
			b, backup := c.StartBackup(t.Context(), next)
			if backup == nil {
				b.Close()
			}
			s, reader := c.OpenSnapshot(t.Context(), ref)
			if reader == nil {
				s.Close()
			}
			for call, err := range map[string]error{"rest": rest, "backup": backup, "reader": reader} {
				if refused := errors.Is(err, pbs.ErrCertificate); refused != tc.refused || !refused && err != nil {
					t.Errorf("%s, %s as %s: %v", name, call, cfg, err)
				}
			}
		}
	}
}

// otherCA is the PEM of an authority that signed nothing here.
func otherCA(t *testing.T) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	raw, err := x509.CreateCertificate(crand.Reader, tmpl, tmpl, public, private)
	must(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}))
}
