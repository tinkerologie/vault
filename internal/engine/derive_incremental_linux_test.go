package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeriveIncrementalOfAPlugin(t *testing.T) {
	previous := pluginsDir
	pluginsDir = t.TempDir()
	t.Cleanup(func() { pluginsDir = previous })
	writeTest(t, pluginsDir, "tool.plg", "<PLUGIN/>")
	item := BackupItem{Name: "tool", Type: "plugin", Settings: map[string]any{"id": "tool"}}
	baseline := map[string]any{"changed_since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "prev_listing_paths": []string{}}
	_, _, a, b := deriveNextTo(t, &PluginHandler{}, item, baseline)
	if got, want := staged(t, b), staged(t, a); got != want {
		t.Errorf("without settings: derived\n%swant\n%s", got, want)
	}

	config := filepath.Join(pluginsDir, "tool")
	writeTest(t, config, "tool.cfg", "a=1")
	writeTest(t, config, "big.dat", "same")
	ageTree(t, config, time.Now().Add(-9*time.Hour))
	baseline["prev_listing_paths"] = parentListing(t, config, false)
	writeTest(t, config, "tool.cfg", "a=2")
	_, _, a, b = deriveNextTo(t, &PluginHandler{}, item, baseline)
	if got, want := staged(t, b), staged(t, a); got != want || strings.Contains(got, `"same"`) {
		t.Errorf("derived\n%swant\n%s", got, want)
	}
}
