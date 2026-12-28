package storage

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- what Google Drive reports
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeDrive is the part of Google Drive that the adapter uses. Like the real
// one it finds files by ID, accepts several of the same name, and shows an
// upload only when all of it has arrived.
type fakeDrive struct {
	t       *testing.T
	mu      sync.Mutex
	now     time.Time
	seq     int
	files   map[string]*fakeDriveFile
	uploads map[string]*fakeDriveUpload
	calls   []string
	grants  int
	// hook answers a request in place of the fake when it returns true.
	hook func(w http.ResponseWriter, r *http.Request) bool
	no   int64
	// about is the storageQuota that Google reports.
	about string
}

type fakeDriveFile struct {
	id, name, parent, mime string
	body                   []byte
	created                time.Time
	trashed                bool
}

type fakeDriveUpload struct {
	id, name, parent string // id is set when a file is replaced
	body             []byte
}

// fakeDrives numbers the fakes, because the adapters share what they know of a
// folder ID.
var fakeDrives atomic.Int64

func newFakeDrive(t *testing.T) *fakeDrive {
	return &fakeDrive{t: t, no: fakeDrives.Add(1), now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), files: map[string]*fakeDriveFile{}, uploads: map[string]*fakeDriveUpload{}}
}

// RoundTrip lets the fake stand in for every Google host.
func (d *fakeDrive) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	d.serve(w, r)
	return w.Result(), nil
}

func (d *fakeDrive) adapter(cfg GDriveConfig) *GDriveAdapter {
	d.t.Helper()
	if cfg.RefreshToken == "" {
		cfg = GDriveConfig{ClientID: "id", ClientSecret: "secret", RefreshToken: "refresh", BasePath: cfg.BasePath}
	}
	g, err := NewGDriveAdapter(cfg)
	if err != nil {
		d.t.Fatal(err)
	}
	g.client = &http.Client{Transport: d}
	g.chunk = 8
	g.backoff = func(int) time.Duration { return 0 }
	d.t.Cleanup(func() { _ = g.Close() })
	return g
}

func (d *fakeDrive) add(parent, name, mime string, body []byte) *fakeDriveFile {
	d.seq++
	d.now = d.now.Add(time.Second)
	f := &fakeDriveFile{id: fmt.Sprintf("d%df%03d", d.no, d.seq), name: name, parent: parent, mime: mime, body: body, created: d.now}
	d.files[f.id] = f
	return f
}

func (d *fakeDrive) hidden(f *fakeDriveFile) bool {
	for f != nil {
		if f.trashed {
			return true
		}
		f = d.files[f.parent]
	}
	return false
}

func (d *fakeDrive) view(f *fakeDriveFile) map[string]any {
	v := map[string]any{"id": f.id, "name": f.name, "mimeType": f.mime, "createdTime": f.created, "modifiedTime": f.created, "trashed": d.hidden(f)}
	if f.mime != gdriveFolderType {
		sum := md5.Sum(f.body) // #nosec G401
		v["size"], v["md5Checksum"] = strconv.Itoa(len(f.body)), hex.EncodeToString(sum[:])
	}
	return v
}

func driveError(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"fake %s","errors":[{"reason":%q}]}}`, code, reason, reason)
}

var (
	driveParentRE = regexp.MustCompile(`'([^']+)' in parents`)
	driveNameRE   = regexp.MustCompile(` and name = '((?:[^'\\]|\\.)*)'$`)
)

func (d *fakeDrive) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, r.Method+" "+r.URL.Path)
	if d.hook != nil && d.hook(w, r) {
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Host == "oauth2.googleapis.com" {
		d.grants++
		reply(map[string]any{"access_token": fmt.Sprintf("access-%d", d.grants), "expires_in": 3600})
		return
	}
	if id := r.URL.Query().Get("upload_id"); id != "" {
		d.serveUpload(w, r, id)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer access-") {
		driveError(w, 401, "authError")
		return
	}
	id := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/files")+len("/files"):], "/")
	if strings.HasSuffix(r.URL.Path, "/about") {
		_, _ = io.WriteString(w, `{"storageQuota":`+d.about+`}`)
		return
	}
	var meta struct {
		Name     string   `json:"name"`
		MimeType string   `json:"mimeType"`
		Parents  []string `json:"parents"`
		Trashed  bool     `json:"trashed"`
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		_ = json.NewDecoder(r.Body).Decode(&meta)
	}
	f := d.files[id]
	if id != "" && f == nil {
		driveError(w, 404, "notFound")
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/upload/"):
		if id == "" && meta.Parents[0] != "root" && d.files[meta.Parents[0]] == nil {
			driveError(w, 404, "notFound")
			return
		}
		up := &fakeDriveUpload{id: id, name: meta.Name}
		if id == "" {
			up.parent = meta.Parents[0]
		}
		d.seq++
		session := fmt.Sprintf("s%d", d.seq)
		d.uploads[session] = up
		w.Header().Set("Location", "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&upload_id="+session)
	case r.Method == http.MethodGet && id == "":
		d.list(w, r)
	case r.Method == http.MethodPost:
		reply(d.view(d.add(meta.Parents[0], meta.Name, meta.MimeType, nil)))
	case r.Method == http.MethodPatch:
		f.trashed = meta.Trashed
		reply(d.view(f))
	case r.Method == http.MethodDelete:
		delete(d.files, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.body))
	}
}

