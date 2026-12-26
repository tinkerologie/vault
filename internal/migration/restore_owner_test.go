//go:build unix

package migration

import (
	"archive/tar"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A restore to a chosen folder keeps the owner, mode and time each archive
// entry has, as a restore in place does (#1039).
func TestExtractTarKeepsOwnerModeAndTime(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 99, 100 // nobody:users, what Unraid's containers write as
	}
	at := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	entries := []tar.Header{
		{Name: "app/", Mode: 0o750, Typeflag: tar.TypeDir},
		{Name: "app/locked/", Mode: 0o550, Typeflag: tar.TypeDir},
		{Name: "app/locked/key", Mode: 0o440, Typeflag: tar.TypeReg, Size: 1},
		{Name: "app/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "locked/key"},
	}
	archive := filepath.Join(t.TempDir(), "a.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, entry := range entries {
		entry.Uid, entry.Gid, entry.ModTime = uid, gid, at
		if err := tw.WriteHeader(&entry); err != nil {
			t.Fatal(err)
		}
		if entry.Size > 0 {
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if files, _, err := extractTarToRoot(t.Context(), archive, "none", false, root, false); err != nil || files != 2 {
		t.Fatalf("extract = %d files, %v", files, err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dest, "app/locked"), 0o700) }) //nolint:gosec // lets TempDir remove it
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(dest, entry.Name))
		if err != nil {
			t.Fatal(err)
		}
		if st := info.Sys().(*syscall.Stat_t); int(st.Uid) != uid || int(st.Gid) != gid {
			t.Errorf("%s belongs to %d:%d, want %d:%d", entry.Name, st.Uid, st.Gid, uid, gid)
		}
		if entry.Typeflag == tar.TypeSymlink {
			continue
		}
		if int64(info.Mode().Perm()) != entry.Mode || !info.ModTime().Equal(at) {
			t.Errorf("%s has mode %o and time %v, want %o and %v", entry.Name, info.Mode().Perm(), info.ModTime(), entry.Mode, at)
		}
	}
}
