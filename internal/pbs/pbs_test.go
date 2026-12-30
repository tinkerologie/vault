package pbs_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/big"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/tinkerologie/vault/internal/pbs"
)

func TestConfigChecks(t *testing.T) {
	good := pbs.Config{Host: "pbs.example", Datastore: "store", TokenID: "vault@pbs!t", TokenSecret: "s3cret"}
	if _, err := pbs.New(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*pbs.Config){
		"no host":          func(c *pbs.Config) { c.Host = "" },
		"host with path":   func(c *pbs.Config) { c.Host = "a/b" },
		"host with break":  func(c *pbs.Config) { c.Host = "a\r\nX: y" },
		"port":             func(c *pbs.Config) { c.Port = 70000 },
		"datastore":        func(c *pbs.Config) { c.Datastore = "../x" },
		"user, no token":   func(c *pbs.Config) { c.TokenID = "vault@pbs" },
		"token with break": func(c *pbs.Config) { c.TokenID = "vault@pbs!t\n" },
		"no secret":        func(c *pbs.Config) { c.TokenSecret = "" },
		"short print":      func(c *pbs.Config) { c.Fingerprint = "ab:cd" },
		"bad print":        func(c *pbs.Config) { c.Fingerprint = strings.Repeat("zz", 32) },
	} {
		cfg := good
		change(&cfg)
		if _, err := pbs.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := pbs.New(pbs.Config{Host: "[fd00::1]", Datastore: "s", TokenID: "a@pam!b", TokenSecret: "x"}); err != nil {
		t.Errorf("IPv6 address: %v", err)
	}
}

func TestSecretIsNeverPrinted(t *testing.T) {
	cfg := pbs.Config{Host: "h", Datastore: "store", TokenID: "vault@pbs!t", TokenSecret: "s3cret"}
	c := connect(t, cfg)
	raw, _ := json.Marshal(cfg)
	for _, text := range []string{
		fmt.Sprint(cfg), fmt.Sprintf("%+v %#v", cfg, cfg), fmt.Sprintf("%+v %#v", &cfg, &cfg),
		fmt.Sprintf("%+v %#v", c, c), string(raw),
	} {
		if strings.Contains(text, "s3cret") {
			t.Errorf("the secret is in %s", text)
		}
	}
}

func TestInvalidNames(t *testing.T) {
	_, tgt := newFake(t)
	c, ctx := connect(t, tgt.cfg), t.Context()
	for _, ref := range []pbs.Ref{
		{Group: pbs.Group{ID: ""}},
		{Group: pbs.Group{ID: "../x"}},
		{Group: pbs.Group{ID: "x", Type: "other"}},
		{Group: pbs.Group{ID: "x", Namespace: "a//b"}},
		{Group: pbs.Group{ID: "x", Namespace: "1/2/3/4/5/6/7/8"}},
	} {
		_, files := c.Files(ctx, ref)
		_, start := c.StartBackup(ctx, ref)
		_, read := c.OpenSnapshot(ctx, ref)
		for _, err := range []error{files, start, read, c.Forget(ctx, ref), c.SetNotes(ctx, ref, "")} {
			if server := (*pbs.ServerError)(nil); err == nil || errors.As(err, &server) {
				t.Errorf("%+v was sent to the server: %v", ref, err)
			}
		}
	}
	if err := c.CheckNamespace(ctx, "a b"); err == nil {
		t.Error("a namespace with a space was accepted")
	}
	if _, err := c.ListSnapshots(ctx, pbs.Group{Namespace: "a b"}); err == nil {
		t.Error("a namespace with a space was accepted")
	}
	if _, err := c.ListSnapshots(ctx, pbs.Group{ID: "a b"}); err == nil {
		t.Error("a group with a space was accepted")
	}
	b := begin(t, c, newRef(t))
	if _, err := b.AddArchive(ctx, "a/b", small); err == nil {
		t.Error("an archive name with a slash was accepted")
	}
	if err := b.AddBlob(ctx, "index.json", nil); err == nil {
		t.Error("a blob replaced the manifest")
	}
}

func TestNamespace(t *testing.T) {
	srv, tgt := newFake(t)
	srv.AddNamespace("home/vault")
	c := connect(t, tgt.cfg)
	must(t, c.CheckNamespace(t.Context(), "home/vault"))
	ref := newRef(t)
	ref.Namespace = "home/vault"
	commitSmall(t, c, ref)
	must(t, c.SetNotes(t.Context(), ref, "note"))
	list, err := c.ListSnapshots(t.Context(), ref.Group)
	must(t, err)
	if len(list) != 1 || list[0].Ref.Namespace != "home/vault" || list[0].Notes != "note" {
		t.Errorf("snapshots %+v", list)
	}
	if want := "home/vault:host/" + ref.ID + "/"; !strings.HasPrefix(ref.String(), want) {
		t.Errorf("name %q", ref)
	}
	open(t, c, ref)
	must(t, c.Forget(t.Context(), ref))
}

func TestProtectedSnapshot(t *testing.T) {
	srv, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	commitSmall(t, c, ref)
	srv.Protect("", "host", ref.ID, ref.Time, true)
	wantErr(t, c.Forget(t.Context(), ref), pbs.ErrProtected)
	list, err := c.ListSnapshots(t.Context(), ref.Group)
	must(t, err)
	if len(list) != 1 || !list[0].Protected {
		t.Errorf("snapshots %+v", list)
	}
	srv.Protect("", "host", ref.ID, ref.Time, false)
	must(t, c.Forget(t.Context(), ref))
}

// answer makes the fake refuse one path.
func answer(path string, status int, text string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, path) {
			return false
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, text)
		return true
	}
}