func (d *fakeDrive) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if !strings.HasPrefix(q, "trashed = false and (") {
		d.t.Errorf("unexpected query %q", q)
	}
	var found []*fakeDriveFile
	for _, m := range driveParentRE.FindAllStringSubmatch(q, -1) {
		if m[1] != "root" && d.files[m[1]] == nil {
			driveError(w, 404, "notFound")
			return
		}
		for _, f := range d.files {
			if f.parent == m[1] && !d.hidden(f) {
				found = append(found, f)
			}
		}
	}
	if m := driveNameRE.FindStringSubmatch(q); m != nil {
		name := strings.NewReplacer(`\\`, `\`, `\'`, `'`).Replace(m[1])
		found = slices.DeleteFunc(found, func(f *fakeDriveFile) bool { return !strings.EqualFold(f.name, name) })
	}
	slices.SortFunc(found, func(a, b *fakeDriveFile) int { return strings.Compare(a.id, b.id) })
	// Small pages, so that every listing has to follow them.
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	size = min(size, 2)
	from, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	page := map[string]any{}
	files := []map[string]any{}
	for i := from; i < len(found) && i < from+size; i++ {
		files = append(files, d.view(found[i]))
	}
	if from+size < len(found) {
		page["nextPageToken"] = strconv.Itoa(from + size)
	}
	page["files"] = files
	_ = json.NewEncoder(w).Encode(page)
}

func (d *fakeDrive) serveUpload(w http.ResponseWriter, r *http.Request, session string) {
	up := d.uploads[session]
	if up == nil {
		driveError(w, 404, "notFound")
		return
	}
	if r.Header.Get("Authorization") != "" {
		d.t.Error("an upload session needs no access token")
	}
	span, total, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Content-Range"), "bytes "), "/")
	body, _ := io.ReadAll(r.Body)
	if first, last, ok := strings.Cut(span, "-"); ok {
		from, _ := strconv.Atoi(first)
		to, _ := strconv.Atoi(last)
		if from != len(up.body) || to-from+1 != len(body) {
			d.t.Errorf("chunk %s of %d bytes, but Google has %d", span, len(body), len(up.body))
		}
		up.body = append(up.body, body...)
	}
	if n, err := strconv.Atoi(total); err == nil && n == len(up.body) {
		f := d.files[up.id]
		if f == nil {
			f = d.add(up.parent, up.name, "application/octet-stream", nil)
		}
		f.body = up.body
		delete(d.uploads, session)
		_ = json.NewEncoder(w).Encode(d.view(f))
		return
	}
	d.incomplete(w, up)
}

func (d *fakeDrive) incomplete(w http.ResponseWriter, up *fakeDriveUpload) {
	if len(up.body) > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(up.body)-1))
	}
	w.WriteHeader(http.StatusPermanentRedirect)
}

func (d *fakeDrive) named(name string) []*fakeDriveFile {
	var out []*fakeDriveFile
	for _, f := range d.files {
		if f.name == name && !d.hidden(f) {
			out = append(out, f)
		}
	}
	return out
}

func gdriveWrite(t *testing.T, a Adapter, p, body string) {
	t.Helper()
	if err := a.Write(p, strings.NewReader(body)); err != nil {
		t.Fatalf("Write(%s): %v", p, err)
	}
}

func gdriveRead(t *testing.T, a Adapter, p string) string {
	t.Helper()
	rc, err := a.Read(p)
	if err != nil {
		t.Fatalf("Read(%s): %v", p, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGDriveRoundTrip(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	if files, err := g.List(""); err != nil || len(files) != 0 {
		t.Fatalf("List of a new destination = %v, %v", files, err)
	}
	// Sizes around the chunk size of 8, and a name that needs quoting.
	for i, size := range []int{0, 1, 7, 8, 9, 16, 50} {
		p := fmt.Sprintf(`job/it's \ %d/data.tar`, i)
		want := strings.Repeat("x", size)
		gdriveWrite(t, g, p, want)
		if got := gdriveRead(t, d.adapter(GDriveConfig{}), p); got != want {
			t.Errorf("%s: read %d bytes, want %d", p, len(got), size)
		}
		if fi, err := g.Stat(p); err != nil || fi.Size != int64(size) || fi.IsDir || fi.Path != p || fi.ModTime.IsZero() {
			t.Errorf("Stat(%s) = %+v, %v", p, fi, err)
		}
	}
	if n := len(d.named("Vault")); n != 1 {
		t.Errorf("%d base folders, want 1", n)
	}
	list, err := g.List("job")
	if err != nil || len(list) != 7 || !list[0].IsDir || list[0].Path != `job/it's \ 0` {
		t.Errorf("List(job) = %+v, %v", list, err)
	}
	if _, err := g.List("nope"); !IsNotExist(err) {
		t.Errorf("List of a missing folder = %v", err)
	}
	if _, err := g.Stat("job/nope"); !IsNotExist(err) {
		t.Errorf("Stat of a missing file = %v", err)
	}
	if _, err := g.Read("job"); err == nil || IsNotExist(err) {
		t.Errorf("Read of a folder = %v", err)
	}
	for _, p := range []string{"", "../x", "a/../../x", "a\xff", "a\x00"} {
		if err := g.Write(p, strings.NewReader("x")); err == nil {
			t.Errorf("Write(%q) was accepted", p)
		}
		if _, err := g.Read(p); err == nil {
			t.Errorf("Read(%q) was accepted", p)
		}
		if err := g.Delete(p); err == nil {
			t.Errorf("Delete(%q) was accepted", p)
		}
		if err := g.RemoveEmptyDir(p); err == nil {
			t.Errorf("RemoveEmptyDir(%q) was accepted", p)
		}
	}
	if _, err := g.List("../x"); err == nil {
		t.Error("List outside the base folder was accepted")
	}
}

