// Package flash owns the Flash Drive Backup rules: how a Flash Drive item or
// Restore Point is recognised, which part of the USB boot drive a scope
// covers, and the safety exclusion floor every Flash Drive Backup applies.
//
// A Flash Drive item is stored as an ordinary folder item whose settings carry
// preset "flash" (no database or Restore Point migration). Everything that
// treats such an item differently asks this package, so the backup engine,
// the runner, Job Intake, the API and the restore path agree on one answer.
package flash

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
)

const (
	// Preset is the folder-item settings preset that marks a Flash Drive item.
	Preset = "flash"
	// Root is the Unraid USB boot drive mount point.
	Root = "/boot"

	// ScopeFull backs up the whole boot drive (/boot). It is the default for
	// new Flash Drive items and for items saved before scopes existed.
	ScopeFull = "full"
	// ScopeConfig backs up only /boot/config, the OS-version-independent part.
	ScopeConfig = "config"

	// SettingScope and SettingIncludeLogs are the folder-item settings keys.
	SettingScope       = "flash_scope"
	SettingIncludeLogs = "include_logs"

	// MetadataKey is the Restore Point metadata key that records, per item
	// name, the scope a Flash Drive Backup was taken with.
	MetadataKey = "flash_items"

	configDir = "config"
	logsDir   = "logs"
	vaultDir  = "config/plugins/vault"
)

// Options is a Flash Drive item's resolved backup scope.
type Options struct {
	Scope       string `json:"flash_scope"`
	IncludeLogs bool   `json:"include_logs"`
}

// SafetyRule is one entry of the non-removable exclusion floor, with the
// reason shown next to it in the Job Editor.
type SafetyRule struct {
	// Pattern is relative to the boot drive root (/boot). A pattern without
	// glob characters matches that path and everything under it; a glob also
	// matches any file name at any depth.
	Pattern string `json:"pattern"`
	Reason  string `json:"reason"`
}

// safetyRules is the exclusion floor. Order is the display order.
var safetyRules = []SafetyRule{
	{"prev", "Previous Unraid OS image"},
	{"previous", "Previous Unraid OS image"},
	{"System Volume Information", "Windows system folder"},
	{".Trash-0", "Desktop trash folder"},
	{".Trashes", "macOS trash folder"},
	{".Spotlight-V100", "macOS search index"},
	{".fseventsd", "macOS file event log"},
	{".TemporaryItems", "macOS temporary files"},
	{"*-boot-backup-*.zip", "Earlier flash backup archive"},
	{"*-flash-backup-*.zip", "Earlier flash backup archive"},
	{"*-flash-config-*.zip", "Earlier flash backup archive"},
	{"*.tmp", "Temporary file"},
	{vaultDir + "/vault.db", "Live Vault database (saved separately)"},
	{vaultDir + "/vault.db-wal", "Vault database write-ahead log"},
	{vaultDir + "/vault.db-shm", "Vault database shared memory"},
	{vaultDir + "/vault.db.backup", "USB Database Shadow copy"},
	{vaultDir + "/vault.db.backup.auth", "USB Database Shadow signature"},
	{vaultDir + "/vault.db.migrated", "Leftover from a database move"},
}

// SafetyRules returns the non-removable exclusion floor for display.
func SafetyRules() []SafetyRule {
	out := make([]SafetyRule, len(safetyRules))
	copy(out, safetyRules)
	return out
}

// LogsPattern is the boot-drive-relative logs folder excluded unless the item
// opts in with include_logs.
const LogsPattern = logsDir

// IsItem reports whether an item of itemType with the given settings is a
// Flash Drive item. A folder item that merely points at /boot without the
// preset is a custom folder and is not one.
func IsItem(itemType string, settings map[string]any) bool {
	if itemType != "folder" || settings == nil {
		return false
	}
	return IsPresetSettings(settings)
}

// IsPresetSettings reports whether folder settings carry the flash preset,
// for callers that already know the item is a folder.
func IsPresetSettings(settings map[string]any) bool {
	p, _ := settings["preset"].(string)
	return strings.EqualFold(strings.TrimSpace(p), Preset)
}

// IsJobItem reports whether a persisted Job item is a Flash Drive item.
func IsJobItem(item db.JobItem) bool {
	if item.ItemType != "folder" {
		return false
	}
	var settings map[string]any
	if json.Unmarshal([]byte(item.Settings), &settings) != nil {
		return false
	}
	return IsItem(item.ItemType, settings)
}

// OptionsFrom resolves the scope from a Flash Drive item's settings. Missing
// or invalid values take the defaults: full scope, logs excluded. Job Intake
// rejects invalid values at save time, so the fallback only covers rows that
// predate the settings.
func OptionsFrom(settings map[string]any) Options {
	o := Options{Scope: ScopeFull}
	if s, _ := settings[SettingScope].(string); s == ScopeConfig {
		o.Scope = ScopeConfig
	}
	if b, ok := settings[SettingIncludeLogs].(bool); ok {
		o.IncludeLogs = b
	}
	return o
}

// ValidateSettings checks the flash-specific settings of a Flash Drive item.
func ValidateSettings(settings map[string]any) error {
	if raw, ok := settings[SettingScope]; ok && raw != nil {
		s, isString := raw.(string)
		if !isString || (s != "" && s != ScopeFull && s != ScopeConfig) {
			return fmt.Errorf("flash_scope must be %q or %q", ScopeFull, ScopeConfig)
		}
	}
	if raw, ok := settings[SettingIncludeLogs]; ok && raw != nil {
		if _, isBool := raw.(bool); !isBool {
			return fmt.Errorf("include_logs must be true or false")
		}
	}
	return nil
}

