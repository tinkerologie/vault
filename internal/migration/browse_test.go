package migration

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeCustomTarGz(t *testing.T, destPath string, writeFn func(tw *tar.Writer)) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	writeFn(tw)
	if err := tw.Close(); err != nil {
		t.Fatalf("tar.Close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip.Close: %v", err)
	}
	if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestBrowseArtifactContentsSupportedFormats(t *testing.T) {
	fix := buildUpstreamFixture(t)
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath},
	}))

	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	okSet := findSet(t, sess.Sets, "ab_20261206_153052")
	byName := make(map[string]ArtifactView, len(okSet.Artifacts))
	for _, a := range okSet.Artifacts {
		byName[a.ArtifactName] = a
	}

	// Container archives (.tar, .tar.gz, .tar.zst) and extra_files.tar.gz have leading '/'.
	for _, tc := range []struct {
		name            string
		wantPath        string
		wantLeading     bool
		wantCompression string
	}{
		{"mosquitto.tar", "mnt/user/appdata/mosquitto/mosquitto.conf", true, "none"},
		{"grafana.tar.gz", "mnt/user/appdata/grafana/grafana.ini", true, "gzip"},
		{"postgres.tar.zst", "mnt/user/appdata/postgres/PG_VERSION", true, "zstd"},
		{"extra_files.tar.gz", "boot/config/custom.cfg", true, "gzip"},
		{"vm_meta.tgz", "etc/libvirt/qemu/win11.xml", false, "gzip"},
		{"tower-v7.4.1-boot-backup-20261206-1531.zip", "config/ident.cfg", false, "zip"},
	} {
		art := byName[tc.name]
		res, err := svc.BrowseArtifactContents(context.Background(), sess.ID, art.ID, BrowseOptions{})
		if err != nil {
			t.Fatalf("BrowseArtifactContents(%s): %v", tc.name, err)
		}
		if res.TotalEntries != 1 || len(res.Entries) != 1 {
			t.Fatalf("%s: expected 1 entry, got total=%d len=%d", tc.name, res.TotalEntries, len(res.Entries))
		}
		e := res.Entries[0]
		if e.Path != tc.wantPath {
			t.Errorf("%s: path = %q, want %q", tc.name, e.Path, tc.wantPath)
		}
		if e.HadLeadingSlash != tc.wantLeading {
			t.Errorf("%s: had_leading_slash = %v, want %v", tc.name, e.HadLeadingSlash, tc.wantLeading)
		}
		if e.Type != "file" {
			t.Errorf("%s: type = %q, want file", tc.name, e.Type)
		}
		if res.Compression != tc.wantCompression {
			t.Errorf("%s: compression = %q, want %q", tc.name, res.Compression, tc.wantCompression)
		}
	}

	// Non-archive artifacts must return ErrUnsupportedArtifact.
	for _, nonArchive := range []string{"my-grafana.xml", "backup.log", "config.json"} {
		if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName[nonArchive].ID, BrowseOptions{}); !errors.Is(err, ErrUnsupportedArtifact) {
			t.Errorf("BrowseArtifactContents(%s): got %v, want ErrUnsupportedArtifact", nonArchive, err)
		}
	}

	// Missing artifact on disk returns ErrSourceNotFound.
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["missing_container.tar.gz"].ID, BrowseOptions{}); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("BrowseArtifactContents(missing): got %v, want ErrSourceNotFound", err)
	}

	// Unknown session or artifact returns ErrNotFound.
	if _, err := svc.BrowseArtifactContents(context.Background(), 99999, byName["mosquitto.tar"].ID, BrowseOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown session: got %v, want ErrNotFound", err)
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, 99999, BrowseOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown artifact: got %v, want ErrNotFound", err)
	}

	// Invalid pagination / prefix.
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["mosquitto.tar"].ID, BrowseOptions{Offset: -1}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("negative offset: got %v, want ErrInvalidInput", err)
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["mosquitto.tar"].ID, BrowseOptions{Prefix: "../etc"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("traversal prefix: got %v, want ErrInvalidInput", err)
	}
}

func TestBrowseArtifactContentsPaginationAndPrefix(t *testing.T) {
	root := t.TempDir()
	setDir := filepath.Join(root, "ab_20261206_200000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(setDir, "multi.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/multi/a/1.txt": "1",
		"/mnt/user/appdata/multi/a/2.txt": "2",
		"/mnt/user/appdata/multi/a/3.txt": "3",
		"/mnt/user/appdata/multi/b/4.txt": "4",
	})
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t)
	svc := NewService(database)
	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "manual", SourcePath: root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var artID int64
	for _, a := range sess.Sets[0].Artifacts {
		if a.ArtifactName == "multi.tar.gz" {
			artID = a.ID
			break
		}
	}

	// Prefix filter + pagination.
	page1, err := svc.BrowseArtifactContents(context.Background(), sess.ID, artID, BrowseOptions{
		Prefix: "/mnt/user/appdata/multi/a",
		Limit:  2,
		Offset: 0,
	})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if page1.TotalEntries != 3 || len(page1.Entries) != 2 || !page1.Truncated {
		t.Fatalf("page1 unexpected: total=%d len=%d truncated=%v", page1.TotalEntries, len(page1.Entries), page1.Truncated)
	}

	page2, err := svc.BrowseArtifactContents(context.Background(), sess.ID, artID, BrowseOptions{
		Prefix: "mnt/user/appdata/multi/a",
		Limit:  2,
		Offset: 2,
	})
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if page2.TotalEntries != 3 || len(page2.Entries) != 1 || page2.Truncated {
		t.Fatalf("page2 unexpected: total=%d len=%d truncated=%v", page2.TotalEntries, len(page2.Entries), page2.Truncated)
	}
}