func TestGDriveReadRange(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "pack", "0123456789")
	for _, tc := range []struct {
		off, n int64
		want   string
	}{{0, 4, "0123"}, {3, 2, "34"}, {8, 10, "89"}, {2, 0, ""}} {
		rc, err := g.ReadRange("pack", tc.off, tc.n)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != tc.want {
			t.Errorf("ReadRange(%d, %d) = %q, want %q", tc.off, tc.n, got, tc.want)
		}
	}
	for _, off := range []int64{10, -1} {
		if _, err := g.ReadRange("pack", off, 1); err == nil {
			t.Errorf("ReadRange at %d was accepted", off)
		}
	}
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("alt") == "media" {
			_, _ = io.WriteString(w, "0123456789")
			return true
		}
		return false
	}
	if _, err := g.ReadRange("pack", 3, 2); err == nil {
		t.Error("an answer that ignores the range was accepted")
	}
}

// Drive holds duplicates where a file system could not.
func TestGDriveDuplicates(t *testing.T) {
	d := newFakeDrive(t)
	base := d.add("root", "Vault", gdriveFolderType, nil)
	one := d.add(base.id, "job", gdriveFolderType, nil)
	two := d.add(base.id, "job", gdriveFolderType, nil)
	d.add(base.id, "JOB", gdriveFolderType, nil)
	d.add(one.id, "a", "x", []byte("old"))
	d.add(two.id, "a", "x", []byte("new"))
	d.add(two.id, "b", "x", []byte("b"))
	d.add(one.id, "bad/name", "x", nil)
	g := d.adapter(GDriveConfig{})
	list, err := g.List("job")
	if err != nil || len(list) != 2 || list[0].Path != "job/a" || list[1].Path != "job/b" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if got := gdriveRead(t, g, "job/a"); got != "new" {
		t.Errorf("read %q, want the newest", got)
	}
	gdriveWrite(t, g, "job/a", "newest")
	if files := d.named("a"); len(files) != 1 || string(files[0].body) != "newest" {
		t.Errorf("after a write there are %d files", len(files))
	}
	d.add(one.id, "b", "x", []byte("b2"))
	if err := g.Delete("job/b"); err != nil || len(d.named("b")) != 0 {
		t.Errorf("Delete = %v and left %d", err, len(d.named("b")))
	}
	if err := g.Delete("job/b"); !IsNotExist(err) {
		t.Errorf("second Delete = %v", err)
	}
}

