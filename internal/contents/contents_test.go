package contents_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

const (
	dir        = "job/run/plex"
	passphrase = "correct horse"
	listing    = engine.ListingSuffix
	index      = engine.IndexSuffix
)

var errDropped = errors.New("connection dropped")

// store is a local Destination that counts open readers. A read of the file
// named drop fails after dropAfter bytes; a read of refuse does not open.
type store struct {
	storage.Adapter
	t            *testing.T
	open, opened int
	drop, refuse string
	dropAfter    int64
}

func newStore(t *testing.T) *store {
	t.Helper()
	return &store{Adapter: storage.NewLocalAdapter(t.TempDir()), t: t}
}

func (s *store) Read(p string) (io.ReadCloser, error) {
	if s.refuse != "" && strings.HasSuffix(p, s.refuse) {
		return nil, errDropped
	}
	rc, err := s.Adapter.Read(p)
	if err != nil {
		return nil, err
	}
	s.open++
	s.opened++
	var r io.Reader = rc
	if s.drop != "" && strings.HasSuffix(p, s.drop) {
		r = io.MultiReader(io.LimitReader(rc, s.dropAfter), dropped{})
	}
	return &countedReader{Reader: r, close: func() error { s.open--; return rc.Close() }}, nil
}

type dropped struct{}

func (dropped) Read([]byte) (int, error) { return 0, errDropped }

type countedReader struct {
	io.Reader
	close func() error
}

func (r *countedReader) Close() error { return r.close() }

func (s *store) put(name string, body []byte) {
	s.t.Helper()
	if err := s.Write(dir+"/"+name, bytes.NewReader(body)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store) seal(plain []byte) []byte {
	s.t.Helper()
	enc, err := crypto.EncryptReader(passphrase, bytes.NewReader(plain))
	if err != nil {
		s.t.Fatal(err)
	}
	defer enc.Close()
	sealed, err := io.ReadAll(enc)
	if err != nil {
		s.t.Fatal(err)
	}
	return sealed
}

func (s *store) item(pass string) *contents.Item {
	s.t.Helper()
	it, err := contents.OpenItem(s, dir, pass)
	if err != nil {
		s.t.Fatal(err)
	}
	return it
}

func (s *store) checkClosed() {
	s.t.Helper()
	if s.open != 0 {
		s.t.Errorf("%d of %d readers left open", s.open, s.opened)
	}
}

func sidecar(files ...engine.TarIndexEntry) []byte {
	b, err := json.Marshal(engine.TarIndex{Version: 1, Files: files})
	if err != nil {
		panic(err)
	}
	return b
}

func file(p string) engine.TarIndexEntry { return engine.TarIndexEntry{Path: p, Size: 3} }

func paths(files []engine.TarIndexEntry) string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Path)
	}
	return strings.Join(out, ",")
}

