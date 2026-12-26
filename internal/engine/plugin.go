//go:build linux

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/safepath"
)

// entityDeclPattern matches DOCTYPE <!ENTITY name "value"> declarations in .plg files.
var entityDeclPattern = regexp.MustCompile(`(?i)<!ENTITY\s+([a-zA-Z0-9._-]+)\s+["']([^"']*)["']\s*>`)

// pluginDisplayName extracts the human-readable plugin name from a .plg file.
// It parses DOCTYPE entity declarations and decodes the root <PLUGIN> element.
// Returns an empty string on any error or if the name attribute is absent.
func pluginDisplayName(plgPath string) string {
	data, err := os.ReadFile(plgPath) // #nosec G304 — plgPath constructed from pluginsDir and entry.Name from ReadDir
	if err != nil {
		return ""
	}
	return parsePluginDisplayName(data)
}

// parsePluginDisplayName extracts the name attribute of the root <PLUGIN> element
// from .plg XML bytes, resolving any DOCTYPE <!ENTITY ...> references.
func parsePluginDisplayName(data []byte) string {
	entities := make(map[string]string)
	matches := entityDeclPattern.FindAllSubmatch(data, -1)
	for _, m := range matches {
		if len(m) == 3 {
			entities[string(m[1])] = string(m[2])
		}
	}

	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false
	decoder.Entity = entities

	for {
		tok, err := decoder.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok {
			if strings.EqualFold(se.Name.Local, "plugin") {
				for _, attr := range se.Attr {
					if strings.EqualFold(attr.Name.Local, "name") {
						return strings.TrimSpace(attr.Value)
					}
				}
			}
			return ""
		}
	}
}

// pluginsDir is the base directory where Unraid plugins are installed. It is a
// var (not a const) only so tests can redirect plugin reads/writes to a
// temporary directory; production never reassigns it.
var pluginsDir = "/boot/config/plugins"

// pluginConfigDirs names the config directory of each plugin that does not keep
// its configuration in a directory of its own name (#1025). The restore wizard
// shows the same path (web/src/lib/restore-confirm.js).
var pluginConfigDirs = map[string]string{
	"dynamix.unraid.net": "dynamix.my.servers", // Unraid Connect
}

// pluginPath returns the config directory for a plugin under
// /boot/config/plugins/. Shared by Backup (tar) and BackupChunked (dedup) so
// both code paths agree on what the plugin's "data" lives in.
func pluginPath(name string) string {
	if name == "" {
		return ""
	}
	if dir, ok := pluginConfigDirs[name]; ok {
		name = dir
	}
	return filepath.Join(pluginsDir, name)
}

// pluginHasConfig reports whether dir is a directory. A missing one is normal:
// some plugins only have an installer. Any other failure to look is an error,
// so an unreadable configuration is never taken for an absent one.
func pluginHasConfig(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// PluginInstallerOnly reports whether a backup of the named plugin holds only
// its installer, and the config directory that does not exist.
func PluginInstallerOnly(name string) (string, bool) {
	safeName, err := normalizeRestoreComponent(name)
	if err != nil {
		return "", false
	}
	dir := pluginPath(safeName)
	has, err := pluginHasConfig(dir)
	return dir, err == nil && !has
}

// checkPluginConfigDir refuses a plugin config directory that is not where it
// claims to be: it must pass the folder policy and resolve inside pluginsDir, so
// a symlink planted at the plugin's name cannot lead to another tree.
func checkPluginConfigDir(dir string) error {
	if _, err := safepath.CheckFolderLocation(dir); err != nil {
		return err
	}
	base, err := pluginsRoot()
	if err != nil {
		return err
	}
	resolved, err := evalExistingPrefix(dir)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resolved, base+string(filepath.Separator)) {
		return fmt.Errorf("plugin config directory %s resolves outside %s", dir, pluginsDir)
	}
	return nil
}

// pluginsRoot returns pluginsDir after checking that no symlink leads to it, so
// a replaced plugins directory cannot carry backups or restores elsewhere.
func pluginsRoot() (string, error) {
	clean := filepath.Clean(pluginsDir)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	if resolved != clean {
		return "", fmt.Errorf("plugins directory %s is reached through a symlink", pluginsDir)
	}
	return resolved, nil
}

// openPluginsRoot opens pluginsDir through a handle that follows no symlinks.
func openPluginsRoot() (*os.Root, error) {
	dir, err := pluginsRoot()
	if err != nil {
		return nil, err
	}
	return safepath.OpenPinnedDir(dir)
}