func TestGDriveConcurrentWritesShareFolders(t *testing.T) {
	d := newFakeDrive(t)
	var wg sync.WaitGroup
	for i := range 8 {
		g := d.adapter(GDriveConfig{})
		wg.Go(func() {
			if err := g.Write(fmt.Sprintf("job/run/%d", i), strings.NewReader("x")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, name := range []string{"Vault", "job", "run"} {
		if n := len(d.named(name)); n != 1 {
			t.Errorf("%d folders %s, want 1", n, name)
		}
	}
}

func TestGDriveRemoveEmptyDir(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "job/run/f", "x")
	if err := g.RemoveEmptyDir("job/run"); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("a folder with a file: %v", err)
	}
	if err := g.Delete("job/run/f"); err != nil {
		t.Fatal(err)
	}
	run := d.named("run")[0]
	if err := g.Delete("job/run"); err != nil {
		t.Fatal(err)
	}
	// Drive would delete files of the user along with the folder.
	if !run.trashed || d.files[run.id] == nil {
		t.Error("the folder must go to the trash, not away for good")
	}
	if err := g.RemoveEmptyDir("job/run"); !IsNotExist(err) {
		t.Errorf("a folder that is gone: %v", err)
	}
	gdriveWrite(t, g, "job/run/f", "again")
	if got := gdriveRead(t, g, "job/run/f"); got != "again" {
		t.Errorf("read %q", got)
	}
}

// A backup and the cleanup of a deleted Job can work on one folder at the same
// time (#1101).
func TestGDriveKeepsAFolderThatIsWrittenTo(t *testing.T) {
	d := newFakeDrive(t)
	backup, cleanup := d.adapter(GDriveConfig{}), d.adapter(GDriveConfig{})
	gdriveWrite(t, cleanup, "job/old", "x")
	// The backup knows the folder from a read, which claims nothing.
	if _, err := backup.List("job"); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.Delete("job/old"); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.RemoveEmptyDir("job"); err != nil {
		t.Fatal(err)
	}
	gdriveWrite(t, backup, "job/new", "x")
	if len(d.named("new")) != 1 {
		t.Fatal("the file went into the trash")
	}
	// Now it writes to the folder, also when a search does not show its file yet.
	if err := backup.Delete("job/new"); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.RemoveEmptyDir("job"); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("a folder in use: %v", err)
	}
	gdriveWrite(t, backup, "job/new", "x")
	if len(d.named("new")) != 1 {
		t.Fatal("the file went into the trash")
	}
	if err := backup.Delete("job/new"); err != nil {
		t.Fatal(err)
	}
	_ = backup.Close()
	if err := cleanup.RemoveEmptyDir("job"); err != nil {
		t.Fatalf("a folder that nothing uses any more: %v", err)
	}
	// A search that lags behind still finds the folder in the trash.
	for _, f := range d.files {
		f.trashed = false
	}
	old := d.named("job")
	next := d.adapter(GDriveConfig{})
	gdriveWrite(t, next, "job/late", "x")
	if len(d.named("job")) != len(old)+1 {
		t.Error("the file went into a folder that Vault had trashed")
	}
}

// Google can take minutes to answer one adapter. The others still close, and stop
// waiting for their turn.
func TestGDriveCloseDoesNotWaitForAnotherAdapter(t *testing.T) {
	d := newFakeDrive(t)
	idle, waiting := d.adapter(GDriveConfig{}), d.adapter(GDriveConfig{})
	gdriveWrite(t, idle, "job/a", "x")
	gdriveFolders.step <- struct{}{} // another adapter is in a call
	defer func() { <-gdriveFolders.step }()
	wrote := make(chan error, 1)
	go func() { wrote <- waiting.Write("job/b", strings.NewReader("x")) }()
	closed := make(chan struct{})
	go func() { _, _ = idle.Close(), waiting.Close(); close(closed) }()
	for range 2 {
		select {
		case <-closed:
			closed = nil
		case err := <-wrote:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Write = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting")
		}
	}
}

// Another adapter can delete what this one remembers.
func TestGDriveForgetsStaleIDs(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "job/a", "one")
	delete(d.files, d.named("a")[0].id)
	d.add(d.named("job")[0].id, "a", "x", []byte("two"))
	if got := gdriveRead(t, g, "job/a"); got != "two" {
		t.Errorf("read %q", got)
	}
	for _, f := range d.files {
		delete(d.files, f.id)
	}
	gdriveWrite(t, g, "job/a", "three")
	if got := gdriveRead(t, g, "job/a"); got != "three" {
		t.Errorf("read %q", got)
	}
	// In the trash, the folder still takes uploads but hides them.
	d.named("job")[0].trashed = true
	err := g.Write("job/b", strings.NewReader("x"))
	if !classify(err) {
		t.Fatalf("a write into the trash = %v, want a retryable error", err)
	}
	gdriveWrite(t, g, "job/b", "x")
	if len(d.named("b")) != 1 {
		t.Error("the second write is not visible")
	}
}

