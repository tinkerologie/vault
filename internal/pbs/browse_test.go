package pbs_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// downloads records what a reader session fetches.
type downloads struct {
	mu     sync.Mutex
	chunks int
	files  []string
}

func watchDownloads(srv *pbstest.Server) *downloads {
	d := &downloads{}
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		switch r.URL.Path {
		case "/chunk":
			d.chunks++
		case "/download":
			d.files = append(d.files, r.URL.Query().Get("file-name"))
		}
		return false
	})
	return d
}

// take returns the number of chunks and the files since the last call.
func (d *downloads) take() (chunks int, files string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	chunks, files = d.chunks, strings.Join(d.files, " ")
	d.chunks, d.files = 0, nil
	return chunks, files
}

const (
	manyFolders = 300
	manyFiles   = 400 // in each folder
)

// manyTree has 120,000 small files in nested folders, and three large files.
func manyTree(_ context.Context, w *pbs.TreeWriter) error {
	folder := func(p string) error { return w.Add(pbs.Entry{Path: p, Mode: fs.ModeDir | 0o755}, nil) }
	if err := folder("."); err != nil {
		return err
	}
	for i := range 3 {
		if err := w.Add(pbs.Entry{Path: fmt.Sprintf("big%d", i), Mode: 0o600, Size: 24 << 20}, bytes.NewReader(random(byte(i), 24<<20))); err != nil {
			return err
		}
	}
	for d := range manyFolders {
		if d%10 == 0 {
			if err := folder(fmt.Sprintf("d%02d", d/10)); err != nil {
				return err
			}
		}
		dir := fmt.Sprintf("d%02d/sub%d", d/10, d%10)
		if err := folder(dir); err != nil {
			return err
		}
		for f := range manyFiles {
			text := fmt.Sprintf("%d %d", d, f)
			if err := w.Add(pbs.Entry{Path: fmt.Sprintf("%s/a file with an ordinary name %d.txt", dir, f), Mode: 0o644, Size: int64(len(text))}, strings.NewReader(text)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Listing reads each chunk of the metadata once and nothing else. Reading some
// files reads only their chunks on top of that (#1120).
func TestReadingSomeFilesDownloadsOnlyTheirChunks(t *testing.T) {
	srv, tgt := newFake(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "a", manyTree)
	must(t, err)
	must(t, b.Commit(t.Context()))
	got := watchDownloads(srv)
	s := open(t, c, ref)
	a, err := s.OpenArchive(t.Context(), "a")
	must(t, err)

	entries := 0
	must(t, a.WalkSome(t.Context(), func(pbs.Entry, io.Reader) error { entries++; return nil }))
	metadata, files := got.take()
	if want := 1 + 3 + manyFolders/10 + manyFolders + manyFolders*manyFiles; entries != want {
		t.Errorf("%d entries, want %d", entries, want)
	}
	if strings.Contains(files, "ppxar") {
		t.Errorf("listing downloaded the index of the contents: %s", files)
	}
	// 120,000 entries need about 18 MiB of metadata, in chunks of about 4 MiB.
	if metadata < 2 || metadata > 18 {
		t.Errorf("listing downloaded %d chunks", metadata)
	}
	t.Logf("%d entries, %d metadata chunks", entries, metadata)

	type walk func(context.Context, func(pbs.Entry, io.Reader) error) error
	read := func(walk walk, want string) int {
		t.Helper()
		found := false
		must(t, walk(t.Context(), func(e pbs.Entry, content io.Reader) error {
			if e.Path != want {
				return nil
			}
			found = true
			data, err := io.ReadAll(content)
			if err == nil && int64(len(data)) != e.Size {
				t.Errorf("%s has %d bytes, want %d", want, len(data), e.Size)
			}
			return err
		}))
		if !found {
			t.Errorf("no %s", want)
		}
		chunks, _ := got.take()
		return chunks - metadata
	}
	if n := read(a.WalkSome, "d17/sub3/a file with an ordinary name 77.txt"); n < 1 || n > 2 {
		t.Errorf("a small file took %d chunks", n)
	}
	some, all := read(a.WalkSome, "big1"), read(a.Walk, "big1")
	t.Logf("a file of 24 MiB took %d chunks, and %d with read ahead", some, all)
	if some < 2 || some >= all {
		t.Errorf("a file of 24 MiB took %d chunks, and %d with read ahead", some, all)
	}
}

// ArchiveFiles names the content of an archive, so that a reviewer can tell
// whether it is still the same.
func TestArchiveFiles(t *testing.T) {
	_, tgt := newFake(t)
	c := connect(t, tgt.cfg)
	ref := newRef(t)
	list := func(text string) []pbs.ArchiveFile {
		t.Helper()
		b := begin(t, c, ref)
		_, err := b.AddArchive(t.Context(), "a", func(_ context.Context, w *pbs.TreeWriter) error {
			if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
				return err
			}
			return w.Add(pbs.Entry{Path: "f", Mode: 0o644, Size: int64(len(text))}, strings.NewReader(text))
		})
		must(t, err)
		must(t, b.Commit(t.Context()))
		s := open(t, c, ref)
		files, err := s.ArchiveFiles("a")
		must(t, err)
		_, err = s.ArchiveFiles("other")
		wantErr(t, err, fs.ErrNotExist)
		ref.Time++
		return files
	}
	one, two := list("one"), list("two")
	if len(one) != 2 || one[0].Name != "a.mpxar.didx" || one[1].Name != "a.ppxar.didx" || one[0].Size <= 0 || len(one[0].Checksum) != 64 {
		t.Errorf("files = %+v", one)
	}
	if one[1] == two[1] {
		t.Error("other contents have the same checksum")
	}
}

// One entry with endless metadata, or a path without end, must not fill the
// memory (#1120).
func TestEndlessEntriesAreRefused(t *testing.T) {
	header := func(raw []byte, kind, content uint64) []byte {
		return binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(raw, kind), content+16)
	}
	entry := func(raw []byte, mode uint64) []byte {
		raw = header(raw, 0xd5956474e588acef, 40)
		raw = binary.LittleEndian.AppendUint64(raw, mode)
		return append(raw, make([]byte, 32)...)
	}
	const folder = 0o040755
	for name, tc := range map[string]struct {
		stream func() []byte
		want   string
	}{
		"prelude": {func() []byte {
			raw := binary.LittleEndian.AppendUint64(header(nil, 0x730f6c75df16a40d, 8), 2)
			return header(raw, 0xe309d79d9f7b771b, 1<<50)
		}, "too large"},
		"attributes": {func() []byte {
			raw := entry(nil, folder)
			value := append([]byte("user.x\x00"), make([]byte, 60_000)...)
			for range 1200 {
				raw = append(header(raw, 0x0dab0229b57dcd03, uint64(len(value))), value...)
			}
			return raw
		}, "too large"},
		"nested folders": {func() []byte {
			raw := entry(nil, folder)
			part := append(bytes.Repeat([]byte("n"), 250), 0)
			for range 400 {
				raw = append(header(raw, 0x16701121063917b3, uint64(len(part))), part...)
				raw = entry(raw, folder)
			}
			return raw
		}, "path"},
	} {
		t.Run(name, func(t *testing.T) {
			a := hostileArchive(t, func([]byte) []byte { return tc.stream() })
			err := a.WalkSome(t.Context(), func(pbs.Entry, io.Reader) error { return nil })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
