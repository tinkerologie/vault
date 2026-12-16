package safepath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDestinationPolicies(t *testing.T) {
	t.Parallel()
	type check func(string) (string, error)
	cases := []struct {
		name  string
		check check
		allow []string
		deny  []string
	}{
		{
			"custom destination", CheckCustomRestoreDestination,
			[]string{"/mnt/user/restore", "/mnt/cache/x", "/tmp/r", "/boot/config/plugins/foo"},
			[]string{"/mnt", "/boot", "/boot/config", "/boot/config/go", "/boot/config/plugins", "/etc/cron.d", "/usr/local/emhttp", "/var/lib/x", "/opt/x", "/home/u", "/root", "relative/x", "/mnt/user/../../etc", "/mnt/a\nb"},
		},
		{
			"volume target", CheckVolumeTarget,
			[]string{"/mnt/user/appdata/plex", "/mnt/cache/appdata/x", "/mnt/disks/ssd/x", "/var/lib/docker/volumes/db/_data", "/var/lib/docker/volumes/db/_data/sub", "/boot/config/plugins/foo"},
			[]string{"/etc/cron.d", "/boot/config/go", "/boot/config", "/var/lib/docker/volumes/db", "/var/lib/docker/image", "/var/lib/foo", "/usr/local/sbin", "/root/.ssh"},
		},
		{
			"vm disk", CheckVMDiskTarget,
			[]string{"/mnt/user/domains/w/vdisk1.img", "/mnt/cache/domains/w/v.qcow2", "/var/lib/libvirt/images/v.qcow2"},
			[]string{"/etc/passwd", "/boot/config/go", "/usr/local/bin/x", "/var/lib/docker/x", "/root/x"},
		},
		{
			"vm nvram", CheckVMNVRAMTarget,
			[]string{"/etc/libvirt/qemu/nvram/u_VARS-pure-efi.fd", "/var/lib/libvirt/qemu/nvram/u.fd", "/mnt/user/domains/w/u.fd"},
			[]string{"/etc/passwd", "/etc/libvirt/qemu/w.xml", "/etc/libvirt/qemu/nvram/sub/u.fd", "/boot/config/go"},
		},
		{
			"folder location", CheckFolderLocation,
			[]string{"/mnt/user/share", "/boot", "/boot/config", "/tank/data", "/opt/data"},
			[]string{"/", "/etc", "/etc/ssh", "/root/.ssh", "/usr/local", "/var/lib/x", "/var", "/proc/1", "/private/etc/ssh"},
		},
		{
			// A container mount source for a backup: wherever a folder item may
			// read, plus a named volume's data directory (issue #746).
			"container mount source", CheckContainerMountSource,
			[]string{"/mnt/user/appdata/plex", "/boot/config/plugins/foo", "/opt/data", "/var/lib/docker/volumes/db/_data", "/var/lib/docker/volumes/db/_data/sub"},
			[]string{"/", "/etc", "/etc/hosts", "/var/lib/docker", "/var/lib/docker/volumes", "/var/lib/docker/volumes/db", "/var/lib/docker/volumes/db/other", "/var/lib/docker/image/_data", "/var/lib/x", "/proc/1", "/mnt/user/../../var/lib/docker/volumes/db/_data", "relative/_data"},
		},
		{
			"snapshot", CheckSnapshotLocation,
			[]string{"/mnt/cache/.vault/vault.db", "/boot/config/plugins/vault/vault.db", "/tmp/s/vault.db"},
			[]string{"/etc/passwd", "/usr/local/x.db", "/mnt", "/mnt/a\nSNAPSHOT_PATH=/etc/passwd"},
		},
	}
	for _, tc := range cases {
		for _, p := range tc.allow {
			// Docker's directories are unreadable to a non-root test run, and
			// an unresolvable path fails closed. The daemon runs as root.
			if _, err := tc.check(p); err != nil && !errors.Is(err, fs.ErrPermission) {
				t.Errorf("%s: %q refused: %v", tc.name, p, err)
			}
		}
		for _, p := range tc.deny {
			if _, err := tc.check(p); err == nil {
				t.Errorf("%s: %q allowed, want refusal", tc.name, p)
			}
		}
	}
}