func TestServerAnswers(t *testing.T) {
	srv, tgt := newFake(t)
	c := connect(t, tgt.cfg)
	srv.SetHook(answer("/status", 400, "no such datastore 'x'"))
	_, err := c.Status(t.Context())
	wantErr(t, err, pbs.ErrDatastoreMissing)
	srv.SetHook(answer("/status", 500, "line\r\nbreak\x1b[31m"+strings.Repeat("x", 5000)))
	_, err = c.Status(t.Context())
	var refused *pbs.ServerError
	if !errors.As(err, &refused) || refused.Status != 500 || strings.ContainsAny(err.Error(), "\r\n\x1b") || len(err.Error()) > 1200 {
		t.Errorf("error %v", err)
	}
	srv.SetHook(answer("/status", 200, "not JSON"))
	if _, err = c.Status(t.Context()); err == nil {
		t.Error("a broken answer was accepted")
	}
	srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
		return true
	})
	if _, err = c.Status(t.Context()); !errors.As(err, &refused) || refused.Status != http.StatusFound {
		t.Errorf("a redirect: %v", err)
	}
}

func TestUnreachableServer(t *testing.T) {
	_, tgt := newFake(t)
	cfg := tgt.cfg
	cfg.Port = 1
	c := connect(t, cfg)
	if _, err := c.Status(t.Context()); err == nil {
		t.Error("status worked")
	}
	if _, err := c.StartBackup(t.Context(), newRef(t)); err == nil {
		t.Error("a session started")
	}
}

// A start that hangs must end with its context.
func TestCancelledStart(t *testing.T) {
	srv, tgt := newFake(t)
	c := connect(t, tgt.cfg)
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.StartBackup(ctx, newRef(t))
	wantErr(t, err, context.DeadlineExceeded)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}

// Two archives with the same data at the same time must send each chunk once.
func TestConcurrentArchives(t *testing.T) {
	srv, tgt := newFake(t)
	c, dir, ref := connect(t, tgt.cfg), makeTree(t, 7), newRef(t)
	b := begin(t, c, ref)
	var sent atomic.Int64
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			stats, err := b.AddArchive(t.Context(), fmt.Sprintf("n%d", i), pbs.Dir(dir))
			if err != nil {
				t.Error(err)
			}
			sent.Add(stats.Sent)
		})
	}
	wg.Wait()
	must(t, b.Commit(t.Context()))
	if sent.Load() > 13<<20 || srv.ChunkUploads() > 12 {
		t.Errorf("sent %d bytes in %d chunks", sent.Load(), srv.ChunkUploads())
	}
	s := open(t, c, ref)
	for i := range 4 {
		sameTree(t, extract(t, s, fmt.Sprintf("n%d", i)), dir)
	}
}