// SourcePath returns the directory the scope backs up under root, which is
// Root in production and a fixture directory in tests.
func (o Options) SourcePath(root string) string {
	if o.Scope == ScopeConfig {
		return path.Join(root, configDir)
	}
	return path.Clean(root)
}

// ArchivePrefix is the boot-drive-relative prefix of the backed-up tree:
// entries of a config-scope backup are relative to /boot/config, so they sit
// under "config/" on a rebuilt drive.
func (o Options) ArchivePrefix() string {
	if o.Scope == ScopeConfig {
		return configDir + "/"
	}
	return ""
}

// Exclusions returns the patterns, relative to SourcePath, that every backup
// of this scope must exclude: the safety floor, plus the logs folder unless
// opted in. Patterns outside the scope's tree are dropped.
func (o Options) Exclusions() []string {
	out := make([]string, 0, len(safetyRules)+1)
	for _, r := range safetyRules {
		if p, ok := o.rebase(r.Pattern); ok {
			out = append(out, p)
		}
	}
	if !o.IncludeLogs {
		if p, ok := o.rebase(LogsPattern); ok {
			out = append(out, p)
		}
	}
	return out
}

// rebase maps a boot-drive-relative pattern onto the scope's source tree.
func (o Options) rebase(pattern string) (string, bool) {
	if strings.ContainsAny(pattern, "*?[") || o.Scope != ScopeConfig {
		return pattern, true
	}
	rest, ok := strings.CutPrefix(pattern, configDir+"/")
	return rest, ok
}

// FromRestorePoint reports whether itemName in rp is a Flash Drive Backup and
// with which scope. Restore Points written since flash scopes exist record it
// under MetadataKey. Older ones are recognised from the Job's item (jobItems):
// the flash preset (always full-drive backups that included the logs
// folder), or a plain folder item whose path is /boot or /boot/config.
func FromRestorePoint(rp db.RestorePoint, itemName string, jobItems []db.JobItem) (Options, bool) {
	if rp.Metadata != "" {
		var meta struct {
			Items map[string]Options `json:"flash_items"`
		}
		if json.Unmarshal([]byte(rp.Metadata), &meta) != nil {
			return Options{}, false
		}
		if o, ok := meta.Items[itemName]; ok {
			if o.Scope != ScopeConfig {
				o.Scope = ScopeFull
			}
			return o, true
		}
	}
	for _, it := range jobItems {
		if it.ItemName != itemName || it.ItemType != "folder" {
			continue
		}
		if IsJobItem(it) {
			return Options{Scope: ScopeFull, IncludeLogs: true}, true
		}
		// A plain folder item at the boot drive or its config folder backs
		// up the same files as a Flash Drive item, and may have replaced
		// one: the boundary treats it the same way.
		var s struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(it.Settings), &s) == nil && strings.TrimSpace(s.Path) != "" {
			switch filepath.Clean(strings.TrimSpace(s.Path)) {
			case Root:
				return Options{Scope: ScopeFull, IncludeLogs: true}, true
			case filepath.Join(Root, configDir):
				return Options{Scope: ScopeConfig}, true
			}
		}
	}
	return Options{}, false
}

// FromFolderMeta reads the folder_meta.json stored beside a folder archive and
// reports whether it describes a Flash Drive Backup: the flash preset, or,
// for archives written before flash scopes existed, a recorded source path of
// /boot or /boot/config, whatever today's Job item says.
func FromFolderMeta(data []byte) (Options, bool) {
	var meta struct {
		Path   string `json:"path"`
		Preset string `json:"preset"`
		Scope  string `json:"flash_scope"`
		Logs   bool   `json:"include_logs"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return Options{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Preset), Preset) {
		// Older archives carry no preset, but the recorded source path
		// still says what was backed up: the boot drive or its config.
		switch p := strings.TrimSpace(meta.Path); {
		case p == "":
			return Options{}, false
		case filepath.Clean(p) == Root:
			return Options{Scope: ScopeFull, IncludeLogs: true}, true
		case filepath.Clean(p) == filepath.Join(Root, configDir):
			return Options{Scope: ScopeConfig}, true
		}
		return Options{}, false
	}
	o := Options{Scope: ScopeFull, IncludeLogs: meta.Logs}
	if meta.Scope == ScopeConfig {
		o.Scope = ScopeConfig
	}
	return o, true
}

// UnencryptedDestination reports whether job backs up a Flash Drive item
// without encryption at rest: no age encryption on the Job and a Destination
// that is not deduplicated (Deduplicated Destinations encrypt every chunk).
// /boot/config holds server secrets, so callers warn but never block: an
// air-gapped or externally encrypted Destination is a valid choice.
func UnencryptedDestination(job db.Job, dest db.StorageDestination, items []db.JobItem) bool {
	if job.Encryption == "age" || dest.DedupEnabled {
		return false
	}
	for _, it := range items {
		if IsJobItem(it) {
			return true
		}
	}
	return false
}

// LooksLikeBootTree reports whether a backed-up tree is a boot drive, or its
// config folder, from the files it holds. has answers for tree-relative,
// slash-separated paths. Deduplicated Restore Points record no source path,
// so this recognises an older Flash Drive Backup whose Job item has since
// been renamed, removed or replaced.
func LooksLikeBootTree(has func(string) bool) (Options, bool) {
	for _, p := range []string{"bzroot", "bzimage", configDir + "/super.dat", DiskCfg} {
		if has(p) {
			return Options{Scope: ScopeFull, IncludeLogs: true}, true
		}
	}
	if has("super.dat") || (has("disk.cfg") && has("ident.cfg")) {
		return Options{Scope: ScopeConfig}, true
	}
	return Options{}, false
}