func TestIsDockerVolumeData(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		"/var/lib/docker/volumes/db/_data":     true,
		"/var/lib/docker/volumes/db/_data/sub": true,
		"/var/lib/docker/volumes/db":           false,
		"/var/lib/docker/volumes/db/other":     false,
		"/var/lib/docker/image/_data":          false,
	} {
		if got := isDockerVolumeData(p); got != want {
			t.Errorf("isDockerVolumeData(%q) = %v", p, got)
		}
		if got := IsDockerVolumeData(p); got != want {
			t.Errorf("IsDockerVolumeData(%q) = %v", p, got)
		}
	}
}

// IsDockerVolumeData takes a path as written: it cleans it and maps macOS's
// /private alias before matching, and never touches the disk.
func TestIsDockerVolumeDataCleansInput(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		"/var/lib/docker/volumes/db/_data/":         true,
		"/var/lib/docker/volumes//db/_data":         true,
		"/private/var/lib/docker/volumes/db/_data":  true,
		"/var/lib/docker/volumes/db/_data/../other": false,
		"/var/lib/docker/volumes/_data":             false,
		"var/lib/docker/volumes/db/_data":           false,
	} {
		if got := IsDockerVolumeData(p); got != want {
			t.Errorf("IsDockerVolumeData(%q) = %v, want %v", p, got, want)
		}
	}
}

// A symlink inside an allowed location must not carry a policy past its roots.
func TestPoliciesFollowSymlinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	for name, check := range map[string]func(string) (string, error){
		"custom": CheckCustomRestoreDestination, "volume": CheckVolumeTarget, "disk": CheckVMDiskTarget,
		"nvram": CheckVMNVRAMTarget, "folder": CheckFolderLocation, "snapshot": CheckSnapshotLocation,
	} {
		if _, err := check(filepath.Join(link, "x")); err == nil {
			t.Errorf("%s: path through a symlink to /etc was allowed", name)
		}
	}
}

func TestCheckSnapshotLocationFileKinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "vault.db")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckSnapshotLocation(regular); err != nil {
		t.Errorf("regular file refused: %v", err)
	}
	if _, err := CheckSnapshotLocation(filepath.Join(dir, "backups..2026.db")); err == nil {
		t.Error("name containing consecutive dots allowed; its .tmp file could not be cleaned up")
	}
	// A parent directory that does not exist yet is fine: saves create it.
	if _, err := CheckSnapshotLocation(filepath.Join(dir, "new", "sub", "vault.db")); err != nil {
		t.Errorf("missing parent refused: %v", err)
	}
	if _, err := CheckSnapshotLocation(dir); err == nil {
		t.Error("directory allowed")
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckSnapshotLocation(link); err == nil {
		t.Error("symlink to a file in the same root allowed")
	}
}

func TestRejectControlChars(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"a\nb", "a\rb", "a\x00b", "a\x7fb", "a\tb"} {
		if RejectControlChars(bad) == nil {
			t.Errorf("%q allowed", bad)
		}
	}
	if err := RejectControlChars("/mnt/user/café (1)"); err != nil {
		t.Errorf("ordinary path refused: %v", err)
	}
}

// Issue #554: /private/var/... is the same tree as /var/... on macOS.
func TestValidateLocalStorageRootPrivateAliases(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"/private/var/log", "/private/var/log/vault", "/private/var/lib", "/private/var/lib/x",
		"/private/var/cache", "/private/var/cache/x", "/private/etc", "/private/etc/x",
	} {
		if _, err := ValidateLocalStorageRoot(p); err == nil {
			t.Errorf("%q allowed, want refusal", p)
		}
	}
	if got := canonicalAlias("/private/variety"); got != "/private/variety" {
		t.Errorf("canonicalAlias matched a partial component: %q", got)
	}
}