func TestCommitDuringArchive(t *testing.T) {
	_, tgt := newFake(t)
	b := begin(t, connect(t, tgt.cfg), newRef(t))
	_, err := b.AddArchive(t.Context(), "a", func(ctx context.Context, w *pbs.TreeWriter) error {
		if err := b.Commit(ctx); err == nil {
			t.Error("committed while an archive was open")
		}
		return small(ctx, w)
	})
	if err == nil {
		t.Error("the archive survived the end of its session")
	}
}

// A chunk that PBS refuses fails its archive only. When PBS takes no chunk at
// all, the index cannot be closed, and the session is lost.
func TestRefusedChunk(t *testing.T) {
	for _, all := range []bool{false, true} {
		srv, tgt := newFake(t)
		b := begin(t, connect(t, tgt.cfg), newRef(t))
		refuse := answer("/dynamic_chunk", 400, "disk full")
		srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			return (all || r.URL.Query().Get("size") != "1") && refuse(w, r)
		})
		_, err := b.AddArchive(t.Context(), "bad", pbs.Dir(makeTree(t, 8)))
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("error %v", err)
		}
		srv.SetHook(nil)
		if _, err = b.AddArchive(t.Context(), "good", small); (err != nil) != all {
			t.Errorf("next archive, all refused %v: %v", all, err)
		}
		if err = b.Commit(t.Context()); (err != nil) != all {
			t.Errorf("commit, all refused %v: %v", all, err)
		}
	}
}

// When the state of an index is unknown, the session must not commit.
func TestBrokenSession(t *testing.T) {
	for _, path := range []string{"/dynamic_index", "/dynamic_close"} {
		t.Run(path[1:], func(t *testing.T) {
			srv, tgt := newFake(t)
			c := connect(t, tgt.cfg)
			b := begin(t, c, newRef(t))
			_, err := b.AddArchive(t.Context(), "good", small)
			must(t, err)
			srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == path {
					if r.Method == http.MethodPut || path == "/dynamic_close" {
						w.WriteHeader(500)
						return true
					}
				}
				return false
			})
			if _, err = b.AddArchive(t.Context(), "bad", small); err == nil {
				t.Error("the archive was accepted")
			}
			srv.SetHook(nil)
			if path == "/dynamic_index" {
				return // PBS still closed the index, so the session is fine
			}
			if _, err = b.AddArchive(t.Context(), "next", small); err == nil {
				t.Error("a broken session accepted an archive")
			}
			if err = b.Commit(t.Context()); err == nil {
				t.Error("a broken session was committed")
			}
		})
	}
}

func TestLostConnection(t *testing.T) {
	srv, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "lost", brokenTree(func() error {
		srv.DropSessions()
		return nil
	}))
	if err == nil {
		t.Error("the archive was accepted")
	}
	if _, err := b.AddArchive(t.Context(), "next", small); err == nil {
		t.Error("an archive was accepted after the connection was lost")
	}
	if err := b.AddBlob(t.Context(), "next", nil); err == nil {
		t.Error("a blob was accepted after the connection was lost")
	}
	if err := b.Commit(t.Context()); err == nil {
		t.Error("committed after the connection was lost")
	}
	list, err := c.ListSnapshots(t.Context(), ref.Group)
	must(t, err)
	if len(list) != 0 {
		t.Errorf("snapshots %+v", list)
	}
}

func TestRefusedCommit(t *testing.T) {
	for _, path := range []string{"/blob", "/finish"} {
		srv, tgt := newFake(t)
		b := begin(t, connect(t, tgt.cfg), newRef(t))
		_, err := b.AddArchive(t.Context(), "a", small)
		must(t, err)
		srv.SetHook(answer(path, 400, "no"))
		if err := b.Commit(t.Context()); err == nil {
			t.Errorf("%s: committed", path)
		}
	}
}