// readPluginInstaller reads <pluginsDir>/<name>.plg, refusing anything but a
// regular file so a planted symlink cannot pull another file into the backup.
func readPluginInstaller(name string) ([]byte, error) {
	root, err := openPluginsRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name + ".plg")
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s.plg is not a regular file", name)
	}
	return root.ReadFile(name + ".plg")
}

// PluginPath returns the canonical config directory for a plugin under
// /boot/config/plugins/. Exported for runner chain prune and restore path resolution.
func PluginPath(name string) string {
	return pluginPath(name)
}

// PluginHandler implements Handler for Unraid plugin backup/restore.
// Each plugin consists of a .plg installer file and an optional per-plugin
// configuration directory under /boot/config/plugins/<name>/.
type PluginHandler struct{}

// NewPluginHandler creates a new PluginHandler.
func NewPluginHandler() (*PluginHandler, error) {
	if _, err := os.Stat(pluginsDir); err != nil {
		return nil, fmt.Errorf("plugins directory not accessible: %w", err)
	}
	return &PluginHandler{}, nil
}

// ListItems scans /boot/config/plugins/ for .plg files and returns each
// as a BackupItem. The item name is the plugin name (filename without .plg).
func (h *PluginHandler) ListItems() ([]BackupItem, error) {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil, fmt.Errorf("reading plugins directory: %w", err)
	}

	items := make([]BackupItem, 0)
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".plg") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".plg")
		plgPath := filepath.Join(pluginsDir, entry.Name())

		// Check if a per-plugin config directory exists.
		configDir := pluginPath(name)
		hasConfig, statErr := pluginHasConfig(configDir)
		if statErr != nil {
			log.Printf("plugin: checking config directory of %q: %v", name, statErr)
		}

		displayName := pluginDisplayName(plgPath)
		if displayName == "" {
			displayName = name
		}

		items = append(items, BackupItem{
			Name: name,
			Type: "plugin",
			Settings: map[string]any{
				"id":           name,
				"display_name": displayName,
				"plg_path":     plgPath,
				"config_dir":   configDir,
				"has_config":   hasConfig,
			},
		})
	}
	return items, nil
}