func TestBrowseArtifactContentsRejectsHostileArchives(t *testing.T) {
	root := t.TempDir()
	setDir := filepath.Join(root, "ab_20261206_210000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Relative traversal ../evil
	writeCustomTarGz(t, filepath.Join(setDir, "rel_traversal.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// 2. Leading-slash traversal /../evil
	writeCustomTarGz(t, filepath.Join(setDir, "abs_traversal.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/../evil.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// 3. Nested traversal /mnt/appdata/../../etc/passwd
	writeCustomTarGz(t, filepath.Join(setDir, "nested_traversal.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/../../etc/passwd", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// 4. Backslash traversal
	writeCustomTarGz(t, filepath.Join(setDir, "backslash.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: `mnt\..\evil.txt`, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// 5. Control char in filename
	writeCustomTarGz(t, filepath.Join(setDir, "ctrlchar.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "mnt/appdata/bad\x07name.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// 6. Symlink escaping archive root
	writeCustomTarGz(t, filepath.Join(setDir, "symlink_escape.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd"})
	})
	// 7. Absolute symlink target
	writeCustomTarGz(t, filepath.Join(setDir, "symlink_abs.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	})
	// 8. Safe relative symlink inside root (must SUCCEED!)
	writeCustomTarGz(t, filepath.Join(setDir, "symlink_safe.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/v1/app.conf", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("ok"))
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/current", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "v1"})
	})
	// 9. Hardlink escaping root
	writeCustomTarGz(t, filepath.Join(setDir, "hardlink_escape.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/hard", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "../../etc/shadow"})
	})
	// 10. Duplicate target collision (/mnt/appdata/dup.txt and mnt/appdata/dup.txt)
	writeCustomTarGz(t, filepath.Join(setDir, "collision.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/dup.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("a"))
		_ = tw.WriteHeader(&tar.Header{Name: "mnt/appdata/dup.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("b"))
	})
	// 11. Device node
	writeCustomTarGz(t, filepath.Join(setDir, "device.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/devnull", Mode: 0o666, Typeflag: tar.TypeChar})
	})
	// 12. vm_meta.tgz with unexpected leading slash (absolute target)
	writeCustomTarGz(t, filepath.Join(setDir, "vm_meta.tgz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/etc/libvirt/qemu/win11.xml", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("vm"))
	})
	// 13. Hostile zip with ../evil
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("../evil.cfg")
		_, _ = w.Write([]byte("bad"))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-1.zip"), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 14. Hostile zip with leading /
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("/etc/passwd")
		_, _ = w.Write([]byte("bad"))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-2.zip"), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 15. Hostile zip with duplicate collision
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w1, _ := zw.Create("config/ident.cfg")
		_, _ = w1.Write([]byte("a"))
		w2, _ := zw.Create("config/ident.cfg")
		_, _ = w2.Write([]byte("b"))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-3.zip"), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 16. Hostile zip with symlink escape
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "config/link"}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, _ := zw.CreateHeader(hdr)
		_, _ = w.Write([]byte("../../etc/passwd"))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-4.zip"), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	database := openTestDB(t)
	svc := NewService(database)
	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "manual", SourcePath: root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	byName := make(map[string]ArtifactView)
	for _, a := range sess.Sets[0].Artifacts {
		byName[a.ArtifactName] = a
	}

	hostileNames := []string{
		"rel_traversal.tar.gz",
		"abs_traversal.tar.gz",
		"nested_traversal.tar.gz",
		"backslash.tar.gz",
		"ctrlchar.tar.gz",
		"symlink_escape.tar.gz",
		"symlink_abs.tar.gz",
		"hardlink_escape.tar.gz",
		"collision.tar.gz",
		"device.tar.gz",
		"vm_meta.tgz",
		"tower-flash-backup-20261206-1.zip",
		"tower-flash-backup-20261206-2.zip",
		"tower-flash-backup-20261206-3.zip",
		"tower-flash-backup-20261206-4.zip",
	}

	for _, name := range hostileNames {
		art, ok := byName[name]
		if !ok {
			t.Fatalf("artifact %s not discovered", name)
		}
		if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, art.ID, BrowseOptions{}); !errors.Is(err, ErrHostileArchive) {
			t.Errorf("%s: expected ErrHostileArchive, got %v", name, err)
		}
	}

	// Safe relative symlink inside root must succeed!
	safeRes, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["symlink_safe.tar.gz"].ID, BrowseOptions{})
	if err != nil {
		t.Fatalf("symlink_safe.tar.gz should be allowed, got %v", err)
	}
	if safeRes.TotalEntries != 2 {
		t.Fatalf("expected 2 entries in symlink_safe.tar.gz, got %d", safeRes.TotalEntries)
	}
}

func TestBrowseArtifactEdgeCasesAndValidation(t *testing.T) {
	root := t.TempDir()
	setDir := filepath.Join(root, "ab_20261206_220000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Tar with root ".", directory, safe hardlink, and PAX header.
	writeCustomTarGz(t, filepath.Join(setDir, "rich.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/", Mode: 0o755, Typeflag: tar.TypeDir})
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/sub/", Mode: 0o755, Typeflag: tar.TypeDir})
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/sub/a.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("hi"))
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/appdata/sub/a_hard.txt", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "/mnt/appdata/sub/a.txt"})
	})
	// Tar with drive letter path, empty symlink target, backslash symlink, control char symlink, file pointing to root.
	writeCustomTarGz(t, filepath.Join(setDir, "drive.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "C:/Windows/evil.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	writeCustomTarGz(t, filepath.Join(setDir, "empty_sym.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: ""})
	})
	writeCustomTarGz(t, filepath.Join(setDir, "bs_sym.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: `..\evil`})
	})
	writeCustomTarGz(t, filepath.Join(setDir, "ctrl_sym.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "bad\x07link"})
	})
	writeCustomTarGz(t, filepath.Join(setDir, "rootfile.tar.gz"), func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: ".", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
	})
	// Zip with directory entry and safe relative symlink.
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		_, _ = zw.Create("config/")
		w, _ := zw.Create("config/ident.cfg")
		_, _ = w.Write([]byte("NAME=tower"))
		hdr := &zip.FileHeader{Name: "config/current"}
		hdr.SetMode(os.ModeSymlink | 0o777)
		sw, _ := zw.CreateHeader(hdr)
		_, _ = sw.Write([]byte("ident.cfg"))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-9.zip"), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Corrupt gzip and corrupt zip.
	if err := os.WriteFile(filepath.Join(setDir, "bad.tar.gz"), []byte("not-gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206-0.zip"), []byte("not-zip"), 0o644); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t)
	svc := NewService(database)
	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "manual", SourcePath: root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	byName := make(map[string]ArtifactView)
	for _, a := range sess.Sets[0].Artifacts {
		byName[a.ArtifactName] = a
	}

	// Rich tar: root dir skipped, dir + file + hardlink returned; limit > MaxBrowseLimit capped; offset > total returns empty slice.
	res, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{Limit: MaxBrowseLimit + 50, Prefix: "/"})
	if err != nil {
		t.Fatalf("rich.tar.gz: %v", err)
	}
	if res.Limit != MaxBrowseLimit || res.TotalEntries != 3 {
		t.Fatalf("rich.tar.gz unexpected: limit=%d total=%d", res.Limit, res.TotalEntries)
	}
	emptyPage, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{Offset: 99})
	if err != nil || len(emptyPage.Entries) != 0 {
		t.Fatalf("offset > total: err=%v len=%d", err, len(emptyPage.Entries))
	}

	// Zip with dir and safe symlink.
	zRes, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["tower-flash-backup-20261206-9.zip"].ID, BrowseOptions{})
	if err != nil || zRes.TotalEntries != 3 {
		t.Fatalf("rich zip: err=%v total=%d", err, zRes.TotalEntries)
	}

	// Cancelled ctx and invalid options.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.BrowseArtifactContents(cancelCtx, sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("cancelled browse: got %v, want ErrOperationCancelled", err)
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{Limit: -1}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("negative limit: got %v, want ErrInvalidInput", err)
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{Prefix: `a\b`}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("backslash prefix: got %v, want ErrInvalidInput", err)
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["rich.tar.gz"].ID, BrowseOptions{Prefix: "a\x00b"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ctrl prefix: got %v, want ErrInvalidInput", err)
	}

	// Hostile cases.
	for _, name := range []string{"drive.tar.gz", "empty_sym.tar.gz", "bs_sym.tar.gz", "ctrl_sym.tar.gz", "rootfile.tar.gz"} {
		if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName[name].ID, BrowseOptions{}); !errors.Is(err, ErrHostileArchive) {
			t.Errorf("%s: got %v, want ErrHostileArchive", name, err)
		}
	}

	// Corrupt archives return error.
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["bad.tar.gz"].ID, BrowseOptions{}); err == nil {
		t.Error("expected error for corrupt bad.tar.gz")
	}
	if _, err := svc.BrowseArtifactContents(context.Background(), sess.ID, byName["tower-flash-backup-20261206-0.zip"].ID, BrowseOptions{}); err == nil {
		t.Error("expected error for corrupt zip")
	}
}