func TestTreeRules(t *testing.T) {
	_, tgt := newFake(t)
	c := connect(t, tgt.cfg)
	b := begin(t, c, newRef(t))
	dir := func(p string) pbs.Entry { return pbs.Entry{Path: p, Mode: fs.ModeDir | 0o755} }
	file := func(p string) pbs.Entry { return pbs.Entry{Path: p, Mode: 0o644, Size: 3} }
	n := 0
	for name, entries := range map[string][]pbs.Entry{
		"nothing":            {},
		"no root":            {file("f")},
		"two roots":          {dir("."), dir(".")},
		"dots":               {dir("."), file("../f")},
		"absolute":           {dir("."), file("/f")},
		"NUL":                {dir("."), file("a\x00b")},
		"no parent":          {dir("."), file("a/f")},
		"closed parent":      {dir("."), dir("a"), dir("b"), file("a/f")},
		"unknown link":       {dir("."), {Path: "l", HardLink: true, LinkTarget: "f"}},
		"unmarked link":      {dir("."), file("f"), {Path: "l", HardLink: true, LinkTarget: "f"}},
		"device":             {dir("."), {Path: "d", Mode: fs.ModeDevice}},
		"negative size":      {dir("."), {Path: "f", Size: -1}},
		"content is shorter": {dir("."), {Path: "f", Size: 4}},
	} {
		n++
		_, err := b.AddArchive(t.Context(), fmt.Sprintf("a%d", n), func(_ context.Context, w *pbs.TreeWriter) error {
			for _, e := range entries {
				if err := w.Add(e, strings.NewReader("abc")); err != nil {
					return err
				}
			}
			return nil
		})
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDirSkipsSpecialFiles(t *testing.T) {
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("no mkfifo")
	}
	_, tgt := newFake(t)
	c, dir := connect(t, tgt.cfg), t.TempDir()
	write(t, filepath.Join(dir, "file"), []byte("x"), 0o600)
	must(t, exec.Command("mkfifo", filepath.Join(dir, "pipe")).Run())
	b := begin(t, c, newRef(t))
	stats, err := b.AddArchive(t.Context(), "a", pbs.Dir(dir))
	must(t, err)
	if !slices.Equal(stats.Skipped, []string{"pipe"}) {
		t.Errorf("skipped %q", stats.Skipped)
	}
}

func TestDirErrors(t *testing.T) {
	_, tgt := newFake(t)
	b := begin(t, connect(t, tgt.cfg), newRef(t))
	_, err := b.AddArchive(t.Context(), "gone", pbs.Dir(filepath.Join(t.TempDir(), "gone")))
	wantErr(t, err, fs.ErrNotExist)
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	for name, item := range map[string]string{"file": "secret", "folder": "sub"} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "sub", "x"), nil, 0o600)
		write(t, filepath.Join(dir, "secret"), nil, 0o600)
		locked := filepath.Join(dir, item)
		must(t, os.Chmod(locked, 0))
		_, err := b.AddArchive(t.Context(), name, pbs.Dir(dir))
		wantErr(t, err, fs.ErrPermission)
		must(t, os.Chmod(locked, 0o700))
	}
}

func TestExtractNeedsEmptyFolder(t *testing.T) {
	_, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	commitSmall(t, c, ref)
	a, err := open(t, c, ref).OpenArchive(t.Context(), "data")
	must(t, err)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "mine"), []byte("x"), 0o600)
	if _, err := a.Extract(t.Context(), dir); err == nil {
		t.Error("restored over existing files")
	}
	if _, err := a.Extract(t.Context(), filepath.Join(dir, "mine")); err == nil {
		t.Error("restored into a file")
	}
}