// Backup creates a tar.gz archive containing the plugin's .plg file and its
// configuration directory (if it exists).
func (h *PluginHandler) Backup(ctx context.Context, item BackupItem, destDir string, progress ProgressFunc) (*BackupResult, error) {
	result := &BackupResult{ItemName: item.Name}

	pluginName, _ := item.Settings["id"].(string)
	if pluginName == "" {
		pluginName = item.Name
	}

	// Validate plugin name to prevent path traversal (CWE-22).
	safePluginName, err := normalizeRestoreComponent(pluginName)
	if err != nil {
		return nil, fmt.Errorf("invalid plugin name: %w", err)
	}
	pluginName = safePluginName

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("creating dest dir: %w", err)
	}

	// Step 1: Copy the .plg file.
	progress(item.Name, 10, "copying plugin file")
	plgSrc := filepath.Join(pluginsDir, pluginName+".plg")
	plgDst := filepath.Join(destDir, pluginName+".plg")
	data, err := readPluginInstaller(pluginName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("plugin file not found: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("reading plugin file %s: %w", plgSrc, err)
	}
	if err := os.WriteFile(plgDst, data, 0644); err != nil {
		return nil, fmt.Errorf("writing plugin file: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(plgDst))

	// Step 2: Archive the config directory if it exists.
	progress(item.Name, 40, "archiving config")
	configDir := pluginPath(pluginName)
	if err := checkPluginConfigDir(configDir); err != nil {
		return nil, fmt.Errorf("refusing to back up plugin config: %w", err)
	}
	hasConfig, err := pluginHasConfig(configDir)
	if err != nil {
		return nil, fmt.Errorf("reading plugin config directory: %w", err)
	}
	if hasConfig {
		effectiveCompression := MaybeDowngradeCompression(configDir, item.Compression)
		archivePath := filepath.Join(destDir, "config.tar"+archiveExt(effectiveCompression))

		// A plugin config directory is a single tree, so it takes the folder
		// path's treatment verbatim: the incremental cut-off, the user's
		// exclusions, and the parent's effective listing. Without this the
		// whole directory was re-archived on every run and the backup type
		// was cosmetic (issue #351).
		var changedSince time.Time
		if cs, ok := item.Settings["changed_since"].(string); ok && cs != "" {
			if t, pErr := time.Parse(time.RFC3339, cs); pErr == nil {
				changedSince = t
			}
		}
		exclusions := extractExcludePaths(item.Settings)
		prevPaths := prevListingSet(item.Settings)

		// Files the archiver could not read intact are reported rather than
		// aborting the run (issue #393).
		var skippedFiles []string
		if !changedSince.IsZero() {
			// WithPrev, not the plain filtered variant: a NEW file whose
			// mtime predates the cut-off (cp -a) is invisible to an mtime
			// test and is caught by its absence from the parent listing
			// (issue #320).
			var err error
			if skippedFiles, err = tarDirectoryFilteredReporting(ctx, configDir, archivePath, changedSince, exclusions, effectiveCompression, prevPaths); err != nil {
				return nil, fmt.Errorf("archiving changed plugin config files: %w", err)
			}
		} else {
			var err error
			if skippedFiles, err = tarDirectoryReporting(ctx, configDir, archivePath, exclusions, effectiveCompression); err != nil {
				return nil, fmt.Errorf("archiving plugin config: %w", err)
			}
		}
		recordSkippedFiles(result, skippedFiles)
		result.Files = append(result.Files, backupFileInfo(archivePath))
		if err := WriteTarIndex(archivePath); err == nil {
			result.Files = append(result.Files, backupFileInfo(archivePath+IndexSuffix))
		}

		// The authoritative point-in-time listing. This is a prerequisite,
		// not parity decoration: the NEXT run loads it as its parent listing,
		// and without it the runner has no listing to load and degrades the
		// run to a full archive.
		if err := WriteEffectiveListing(configDir, archivePath, exclusions, skippedFiles); err == nil {
			result.Files = append(result.Files, backupFileInfo(archivePath+ListingSuffix))
		}
	}

	// Step 3: Save metadata.
	progress(item.Name, 80, "saving metadata")
	meta := map[string]string{
		"name":       pluginName,
		"plg_file":   pluginName + ".plg",
		"config_dir": configDir,
	}
	metaJSON, _ := json.MarshalIndent(meta, "", "  ")
	metaPath := filepath.Join(destDir, "plugin_meta.json")
	if err := os.WriteFile(metaPath, metaJSON, 0644); err != nil {
		return nil, fmt.Errorf("writing plugin metadata: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(metaPath))

	progress(item.Name, 100, "backup complete")
	result.Success = true
	return result, nil
}

// Restore extracts the plugin's .plg file and config directory back to
// /boot/config/plugins/. The plugin will be recognized on next Unraid boot
// or when the Plugins page is refreshed.
func (h *PluginHandler) Restore(ctx context.Context, item BackupItem, sourceDir string, progress ProgressFunc) error {
	progress(item.Name, 10, "reading metadata")

	pluginName := item.Name

	// Try to read metadata for plugin name.
	metaPath := filepath.Join(sourceDir, "plugin_meta.json")
	if data, err := os.ReadFile(metaPath); err == nil { // #nosec G304 — metaPath is sourceDir (caller-controlled temp dir) + fixed filename
		var meta struct {
			Name string `json:"name"`
		}
		if jsonErr := json.Unmarshal(data, &meta); jsonErr == nil && meta.Name != "" {
			pluginName = meta.Name
		}
	}

	safePluginName, err := normalizeRestoreComponent(pluginName)
	if err != nil {
		return err
	}
	pluginName = safePluginName

	// Step 1: Restore the .plg file.
	progress(item.Name, 30, "restoring plugin file")
	plgSrc := filepath.Join(sourceDir, pluginName+".plg")
	if data, err := os.ReadFile(plgSrc); err == nil { // #nosec G304 — pluginName validated by normalizeRestoreComponent above
		if err := writePluginInstaller(pluginName, data); err != nil {
			return fmt.Errorf("writing plugin file: %w", err)
		}
	} else {
		return fmt.Errorf("plugin file not found in backup: %w", err)
	}

	// Step 2: Restore config directory.
	progress(item.Name, 60, "restoring config")
	if configArchive, err := findArchive(sourceDir, "config.tar"); err == nil {
		// Honour an alternate destination, the same way the chunked path and
		// ContainerHandler.Restore do. Without this the setting was silently
		// dropped and the config always landed back in /boot/config/plugins
		// (issue #381). The .plg installer deliberately stays at pluginsDir:
		// Unraid only scans that directory, so relocating the installer would
		// produce a plugin that can never be recognised.
		configDir := pluginPath(pluginName)
		if restoreDest, _ := item.Settings["restore_destination"].(string); restoreDest != "" {
			if !restorePathSafe(restoreDest) || strings.Contains(restoreDest, "../") || strings.Contains(restoreDest, "..\\") {
				return fmt.Errorf("suspicious plugin restore destination %q", restoreDest)
			}
			normalized, err := normalizeRestorePath(restoreDest)
			if err != nil {
				return err
			}
			if _, err := safepath.CheckCustomRestoreDestination(restoreDest); err != nil {
				return err
			}
			configDir = normalized
		}
		if err := mkdirRestored(configDir, 0755); err != nil {
			return fmt.Errorf("creating config dir: %w", err)
		}
		include := extractRestoreFilePaths(item.Settings)
		if err := untarDirectoryFiltered(ctx, configArchive, configDir, include); err != nil { // untarDirectoryFiltered inherits Zip Slip (CWE-22) protection via joinArchiveTarget + resolveWithinBase
			return fmt.Errorf("restoring plugin config: %w", err)
		}
	}

	progress(item.Name, 100, "restore complete")
	return nil
}

// BackupChunked walks the plugin's config directory tree and chunks every
// regular file into the dedup repo, then records the plugin's .plg installer
// file in the manifest's Installer field so a dedup-only restore can reinstate
// it. Delegates the config directory to FolderHandler's manifest builder —
// plugins are folder-shaped under /boot/config/plugins/<name>/.
//
// item.Settings["path"] overrides the default config path lookup (used by
// tests so they can point at a t.TempDir() instead of /boot/config/plugins/);
// in production the runner does not set it and pluginPath(item.Name) applies.
//
// When no .plg file is present (a plugin without an installer, or tests) the
// manifest holds only the config files, exactly as the folder backup produced
// before this change, so existing restore points are unaffected.
func (h *PluginHandler) BackupChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, error) {
	safeName, err := normalizeRestoreComponent(item.Name)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("invalid plugin name: %w", err)
	}
	src, _ := item.Settings["path"].(string)
	hasConfig := true
	if src == "" {
		if err := checkPluginConfigDir(pluginPath(safeName)); err != nil {
			return dedup.ID{}, fmt.Errorf("plugin: %w", err)
		}
		src = pluginPath(safeName)
		if hasConfig, err = pluginHasConfig(src); err != nil {
			return dedup.ID{}, fmt.Errorf("plugin: reading config directory: %w", err)
		}
	} else if _, err := safepath.CheckFolderLocation(src); err != nil {
		return dedup.ID{}, fmt.Errorf("plugin: %w", err)
	}
	// Forward the incremental cut-off and exclusions into the folder proxy.
	// Dropping changed_since here is what made every dedup plugin backup a
	// full one: buildChunkedManifest's carry-forward branch never ran, so
	// every file was re-chunked (issue #351). prev_listing_paths is
	// deliberately NOT forwarded — the dedup path carries unchanged files
	// forward through the parent manifest, which it already receives, and
	// buildChunkedManifest does not read that setting.
	proxySettings := map[string]any{"path": src}
	if cs, ok := item.Settings["changed_since"].(string); ok && cs != "" {
		proxySettings["changed_since"] = cs
	}
	if ex, ok := item.Settings["exclude_paths"]; ok && ex != nil {
		proxySettings["exclude_paths"] = ex
	}
	proxy := BackupItem{Name: item.Name, Type: "folder", Settings: proxySettings}
	fh := &FolderHandler{}
	m := dedup.Manifest{Version: dedup.ManifestVersion, Item: item.Name, Files: map[string]dedup.ManifestEntry{}}
	if hasConfig {
		if m, _, _, err = fh.buildChunkedManifest(ctx, proxy, repo, parent, progress); err != nil {
			return dedup.ID{}, fmt.Errorf("plugin: chunking config for %q: %w", item.Name, err)
		}
	}

	// Record the .plg installer out-of-tree in the manifest. A missing
	// installer is optional when there is a configuration; anything else that is not a plain regular file
	// (a planted symlink, FIFO or directory) fails the backup, through the same
	// pinned reader as the classic backup (#595). Attached before PutManifest
	// because the config manifest is not yet flushed and so cannot be read back
	// mid-run.
	plgData, rErr := readPluginInstaller(safeName)
	switch {
	case rErr == nil:
		chunkID, pErr := repo.Put(plgData)
		if pErr != nil {
			return dedup.ID{}, fmt.Errorf("plugin: storing .plg for %q: %w", item.Name, pErr)
		}
		m.Installer = &dedup.ManifestEntry{Size: int64(len(plgData)), Chunks: []dedup.ID{chunkID}}
	case !hasConfig || !errors.Is(rErr, os.ErrNotExist):
		return dedup.ID{}, fmt.Errorf("plugin: reading .plg for %q: %w", item.Name, rErr)
	}
	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("plugin: writing manifest for %q: %w", item.Name, err)
	}
	return manifestID, nil
}

// RestoreChunked reconstructs the plugin's config directory tree from the
// manifest and, when the backup captured one, restores the .plg installer
// file. destPath selects the config restore directory: the runner passes it
// explicitly, but when empty it falls back to the item's restore_destination
// setting and then to the plugin's well-known directory
// (pluginPath(item.Name)) so production restore lands in
// /boot/config/plugins/<name>/. Tests pass a t.TempDir().
func (h *PluginHandler) RestoreChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, manifestID dedup.ID, destPath string, progress ProgressFunc) error {
	if _, err := normalizeRestoreComponent(item.Name); err != nil {
		return fmt.Errorf("invalid plugin name: %w", err)
	}
	if destPath == "" {
		// Mirror ContainerHandler.RestoreChunked: honour restore_destination as
		// a fallback before the well-known directory, so the parameter and the
		// setting cannot drift apart.
		if rd, _ := item.Settings["restore_destination"].(string); rd != "" {
			destPath = rd
		} else {
			destPath = pluginPath(item.Name)
		}
	}
	if destPath == "" {
		return fmt.Errorf("plugin: cannot resolve restore directory for %q", item.Name)
	}
	if custom, _ := item.Settings["restore_destination"].(string); custom != "" {
		if _, err := safepath.CheckCustomRestoreDestination(custom); err != nil {
			return err
		}
	} else if _, err := safepath.CheckFolderLocation(destPath); err != nil {
		return err
	}
	// Propagate the partial-restore file picker through the proxy item so a
	// selection made on a dedup plugin restore reaches FolderHandler.
	// RestoreChunked, which honours restore_file_paths. Without this the
	// setting is dropped and the whole config directory is restored.
	proxySettings := map[string]any{"path": destPath}
	if rfp := extractRestoreFilePaths(item.Settings); rfp != nil {
		proxySettings["restore_file_paths"] = rfp
	}
	m, err := repo.GetManifest(manifestID)
	if err != nil {
		return fmt.Errorf("plugin: reading manifest for %q: %w", item.Name, err)
	}
	if m.Installer != nil && len(m.Files) == 0 && len(m.Links) == 0 {
		// Installer only: leave whatever configuration is there now, as the
		// classic restore does.
		return h.restorePluginInstaller(ctx, item, repo, manifestID)
	}
	proxy := BackupItem{Name: item.Name, Type: "folder", Settings: proxySettings}
	fh := &FolderHandler{}
	if err := fh.restoreChunkedTree(ctx, proxy, repo, manifestID, destPath, progress); err != nil {
		return fmt.Errorf("plugin: restoring config for %q: %w", item.Name, err)
	}
	return h.restorePluginInstaller(ctx, item, repo, manifestID)
}