func isPut(r *http.Request) bool { return r.Method == http.MethodPut }

func TestGDriveUploadResumes(t *testing.T) {
	const body = "0123456789abcdefghijklmnop"
	session := func(d *fakeDrive) *fakeDriveUpload {
		for _, up := range d.uploads {
			return up
		}
		return nil
	}
	for name, fault := range map[string]func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool{
		"server error before the chunk": func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool {
			if n == 2 {
				w.WriteHeader(503)
			}
			return n == 2
		},
		"only part of a chunk arrives": func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool {
			if n == 2 {
				part := make([]byte, 3)
				_, _ = io.ReadFull(r.Body, part)
				up := session(d)
				up.body = append(up.body, part...)
				d.incomplete(w, up)
			}
			return n == 2
		},
		"answer to a stored chunk is lost": func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool {
			if n == 2 {
				got, _ := io.ReadAll(r.Body)
				up := session(d)
				up.body = append(up.body, got...)
				w.WriteHeader(500)
			}
			return n == 2
		},
		"answer to the last chunk is lost": func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool {
			if n == 4 {
				got, _ := io.ReadAll(r.Body)
				up := session(d)
				up.body = append(up.body, got...)
				w.WriteHeader(502)
			}
			return n == 4
		},
		"rate limit": func(d *fakeDrive, w http.ResponseWriter, r *http.Request, n int) bool {
			if n < 4 {
				driveError(w, 403, "userRateLimitExceeded")
			}
			return n < 4
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDrive(t)
			n := 0
			d.hook = func(w http.ResponseWriter, r *http.Request) bool {
				if !isPut(r) {
					return false
				}
				n++
				return fault(d, w, r, n)
			}
			g := d.adapter(GDriveConfig{})
			gdriveWrite(t, g, "f", body)
			if got := gdriveRead(t, g, "f"); got != body {
				t.Errorf("read %q", got)
			}
		})
	}
}

func TestGDriveUploadFailures(t *testing.T) {
	respond := func(code int, reason string) func(d *fakeDrive, w http.ResponseWriter, r *http.Request) {
		return func(_ *fakeDrive, w http.ResponseWriter, _ *http.Request) { driveError(w, code, reason) }
	}
	for name, tc := range map[string]struct {
		put   func(d *fakeDrive, w http.ResponseWriter, r *http.Request)
		retry bool
		check func(error) bool
	}{
		"Drive is full":           {respond(403, "storageQuotaExceeded"), false, IsNoSpace},
		"server stays down":       {respond(503, "backendError"), true, nil},
		"no progress":             {func(d *fakeDrive, w http.ResponseWriter, _ *http.Request) { d.incomplete(w, &fakeDriveUpload{}) }, true, nil},
		"session lost":            {respond(404, "notFound"), false, func(err error) bool { return errors.Is(err, errGDriveSessionLost) && !IsNotExist(err) }},
		"finished too early":      {func(_ *fakeDrive, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":"x"}`) }, false, nil},
		"answer that is not JSON": {func(_ *fakeDrive, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `<html>`) }, true, nil},
		"range that is no number": {func(_ *fakeDrive, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Range", "bytes=x")
			w.WriteHeader(308)
		}, false, nil},
		"more than was sent": {func(_ *fakeDrive, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Range", "bytes=0-99")
			w.WriteHeader(308)
		}, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDrive(t)
			g := d.adapter(GDriveConfig{})
			gdriveWrite(t, g, "f", "old")
			d.hook = func(w http.ResponseWriter, r *http.Request) bool {
				if isPut(r) {
					tc.put(d, w, r)
				}
				return isPut(r)
			}
			err := g.Write("f", strings.NewReader("a longer new content"))
			if err == nil || classify(err) != tc.retry || (tc.check != nil && !tc.check(err)) {
				t.Errorf("err = %v (retryable %v)", err, classify(err))
			}
			if strings.Contains(fmt.Sprint(err), "upload_id") {
				t.Errorf("the error shows the upload session: %v", err)
			}
			d.hook = nil
			if got := gdriveRead(t, g, "f"); got != "old" {
				t.Errorf("a failed upload changed the file to %q", got)
			}
		})
	}
}

// A source that fails must not leave a file that looks complete.
func TestGDriveUploadSourceFails(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	broken := errors.New("disk error")
	for _, n := range []int{0, 5, 8, 20} {
		err := g.Write("f", io.MultiReader(strings.NewReader(strings.Repeat("x", n)), &failingReader{broken}))
		if !errors.Is(err, broken) {
			t.Errorf("after %d bytes: %v", n, err)
		}
	}
	if len(d.named("f")) != 0 {
		t.Error("a partial file is visible")
	}
}

