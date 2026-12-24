package flash

import (
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestIsItem(t *testing.T) {
	cases := []struct {
		name     string
		itemType string
		settings map[string]any
		want     bool
	}{
		{"flash preset", "folder", map[string]any{"preset": "flash", "path": "/boot"}, true},
		{"preset case and spaces", "folder", map[string]any{"preset": " Flash "}, true},
		{"custom /boot folder", "folder", map[string]any{"path": "/boot"}, false},
		{"empty preset", "folder", map[string]any{"preset": ""}, false},
		{"wrong type", "container", map[string]any{"preset": "flash"}, false},
		{"non-string preset", "folder", map[string]any{"preset": 1}, false},
		{"nil settings", "folder", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsItem(tc.itemType, tc.settings); got != tc.want {
				t.Fatalf("IsItem = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsJobItem(t *testing.T) {
	if !IsJobItem(db.JobItem{ItemType: "folder", Settings: `{"path":"/boot","preset":"flash"}`}) {
		t.Fatal("flash job item not detected")
	}
	if IsJobItem(db.JobItem{ItemType: "folder", Settings: `{"path":"/boot"}`}) {
		t.Fatal("custom /boot folder detected as flash")
	}
	if IsJobItem(db.JobItem{ItemType: "folder", Settings: `not json`}) {
		t.Fatal("malformed settings detected as flash")
	}
}

func TestOptionsFromDefaults(t *testing.T) {
	// A Flash Drive Job saved before flash_scope existed keeps backing up the
	// whole drive without logs.
	o := OptionsFrom(map[string]any{"preset": "flash", "path": "/boot"})
	if o.Scope != ScopeFull || o.IncludeLogs {
		t.Fatalf("defaults = %+v, want full scope without logs", o)
	}
	o = OptionsFrom(map[string]any{"flash_scope": "config", "include_logs": true})
	if o.Scope != ScopeConfig || !o.IncludeLogs {
		t.Fatalf("explicit = %+v", o)
	}
	o = OptionsFrom(map[string]any{"flash_scope": "bogus", "include_logs": "yes"})
	if o.Scope != ScopeFull || o.IncludeLogs {
		t.Fatalf("invalid values must fall back to defaults, got %+v", o)
	}
}

func TestValidateSettings(t *testing.T) {
	ok := []map[string]any{
		{},
		{"flash_scope": "full"},
		{"flash_scope": "config", "include_logs": false},
		{"flash_scope": "", "include_logs": true},
	}
	for _, s := range ok {
		if err := ValidateSettings(s); err != nil {
			t.Errorf("ValidateSettings(%v) = %v, want nil", s, err)
		}
	}
	bad := []map[string]any{
		{"flash_scope": "boot"},
		{"flash_scope": 1},
		{"include_logs": "true"},
	}
	for _, s := range bad {
		if err := ValidateSettings(s); err == nil {
			t.Errorf("ValidateSettings(%v) = nil, want error", s)
		}
	}
}

func TestSourcePathAndArchivePrefix(t *testing.T) {
	full := Options{Scope: ScopeFull}
	cfg := Options{Scope: ScopeConfig}
	if got := full.SourcePath("/boot"); got != "/boot" {
		t.Errorf("full SourcePath = %q", got)
	}
	if got := cfg.SourcePath("/boot"); got != "/boot/config" {
		t.Errorf("config SourcePath = %q", got)
	}
	if got := cfg.SourcePath("/tmp/fixture"); got != "/tmp/fixture/config" {
		t.Errorf("config SourcePath with test root = %q", got)
	}
	if full.ArchivePrefix() != "" || cfg.ArchivePrefix() != "config/" {
		t.Errorf("ArchivePrefix full=%q config=%q", full.ArchivePrefix(), cfg.ArchivePrefix())
	}
}

func TestExclusionsFullScope(t *testing.T) {
	got := Options{Scope: ScopeFull}.Exclusions()
	want := []string{
		"prev", "previous", "System Volume Information", ".Trash-0", ".Trashes",
		".Spotlight-V100", ".fseventsd", ".TemporaryItems",
		"*-boot-backup-*.zip", "*-flash-backup-*.zip", "*-flash-config-*.zip", "*.tmp",
		"config/plugins/vault/vault.db",
		"config/plugins/vault/vault.db-wal",
		"config/plugins/vault/vault.db-shm",
		"config/plugins/vault/vault.db.backup",
		"config/plugins/vault/vault.db.backup.auth",
		"config/plugins/vault/vault.db.migrated",
		"logs",
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("full exclusions missing %q (got %v)", w, got)
		}
	}
	for _, keep := range []string{"config/plugins/vault/vault.cfg", "config/plugins/vault/vault.key", "config/plugins/vault/snapshot-auth.enrolled"} {
		if slices.Contains(got, keep) {
			t.Errorf("exclusions must keep %q", keep)
		}
	}
	withLogs := Options{Scope: ScopeFull, IncludeLogs: true}.Exclusions()
	if slices.Contains(withLogs, "logs") {
		t.Error("include_logs must drop the logs exclusion")
	}
}

func TestExclusionsConfigScopeRebased(t *testing.T) {
	got := Options{Scope: ScopeConfig}.Exclusions()
	for _, w := range []string{"plugins/vault/vault.db-wal", "plugins/vault/vault.db", "*.tmp", "*-flash-backup-*.zip", "*-flash-config-*.zip"} {
		if !slices.Contains(got, w) {
			t.Errorf("config exclusions missing %q (got %v)", w, got)
		}
	}
	for _, absent := range []string{"prev", "logs", "config/plugins/vault/vault.db"} {
		if slices.Contains(got, absent) {
			t.Errorf("config exclusions should not contain %q", absent)
		}
	}
}

func TestSafetyRulesDisplay(t *testing.T) {
	rules := SafetyRules()
	if len(rules) != 18 {
		t.Fatalf("SafetyRules() has %d entries, want 18", len(rules))
	}
	for _, r := range rules {
		if r.Pattern == "" || r.Reason == "" {
			t.Errorf("rule %+v missing pattern or reason", r)
		}
	}
}

func TestFromRestorePoint(t *testing.T) {
	flashJob := []db.JobItem{{ItemName: "Flash Drive", ItemType: "folder", Settings: `{"path":"/boot","preset":"flash","flash_scope":"config"}`}}
	customJob := []db.JobItem{{ItemName: "Flash Drive", ItemType: "folder", Settings: `{"path":"/boot"}`}}

	// New Restore Points record the scope they were taken with.
	rp := db.RestorePoint{Metadata: `{"item_types":{"Flash Drive":"folder"},"flash_items":{"Flash Drive":{"flash_scope":"config","include_logs":false}}}`}
	o, ok := FromRestorePoint(rp, "Flash Drive", nil)
	if !ok || o.Scope != ScopeConfig {
		t.Fatalf("recorded = %+v %v, want config", o, ok)
	}

	// Legacy Restore Points predate flash_items: the Job item decides, and the
	// scope is the full drive whatever the Job says now.
	legacy := db.RestorePoint{Metadata: `{"item_types":{"Flash Drive":"folder"}}`}
	o, ok = FromRestorePoint(legacy, "Flash Drive", flashJob)
	if !ok || o.Scope != ScopeFull || !o.IncludeLogs {
		t.Fatalf("legacy = %+v %v, want full with logs", o, ok)
	}
	// A plain folder item at /boot or /boot/config (which may have replaced
	// a Flash Drive item) counts for the restore boundary; deeper ones not.
	if o, ok := FromRestorePoint(legacy, "Flash Drive", customJob); !ok || o.Scope != ScopeFull {
		t.Fatalf("custom /boot folder = %+v %v, want full", o, ok)
	}
	configJob := []db.JobItem{{ItemName: "Flash Drive", ItemType: "folder", Settings: `{"path":"/boot/config/"}`}}
	if o, ok := FromRestorePoint(legacy, "Flash Drive", configJob); !ok || o.Scope != ScopeConfig {
		t.Fatalf("custom /boot/config folder = %+v %v, want config", o, ok)
	}
	pluginJob := []db.JobItem{{ItemName: "Flash Drive", ItemType: "folder", Settings: `{"path":"/boot/config/plugins/x"}`}}
	if _, ok := FromRestorePoint(legacy, "Flash Drive", pluginJob); ok {
		t.Fatal("plugin folder detected as flash")
	}
	containerJob := []db.JobItem{{ItemName: "Flash Drive", ItemType: "container", Settings: `{"path":"/boot"}`}}
	if _, ok := FromRestorePoint(legacy, "Flash Drive", containerJob); ok {
		t.Fatal("container item detected as flash")
	}
	if _, ok := FromRestorePoint(legacy, "Other", flashJob); ok {
		t.Fatal("unrelated item detected as flash")
	}
	if _, ok := FromRestorePoint(db.RestorePoint{Metadata: "{bad"}, "Flash Drive", nil); ok {
		t.Fatal("malformed metadata detected as flash")
	}
}

func TestFromFolderMeta(t *testing.T) {
	o, ok := FromFolderMeta([]byte(`{"path":"/boot/config","name":"Flash Drive","preset":"flash","flash_scope":"config"}`))
	if !ok || o.Scope != ScopeConfig {
		t.Fatalf("got %+v %v", o, ok)
	}
	o, ok = FromFolderMeta([]byte(`{"path":"/boot","name":"Flash Drive","preset":"flash"}`))
	if !ok || o.Scope != ScopeFull {
		t.Fatalf("got %+v %v", o, ok)
	}
	if _, ok := FromFolderMeta([]byte(`{"path":"/boot/config/plugins/x","name":"x"}`)); ok {
		t.Fatal("plugin folder_meta without preset detected as flash")
	}
	if _, ok := FromFolderMeta([]byte(`nope`)); ok {
		t.Fatal("malformed folder_meta detected as flash")
	}
}

func TestUnencryptedDestination(t *testing.T) {
	flashItem := []db.JobItem{{ItemType: "folder", Settings: `{"preset":"flash"}`}}
	custom := []db.JobItem{{ItemType: "folder", Settings: `{"path":"/boot"}`}}
	plain := db.StorageDestination{Type: "local"}
	dedupDest := db.StorageDestination{Type: "local", DedupEnabled: true}

	if !UnencryptedDestination(db.Job{Encryption: "none"}, plain, flashItem) {
		t.Error("flash on a plain destination without encryption must warn")
	}
	if !UnencryptedDestination(db.Job{Encryption: ""}, plain, flashItem) {
		t.Error("an empty encryption setting is unencrypted")
	}
	if UnencryptedDestination(db.Job{Encryption: "age"}, plain, flashItem) {
		t.Error("age-encrypted Job must not warn")
	}
	if UnencryptedDestination(db.Job{Encryption: "none"}, dedupDest, flashItem) {
		t.Error("a Deduplicated Destination encrypts its chunks and must not warn")
	}
	if UnencryptedDestination(db.Job{Encryption: "none"}, plain, custom) {
		t.Error("a custom /boot folder is not a Flash Drive item")
	}
}
