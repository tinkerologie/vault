package engine

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

type tarFixture struct{ name, body string }

// openTar returns the entries as a tar archive without its end marker.
func openTar(t *testing.T, files ...tarFixture) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zeros(n int) []byte { return make([]byte, n) }

// writeCompressed stores plain as an archive of one compression.
func writeCompressed(t *testing.T, plain []byte, compression string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "data.tar"+archiveExt(compression))
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w, done, err := compressedWriter(f, compression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := done(); err != nil {
		t.Fatal(err)
	}
	return name
}

// An archive restores with its end marker, whatever follows that, and does not
// without it, whatever comes before the cut (#1086).
func TestUntarNeedsTheEndMarker(t *testing.T) {
	long := strings.Repeat("n", 200) // takes an extended header
	a, db := tarFixture{"a", "a"}, tarFixture{"z.db", strings.Repeat("\x00", 8192)}
	for _, tc := range []struct {
		name  string
		plain []byte
		cut   bool
	}{
		{"whole", append(openTar(t, a, db), zeros(1024)...), false},
		{"padded to a tar record", append(openTar(t, a), zeros(10240)...), false},
		{"something after the marker", append(append(openTar(t, a), zeros(1024)...), "rest"...), false},
		{"empty", zeros(1024), false},
		{"last file is empty", append(openTar(t, a, tarFixture{"b", ""}), zeros(1024)...), false},
		{"nothing at all", nil, true},
		{"after a file", openTar(t, a), true},
		{"after a file of zeros", openTar(t, a, db), true},
		{"after an empty file", openTar(t, tarFixture{"b", ""}), true},
		{"in the marker", append(openTar(t, a), zeros(512)...), true},
		{"in the padding of a file", openTar(t, a)[:600], true},
		{"after an extended header", openTar(t, a, tarFixture{long, "x"})[:1024+1024], true},
	} {
		for _, compression := range []string{CompressionNone, CompressionGzip, CompressionZstd} {
			for _, include := range [][]string{nil, {"a"}} {
				archive := writeCompressed(t, tc.plain, compression)
				err := untarDirectoryFiltered(t.Context(), archive, t.TempDir(), include)
				if errors.Is(err, ErrEntriesMissing) && !bytes.Contains(tc.plain, []byte("a\x00")) {
					err = nil // the archive has no file "a" to pick
				}
				if errors.Is(err, ErrArchiveCutOff) != tc.cut || !tc.cut && err != nil {
					t.Errorf("%s, %s, picked %v: %v", tc.name, compression, include, err)
				}
				if tc.cut && err != nil && !strings.Contains(err.Error(), filepath.Base(archive)) {
					t.Errorf("%s: error %q does not name the archive", tc.name, err)
				}
			}
		}
	}
}

// A single-file mount takes the first file and leaves the rest of the archive
// alone, so only a missing end right after that file is a fault.
func TestUntarFileStopsAfterItsFile(t *testing.T) {
	file := openTar(t, tarFixture{"app.conf", "conf"})
	for _, tc := range []struct {
		name  string
		plain []byte
		cut   bool
	}{
		{"whole", append(bytes.Clone(file), zeros(1024)...), false},
		{"another entry without an end", openTar(t, tarFixture{"app.conf", "conf"}, tarFixture{"b", "b"}), false},
		{"other content after it", append(bytes.Clone(file), bytes.Repeat([]byte{0xff}, 1024)...), false},
		{"cut off", file, true},
	} {
		dest := filepath.Join(t.TempDir(), "app.conf")
		err := untarFile(t.Context(), writeCompressed(t, tc.plain, CompressionZstd), dest)
		if errors.Is(err, ErrArchiveCutOff) != tc.cut || !tc.cut && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got, _ := os.ReadFile(dest); !tc.cut && string(got) != "conf" {
			t.Errorf("%s: restored %q", tc.name, got)
		}
	}
}

