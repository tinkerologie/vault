//go:build !windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/storage"
)

// flashFixture builds a fake Unraid /boot tree holding every file the Flash
// Drive safety floor must drop next to the files it must keep.
func flashFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := []string{
		"bzimage",
		"bzroot",
		"syslinux/syslinux.cfg",
		"EFI/boot/bootx64.efi",
		"config/disk.cfg",
		"config/super.dat",
		"config/plugins/vault/vault.cfg",
		"config/plugins/vault/vault.key",
		"config/plugins/vault/snapshot-auth.enrolled",
		// Dropped by the safety floor:
		"prev/bzimage",
		"previous/bzroot",
		"System Volume Information/IndexerVolumeGuid",
		".Trash-0/files/old.txt",
		".Trashes/501/x",
		".Spotlight-V100/Store-V2/x",
		".fseventsd/0000",
		".TemporaryItems/folders.501/x",
		"tower-boot-backup-20260101-0000.zip",
		"config/tower-flash-backup-2026.zip",
		"config/tower-flash-config-20260101-0000.zip",
		"config/plugins/foo/cache.tmp",
		"config/plugins/vault/vault.db",
		"config/plugins/vault/vault.db-wal",
		"config/plugins/vault/vault.db-shm",
		"config/plugins/vault/vault.db.backup",
		"config/plugins/vault/vault.db.backup.auth",
		"config/plugins/vault/vault.db.migrated",
		// Dropped unless include_logs:
		"logs/syslog.txt",
	}
	for _, rel := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// useFlashRoot points the Flash Drive scopes at a fixture tree.
func useFlashRoot(t *testing.T, root string) {
	t.Helper()
	prev := flashBootRoot
	flashBootRoot = root
	t.Cleanup(func() { flashBootRoot = prev })
}

var flashDropped = []string{
	"prev/bzimage", "previous/bzroot", "System Volume Information/IndexerVolumeGuid",
	".Trash-0/files/old.txt", ".Trashes/501/x", ".Spotlight-V100/Store-V2/x",
	".fseventsd/0000", ".TemporaryItems/folders.501/x",
	"tower-boot-backup-20260101-0000.zip", "config/tower-flash-backup-2026.zip",
	"config/tower-flash-config-20260101-0000.zip", "config/plugins/foo/cache.tmp",
	"config/plugins/vault/vault.db", "config/plugins/vault/vault.db-wal",
	"config/plugins/vault/vault.db-shm", "config/plugins/vault/vault.db.backup",
	"config/plugins/vault/vault.db.backup.auth", "config/plugins/vault/vault.db.migrated",
}

var flashKept = []string{
	"bzimage", "bzroot", "syslinux/syslinux.cfg", "EFI/boot/bootx64.efi",
	"config/disk.cfg", "config/super.dat",
	"config/plugins/vault/vault.cfg", "config/plugins/vault/vault.key",
	"config/plugins/vault/snapshot-auth.enrolled",
}