// Listing a v2 archive must not download the contents of its files.
func TestWalkReadsContentOnDemand(t *testing.T) {
	srv, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	dir := makeTree(t, 11)
	_, err := b.AddArchive(t.Context(), "a", pbs.Dir(dir))
	must(t, err)
	must(t, b.Commit(t.Context()))
	a, err := open(t, c, ref).OpenArchive(t.Context(), "a")
	must(t, err)

	var chunks atomic.Int32
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/chunk" {
			chunks.Add(1)
		}
		return false
	})
	var paths []string
	must(t, a.Walk(t.Context(), func(e pbs.Entry, _ io.Reader) error {
		paths = append(paths, e.Path)
		return nil
	}))
	if chunks.Load() != 1 || len(paths) != len(describe(t, dir)) || paths[0] != "." {
		t.Errorf("%d chunks for %q", chunks.Load(), paths)
	}
	stop := errors.New("enough")
	wantErr(t, a.Walk(t.Context(), func(pbs.Entry, io.Reader) error { return stop }), stop)
	// Part of a file is enough, too.
	must(t, a.Walk(t.Context(), func(e pbs.Entry, content io.Reader) error {
		if e.Path != "big.bin" {
			return nil
		}
		head := make([]byte, 100)
		_, err := io.ReadFull(content, head)
		if want := random(11, 100); err == nil && !bytes.Equal(head, want) {
			t.Error("wrong content")
		}
		return err
	}))
}

// blob wraps data as an uncompressed PBS blob.
func blob(data []byte) []byte {
	raw := append([]byte{66, 171, 56, 7, 190, 131, 112, 161, 0, 0, 0, 0}, data...)
	binary.LittleEndian.PutUint32(raw[8:], crc32.ChecksumIEEE(data))
	return raw
}

// decode opens a blob without the PXAR library.
func decode(t *testing.T, raw []byte) []byte {
	if raw[0] == 66 {
		return raw[12:]
	}
	dec, err := zstd.NewReader(nil)
	must(t, err)
	defer dec.Close()
	data, err := dec.DecodeAll(raw[12:], nil)
	must(t, err)
	return data
}

// Whatever a damaged or hostile server sends, reading fails and does not panic.
func TestDamagedSnapshot(t *testing.T) {
	encrypted := append([]byte{123, 103, 133, 190, 34, 45, 76, 240}, make([]byte, 60)...)
	for name, tc := range map[string]struct {
		file string // of /download, or "chunk"
		data []byte
		want error
	}{
		"chunk with other data": {"chunk", blob([]byte("other data")), nil},
		"chunk is no blob":      {"chunk", []byte("junk"), nil},
		"chunk is encrypted":    {"chunk", encrypted, pbs.ErrEncrypted},
		"blob with other data":  {"b.blob", blob([]byte("other data")), nil},
		"index is short":        {"data.mpxar.didx", []byte("junk"), nil},
		"index is empty":        {"data.mpxar.didx", append([]byte{28, 145, 78, 165, 25, 186, 179, 205}, make([]byte, 4088)...), nil},
		"payload index":         {"data.ppxar.didx", []byte("junk"), nil},
		"manifest is no blob":   {"index.json.blob", []byte("junk"), nil},
		"manifest is no JSON":   {"index.json.blob", blob([]byte("junk")), nil},
		"manifest is encrypted": {"index.json.blob", encrypted, pbs.ErrEncrypted},
		"archive is encrypted": {"index.json.blob", blob([]byte(`{"backup-type":"host","backup-id":"x","backup-time":1,"files":[
			{"filename":"data.mpxar.didx","crypt-mode":"encrypt","csum":"","size":1},
			{"filename":"b.blob","crypt-mode":"encrypt","csum":"","size":1}]}`)), pbs.ErrEncrypted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, tgt := newFake(t)
			c, ref := connect(t, tgt.cfg), newRef(t)
			b := begin(t, c, ref)
			must(t, b.AddBlob(t.Context(), "b", []byte("blob")))
			_, err := b.AddArchive(t.Context(), "data", small)
			must(t, err)
			must(t, b.Commit(t.Context()))
			srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/"+tc.file || r.URL.Query().Get("file-name") == tc.file {
					_, _ = w.Write(tc.data)
					return true
				}
				return false
			})
			err = func() error {
				s, err := c.OpenSnapshot(t.Context(), ref)
				if err != nil {
					return err
				}
				defer s.Close()
				if tc.file == "b.blob" {
					_, err = s.ReadBlob(t.Context(), "b", 1<<20)
					return err
				}
				a, err := s.OpenArchive(t.Context(), "data")
				if err != nil {
					return err
				}
				_, err = a.Extract(t.Context(), filepath.Join(t.TempDir(), "x"))
				return err
			}()
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// hostileArchive stores an archive with one file named "evil", and serves edit's
// version of its metadata with a correct index and manifest.
func hostileArchive(t *testing.T, edit func([]byte) []byte) *pbs.Archive {
	t.Helper()
	a, err := hostileSnapshot(t, 16<<20, edit).OpenArchive(t.Context(), "data")
	must(t, err)
	return a
}