type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestGDriveDamagedUploadIsDeleted(t *testing.T) {
	d := newFakeDrive(t)
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if !isPut(r) {
			return false
		}
		f := d.add("root", "f", "x", []byte("damaged"))
		_ = json.NewEncoder(w).Encode(d.view(f))
		return true
	}
	err := d.adapter(GDriveConfig{}).Write("f", strings.NewReader("content"))
	if !classify(err) || len(d.named("f")) != 0 {
		t.Errorf("err = %v, %d files left", err, len(d.named("f")))
	}
}

func TestGDriveRetriesThroughMiddleware(t *testing.T) {
	d := newFakeDrive(t)
	puts := 0
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if isPut(r) {
			puts++
			if puts == 2 { // the session expires in the middle
				driveError(w, 410, "gone")
				return true
			}
		}
		return false
	}
	a := withRetry(d.adapter(GDriveConfig{}), RetryPolicy{MaxAttempts: 3}, nil)
	const body = "0123456789abcdef"
	err := a.WriteFrom("f", func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := gdriveRead(t, a, "f"); got != body {
		t.Errorf("read %q", got)
	}
}

func TestGDriveTokens(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "f", "x")
	if d.grants != 1 {
		t.Errorf("%d access tokens for one adapter, want 1", d.grants)
	}
	// Google refuses the token before it expires.
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") == "Bearer access-1" {
			driveError(w, 401, "authError")
			return true
		}
		return false
	}
	if _, err := g.Stat("f"); err != nil || d.grants != 2 {
		t.Errorf("Stat = %v after %d tokens", err, d.grants)
	}
	for answer, check := range map[string]func(error) bool{
		`{"error":"invalid_grant","error_description":"revoked"}`: func(err error) bool { return errors.Is(err, errGDriveReconnect) && !classify(err) },
		`{"error":"invalid_client"}`:                              func(err error) bool { return strings.Contains(err.Error(), "TVs and Limited Input") },
		`<html>`:                                                  func(err error) bool { return !classify(err) },
	} {
		d.hook = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, answer)
			return true
		}
		if err := d.adapter(GDriveConfig{}).TestConnection(); err == nil || !check(err) {
			t.Errorf("%s: %v", answer, err)
		}
	}
	for _, body := range []string{`{}`, `x`} {
		d.hook = func(w http.ResponseWriter, _ *http.Request) bool { _, _ = io.WriteString(w, body); return true }
		if _, err := d.adapter(GDriveConfig{}).Stat("f"); err == nil {
			t.Errorf("the token answer %s was accepted", body)
		}
	}
}

func TestGDriveErrorsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		code            int
		reason          string
		retry, gone, no bool
	}{
		{403, "storageQuotaExceeded", false, false, true},
		{403, "rateLimitExceeded", true, false, false},
		{429, "", true, false, false},
		{500, "backendError", true, false, false},
		{404, "notFound", false, true, false},
		{403, "accessNotConfigured", false, false, false},
	} {
		d := newFakeDrive(t)
		d.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.URL.Path, "/drive/") {
				driveError(w, tc.code, tc.reason)
				return true
			}
			return false
		}
		_, err := d.adapter(GDriveConfig{}).Stat("f")
		if err == nil || classify(err) != tc.retry || errors.Is(err, fs.ErrNotExist) != tc.gone || IsNoSpace(err) != tc.no {
			t.Errorf("%d %s: %v", tc.code, tc.reason, err)
		}
	}
}

func TestGDriveMalwareWarning(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "f", "archive")
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		if q.Get("alt") == "media" && q.Get("acknowledgeAbuse") == "" {
			driveError(w, 403, "cannotDownloadAbusiveFile")
			return true
		}
		return false
	}
	if got := gdriveRead(t, g, "f"); got != "archive" {
		t.Errorf("read %q", got)
	}
}

func TestGDriveTestConnectionCleansUp(t *testing.T) {
	d := newFakeDrive(t)
	if err := d.adapter(GDriveConfig{}).TestConnection(); err != nil {
		t.Fatal(err)
	}
	for _, f := range d.files {
		if f.mime != gdriveFolderType {
			t.Errorf("the test left %s", f.name)
		}
	}
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("alt") == "media" {
			_, _ = io.WriteString(w, "other")
			return true
		}
		return false
	}
	if err := d.adapter(GDriveConfig{}).TestConnection(); err == nil {
		t.Error("other content was accepted")
	}
}