// Each way a listing can fail is told apart, and none leaves a reader open.
func TestIndexTellsFaultsApart(t *testing.T) {
	t.Parallel()
	const name = "data.tar" + listing
	good := sidecar(file("a.txt"))
	kinds := []error{contents.ErrMissing, contents.ErrNoPassphrase, contents.ErrWrongPassphrase, contents.ErrCorrupt, errDropped}
	for title, tc := range map[string]struct {
		plain, sealed bool
		body          func(*store) []byte
		pass          string
		drop          int64 // the storage fails after this many bytes
		refuse        bool
		want          error
	}{
		"plain":                      {plain: true},
		"encrypted":                  {sealed: true, pass: passphrase},
		"plain with a passphrase":    {plain: true, pass: passphrase},
		"missing":                    {want: contents.ErrMissing},
		"no passphrase":              {sealed: true, want: contents.ErrNoPassphrase},
		"wrong passphrase":           {sealed: true, pass: "wrong", want: contents.ErrWrongPassphrase},
		"not JSON":                   {plain: true, body: func(*store) []byte { return []byte("{nope") }, want: contents.ErrCorrupt},
		"unknown version":            {plain: true, body: func(*store) []byte { return []byte(`{"version":99}`) }, want: contents.ErrCorrupt},
		"empty":                      {plain: true, body: func(*store) []byte { return nil }, want: contents.ErrCorrupt},
		"not an age file":            {sealed: true, pass: passphrase, body: func(*store) []byte { return []byte("not age") }, want: contents.ErrCorrupt},
		"encrypted, not JSON":        {sealed: true, pass: passphrase, body: func(s *store) []byte { return s.seal([]byte("{nope")) }, want: contents.ErrCorrupt},
		"encrypted, cut short":       {sealed: true, pass: passphrase, body: func(s *store) []byte { b := s.seal(good); return b[:len(b)-5] }, want: contents.ErrCorrupt},
		"storage refuses":            {plain: true, refuse: true, want: errDropped},
		"storage fails while read":   {plain: true, drop: 5, want: errDropped},
		"storage fails in header":    {sealed: true, pass: passphrase, drop: 5, want: errDropped},
		"storage fails in encrypted": {sealed: true, pass: passphrase, drop: int64(len(good)) + 100, want: errDropped},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			s.put("config.json", []byte("{}"))
			stored := name
			if tc.sealed {
				stored += ".age"
			}
			if tc.plain || tc.sealed {
				body := good
				switch {
				case tc.body != nil:
					body = tc.body(s)
				case tc.sealed:
					body = s.seal(good)
				}
				s.put(stored, body)
			}
			if tc.refuse {
				s.refuse = stored
			}
			if tc.drop > 0 {
				s.drop, s.dropAfter = stored, tc.drop
			}
			idx, err := s.item(tc.pass).Index(name)
			if tc.want == nil && (err != nil || paths(idx.Files) != "a.txt") {
				t.Errorf("index = %+v, %v", idx, err)
			}
			for _, kind := range kinds {
				if got, want := errors.Is(err, kind), kind == tc.want; got != want {
					t.Errorf("errors.Is(%v, %v) = %v", err, kind, got)
				}
			}
			s.checkClosed()
		})
	}
}

func TestOpenClosesTheStorageReader(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	s.put("database.sql", []byte("plain"))
	s.put("config.json.age", s.seal([]byte("secret")))
	it := s.item(passphrase)
	for name, want := range map[string]string{"database.sql": "plain", "config.json": "secret", "config.json.age": "secret"} {
		rc, err := it.Open(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := io.ReadAll(rc)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
		if s.open != 1 {
			t.Errorf("%s: %d readers open, want 1", name, s.open)
		}
		if err := rc.Close(); err != nil {
			t.Error(err)
		}
		s.checkClosed()
	}
	if rc, err := it.Open("absent"); rc != nil || !errors.Is(err, contents.ErrMissing) {
		t.Errorf("absent = %v, %v", rc, err)
	}
}

func TestOpenItem(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if _, err := contents.OpenItem(s, dir, ""); !storage.IsNotExist(err) {
		t.Errorf("absent directory = %v, want not-exist", err)
	}
	for _, name := range []string{
		"volume_1.tar.gz" + listing + ".age", "volume_0.tar.zst" + listing, "volume_0.tar" + index,
		"unrelated" + listing, listing, "config.json", "sub/data.tar" + listing,
	} {
		s.put(name, []byte("x"))
	}
	it := s.item("")
	if got, want := it.Sidecars(listing), []string{"volume_0.tar.zst" + listing, "volume_1.tar.gz" + listing + ".age"}; !slices.Equal(got, want) {
		t.Errorf("listings = %v, want %v", got, want)
	}
	if got := it.Sidecars(index); !slices.Equal(got, []string{"volume_0.tar" + index}) {
		t.Errorf("indexes = %v", got)
	}
	if got := len(it.Files()); got != 6 {
		t.Errorf("%d files, want 6 without the directory", got)
	}
	var none contents.Item
	if _, err := none.Volumes(); !errors.Is(err, contents.ErrMissing) || len(none.Files()) != 0 {
		t.Errorf("the zero Item = %v", err)
	}
}

func TestVolumes(t *testing.T) {
	t.Parallel()
	const body = `[{"source":"/mnt/user/appdata/plex","destination":"/config","backed_up":true,"archive":"volume_0.tar"}]`
	for title, tc := range map[string]struct {
		name, body, pass string
		seal             bool
		want             error
	}{
		"plain":            {name: "volumes.json", body: body},
		"encrypted":        {name: "volumes.json.age", body: body, seal: true, pass: passphrase},
		"older backup":     {name: "config.json", body: "{}", want: contents.ErrMissing},
		"corrupt":          {name: "volumes.json", body: "{", want: contents.ErrCorrupt},
		"no passphrase":    {name: "volumes.json.age", body: body, seal: true, want: contents.ErrNoPassphrase},
		"wrong passphrase": {name: "volumes.json.age", body: body, seal: true, pass: "wrong", want: contents.ErrWrongPassphrase},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			data := []byte(tc.body)
			if tc.seal {
				data = s.seal(data)
			}
			s.put(tc.name, data)
			vols, err := s.item(tc.pass).Volumes()
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (len(vols) != 1 || vols[0].Destination != "/config" || !vols[0].BackedUp) {
				t.Errorf("volumes = %+v", vols)
			}
			s.checkClosed()
		})
	}
}