// classicFlashBackup runs a classic (tar) folder backup and returns the
// archived regular-file names plus the folder_meta.json it wrote.
func classicFlashBackup(t *testing.T, settings map[string]any) ([]string, map[string]any) {
	t.Helper()
	dest := t.TempDir()
	item := BackupItem{Name: "Flash Drive", Type: "folder", Compression: CompressionNone, Settings: settings}
	if _, err := (&FolderHandler{}).Backup(context.Background(), item, dest, func(string, int, string) {}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	names := listTarEntries(t, filepath.Join(dest, "data.tar"))
	raw, err := os.ReadFile(filepath.Join(dest, "folder_meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("folder_meta.json: %v", err)
	}
	return names, meta
}

func chunkedFlashBackup(t *testing.T, settings map[string]any) []string {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	repoDir := t.TempDir()
	cfg := `{"path":"` + repoDir + `"}`
	adapter, err := storage.NewAdapter("local", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.CloseAdapter(adapter) })
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "flash", Type: "local", Config: cfg, DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := dedup.InitRepo(database, adapter, destID, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	item := BackupItem{Name: "Flash Drive", Type: "folder", Settings: settings}
	id, err := (&FolderHandler{}).BackupChunked(context.Background(), item, repo, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for p, e := range m.Files {
		if !e.IsDir {
			names = append(names, p)
		}
	}
	sort.Strings(names)
	return names
}

func assertFlashFloor(t *testing.T, names []string, prefix string) {
	t.Helper()
	for _, rel := range flashKept {
		want, ok := cutConfig(rel, prefix)
		if ok && !slices.Contains(names, want) {
			t.Errorf("%q missing from Flash Drive Backup (got %v)", want, names)
		}
	}
	for _, rel := range flashDropped {
		want, ok := cutConfig(rel, prefix)
		if ok && slices.Contains(names, want) {
			t.Errorf("%q must always be excluded for safety", want)
		}
	}
}

// cutConfig maps a boot-relative path into a config-scope tree.
func cutConfig(rel, prefix string) (string, bool) {
	if prefix == "" {
		return rel, true
	}
	if len(rel) > len(prefix) && rel[:len(prefix)] == prefix {
		return rel[len(prefix):], true
	}
	return "", false
}

func TestFlashDriveBackup_ScopesAndSafetyFloor(t *testing.T) {
	root := flashFixture(t)
	useFlashRoot(t, root)

	pipelines := map[string]func(*testing.T, map[string]any) []string{
		"classic": func(t *testing.T, s map[string]any) []string { n, _ := classicFlashBackup(t, s); return n },
		"chunked": chunkedFlashBackup,
	}
	for name, run := range pipelines {
		t.Run(name+"/full default", func(t *testing.T) {
			// A Flash Drive item saved before scopes existed: path and preset only.
			names := run(t, map[string]any{"path": "/boot", "preset": "flash"})
			assertFlashFloor(t, names, "")
			if slices.Contains(names, "logs/syslog.txt") {
				t.Error("logs/ must be excluded by default")
			}
		})
		t.Run(name+"/include_logs", func(t *testing.T) {
			names := run(t, map[string]any{"path": "/boot", "preset": "flash", "include_logs": true})
			assertFlashFloor(t, names, "")
			if !slices.Contains(names, "logs/syslog.txt") {
				t.Error("include_logs must back up logs/")
			}
		})
		t.Run(name+"/config scope", func(t *testing.T) {
			names := run(t, map[string]any{"path": "/boot", "preset": "flash", "flash_scope": "config"})
			assertFlashFloor(t, names, "config/")
			if slices.Contains(names, "bzimage") || slices.Contains(names, "config/disk.cfg") {
				t.Errorf("config scope must hold only /boot/config, relative to it: %v", names)
			}
		})
		t.Run(name+"/user exclusions kept", func(t *testing.T) {
			names := run(t, map[string]any{"path": "/boot", "preset": "flash", "exclude_paths": []any{"syslinux"}})
			if slices.Contains(names, "syslinux/syslinux.cfg") {
				t.Error("user exclusion dropped by flash routing")
			}
		})
		t.Run(name+"/custom boot folder untouched", func(t *testing.T) {
			// No preset: an ordinary folder item, even when it points at the
			// boot drive, gets no flash rules.
			names := run(t, map[string]any{"path": root})
			for _, rel := range []string{"prev/bzimage", "config/plugins/vault/vault.db-wal", "logs/syslog.txt"} {
				if !slices.Contains(names, rel) {
					t.Errorf("custom folder item lost %q", rel)
				}
			}
		})
	}
}

func TestFlashDriveBackup_IncrementalKeepsFloor(t *testing.T) {
	useFlashRoot(t, flashFixture(t))
	names, _ := classicFlashBackup(t, map[string]any{
		"path": "/boot", "preset": "flash", "changed_since": "2000-01-01T00:00:00Z",
	})
	assertFlashFloor(t, names, "")
}

func TestFlashDriveBackup_FolderMetaRecordsScope(t *testing.T) {
	root := flashFixture(t)
	useFlashRoot(t, root)
	_, meta := classicFlashBackup(t, map[string]any{"path": "/boot", "preset": "flash", "flash_scope": "config"})
	if meta["preset"] != "flash" || meta["flash_scope"] != "config" || meta["include_logs"] != false {
		t.Errorf("folder_meta.json = %v, want preset/scope/logs recorded", meta)
	}
	if meta["path"] != filepath.Join(root, "config") {
		t.Errorf("folder_meta.json path = %v, want the scope root", meta["path"])
	}
	_, meta = classicFlashBackup(t, map[string]any{"path": root})
	if _, has := meta["preset"]; has {
		t.Errorf("custom folder folder_meta.json gained flash keys: %v", meta)
	}
}

func TestFolderListItems_FlashDriveDefaults(t *testing.T) {
	useFlashRoot(t, flashFixture(t))
	items, err := (&FolderHandler{}).ListItems()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("ListItems = %d items, want the Flash Drive", len(items))
	}
	s := items[0].Settings
	if s["path"] != "/boot" || s["preset"] != "flash" || s["flash_scope"] != "full" || s["include_logs"] != false {
		t.Errorf("Flash Drive defaults = %v", s)
	}
}

// TestFlashRestoreNeverWritesTheBootDrive: the engine refuses a Flash Drive
// item onto the boot drive before writing anything, even through the custom
// restore policy's /boot/config/plugins allowance, and recognises an archive
// whose folder_meta.json records the flash preset. (The runner sets the
// preset on deduplicated restores of a Flash Drive item, so the chunked case
// below is what production sends.)
func TestFlashRestoreNeverWritesTheBootDrive(t *testing.T) {
	h := &FolderHandler{}
	noop := func(string, int, string) {}
	target := "/boot/config/plugins/vault-flash-restore-test"
	preset := BackupItem{Name: "Flash Drive", Type: "folder", Settings: map[string]any{"preset": "flash", "restore_destination": target}}
	if err := h.Restore(context.Background(), preset, t.TempDir(), noop); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Fatalf("classic preset restore = %v, want ErrBootOverwrite", err)
	}
	if err := h.RestoreChunked(context.Background(), preset, nil, dedup.ID{}, "", noop); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Fatalf("chunked preset restore = %v, want ErrBootOverwrite", err)
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "folder_meta.json"), []byte(`{"path":"/boot","preset":"flash","flash_scope":"full"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := BackupItem{Name: "Flash Drive", Type: "folder", Settings: map[string]any{"restore_destination": target}}
	if err := h.Restore(context.Background(), plain, src, noop); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Fatalf("folder_meta flash restore = %v, want ErrBootOverwrite", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("restore target was created: %v", err)
	}
}

// bootTreeRepo serves one manifest, for restoreChunkedTree.
type bootTreeRepo struct{ m dedup.Manifest }

func (r bootTreeRepo) Get(dedup.ID) ([]byte, error)                 { return nil, errors.New("no chunks") }
func (r bootTreeRepo) GetManifest(dedup.ID) (dedup.Manifest, error) { return r.m, nil }

// TestOlderFlashBackupsAreRecognisedWithoutTheirJobItem is review finding 1
// at the engine: an older Flash Drive Backup whose Job item was renamed,
// removed or replaced by a plain folder still never reaches the boot drive.
func TestOlderFlashBackupsAreRecognisedWithoutTheirJobItem(t *testing.T) {
	h := &FolderHandler{}
	noop := func(string, int, string) {}
	ctx := context.Background()
	plugins := "/boot/config/plugins/vault-flash-restore-test"

	// Classic: folder_meta.json records the source path /boot, no preset.
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "folder_meta.json"), []byte(`{"path":"/boot","name":"Flash"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, settings := range map[string]map[string]any{
		"deleted or renamed (custom destination)": {"restore_destination": plugins},
		"replaced by a plain folder at /boot":     {"path": "/boot"},
		"metadata path only (in place)":           {},
	} {
		item := BackupItem{Name: "Flash", Type: "folder", Settings: settings}
		err := h.Restore(ctx, item, src, noop)
		if !errors.Is(err, flash.ErrBootOverwrite) && !errors.Is(err, flash.ErrBootDriveRoot) {
			t.Errorf("classic %s = %v, want a boot-drive refusal", name, err)
		}
	}

	// Deduplicated: no source path is recorded, so the files tell.
	repo := bootTreeRepo{m: dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"bzroot": {}, "config/super.dat": {}, "config/disk.cfg": {},
	}}}
	item := BackupItem{Name: "Flash", Type: "folder", Settings: map[string]any{"restore_destination": plugins}}
	if err := h.restoreChunkedTree(ctx, item, repo, dedup.ID{}, plugins, noop); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Errorf("chunked boot tree = %v, want ErrBootOverwrite", err)
	}
	if _, err := os.Stat(plugins); !os.IsNotExist(err) {
		t.Fatalf("restore target was created: %v", err)
	}
}

