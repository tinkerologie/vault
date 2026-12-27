package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PluginMetaFile holds the details of a classic plugin backup.
const PluginMetaFile = "plugin_meta.json"

// PluginMeta is the content of PluginMetaFile.
type PluginMeta struct {
	Name      string `json:"name"`
	PlgFile   string `json:"plg_file"`
	ConfigDir string `json:"config_dir"`
	// HasConfig says that the backup stored a configuration, which a plugin can
	// be without (#1025). Backups before #1086 do not record it.
	HasConfig bool `json:"has_config"`
}

// ErrPluginConfigMissing reports a plugin backup that had a configuration and does
// not hold its archive any more.
var ErrPluginConfigMissing = errors.New("the plugin's configuration archive is missing")

// readPluginMeta reads the details of a staged plugin backup. They are empty when
// there are none that can be read: a restore does without them.
func readPluginMeta(dir string) PluginMeta {
	var meta PluginMeta
	data, err := os.ReadFile(filepath.Join(dir, PluginMetaFile)) // #nosec G304 — dir is a vault-controlled staging directory
	if err != nil || json.Unmarshal(data, &meta) != nil {
		return PluginMeta{}
	}
	return meta
}

// pluginConfigArchive returns the staged archive of a plugin's configuration, or
// "" when the backup had none or the restore takes nothing from it. It fails when
// the details or a list beside the archive show that there was one.
func pluginConfigArchive(ctx context.Context, dir string, meta PluginMeta) (string, error) {
	const base = "config.tar"
	if archive, err := findArchive(dir, base); err == nil {
		return archive, nil
	}
	if unneededArchive(ctx, dir, base) {
		return "", nil
	}
	lists, err := filepath.Glob(filepath.Join(dir, base+"*"))
	if err != nil {
		return "", err
	}
	if meta.HasConfig || len(lists) > 0 {
		return "", fmt.Errorf("%w: %s", ErrPluginConfigMissing, base)
	}
	return "", nil
}
