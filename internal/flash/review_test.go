package flash

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review findings for #797: tests for the boot-drive root rule, legacy
// detection from the recorded source path and the backed-up files, the
// pinned startArray rewrite and the wider startArray forms.

func TestCheckBootRootTargetRefusesTheBootDriveAndItsAncestors(t *testing.T) {
	boot := fakeBoot(t, nil)
	if err := os.MkdirAll(filepath.Join(boot, "config", "plugins", "demo"), 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(boot), "boot-link")
	if err := os.Symlink(boot, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		boot, boot + "/", boot + "/config", boot + "/config/", boot + "/./config",
		filepath.Dir(boot), "/", link, link + "/config",
	} {
		if err := CheckBootRootTarget(target); !errors.Is(err, ErrBootDriveRoot) {
			t.Errorf("CheckBootRootTarget(%q) = %v, want ErrBootDriveRoot", target, err)
		}
	}
	for _, target := range []string{
		"", "pool/dataset", boot + "/config/plugins/demo", boot + "/config/plugins/new",
		boot + "/syslinux", filepath.Join(filepath.Dir(boot), "stage"),
	} {
		if err := CheckBootRootTarget(target); err != nil {
			t.Errorf("CheckBootRootTarget(%q) = %v, want allowed", target, err)
		}
	}
}

func TestCheckBootRootTargetCatchesABindMountOfTheBootDrive(t *testing.T) {
	boot := fakeBoot(t, nil)
	// A second name for the same directory, as a bind mount would give.
	alias := filepath.Join(filepath.Dir(boot), "alias")
	if err := os.Link(boot, alias); err == nil {
		defer os.Remove(alias)
		if err := CheckBootRootTarget(alias); !errors.Is(err, ErrBootDriveRoot) {
			t.Errorf("alias = %v", err)
		}
	}
	// Hard links to directories are not allowed on most systems; the
	// same-file rule is checked through sameFileAsBoot directly instead.
	if !sameFileAsBoot(boot, boot) || !sameFileAsBoot(boot, filepath.Join(boot, "config")) {
		t.Error("sameFileAsBoot misses the boot drive itself")
	}
	if sameFileAsBoot(boot, filepath.Dir(boot)) {
		t.Error("sameFileAsBoot matched another folder")
	}
}

func TestFromFolderMetaRecognisesLegacyBootSourcePaths(t *testing.T) {
	cases := []struct {
		meta      string
		wantFlash bool
		wantScope string
	}{
		{`{"path":"/boot","name":"Flash"}`, true, ScopeFull},
		{`{"path":"/boot/","name":"Flash"}`, true, ScopeFull},
		{`{"path":"/boot/config","name":"cfg"}`, true, ScopeConfig},
		{`{"path":"/boot/config/plugins/demo","name":"demo"}`, false, ""},
		{`{"path":"/mnt/user/appdata","name":"apps"}`, false, ""},
		{`{"path":"/boot/config","preset":"flash","flash_scope":"config"}`, true, ScopeConfig},
	}
	for _, c := range cases {
		o, ok := FromFolderMeta([]byte(c.meta))
		if ok != c.wantFlash || (ok && o.Scope != c.wantScope) {
			t.Errorf("FromFolderMeta(%s) = %+v, %v; want flash=%v scope=%q", c.meta, o, ok, c.wantFlash, c.wantScope)
		}
	}
}

func TestLooksLikeBootTree(t *testing.T) {
	cases := []struct {
		files []string
		want  bool
		scope string
	}{
		{[]string{"bzimage", "bzroot", "config/disk.cfg"}, true, ScopeFull},
		{[]string{"config/super.dat"}, true, ScopeFull},
		{[]string{"super.dat", "disk.cfg", "ident.cfg"}, true, ScopeConfig},
		{[]string{"disk.cfg", "ident.cfg"}, true, ScopeConfig},
		{[]string{"demo.cfg", "data/x"}, false, ""},
		{[]string{"appdata/config/disk.cfg"}, false, ""},
	}
	for _, c := range cases {
		set := map[string]bool{}
		for _, f := range c.files {
			set[f] = true
		}
		o, ok := LooksLikeBootTree(func(p string) bool { return set[p] })
		if ok != c.want || (ok && o.Scope != c.scope) {
			t.Errorf("LooksLikeBootTree(%v) = %+v, %v; want %v %q", c.files, o, ok, c.want, c.scope)
		}
	}
}