// TestFolderRestoresNeverReplaceTheBootDriveRoot: any folder item, whatever
// its contents, is refused over /boot, /boot/config or /.
func TestFolderRestoresNeverReplaceTheBootDriveRoot(t *testing.T) {
	h := &FolderHandler{}
	noop := func(string, int, string) {}
	ctx := context.Background()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "folder_meta.json"), []byte(`{"path":"/mnt/user/appdata/x","name":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := bootTreeRepo{m: dedup.Manifest{Files: map[string]dedup.ManifestEntry{"notes.txt": {}}}}
	for _, target := range []string{"/boot", "/boot/config", "/boot/config/", "/"} {
		classic := BackupItem{Name: "x", Type: "folder", Settings: map[string]any{"path": target}}
		if err := h.Restore(ctx, classic, src, noop); !errors.Is(err, flash.ErrBootDriveRoot) {
			t.Errorf("classic restore to %q = %v, want ErrBootDriveRoot", target, err)
		}
		chunked := BackupItem{Name: "x", Type: "folder", Settings: map[string]any{"path": target}}
		// "/" is already outside the approved roots there; any refusal does.
		err := h.restoreChunkedTree(ctx, chunked, repo, dedup.ID{}, target, noop)
		if err == nil || (target != "/" && !errors.Is(err, flash.ErrBootDriveRoot)) {
			t.Errorf("chunked restore to %q = %v, want ErrBootDriveRoot", target, err)
		}
	}
}