func TestVolumeFiles(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	link := func(p string) engine.TarIndexEntry { return engine.TarIndexEntry{Path: p, IsSymlink: true} }
	s.put("volume_0.tar"+listing, sidecar(file("app.yml"), link("cache"), link("latest")))
	s.put("volume_1.tar"+listing+".age", s.seal(sidecar(file("tmp/x"))))
	s.put("volume_2.tar"+listing, sidecar(file("localtime")))
	s.put("volume_4.tar"+listing, []byte("{"))
	s.put("volume_7.tar.zst"+listing, sidecar(file("z")))
	volumes := []contents.Volume{
		{Destination: "/config", BackedUp: true, Archive: "volume_0.tar"},
		{Destination: "/config/cache", BackedUp: true, Archive: "volume_1.tar"},
		{Destination: "/etc/localtime", BackedUp: true, Archive: "volume_2.tar", IsFile: true},
		{Destination: "/data", BackedUp: true, Archive: "volume_3.tar"},
		{Destination: "/bad", BackedUp: true, Archive: "volume_4.tar"},
		{Destination: "/media", SkipReason: "excluded"},
		{BackedUp: true, Archive: "volume_6.tar"},
		{Destination: "/gz", BackedUp: true, Archive: "volume_7.tar.gz"},
	}
	want := []struct {
		dest, files string
		err         error
	}{
		// A restore of /config/cache takes it from the deeper mount.
		{dest: "/config", files: "/config/app.yml,/config/latest"},
		{dest: "/config/cache", files: "/config/cache/tmp/x"},
		{dest: "/etc/localtime", files: "/etc/localtime"},
		{dest: "/data", err: contents.ErrMissing},
		{dest: "/bad", err: contents.ErrCorrupt},
		// Another chain step may have used another compression.
		{dest: "/gz", files: "/gz/z"},
	}
	got := s.item(passphrase).VolumeFiles(volumes, listing)
	if len(got) != len(want) {
		t.Fatalf("%d volumes, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if g := got[i]; g.Volume.Destination != w.dest || paths(g.Files) != w.files || !errors.Is(g.Err, w.err) {
			t.Errorf("volume %d = %s %s %v, want %+v", i, g.Volume.Destination, paths(g.Files), g.Err, w)
		}
	}
	s.checkClosed()
}