// hostileSnapshot is hostileArchive with chunks of chunkSize.
func hostileSnapshot(t *testing.T, chunkSize int, edit func([]byte) []byte) *pbs.Snapshot {
	t.Helper()
	srv, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	var meta []byte
	var manifest map[string]any
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/dynamic_chunk" && r.URL.Path != "/blob" {
			return false
		}
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		data := decode(t, raw)
		if bytes.Contains(data, []byte("evil\x00")) {
			meta = data
		}
		_ = json.Unmarshal(data, &manifest)
		return false
	})
	_, err := b.AddArchive(t.Context(), "data", func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		return w.Add(pbs.Entry{Path: "evil", Mode: 0o644, Size: 5}, strings.NewReader("hello"))
	})
	must(t, err)
	must(t, b.Commit(t.Context()))

	// Serve the changed stream with a correct index and manifest.
	hostile := edit(meta)
	if bytes.Equal(hostile, meta) {
		t.Fatal("nothing changed")
	}
	var entries []byte
	chunks, end := map[string][]byte{}, 0
	for part := range slices.Chunk(hostile, chunkSize) {
		sum := sha256.Sum256(part)
		chunks[hex.EncodeToString(sum[:])] = part
		end += len(part)
		entries = append(binary.LittleEndian.AppendUint64(entries, uint64(end)), sum[:]...)
	}
	csum := sha256.Sum256(entries)
	index := append([]byte{28, 145, 78, 165, 25, 186, 179, 205}, make([]byte, 4088)...)
	copy(index[32:], csum[:])
	index = append(index, entries...)
	for _, f := range manifest["files"].([]any) {
		if f := f.(map[string]any); f["filename"] == "data.mpxar.didx" {
			f["csum"], f["size"] = hex.EncodeToString(csum[:]), len(hostile)
		}
	}
	listing, err := json.Marshal(manifest)
	must(t, err)
	srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		switch {
		case q.Get("file-name") == "index.json.blob":
			_, _ = w.Write(blob(listing))
		case q.Get("file-name") == "data.mpxar.didx":
			_, _ = w.Write(index)
		case chunks[q.Get("digest")] != nil:
			_, _ = w.Write(blob(chunks[q.Get("digest")]))
		default:
			return false
		}
		return true
	})
	return open(t, c, ref)
}

// A chunk that is larger than PBS allows would take that much memory.
func TestOversizedChunk(t *testing.T) {
	s := hostileSnapshot(t, 32<<20, func([]byte) []byte { return make([]byte, 16<<20+1) })
	if _, err := s.OpenArchive(t.Context(), "data"); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("error = %v", err)
	}
}

