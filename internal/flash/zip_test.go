package flash

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readZip(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			out[f.Name] = "<dir>"
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

func TestWriteZIPIsRootRelative(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"bzimage":                  "kernel",
		"syslinux/syslinux.cfg":    "boot",
		"config/super.dat":         "slots",
		"config/disk.cfg":          "startArray=\"yes\"\n",
		"config/plugins/x/x.cfg":   "x",
		"EFI/boot/bootx64.efi":     "efi",
		"config/plugins/empty/.kp": "",
	})
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "config", "link")); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, "bzimage"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	n, err := WriteZIP(context.Background(), &buf, dir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 7 {
		t.Errorf("files = %d, want 7", n)
	}
	got := readZip(t, buf.Bytes())
	for name, want := range map[string]string{
		"bzimage": "kernel", "syslinux/syslinux.cfg": "boot", "config/super.dat": "slots",
		"config/disk.cfg": "startArray=\"yes\"\n", "EFI/boot/bootx64.efi": "efi",
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
	if _, ok := got["config/link"]; ok {
		t.Error("symlink must not be exported")
	}
	for name := range got {
		if filepath.IsAbs(name) || name == "" || name[0] == '/' || bytes.Contains([]byte(name), []byte("..")) {
			t.Errorf("entry %q is not root-relative", name)
		}
	}
	zr, _ := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	idx := slices.IndexFunc(zr.File, func(f *zip.File) bool { return f.Name == "bzimage" })
	if !zr.File[idx].Modified.Equal(mtime) {
		t.Errorf("bzimage modified = %v, want %v", zr.File[idx].Modified, mtime)
	}
}

func TestWriteZIPStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"a": "1", "b": "2"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := WriteZIP(ctx, io.Discard, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestWriteZIPReportsFailures(t *testing.T) {
	if _, err := WriteZIP(context.Background(), io.Discard, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing tree must be an error")
	}
	small := t.TempDir()
	writeTree(t, small, map[string]string{"bzimage": "kernel"})
	if _, err := WriteZIP(context.Background(), failingWriter{}, small); err == nil {
		t.Error("a failing writer must be an error")
	}
	big := t.TempDir()
	writeTree(t, big, map[string]string{"a": string(bytes.Repeat([]byte{1}, 1<<16)), "b": "x"})
	if _, err := WriteZIP(context.Background(), failingWriter{}, big); err == nil {
		t.Error("a failing writer must be an error for a large tree")
	}
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
	locked := t.TempDir()
	writeTree(t, locked, map[string]string{"secret": "x"})
	if err := os.Chmod(filepath.Join(locked, "secret"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteZIP(context.Background(), io.Discard, locked); err == nil {
		t.Error("an unreadable file must be an error")
	}
}