// restorePluginInstaller writes the plugin's .plg installer back to its
// well-known location (<pluginsDir>/<name>.plg) when the manifest carries one.
// Manifests written before the installer was captured have no Installer entry
// and this is a no-op.
func (h *PluginHandler) restorePluginInstaller(ctx context.Context, item BackupItem, repo *dedup.Repo, manifestID dedup.ID) error {
	m, err := repo.GetManifest(manifestID)
	if err != nil {
		return fmt.Errorf("plugin: reading manifest for %q: %w", item.Name, err)
	}
	if m.Installer == nil || len(m.Installer.Chunks) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := repo.Get(m.Installer.Chunks[0])
	if err != nil {
		return fmt.Errorf("plugin: reading stored .plg for %q: %w", item.Name, err)
	}

	// The destination base is a package var and the name is sanitised, so no
	// request-controlled value reaches the path.
	safeName, err := normalizeRestoreComponent(item.Name)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writePluginInstaller(safeName, data); err != nil {
		return fmt.Errorf("plugin: writing .plg for %q: %w", item.Name, err)
	}
	return nil
}

// writePluginInstaller writes <pluginsDir>/<name>.plg through a handle on the
// plugins directory, refusing to follow a symlink at that name. name must already
// be a validated single component.
func writePluginInstaller(name string, data []byte) error {
	root, err := openPluginsRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name+".plg", os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644) // #nosec G302 -- Unraid installs .plg files world-readable
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
