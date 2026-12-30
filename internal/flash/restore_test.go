package flash

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBoot points the boot-drive checks at a temp directory standing in for
// /boot, with device lookups answered from devs (path -> device).
func fakeBoot(t *testing.T, devs map[string]uint64) string {
	t.Helper()
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	boot := filepath.Join(base, "boot")
	if err := os.MkdirAll(filepath.Join(boot, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	prevRoot, prevDev := bootRoot, deviceOf
	bootRoot = boot
	deviceOf = func(p string) (uint64, bool) {
		for prefix, dev := range devs {
			if p == prefix || isUnder(prefix, p) {
				return dev, true
			}
		}
		return 1, true
	}
	t.Cleanup(func() { bootRoot, deviceOf = prevRoot, prevDev })
	return boot
}

func TestCheckRestoreTargetRefusesTheLiveBootDrive(t *testing.T) {
	boot := fakeBoot(t, nil)
	base := filepath.Dir(boot)
	mnt := filepath.Join(base, "mnt")
	if err := os.MkdirAll(filepath.Join(mnt, "user"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(boot, filepath.Join(mnt, "user", "bootlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(boot, "config"), filepath.Join(mnt, "cfglink")); err != nil {
		t.Fatal(err)
	}
	refused := map[string]string{
		"root":                    boot,
		"trailing slash":          boot + "/",
		"double slash":            "/" + boot,
		"dot segment":             boot + "/./",
		"traversal back to boot":  boot + "/../boot",
		"alias via mnt traversal": mnt + "/../boot",
		"config":                  boot + "/config",
		"deep new folder":         boot + "/config/plugins/new/dir",
		"symlink to boot":         mnt + "/user/bootlink",
		"symlink below boot":      mnt + "/user/bootlink/config",
		"symlink to config":       mnt + "/cfglink/new",
	}
	for name, target := range refused {
		t.Run(name, func(t *testing.T) {
			if err := CheckRestoreTarget(target); !errors.Is(err, ErrBootOverwrite) {
				t.Fatalf("CheckRestoreTarget(%q) = %v, want ErrBootOverwrite", target, err)
			}
		})
	}
	allowed := []string{mnt + "/user/flash-restore", filepath.Join(base, "bootx"), filepath.Join(base, "tmp", "stage")}
	for _, target := range allowed {
		if err := CheckRestoreTarget(target); err != nil {
			t.Errorf("CheckRestoreTarget(%q) = %v, want nil", target, err)
		}
	}
}

func TestCheckRestoreTargetRefusesBlankAndRelativeTargets(t *testing.T) {
	fakeBoot(t, nil)
	for _, target := range []string{"", "  ", "boot", "relative/dir"} {
		if err := CheckRestoreTarget(target); !errors.Is(err, ErrBootOverwrite) {
			t.Errorf("CheckRestoreTarget(%q) = %v, want ErrBootOverwrite", target, err)
		}
	}
}

func TestCheckRestoreTargetRefusesAnotherPathOnTheBootDevice(t *testing.T) {
	boot := fakeBoot(t, nil)
	base := filepath.Dir(boot)
	bind := filepath.Join(base, "mnt", "bindboot")
	other := filepath.Join(base, "mnt", "disk1")
	for _, d := range []string{bind, other} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	// /boot is its own mount (device 7, its parent is device 1), and a bind
	// mount exposes the same device under /mnt.
	deviceOf = func(p string) (uint64, bool) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if p == boot || isUnder(boot, p) || p == bind || isUnder(bind, p) {
			return 7, true
		}
		return 1, true
	}
	if err := CheckRestoreTarget(bind + "/restore"); !errors.Is(err, ErrBootOverwrite) {
		t.Fatalf("bind mount of the boot device = %v, want ErrBootOverwrite", err)
	}
	if err := CheckRestoreTarget(other + "/restore"); err != nil {
		t.Fatalf("other device = %v, want nil", err)
	}
}

func TestCheckRestoreTargetSkipsDeviceRuleWhenBootIsNotAMount(t *testing.T) {
	boot := fakeBoot(t, nil)
	// Everything on one device: /boot is a plain folder (a dev machine), so
	// the device rule would refuse every path and is not applied.
	deviceOf = func(string) (uint64, bool) { return 3, true }
	if err := CheckRestoreTarget(filepath.Join(filepath.Dir(boot), "mnt", "x")); err != nil {
		t.Fatalf("CheckRestoreTarget = %v, want nil", err)
	}
	if err := CheckRestoreTarget(boot + "/config"); !errors.Is(err, ErrBootOverwrite) {
		t.Fatalf("path rule still applies: %v", err)
	}
}

func TestCheckRestoreTargetRefusesUnresolvableTargets(t *testing.T) {
	boot := fakeBoot(t, nil)
	loop := filepath.Join(filepath.Dir(boot), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if err := CheckRestoreTarget(loop + "/x"); !errors.Is(err, ErrBootOverwrite) || !errors.Is(err, ErrUnresolvedTarget) {
		t.Fatalf("symlink loop = %v, want ErrBootOverwrite (fail closed)", err)
	}
}

func TestExtractionDirAddsTheScopePrefix(t *testing.T) {
	if got := (Options{Scope: ScopeFull}).ExtractionDir("/mnt/user/r"); got != "/mnt/user/r" {
		t.Errorf("full = %q", got)
	}
	if got := (Options{Scope: ScopeConfig}).ExtractionDir("/mnt/user/r"); got != "/mnt/user/r/config" {
		t.Errorf("config = %q", got)
	}
}

func TestWritesDiskCfg(t *testing.T) {
	full, cfg := Options{Scope: ScopeFull}, Options{Scope: ScopeConfig}
	cases := []struct {
		opts  Options
		paths []string
		want  bool
	}{
		{full, nil, true},
		{cfg, nil, true},
		{full, []string{"config/disk.cfg"}, true},
		{full, []string{"config"}, true},
		{full, []string{"./config/"}, true},
		{full, []string{"bzimage", "config/ident.cfg"}, false},
		{cfg, []string{"disk.cfg"}, true},
		{cfg, []string{"config/disk.cfg"}, false},
		{cfg, []string{"."}, true},
	}
	for _, c := range cases {
		if got := c.opts.WritesDiskCfg(c.paths); got != c.want {
			t.Errorf("%s %v = %v, want %v", c.opts.Scope, c.paths, got, c.want)
		}
	}
}

// The boot drive is FAT, where Unraid reads config/disk.cfg under any case. A
// restore writes the names as they were stored, often to a file system that
// tells them apart (#1125).
func TestArrayStartSafeguardIgnoresTheCaseOfNames(t *testing.T) {
	for _, names := range [][]string{
		{"config/DISK.CFG"}, {"Config/disk.cfg"}, {"CONFIG/Disk.cfg"},
		{"config/disk.cfg", "CONFIG/other.cfg"}, // on FAT they are one folder
		{"Config/disk.cfg", "config/disk.cfg"},
	} {
		dir := t.TempDir()
		for _, name := range names {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("startArray=\"yes\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := DisableArrayAutostartIn(dir); err != nil || !res.Changed || res.Before != "yes" {
			t.Errorf("%v: %+v, %v", names, res, err)
		}
		for _, name := range names {
			if raw, err := os.ReadFile(filepath.Join(dir, name)); strings.EqualFold(name, DiskCfg) && string(raw) != "startArray=\"no\"\n" {
				t.Errorf("%v: %s = %q, %v", names, name, raw, err)
			}
		}
		if !(Options{}).WritesDiskCfg([]string{names[0]}) || !(Options{}).WritesDiskCfg([]string{filepath.Dir(names[0])}) {
			t.Errorf("a selection of %s does not count as disk.cfg", names[0])
		}
	}
	if (Options{Scope: ScopeConfig}).WritesDiskCfg([]string{"DISK.CFG.bak"}) || !(Options{Scope: ScopeConfig}).WritesDiskCfg([]string{"DISK.CFG"}) {
		t.Error("wrong answer for a config backup")
	}
}

func TestDisableArrayAutostartRewritesOnlyStartArray(t *testing.T) {
	cases := map[string]struct{ in, out string }{
		"yes":        {"startArray=\"yes\"\nspindownDelay=\"0\"\n", "startArray=\"no\"\nspindownDelay=\"0\"\n"},
		"crlf":       {"a=\"1\"\r\nstartArray=\"yes\"\r\n", "a=\"1\"\r\nstartArray=\"no\"\r\n"},
		"spaces":     {"  startArray = \"yes\"  \n", "  startArray = \"no\"  \n"},
		"already no": {"startArray=\"no\"\n", "startArray=\"no\"\n"},
		"other key":  {"xstartArray=\"yes\"\nstartArrayX=\"yes\"\n", "xstartArray=\"yes\"\nstartArrayX=\"yes\"\n"},
		"no newline": {"startArray=\"yes\"", "startArray=\"no\""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got, _ := DisableArrayAutostart([]byte(c.in)); string(got) != c.out {
				t.Fatalf("got %q, want %q", got, c.out)
			}
		})
	}
}

func TestDisableArrayAutostartInTree(t *testing.T) {
	dir := t.TempDir()
	// Absent disk.cfg: a clean no-op.
	if res, err := DisableArrayAutostartIn(dir); err != nil || res.Changed {
		t.Fatalf("absent = %+v, %v", res, err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config", "disk.cfg")
	if err := os.WriteFile(cfg, []byte("startArray=\"yes\"\nfsAutoFormat=\"no\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := DisableArrayAutostartIn(dir)
	if err != nil || !res.Changed {
		t.Fatalf("rewrite = %+v, %v", res, err)
	}
	got, _ := os.ReadFile(cfg)
	if string(got) != "startArray=\"no\"\nfsAutoFormat=\"no\"\n" {
		t.Fatalf("disk.cfg = %q", got)
	}
	info, _ := os.Stat(cfg)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600 kept", info.Mode().Perm())
	}
	if res, err := DisableArrayAutostartIn(dir); err != nil || res.Changed {
		t.Fatalf("second pass = %+v, %v, want no change", res, err)
	}
}

func TestDisableArrayAutostartInRefusesSymlinksAndHugeFiles(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "victim.cfg")
	if err := os.WriteFile(outside, []byte("startArray=\"yes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "config", "disk.cfg")); err != nil {
		t.Fatal(err)
	}
	if _, err := DisableArrayAutostartIn(dir); err == nil {
		t.Fatal("symlinked disk.cfg must be refused")
	}
	if got, _ := os.ReadFile(outside); string(got) != "startArray=\"yes\"\n" {
		t.Fatalf("file behind the symlink changed: %q", got)
	}

	big := t.TempDir()
	if err := os.MkdirAll(filepath.Join(big, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(big, "config", "disk.cfg"), make([]byte, maxDiskCfgSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DisableArrayAutostartIn(big); err == nil {
		t.Fatal("oversized disk.cfg must be refused")
	}
}

func TestExportFileName(t *testing.T) {
	ts := mustTime(t, "2026-12-13T09:05:00")
	cases := []struct {
		host  string
		scope string
		want  string
	}{
		{"Tower", ScopeFull, "tower-boot-backup-20261213-0905.zip"},
		{"My Server", ScopeConfig, "my_server-flash-config-20261213-0905.zip"},
		{"../evil\"name", ScopeFull, "evilname-boot-backup-20261213-0905.zip"},
		{"", ScopeFull, "tower-boot-backup-20261213-0905.zip"},
		{"\"/\\", ScopeConfig, "tower-flash-config-20261213-0905.zip"},
		{strings.Repeat("a", 70), ScopeFull, strings.Repeat("a", 63) + "-boot-backup-20261213-0905.zip"},
	}
	for _, c := range cases {
		if got := ExportFileName(c.host, Options{Scope: c.scope}, ts); got != c.want {
			t.Errorf("ExportFileName(%q, %s) = %q, want %q", c.host, c.scope, got, c.want)
		}
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.ParseInLocation("2006-01-02T15:04:05", s, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestDisableArrayAutostartInReportsUnusableTrees(t *testing.T) {
	if _, err := DisableArrayAutostartIn(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing tree must be an error")
	}
	// config is a file, so config/disk.cfg cannot be inspected.
	notDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notDir, "config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DisableArrayAutostartIn(notDir); err == nil {
		t.Error("config as a file must be an error")
	}
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
	for _, mode := range []os.FileMode{0o000, 0o400} {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "config", "disk.cfg")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte("startArray=\"yes\"\n"), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := DisableArrayAutostartIn(dir); err == nil {
			t.Errorf("disk.cfg with mode %v must be an error", mode)
		}
	}
}

func TestIsUnderTheFilesystemRoot(t *testing.T) {
	if !isUnder("/", "/boot") || isUnder("/", "/") {
		t.Error("isUnder(\"/\", ...) is wrong")
	}
}

func TestCheckRestoreTargetFollowsDanglingAndRelativeLinks(t *testing.T) {
	boot := fakeBoot(t, nil)
	base := filepath.Dir(boot)
	stage := filepath.Join(base, "stage")
	if err := os.MkdirAll(filepath.Join(stage, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		// Points at a boot-drive folder that does not exist yet.
		"dangling": filepath.Join(boot, "new-folder"),
		// Relative, climbing out of stage into boot.
		"relative": "../boot/config",
		// A link inside a link: sub/up resolves through sub before "..".
		"chained": "sub/up/boot",
	}
	if err := os.Symlink("..", filepath.Join(stage, "sub", "up")); err != nil {
		t.Fatal(err)
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(stage, name)); err != nil {
			t.Fatal(err)
		}
	}
	// sub/up is "..", so stage/chained resolves to stage/boot, which is
	// not the boot drive.
	for _, name := range []string{"dangling", "relative"} {
		if err := CheckRestoreTarget(filepath.Join(stage, name, "x")); !errors.Is(err, ErrBootOverwrite) {
			t.Errorf("%s link = %v, want ErrBootOverwrite", name, err)
		}
	}
	if err := CheckRestoreTarget(filepath.Join(stage, "chained", "x")); err != nil {
		t.Errorf("chained link that stays in stage = %v", err)
	}
	// Built by hand: filepath.Join would clean the ".." away lexically.
	if err := CheckRestoreTarget(stage + "/sub/up/../boot"); !errors.Is(err, ErrBootOverwrite) {
		t.Errorf("link then .. onto boot = %v, want ErrBootOverwrite", err)
	}
}