// readCounter counts the bytes that were read.
type readCounter struct {
	r io.Reader
	n int
}

func (c *readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// The check reads nothing twice, and nothing that the caller did not ask for.
func TestTarReaderReadsOnce(t *testing.T) {
	plain := append(openTar(t, tarFixture{"a", strings.Repeat("a", 1<<20)}, tarFixture{"b", strings.Repeat("b", 1<<20)}), zeros(1024)...)
	src := &readCounter{r: bytes.NewReader(plain)}
	tr := NewTarReader(src)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	if src.n > 4096 {
		t.Errorf("%d bytes read for the first header", src.n)
	}
	for {
		if _, err := tr.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if src.n != len(plain) {
		t.Errorf("%d bytes read of an archive of %d", src.n, len(plain))
	}
}

// A reviewed restore checks each staged archive before the first write.
func TestValidateStagedFolderFindsACutOffArchive(t *testing.T) {
	whole := openTar(t, tarFixture{"a", "a"})
	for _, cut := range []bool{false, true} {
		plain := bytes.Clone(whole)
		if !cut {
			plain = append(plain, zeros(1024)...)
		}
		err := ValidateStagedFolder(t.Context(), filepath.Dir(writeCompressed(t, plain, CompressionGzip)), t.TempDir())
		if errors.Is(err, ErrArchiveCutOff) != cut || !cut && err != nil {
			t.Errorf("cut %v: %v", cut, err)
		}
		if cut && !strings.Contains(err.Error(), "data.tar.gz") {
			t.Errorf("error %q does not name the archive", err)
		}
	}
}

// A deduplicated backup that is made from a staged archive must not leave files out.
func TestStagedArchiveWithoutEndIsNotDeduplicated(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	archive := writeCompressed(t, openTar(t, tarFixture{"a", "a"}), CompressionNone)
	root, err := os.OpenRoot(filepath.Dir(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, _, err := buildManifestFromStagedTar(t.Context(), root, filepath.Base(archive), "x", repo, nil, false, nil); !errors.Is(err, ErrArchiveCutOff) {
		t.Errorf("error = %v", err)
	}
}

func TestPluginConfigArchive(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		files      map[string]string
		unneeded   bool
		missing    bool
	}{
		{name: "whole", files: map[string]string{PluginMetaFile: `{"name":"x","has_config":true}`, "config.tar.zst": "c"}, want: "config.tar.zst"},
		{name: "recorded", files: map[string]string{PluginMetaFile: `{"name":"x","has_config":true}`}, missing: true},
		{name: "an index beside it", files: map[string]string{PluginMetaFile: `{"name":"x"}`, "config.tar.gz" + IndexSuffix: "{}"}, missing: true},
		{name: "a listing beside it", files: map[string]string{"config.tar" + ListingSuffix: "{}"}, missing: true},
		{name: "not needed", files: map[string]string{PluginMetaFile: `{"name":"x","has_config":true}`}, unneeded: true},
		{name: "none recorded", files: map[string]string{PluginMetaFile: `{"name":"x","has_config":false}`}},
		{name: "an earlier release", files: map[string]string{PluginMetaFile: `{"name":"x","plg_file":"x.plg","config_dir":"/x"}`}},
		{name: "damaged details", files: map[string]string{PluginMetaFile: `{"name":`}},
		{name: "no details"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if tc.unneeded {
				ctx = WithUnneededArchives(ctx, map[string]bool{filepath.Join(dir, "config.tar"): true})
			}
			got, err := pluginConfigArchive(ctx, dir, readPluginMeta(dir))
			if errors.Is(err, ErrPluginConfigMissing) != tc.missing || !tc.missing && err != nil {
				t.Fatalf("error = %v", err)
			}
			if tc.want != "" && got != filepath.Join(dir, tc.want) || tc.want == "" && got != "" {
				t.Errorf("archive = %q", got)
			}
		})
	}
}