func TestOpenPinnedDir(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	root, err := OpenPinnedDir(real)
	if err != nil {
		t.Fatalf("OpenPinnedDir: %v", err)
	}
	// The handle stays on the original directory after the path is swapped.
	if err := os.Rename(real, real+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", real); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("pinned", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = root.Close()
	if _, err := os.Lstat(filepath.Join(real+".moved", "pinned")); err != nil {
		t.Errorf("write did not land in the pinned directory: %v", err)
	}

	if _, err := OpenPinnedDir(real); !errors.Is(err, ErrSymlinkInPath) {
		t.Errorf("swapped final component: err = %v", err)
	}
	if _, err := OpenPinnedDir(filepath.Join(dir, "link", "b")); !errors.Is(err, ErrSymlinkInPath) {
		t.Errorf("symlinked ancestor: err = %v", err)
	}
	if _, err := OpenPinnedDir(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: err = %v", err)
	}
	if _, err := OpenPinnedDir(filepath.Join(dir, "file")); err == nil {
		t.Error("regular file opened as a directory")
	}
	if _, err := OpenPinnedDir("relative"); err == nil {
		t.Error("relative path accepted")
	}
}

func TestNormalizeComponentRejectsDot(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{".", " . "} {
		if _, err := NormalizeComponent(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestResolvesUnderRoots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	roots := []string{"/mnt", "/boot"}
	if ResolvesUnderRoots(filepath.Join(link, "x"), roots) {
		t.Error("symlink to /etc accepted")
	}
	for _, ok := range []string{"/mnt", "/mnt/user/x", "/boot/config", filepath.Join(dir, "new")} {
		if !ResolvesUnderRoots(ok, roots) {
			t.Errorf("%q refused", ok)
		}
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if ResolvesUnderRoots(filepath.Join(loop, "x"), roots) {
		t.Error("unresolvable path accepted")
	}
}

func TestOpenPinnedDirEdgeCases(t *testing.T) {
	t.Parallel()
	root, err := OpenPinnedDir(string(filepath.Separator))
	if err != nil {
		t.Fatalf("filesystem root: %v", err)
	}
	_ = root.Close()
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckCustomRestoreDestination(filepath.Join(loop, "x")); err == nil {
		t.Error("unresolvable destination accepted")
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(real, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := OpenPinnedDir(locked); err == nil {
		t.Error("opened an unreadable directory")
	}
}

func TestCheckStageCleanupLocation(t *testing.T) {
	t.Parallel()
	// A temp directory of this test's own, not a fixed /tmp path another
	// process may have created or replaced with a symlink.
	tempStage := filepath.Join(t.TempDir(), ".vault-stage")
	for _, ok := range []string{"/mnt/cache/.vault-stage", "/mnt/user/backups/.vault-stage", "/boot/.vault-stage", tempStage} {
		if _, err := CheckStageCleanupLocation(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"/opt/app/.vault-stage", "/home/u/.vault-stage", "/etc/.vault-stage", "/mnt", "/tank/.vault-stage"} {
		if _, err := CheckStageCleanupLocation(bad); err == nil {
			t.Errorf("%q allowed", bad)
		}
	}
}

func TestRemoveAllowlistedFiles(t *testing.T) {
	t.Parallel()

	t.Run("removes allowlisted files and preserves others", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		for _, name := range []string{"a.tmp", "b.tmp", "keep.txt"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		removed, err := RemoveAllowlistedFiles(dir, []string{"a.tmp", "missing.tmp", "b.tmp"})
		if err != nil {
			t.Fatalf("RemoveAllowlistedFiles error = %v", err)
		}
		if removed != 2 {
			t.Fatalf("removed = %d, want 2", removed)
		}
		if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
			t.Errorf("keep.txt should remain: %v", err)
		}
		for _, gone := range []string{"a.tmp", "b.tmp"} {
			if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
				t.Errorf("%s should be removed (err=%v)", gone, err)
			}
		}
	})

	t.Run("handles empty and missing directory", func(t *testing.T) {
		t.Parallel()
		if n, err := RemoveAllowlistedFiles("", []string{"a"}); err != nil || n != 0 {
			t.Fatalf("empty dir = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := RemoveAllowlistedFiles(filepath.Join(t.TempDir(), "missing"), []string{"a"}); err != nil || n != 0 {
			t.Fatalf("missing dir = (%d, %v), want (0, nil)", n, err)
		}
	})

	t.Run("rejects traversal, control chars, invalid names, and non-empty dir targets", func(t *testing.T) {
		t.Parallel()
		if _, err := RemoveAllowlistedFiles("/bad/../dir", []string{"a"}); err == nil {
			t.Error("expected error for traversal dir")
		}
		if _, err := RemoveAllowlistedFiles("/tmp/bad\ndir", []string{"a"}); err == nil {
			t.Error("expected error for control char in dir")
		}

		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "subdir", "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "good.tmp"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		removed, err := RemoveAllowlistedFiles(dir, []string{"../escape", "sub/file", "subdir", "good.tmp"})
		if err == nil {
			t.Fatal("expected joined error for invalid names and non-empty subdir")
		}
		if removed != 1 {
			t.Fatalf("removed = %d, want 1 (good.tmp should still be removed)", removed)
		}
	})

	t.Run("ignores broken symlink directory and rejects symlinked parent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		broken := filepath.Join(dir, "broken-link")
		if err := os.Symlink(filepath.Join(dir, "missing-target"), broken); err != nil {
			t.Fatal(err)
		}
		if n, err := RemoveAllowlistedFiles(broken, []string{"a.tmp"}); err != nil || n != 0 {
			t.Fatalf("broken symlink dir = (%d, %v), want (0, nil)", n, err)
		}

		// File instead of directory causes OpenPinnedDir error.
		fileTarget := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(fileTarget, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := RemoveAllowlistedFiles(fileTarget, []string{"a.tmp"}); err == nil {
			t.Error("expected error when dir is a regular file")
		}
	})
}

func TestIsProtectedSystemPath(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"/", "/etc", "/etc/timezone", "/etc/localtime", "/usr/share/zoneinfo", "/var/log/nginx", "/var/lib/docker/image", "/var/run/docker.sock", "/root/.ssh", "/var", "/private/etc/localtime", "/etc/../etc/passwd"} {
		if !IsProtectedSystemPath(p) {
			t.Errorf("IsProtectedSystemPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/boot", "/boot/config/plugins/x", "/mnt/user/appdata/gitea", "/mnt/disks/ssd/x", "/opt/data", "/tmp/x", "/srv/x", "/etcetera/x", "/variable"} {
		if IsProtectedSystemPath(p) {
			t.Errorf("IsProtectedSystemPath(%q) = true, want false", p)
		}
	}
	// It is the same rule CheckFolderLocation applies, so the two cannot drift.
	for _, p := range []string{"/etc/timezone", "/usr/local", "/var", "/mnt/user/share", "/boot", "/opt/data"} {
		_, err := CheckFolderLocation(p)
		if refused := err != nil; refused != IsProtectedSystemPath(p) {
			t.Errorf("%q: CheckFolderLocation refused=%v, IsProtectedSystemPath=%v", p, refused, IsProtectedSystemPath(p))
		}
	}
}

// A path refused as written gets that reason before the filesystem is read,
// so the answer does not depend on the caller's privileges. A permitted path
// that cannot be resolved, such as one beneath an unreadable directory, still
// fails closed.
func TestCheckPolicyRefusesAsWrittenBeforeResolving(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test user cannot search")
	}
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	target := filepath.Join(locked, ".ssh")

	_, err := checkPolicy(target, "target", "hint", func(string) bool { return false })
	if err == nil || !strings.Contains(err.Error(), "outside the approved locations") {
		t.Errorf("refused as written: %v", err)
	}
	_, err = checkPolicy(target, "target", "hint", func(string) bool { return true })
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "cannot be resolved") {
		t.Errorf("unresolvable permitted path: %v", err)
	}
}

func TestResolveExistingPrefixFollowsDanglingChainedAndDotDotLinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	canonDir := canonicalAlias(realDir)

	if err := os.MkdirAll(filepath.Join(dir, "sub", "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Dangling symlink pointing outside the root to a not-yet-created path.
	danglingOutside := filepath.Join(dir, "dangling-etc")
	if err := os.Symlink("/etc/vault-nonexistent-848", danglingOutside); err != nil {
		t.Fatal(err)
	}

	// Chained relative -> relative -> dangling absolute symlink.
	relHop1 := filepath.Join(dir, "sub", "hop1")
	if err := os.Symlink("nested/hop2", relHop1); err != nil {
		t.Fatal(err)
	}
	relHop2 := filepath.Join(dir, "sub", "nested", "hop2")
	if err := os.Symlink("../../dangling-etc/child", relHop2); err != nil {
		t.Fatal(err)
	}

	// Relative symlink "up" -> ".." to test ".." applied AFTER link resolution.
	if err := os.Symlink("..", filepath.Join(dir, "sub", "up")); err != nil {
		t.Fatal(err)
	}
	// Chained link whose target contains a relative link before another component.
	if err := os.Symlink("sub/up/target-new", filepath.Join(dir, "via-up")); err != nil {
		t.Fatal(err)
	}

	// Dangling symlink pointing inside dir, then ".." back into dir to another link.
	danglingInside := filepath.Join(dir, "dangling-inside")
	if err := os.Symlink(filepath.Join(dir, "missing-dir"), danglingInside); err != nil {
		t.Fatal(err)
	}

	// Direct loop, mutual loop, and chain exceeding maxLinks.
	selfLoop := filepath.Join(dir, "self-loop")
	if err := os.Symlink(selfLoop, selfLoop); err != nil {
		t.Fatal(err)
	}
	loopA := filepath.Join(dir, "loop-a")
	loopB := filepath.Join(dir, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"dangling symlink itself", danglingOutside, "/etc/vault-nonexistent-848"},
		{"child below dangling symlink", filepath.Join(danglingOutside, "a", "b"), "/etc/vault-nonexistent-848/a/b"},
		{"chained relative and absolute dangling links", filepath.Join(relHop1, "leaf"), "/etc/vault-nonexistent-848/child/leaf"},
		{"chained link through relative .. link", filepath.Join(dir, "via-up", "x"), filepath.Join(canonDir, "target-new", "x")},
		// Built without filepath.Join so ".." is preserved for the resolver.
		{"dot-dot after symlink resolves target first", dir + "/sub/up/../" + filepath.Base(dir) + "/dangling-etc/x", "/etc/vault-nonexistent-848/x"},
		{"dot-dot after dangling link back to another link", danglingInside + "/../dangling-etc/x", "/etc/vault-nonexistent-848/x"},
		{"non-existent path without links", filepath.Join(dir, "fresh", "child"), filepath.Join(canonDir, "fresh", "child")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveExistingPrefix(tc.in)
			if err != nil {
				t.Fatalf("ResolveExistingPrefix(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("ResolveExistingPrefix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Loops and non-ENOENT filesystem errors must fail closed.
	for _, bad := range []string{
		selfLoop,
		filepath.Join(selfLoop, "x"),
		loopA,
		filepath.Join(loopA, "x"),
		filepath.Join(dir, "blocker", "child"),
	} {
		if got, err := ResolveExistingPrefix(bad); err == nil {
			t.Errorf("ResolveExistingPrefix(%q) = %q, want error", bad, got)
		}
	}

	// Relative paths resolve against the current working directory.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantWD, err := ResolveExistingPrefix(wd)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveExistingPrefix("nonexistent-rel-848/leaf"); err != nil {
		t.Fatalf("ResolveExistingPrefix(relative) error = %v", err)
	} else if want := filepath.Join(wantWD, "nonexistent-rel-848", "leaf"); got != want {
		t.Errorf("ResolveExistingPrefix(relative) = %q, want %q", got, want)
	}
}

func TestPoliciesRefuseDanglingSymlinksOutsideRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink("/etc/vault-nonexistent-848", dangling); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	checks := map[string]func(string) (string, error){
		"custom":       CheckCustomRestoreDestination,
		"volume":       CheckVolumeTarget,
		"disk":         CheckVMDiskTarget,
		"nvram":        CheckVMNVRAMTarget,
		"folder":       CheckFolderLocation,
		"containerSrc": CheckContainerMountSource,
		"stageCleanup": CheckStageCleanupLocation,
		"snapshot":     CheckSnapshotLocation,
		"localStorage": ValidateLocalStorageRoot,
	}
	for name, check := range checks {
		for _, target := range []string{dangling, filepath.Join(dangling, "sub"), loop, filepath.Join(loop, "sub")} {
			if _, err := check(target); err == nil {
				t.Errorf("%s(%q) allowed, want refusal", name, target)
			}
		}
	}

	roots := []string{"/mnt", "/boot"}
	if ResolvesUnderRoots(dangling, roots) {
		t.Error("ResolvesUnderRoots accepted dangling symlink to /etc")
	}
	if ResolvesUnderRoots(filepath.Join(dangling, "sub"), roots) {
		t.Error("ResolvesUnderRoots accepted child of dangling symlink to /etc")
	}

	// Snapshot also refuses a dangling symlink whose target is inside the allowed root.
	danglingLocal := filepath.Join(dir, "dangling-local.db")
	if err := os.Symlink(filepath.Join(dir, "missing.db"), danglingLocal); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckSnapshotLocation(danglingLocal); err == nil {
		t.Error("CheckSnapshotLocation accepted dangling symlink inside allowed root")
	}
}