func TestGDriveCapacity(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	for about, want := range map[string]Capacity{
		`{"limit":"100","usage":"30"}`: {TotalBytes: 100, UsedBytes: 30, FreeBytes: 70},
		`{"limit":"10","usage":"30"}`:  {TotalBytes: 10, UsedBytes: 30},
		`{"usage":"30"}`:               {UsedBytes: 30},
	} {
		d.about = about
		got, err := g.GetCapacity(t.Context())
		if err != nil || got.TotalBytes != want.TotalBytes || got.UsedBytes != want.UsedBytes || got.FreeBytes != want.FreeBytes || got.Source != "gdrive-about" {
			t.Errorf("%s: %+v, %v", about, got, err)
		}
	}
	d.about = "x"
	if _, err := g.GetCapacity(t.Context()); err == nil {
		t.Error("a broken answer was accepted")
	}
}

func TestGDriveStopsWithItsContext(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "f", "x")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.ListContext(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext = %v", err)
	}
	if _, err := g.ReadContext(ctx, "f"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadContext = %v", err)
	}
	if err := g.wait(ctx, 1); err == nil {
		g.backoff = func(int) time.Duration { return time.Hour }
		if err := g.wait(ctx, 1); !errors.Is(err, context.Canceled) {
			t.Errorf("wait = %v", err)
		}
	}
	_ = g.Close()
	if err := g.Write("g", strings.NewReader("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Write after Close = %v", err)
	}
}

func TestGDriveBoundedMetadata(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	for i := range 3 {
		gdriveWrite(t, g, fmt.Sprintf("job/%d", i), "x")
	}
	m := newMetadataAdapter(g, Options{MetadataProbeLimit: 3})
	if files, err := m.List("job"); err != nil || len(files) != 3 {
		t.Errorf("List = %v, %v", files, err)
	}
	if fi, err := m.Stat("job/1"); err != nil || fi.Size != 1 {
		t.Errorf("Stat = %+v, %v", fi, err)
	}
	m = newMetadataAdapter(g, Options{MetadataProbeLimit: 2})
	if _, err := m.List("job"); !errors.Is(err, errBoundedMetadataUnavailable) {
		t.Errorf("List over the limit = %v", err)
	}
}

func useGDriveClient(t *testing.T, id, secret string) {
	t.Helper()
	oldID, oldSecret := gdriveClientID, gdriveClientSecret
	gdriveClientID, gdriveClientSecret = id, secret
	t.Cleanup(func() { gdriveClientID, gdriveClientSecret = oldID, oldSecret })
}

