package db

import (
	"path/filepath"
	"testing"
)

// TestScheduleUnlockDataMigration proves the #807 upgrade unlocks any
// non-history Jobs previously left schedule_locked = 1 while keeping disabled
// legacy_history Jobs locked, and is idempotent across repeated opens.
func TestScheduleUnlockDataMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	seed := []struct {
		name           string
		jobKind        string
		scheduleLocked int
		enabled        int
	}{
		{"migrated-prod", JobKindMigrationProduction, 1, 0},
		{"standard-locked", JobKindStandard, 1, 0},
		{"standard-unlocked", JobKindStandard, 0, 1},
		{"imported-history", JobKindLegacyHistory, 1, 0},
	}
	for _, tc := range seed {
		if _, err := d.Exec(
			"INSERT INTO jobs (name, job_kind, schedule_locked, enabled, backup_type_chain) VALUES (?, ?, ?, ?, 'full')",
			tc.name, tc.jobKind, tc.scheduleLocked, tc.enabled,
		); err != nil {
			t.Fatalf("seeding %s: %v", tc.name, err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening runs dataMigrations, as an upgrade would.
	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	want := map[string]struct {
		locked  int
		enabled int
	}{
		"migrated-prod":     {locked: 0, enabled: 0},
		"standard-locked":   {locked: 0, enabled: 0},
		"standard-unlocked": {locked: 0, enabled: 1},
		"imported-history":  {locked: 1, enabled: 0},
	}
	checkRows := func(dbHandle *DB, pass string) {
		t.Helper()
		for name, expected := range want {
			var locked, enabled int
			if err := dbHandle.QueryRow(
				"SELECT schedule_locked, enabled FROM jobs WHERE name = ?", name,
			).Scan(&locked, &enabled); err != nil {
				t.Fatalf("%s reading %s: %v", pass, name, err)
			}
			if locked != expected.locked || enabled != expected.enabled {
				t.Errorf("%s job %q = (locked=%d, enabled=%d), want (locked=%d, enabled=%d)",
					pass, name, locked, enabled, expected.locked, expected.enabled)
			}
		}
	}

	checkRows(d2, "first upgrade")
	if err := d2.Close(); err != nil {
		t.Fatalf("Close d2: %v", err)
	}

	// Reopening a second time must be idempotent.
	d3, err := Open(path)
	if err != nil {
		t.Fatalf("third open: %v", err)
	}
	defer func() { _ = d3.Close() }()
	checkRows(d3, "second upgrade")
}

// TestImportedHistoryRenameDataMigration proves pre-existing default Imported
// History Jobs named "(Legacy)" are renamed to "(Imported)" on upgrade without
// colliding with an existing job name, and their descriptions drop "legacy".
func TestImportedHistoryRenameDataMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := d.Exec(
		`INSERT INTO jobs (name, description, job_kind, schedule_locked, enabled, backup_type_chain)
		 VALUES ('AppData Backup (Legacy)', 'Read-only imported AppData Backup legacy history (main)', ?, 1, 0, 'full')`,
		JobKindLegacyHistory,
	); err != nil {
		t.Fatalf("seed legacy history job: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = d2.Close() }()

	var name, desc string
	if err := d2.QueryRow(`SELECT name, description FROM jobs WHERE job_kind = ?`, JobKindLegacyHistory).Scan(&name, &desc); err != nil {
		t.Fatalf("query renamed job: %v", err)
	}
	if name != "AppData Backup (Imported)" {
		t.Errorf("name = %q, want %q", name, "AppData Backup (Imported)")
	}
	if desc != "Read-only imported AppData Backup history (main)" {
		t.Errorf("description = %q, want %q", desc, "Read-only imported AppData Backup history (main)")
	}
}