// A stream that lies about its names or offsets must not reach the disk.
func TestHostileArchive(t *testing.T) {
	// The archive has one file, named "f". Replacing bytes in its metadata keeps
	// every size, so only the checks of the client can find the change.
	change := func(old, new string) func([]byte) []byte {
		return func(raw []byte) []byte { return bytes.Replace(raw, []byte(old), []byte(new), 1) }
	}
	for name, edit := range map[string]func([]byte) []byte{
		"parent folder": change("evil\x00", "../x\x00"),
		"slash":         change("evil\x00", "a/bc\x00"),
		"cut":           func(raw []byte) []byte { return raw[:len(raw)/2] },
		"offset": func(raw []byte) []byte {
			// PXAR_PAYLOAD_REF: type, size, offset, length
			at := bytes.Index(raw, binary.LittleEndian.AppendUint64(nil, 0x419d3d6bc4ba977e))
			if at < 0 {
				panic("no payload reference")
			}
			raw = bytes.Clone(raw)
			binary.LittleEndian.PutUint64(raw[at+16:], 1<<62)
			return raw
		},
		"length": func(raw []byte) []byte {
			at := bytes.Index(raw, binary.LittleEndian.AppendUint64(nil, 0x419d3d6bc4ba977e))
			raw = bytes.Clone(raw)
			binary.LittleEndian.PutUint64(raw[at+24:], 4)
			return raw
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := hostileArchive(t, edit)
			parent := t.TempDir()
			if _, err := a.Extract(t.Context(), filepath.Join(parent, "x")); err == nil {
				t.Error("the archive was restored")
			}
			list, _ := os.ReadDir(parent)
			if len(list) != 1 {
				t.Errorf("files outside the folder: %v", list)
			}
		})
	}
}

// The peak must not follow the size of a file.
func TestMemoryIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("sends 384 MiB")
	}
	_, tgt := newFake(t)
	stored := moveBigFile(t, tgt, 384<<20)
	// The fake keeps the compressed chunks in this process. The rest is the
	// client: 8 chunks of about 4 MiB in flight, with their buffers.
	if limit := stored.sent + stored.sent/4 + 128<<20; stored.up > limit || stored.down > limit {
		t.Errorf("more than %d MiB: %+v", limit>>20, stored)
	}
}

type bigFileResult struct{ sent, up, down int64 } // bytes sent, and peaks of the heap

// moveBigFile backs up one file and reads it again.
func moveBigFile(t *testing.T, tgt *target, size int64) bigFileResult {
	t.Helper()
	// Count what is in use, not what waits for the collector.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	peak := watchHeap()
	stats, err := b.AddArchive(t.Context(), "big", bigTree(size))
	res := bigFileResult{sent: stats.Sent, up: peak()}
	must(t, err)
	must(t, b.Commit(t.Context()))
	a, err := open(t, c, ref).OpenArchive(t.Context(), "big")
	must(t, err)
	peak = watchHeap()
	err = a.Walk(t.Context(), func(e pbs.Entry, content io.Reader) error {
		if content == nil {
			return nil
		}
		n, err := io.Copy(io.Discard, content)
		if n != size {
			t.Errorf("read %d bytes", n)
		}
		return err
	})
	res.down = peak()
	must(t, err)
	t.Logf("%d MiB file: sent %d MiB, peak heap %d MiB up and %d MiB down", size>>20, res.sent>>20, res.up>>20, res.down>>20)
	return res
}

// bigTree has one file of unique data that compresses well.
func bigTree(size int64) pbs.Tree {
	return func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		return w.Add(pbs.Entry{Path: "big", Mode: 0o644, Size: size}, &bits{rng: rand.NewChaCha8([32]byte{42})})
	}
}

// bits reads random bytes that hold one random bit each.
type bits struct{ rng *rand.ChaCha8 }

func (b *bits) Read(p []byte) (int, error) {
	for i := 0; i < len(p); i += 64 {
		v := b.rng.Uint64()
		for j := i; j < min(i+64, len(p)); j++ {
			p[j] = byte(v & 1)
			v >>= 1
		}
	}
	return len(p), nil
}

