//go:build linux

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// installPlugin points pluginsDir at a temp directory that holds the plugin's
// installer and, when configDir is set, one file in that config directory.
func installPlugin(t *testing.T, name, configDir string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig := pluginsDir
	pluginsDir = base
	t.Cleanup(func() { pluginsDir = orig })
	if err := os.WriteFile(filepath.Join(base, name+".plg"), []byte("<PLUGIN/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if configDir != "" {
		dir := filepath.Join(base, configDir)
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		writePluginFile(t, dir, "myservers.cfg", "synthetic", time.Now())
	}
	return base
}

// TestPluginConfigDirRoundTrip covers #1025: Unraid Connect keeps its
// configuration in dynamix.my.servers, and a plugin may have none at all. Both
// kinds of Destination must back up and restore what is there, and restoring
// an installer-only backup must leave the present configuration alone, even
// when the restore clears its location first.
func TestPluginConfigDirRoundTrip(t *testing.T) {
	cases := []struct{ name, plugin, configDir string }{
		{"Unraid Connect", "dynamix.unraid.net", "dynamix.my.servers"},
		{"same name", "p", "p"},
		{"installer only", "p", ""},
	}
	noop := func(string, int, string) {}
	for _, tc := range cases {
		for _, chunked := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " classic", true: " deduplicated"}[chunked], func(t *testing.T) {
				base := installPlugin(t, tc.plugin, tc.configDir)
				h, item := &PluginHandler{}, BackupItem{Name: tc.plugin, Type: "plugin", Settings: map[string]any{}}

				var restore func(BackupItem) error
				if chunked {
					repo, _, cleanup := dedup.NewTestRepoForEngine(t)
					defer cleanup()
					id, err := h.BackupChunked(t.Context(), item, repo, nil, noop)
					if err != nil {
						t.Fatalf("BackupChunked: %v", err)
					}
					if err := repo.Flush(); err != nil {
						t.Fatal(err)
					}
					restore = func(i BackupItem) error { return h.RestoreChunked(t.Context(), i, repo, id, "", noop) }
				} else {
					staged := t.TempDir()
					if _, err := h.Backup(t.Context(), item, staged, noop); err != nil {
						t.Fatalf("Backup: %v", err)
					}
					restore = func(i BackupItem) error { return h.Restore(t.Context(), i, staged, noop) }
				}

				if err := os.Remove(filepath.Join(base, tc.plugin+".plg")); err != nil {
					t.Fatal(err)
				}
				live := pluginPath(tc.plugin)
				if tc.configDir != "" {
					if err := os.RemoveAll(live); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(live, 0o750); err != nil {
						t.Fatal(err)
					}
					writePluginFile(t, live, "myservers.cfg", "made since", time.Now())
				}
				item.Settings[SettingCleanDestination] = true
				if err := restore(item); err != nil {
					t.Fatalf("restore: %v", err)
				}
				if _, err := os.Stat(filepath.Join(base, tc.plugin+".plg")); err != nil {
					t.Errorf("installer not restored: %v", err)
				}
				want := map[bool]string{true: "synthetic", false: "made since"}[tc.configDir != ""]
				got, err := os.ReadFile(filepath.Join(live, "myservers.cfg")) // #nosec G304 -- test temp dir
				if err != nil || string(got) != want {
					t.Errorf("config = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

// TestPluginNothingToBackUp keeps an uninstalled plugin a failure: neither an
// installer nor a configuration is not a successful empty backup.
func TestPluginNothingToBackUp(t *testing.T) {
	installPlugin(t, "other", "")
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	item := BackupItem{Name: "gone", Type: "plugin", Settings: map[string]any{}}
	if _, err := (&PluginHandler{}).BackupChunked(t.Context(), item, repo, nil, nil); err == nil || !strings.Contains(err.Error(), ".plg") {
		t.Errorf("BackupChunked error = %v, want the missing installer named", err)
	}
}

func TestPluginInstallerOnly(t *testing.T) {
	base := installPlugin(t, "dynamix.unraid.net", "dynamix.my.servers")
	if dir, only := PluginInstallerOnly("dynamix.unraid.net"); only || dir != filepath.Join(base, "dynamix.my.servers") {
		t.Errorf("Unraid Connect = %q, %v; want its real config directory", dir, only)
	}
	if _, only := PluginInstallerOnly("none"); !only {
		t.Error("a plugin without a config directory must be reported")
	}
	if _, only := PluginInstallerOnly("../etc"); only {
		t.Error("an invalid name must not be reported as a plugin")
	}
	// A path that cannot be looked at is an error, not an absent directory.
	if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if has, err := pluginHasConfig(filepath.Join(base, "file", "below")); err == nil || has {
		t.Errorf("pluginHasConfig below a file = %v, %v; want an error", has, err)
	}
}

// A backup records whether there was a configuration, and a restore that finds the
// archive gone fails before it writes the installer (#1086).
func TestPluginRestoreNeedsTheRecordedConfiguration(t *testing.T) {
	noop := func(string, int, string) {}
	for _, configDir := range []string{"p", ""} {
		base := installPlugin(t, "p", configDir)
		h, item, staged := &PluginHandler{}, BackupItem{Name: "p", Type: "plugin", Settings: map[string]any{}}, t.TempDir()
		if _, err := h.Backup(t.Context(), item, staged, noop); err != nil {
			t.Fatal(err)
		}
		if got := readPluginMeta(staged); got.HasConfig != (configDir != "") || got.Name != "p" || got.PlgFile != "p.plg" {
			t.Errorf("details = %+v", got)
		}
		archives, _ := filepath.Glob(filepath.Join(staged, "config.tar*"))
		for _, name := range archives {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		installer := filepath.Join(base, "p.plg")
		if err := os.Remove(installer); err != nil {
			t.Fatal(err)
		}
		err := h.Restore(t.Context(), item, staged, noop)
		_, statErr := os.Stat(installer)
		if configDir == "" && (err != nil || statErr != nil) {
			t.Errorf("a plugin with only an installer: %v, %v", err, statErr)
		}
		if configDir != "" && (!errors.Is(err, ErrPluginConfigMissing) || !os.IsNotExist(statErr)) {
			t.Errorf("a lost configuration: %v, installer: %v", err, statErr)
		}
	}
}