func TestGDriveConfig(t *testing.T) {
	useGDriveClient(t, "", "")
	for name, cfg := range map[string]string{
		"no client at all":  `{"refresh_token":"r"}`,
		"half a client":     `{"client_id":"i","refresh_token":"r"}`,
		"not connected":     `{"client_id":"i","client_secret":"s"}`,
		"folder outside":    `{"client_id":"i","client_secret":"s","refresh_token":"r","base_path":"../x"}`,
		"backslash":         `{"client_id":"i","client_secret":"s","refresh_token":"r","base_path":"a\\\\b"}`,
		"config of no type": `[]`,
	} {
		if _, err := NewAdapter("gdrive", cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if GDriveBuiltInClient() {
		t.Error("a build without a client reports one")
	}
	useGDriveClient(t, "vault-id", "vault-secret")
	g, err := NewGDriveAdapter(GDriveConfig{RefreshToken: "r", BasePath: "/a/b/"})
	if err != nil || !GDriveBuiltInClient() {
		t.Fatal(err)
	}
	if g.config.ClientID != "vault-id" || g.config.ClientSecret != "vault-secret" || strings.Join(g.base, "/") != "a/b" {
		t.Errorf("config = %+v, base %v", g.config, g.base)
	}
	// Names that Windows refuses for its own files, and `vault recover` must open.
	for folder, want := range map[string]string{"": "Vault", ".": "Vault", " /a/./b/ ": "a/b", "Vault:home/CON": "Vault:home/CON", "../x": "../x"} {
		if got := GDriveFolder(folder); got != want {
			t.Errorf("GDriveFolder(%q) = %q, want %q", folder, got, want)
		}
	}
	if d := g.backoff(1); d < 2*time.Second || g.backoff(5) < 32*time.Second {
		t.Errorf("the first wait is %v", d)
	}
}

func TestGDriveSignIn(t *testing.T) {
	cfg := GDriveConfig{ClientID: "id", ClientSecret: "secret"}
	var form url.Values
	code, answer := 200, ""
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		form = r.PostForm
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}
	answer = `{"device_code":"dev","user_code":"ABCD-EFGH","verification_url":"https://www.google.com/device","expires_in":1800}`
	auth, err := StartGDriveAuth(t.Context(), client, cfg)
	if err != nil || auth.UserCode != "ABCD-EFGH" || auth.Interval != 5 {
		t.Fatalf("start = %+v, %v", auth, err)
	}
	if form.Get("scope") != gdriveScope || form.Get("client_id") != "id" {
		t.Errorf("sent %v", form)
	}
	answer = `{"device_code":"dev","user_code":"A","verification_url":"javascript:alert(1)"}`
	if _, err := StartGDriveAuth(t.Context(), client, cfg); err == nil {
		t.Error("a URL that is not https was accepted")
	}
	code, answer = 403, `{"error_code":"rate_limit_exceeded"}`
	if _, err := StartGDriveAuth(t.Context(), client, cfg); err == nil || !strings.Contains(err.Error(), "rate_limit_exceeded") {
		t.Errorf("rate limit = %v", err)
	}
	for _, tc := range []struct {
		code               int
		answer, state, tok string
		fails              bool
	}{
		{428, `{"error":"authorization_pending"}`, GDriveAuthPending, "", false},
		{403, `{"error":"slow_down"}`, GDriveAuthSlowDown, "", false},
		{403, `{"error":"access_denied"}`, GDriveAuthDenied, "", false},
		{400, `{"error":"expired_token"}`, GDriveAuthExpired, "", false},
		{401, `{"error":"invalid_client"}`, "", "", true},
		{503, ``, "", "", true},
		{200, `{"access_token":"a"}`, "", "", true},
		{200, `{"refresh_token":"r","scope":"openid"}`, "", "", true},
		{200, `{"refresh_token":"r","scope":"` + gdriveScope + `"}`, GDriveAuthConnected, "r", false},
	} {
		code, answer = tc.code, tc.answer
		state, tok, err := PollGDriveAuth(t.Context(), client, cfg, "dev")
		if state != tc.state || tok != tc.tok || (err != nil) != tc.fails {
			t.Errorf("%s: %q %q %v", tc.answer, state, tok, err)
		}
	}
	if form.Get("device_code") != "dev" || form.Get("client_secret") != "secret" {
		t.Errorf("sent %v", form)
	}
	useGDriveClient(t, "", "")
	if _, err := StartGDriveAuth(t.Context(), client, GDriveConfig{}); err == nil {
		t.Error("start without a client was accepted")
	}
	if _, _, err := PollGDriveAuth(t.Context(), client, GDriveConfig{}, "dev"); err == nil {
		t.Error("poll without a client was accepted")
	}
	down := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
	if _, err := StartGDriveAuth(t.Context(), down, cfg); !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "http") {
		t.Errorf("no connection = %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Nothing above retries Write, because its reader can be read only once.
func TestGDriveWriteWaitsOutFailures(t *testing.T) {
	d := newFakeDrive(t)
	failures := 0
	d.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if isPut(r) || failures == 0 {
			return false
		}
		failures--
		driveError(w, 503, "backendError")
		return true
	}
	g := d.adapter(GDriveConfig{})
	failures = 3
	gdriveWrite(t, g, "job/manifest.json", "content")
	if got := gdriveRead(t, g, "job/manifest.json"); got != "content" {
		t.Errorf("read %q", got)
	}
	failures = 1000
	if err := g.Write("f", strings.NewReader("x")); !classify(err) || failures != 1000-gdrivePrepareAttempts {
		t.Errorf("err = %v after %d requests", err, 1000-failures)
	}
}

// brokenStream fails the way a reset HTTP/2 stream does, which is no net.Error.
type brokenStream struct{ sent bool }

var errStreamReset = errors.New("stream error: stream ID 7; INTERNAL_ERROR; received from peer")

func (b *brokenStream) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errStreamReset
	}
	b.sent = true
	return copy(p, "half"), nil
}

func TestGDriveBrokenConnectionsAreRetryable(t *testing.T) {
	d := newFakeDrive(t)
	g := d.adapter(GDriveConfig{})
	gdriveWrite(t, g, "f", "half and half")
	g.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("alt") == "media" {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(&brokenStream{})}, nil
		}
		return nil, errStreamReset
	})}
	if _, err := g.List(""); !IsTransient(err) || !errors.Is(err, errStreamReset) {
		t.Errorf("List = %v", err)
	}
	rc, err := g.Read("f")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if got, err := io.ReadAll(rc); string(got) != "half" || !IsTransient(err) {
		t.Errorf("read %q, %v", got, err)
	}
}