// watchHeap samples the heap until the returned function is called.
func watchHeap() func() int64 {
	runtime.GC()
	stop, result := make(chan struct{}), make(chan int64)
	go func() {
		var peak int64
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, int64(m.HeapAlloc))
			select {
			case <-stop:
				result <- peak
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	return func() int64 { close(stop); return <-result }
}

// Only this package may depend on the PXAR library.
func TestLibraryStaysInside(t *testing.T) {
	root, err := filepath.Abs("../..")
	must(t, err)
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && slices.Contains([]string{"third_party", "node_modules", ".git", "pbs", "build", "web"}, d.Name()) {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err == nil && bytes.Contains(src, []byte(`"github.com/pbs-plus/pxar`)) {
			t.Errorf("%s imports the PXAR library; use internal/pbs", p)
		}
		return err
	}))
}

// PBS commits, and the answer is lost. Only then is a commit unclear.
func TestUnclearCommit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		path            string
		stored, unclear bool
	}{
		{"answer to the finish", "/finish", true, true},
		{"finish", "/finish", false, true},
		{"manifest", "/blob", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, tgt := newFake(t)
			c, ref := connect(t, tgt.cfg), newRef(t)
			b := begin(t, c, ref)
			_, err := b.AddArchive(t.Context(), "a", small)
			must(t, err)
			if tc.stored {
				srv.LoseFinish()
			} else {
				srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == tc.path {
						srv.DropSessions()
						return true
					}
					return false
				})
			}
			err = b.Commit(t.Context())
			if err == nil || errors.Is(err, pbs.ErrCommitUnclear) != tc.unclear {
				t.Errorf("commit: %v", err)
			}
			got, err := c.Committed(t.Context(), ref)
			must(t, err)
			if got != tc.stored {
				t.Errorf("committed %v", got)
			}
		})
	}
}

// The server has not noticed yet that the session ended.
func TestCommittedWaitsForTheSession(t *testing.T) {
	_, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if got, err := c.Committed(ctx, ref); err == nil {
		t.Errorf("a running session: %v without an error", got)
	}
	time.AfterFunc(500*time.Millisecond, b.Close)
	got, err := c.Committed(t.Context(), ref)
	must(t, err)
	if got {
		t.Error("a snapshot that was never finished")
	}
}

// A group takes one session at a time.
func TestGroupIsLocked(t *testing.T) {
	_, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	begin(t, c, ref)
	ref.Time++
	if _, err := c.StartBackup(t.Context(), ref); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Errorf("a second session: %v", err)
	}
}

// The first answer of a session comes before anything is known about the server.
func TestEndlessUpgradeAnswer(t *testing.T) {
	_, tgt := newFake(t)
	cert, err := tls.X509KeyPair(selfSigned(t))
	must(t, err)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}) // #nosec G402 -- a test server
	must(t, err)
	defer func() { _ = l.Close() }()
	sent := make(chan int, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		n, _ := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nX: ")
		part := bytes.Repeat([]byte("x"), 64<<10)
		for n < 64<<20 {
			m, err := conn.Write(part)
			if n += m; err != nil {
				break
			}
		}
		sent <- n
	}()
	addr := l.Addr().(*net.TCPAddr)
	tgt.cfg.Host, tgt.cfg.Port, tgt.cfg.Fingerprint, tgt.cfg.SkipVerify = addr.IP.String(), addr.Port, "", true
	if _, err := connect(t, tgt.cfg).StartBackup(t.Context(), newRef(t)); err == nil {
		t.Error("the session started")
	}
	if n := <-sent; n > 32<<20 {
		t.Errorf("the client read %d MiB of headers", n>>20)
	}
}

func selfSigned(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	must(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(crand.Reader, template, template, &key.PublicKey, key)
	must(t, err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})
}

// A cut stream is refused, also where the next item would begin and where only
// its header arrived.
func TestCutArchive(t *testing.T) {
	name := []byte("evil\x00")
	for _, beyond := range []int{0, 16} {
		a := hostileArchive(t, func(raw []byte) []byte { return raw[:bytes.Index(raw, name)+len(name)+beyond] })
		if err := a.Walk(t.Context(), func(pbs.Entry, io.Reader) error { return nil }); err == nil {
			t.Errorf("cut %d bytes after the name: read as a whole archive", beyond)
		}
	}
}