func TestDisableArrayAutostartMatchesEveryYesForm(t *testing.T) {
	cases := map[string]string{
		"startArray=\"yes\"\n":                 "startArray=\"no\"\n",
		"startArray=yes\n":                     "startArray=no\n",
		"startArray='yes'\n":                   "startArray='no'\n",
		"startArray=\"YES\"\r\n":               "startArray=\"no\"\r\n",
		"  startArray = Yes  \n":               "  startArray = no  \n",
		"startArray=\"no\"\n":                  "startArray=\"no\"\n",
		"startArrayX=\"yes\"\n":                "startArrayX=\"yes\"\n",
		"spindown=\"yes\"\nstartArray=\"yes\"": "spindown=\"yes\"\nstartArray=\"no\"",
	}
	for in, want := range cases {
		got, _ := DisableArrayAutostart([]byte(in))
		if string(got) != want {
			t.Errorf("DisableArrayAutostart(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDisableArrayAutostartReportsWhatItChangedAndLeft(t *testing.T) {
	_, res := DisableArrayAutostart([]byte("startArray=yes\n"))
	if !res.Changed || res.Before != "yes" || res.Unrecognised != "" {
		t.Errorf("result = %+v", res)
	}
	_, res = DisableArrayAutostart([]byte("startArray=\"auto\"\n"))
	if res.Changed || res.Unrecognised != `"auto"` {
		t.Errorf("non-standard value = %+v", res)
	}
	_, res = DisableArrayAutostart([]byte("startArray=\"no\"\n"))
	if res.Changed || res.Unrecognised != "" {
		t.Errorf("already off = %+v", res)
	}
}

func TestPinRestoreRootRefusesTheBootDrive(t *testing.T) {
	boot := fakeBoot(t, nil)
	if _, err := PinRestoreRoot(boot); !errors.Is(err, ErrBootOverwrite) {
		t.Errorf("PinRestoreRoot(boot) = %v", err)
	}
	stage := filepath.Join(filepath.Dir(boot), "stage", "new")
	root, err := PinRestoreRoot(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if info, err := os.Stat(stage); err != nil || !info.IsDir() {
		t.Fatalf("PinRestoreRoot did not create %s: %v", stage, err)
	}
}

// TestPinnedRewriteIgnoresASwappedPath is finding 3: after the restore, the
// destination path is replaced by a link to the boot drive; the rewrite still
// goes to the folder pinned before the restore.
func TestPinnedRewriteIgnoresASwappedPath(t *testing.T) {
	boot := fakeBoot(t, nil)
	live := filepath.Join(boot, DiskCfg)
	if err := os.WriteFile(live, []byte("startArray=\"yes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(filepath.Dir(boot), "stage")
	root, err := PinRestoreRoot(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.MkdirAll(filepath.Join(stage, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, DiskCfg), []byte("startArray=\"yes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	moved := stage + ".moved"
	if err := os.Rename(stage, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(boot, stage); err != nil {
		t.Fatal(err)
	}
	res, err := DisableArrayAutostartInRoot(root)
	if err != nil || !res.Changed {
		t.Fatalf("rewrite = %+v, %v", res, err)
	}
	if got, _ := os.ReadFile(live); string(got) != "startArray=\"yes\"\n" {
		t.Errorf("live boot drive disk.cfg changed: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(moved, DiskCfg)); !strings.Contains(string(got), `"no"`) {
		t.Errorf("pinned copy not rewritten: %q", got)
	}
}

// TestCheckRestoreTargetUsesTheKernelPathForTheDeviceRule is finding 6: the
// device of the path as written (the kernel's view, e.g. through
// /proc/<pid>/root) counts, not only the user-space resolution.
func TestCheckRestoreTargetUsesTheKernelPathForTheDeviceRule(t *testing.T) {
	boot := fakeBoot(t, nil)
	// A stand-in for /proc/<pid>/root: its link text is "/", but the
	// kernel follows it into another mount namespace where the boot drive
	// is mounted. deviceOf (a stat, so the kernel's view) reports the boot
	// device for it; the user-space resolution (/flash/config) does not.
	magic := filepath.Join(filepath.Dir(boot), "proc-root")
	if err := os.Symlink("/", magic); err != nil {
		t.Fatal(err)
	}
	prev := deviceOf
	deviceOf = func(p string) (uint64, bool) {
		switch {
		case p == boot || isUnder(boot, p), p == magic || isUnder(magic, p):
			return 9, true
		}
		return 1, true
	}
	t.Cleanup(func() { deviceOf = prev })
	if err := CheckRestoreTarget(magic + "/flash/config"); !errors.Is(err, ErrBootOverwrite) {
		t.Errorf("path whose kernel view is the boot device = %v, want ErrBootOverwrite", err)
	}
}

func TestPinRestoreRootReportsAnUnusableFolder(t *testing.T) {
	fakeBoot(t, nil)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PinRestoreRoot(filepath.Join(blocker, "sub")); err == nil {
		t.Error("a folder under a file must be an error")
	}
}
