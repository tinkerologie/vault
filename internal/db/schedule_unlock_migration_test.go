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

// TestNormalizeMigrationProductionJobsDataMigration proves the #814 upgrade
// normalizes existing migration_production Jobs to standard (with schedule
// unlocked) while preserving Job Items, Destination, schedule, and Migration
// Session links, leaving legacy_history Jobs untouched, and remaining
// idempotent across repeated opens.
func TestNormalizeMigrationProductionJobsDataMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	destID, err := d.CreateStorageDestination(StorageDestination{
		Name:   "Vault Array",
		Type:   "local",
		Config: `{"path":"/mnt/user/backups/vault"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	sessRes, err := d.Exec(
		`INSERT INTO migration_sessions (source_identity, source_kind, status) VALUES ('appdata:test', 'appdata.backup', 'reconstructed')`,
	)
	if err != nil {
		t.Fatalf("insert migration_session: %v", err)
	}
	sessID, err := sessRes.LastInsertId()
	if err != nil {
		t.Fatalf("session id: %v", err)
	}

	prodRes, err := d.Exec(
		`INSERT INTO jobs (name, description, enabled, schedule, backup_type_chain, storage_dest_id, job_kind, migration_session_id, schedule_locked)
		 VALUES ('AppData Backup', 'Migrated Vault Job', 0, '0 3 * * *', 'full', ?, ?, ?, 1)`,
		destID, JobKindMigrationProduction, sessID,
	)
	if err != nil {
		t.Fatalf("insert migration_production job: %v", err)
	}
	prodJobID, err := prodRes.LastInsertId()
	if err != nil {
		t.Fatalf("prod job id: %v", err)
	}

	if _, err := d.Exec(
		`INSERT INTO job_items (job_id, item_type, item_id, item_name, settings, sort_order)
		 VALUES (?, 'container', 'cid-plex', 'plex', '{"group":"media"}', 1),
		        (?, 'folder', '/boot', 'Flash Drive', '{"path":"/boot","preset":"flash"}', 2)`,
		prodJobID, prodJobID,
	); err != nil {
		t.Fatalf("insert job_items: %v", err)
	}

	if _, err := d.Exec(
		`INSERT INTO migration_schedules (session_id, schedule_key, label, source_root, production_dest_id, production_job_id)
		 VALUES (?, 'main', 'Main', '/mnt/user/appdata-backups', ?, ?)`,
		sessID, destID, prodJobID,
	); err != nil {
		t.Fatalf("insert migration_schedules: %v", err)
	}

	if _, err := d.Exec(
		`INSERT INTO jobs (name, description, enabled, schedule, backup_type_chain, job_kind, migration_session_id, schedule_locked)
		 VALUES ('AppData Backup (Imported)', 'Imported history', 0, '', 'full', ?, ?, 1)`,
		JobKindLegacyHistory, sessID,
	); err != nil {
		t.Fatalf("insert legacy_history job: %v", err)
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	verify := func(dbHandle *DB, pass string) {
		t.Helper()

		got, err := dbHandle.GetJob(prodJobID)
		if err != nil {
			t.Fatalf("%s GetJob(prodJobID): %v", pass, err)
		}
		if got.JobKind != JobKindStandard {
			t.Errorf("%s prod job kind = %q, want %q", pass, got.JobKind, JobKindStandard)
		}
		if got.ScheduleLocked {
			t.Errorf("%s prod job schedule_locked = true, want false", pass)
		}
		if got.Enabled {
			t.Errorf("%s prod job enabled = true, want false", pass)
		}
		if got.StorageDestID != destID {
			t.Errorf("%s prod job storage_dest_id = %d, want %d", pass, got.StorageDestID, destID)
		}
		if got.Schedule != "0 3 * * *" {
			t.Errorf("%s prod job schedule = %q, want %q", pass, got.Schedule, "0 3 * * *")
		}
		if got.MigrationSessionID != sessID {
			t.Errorf("%s prod job migration_session_id = %d, want %d", pass, got.MigrationSessionID, sessID)
		}

		items, err := dbHandle.GetJobItems(prodJobID)
		if err != nil {
			t.Fatalf("%s GetJobItems: %v", pass, err)
		}
		if len(items) != 2 {
			t.Fatalf("%s got %d job items, want 2", pass, len(items))
		}
		if items[0].ItemName != "plex" || items[1].ItemName != "Flash Drive" {
			t.Errorf("%s job items = %+v, want plex and Flash Drive preserved", pass, items)
		}

		var linkedJobID int64
		if err := dbHandle.QueryRow(
			`SELECT production_job_id FROM migration_schedules WHERE session_id = ? AND schedule_key = 'main'`,
			sessID,
		).Scan(&linkedJobID); err != nil {
			t.Fatalf("%s query migration_schedules: %v", pass, err)
		}
		if linkedJobID != prodJobID {
			t.Errorf("%s migration_schedules.production_job_id = %d, want %d", pass, linkedJobID, prodJobID)
		}

		var legacyKind string
		var legacyLocked int
		if err := dbHandle.QueryRow(
			`SELECT job_kind, schedule_locked FROM jobs WHERE name = 'AppData Backup (Imported)'`,
		).Scan(&legacyKind, &legacyLocked); err != nil {
			t.Fatalf("%s query legacy_history job: %v", pass, err)
		}
		if legacyKind != JobKindLegacyHistory || legacyLocked != 1 {
			t.Errorf("%s legacy_history job = (kind=%q, locked=%d), want (%q, 1)", pass, legacyKind, legacyLocked, JobKindLegacyHistory)
		}
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("first reopen: %v", err)
	}
	verify(d2, "first upgrade")
	if err := d2.Close(); err != nil {
		t.Fatalf("Close d2: %v", err)
	}

	d3, err := Open(path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer func() { _ = d3.Close() }()
	verify(d3, "second upgrade")
}

// TestClearStaleLegacyDestinationHealthDataMigration verifies that upgrading
// clears pre-existing failed health-check and open circuit-breaker state on
// read-only legacy destinations while preserving writable destination health.
func TestClearStaleLegacyDestinationHealthDataMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	legacyRO, err := d.CreateStorageDestination(StorageDestination{
		Name:            "Legacy ReadOnly",
		Type:            "local",
		Config:          `{"path":"/mnt/user/old-ab"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("create legacyRO: %v", err)
	}
	legacySourceOnly, err := d.CreateStorageDestination(StorageDestination{
		Name:            "Legacy SourceOnly",
		Type:            "local",
		Config:          `{"path":"/mnt/user/old-ab-2"}`,
		ReadOnly:        false,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("create legacySourceOnly: %v", err)
	}
	writableID, err := d.CreateStorageDestination(StorageDestination{
		Name:   "Writable Local",
		Type:   "local",
		Config: `{"path":"/mnt/user/vault"}`,
	})
	if err != nil {
		t.Fatalf("create writable: %v", err)
	}

	for _, id := range []int64{legacyRO, legacySourceOnly, writableID} {
		if err := d.UpdateStorageDestinationHealth(id, "failed", "folder missing"); err != nil {
			t.Fatalf("seed health %d: %v", id, err)
		}
		if err := d.OpenBreaker(id, 3); err != nil {
			t.Fatalf("seed breaker %d: %v", id, err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	verify := func(dbHandle *DB, pass string) {
		t.Helper()
		for _, id := range []int64{legacyRO, legacySourceOnly} {
			got, err := dbHandle.GetStorageDestination(id)
			if err != nil {
				t.Fatalf("%s GetStorageDestination(%d): %v", pass, id, err)
			}
			if got.LastHealthCheckAt != nil || got.LastHealthCheckStatus != "" ||
				got.LastHealthCheckError != "" || got.ConsecutiveFailures != 0 ||
				got.BreakerState != "closed" || got.BreakerOpenedAt != nil {
				t.Errorf("%s legacy dest %d still has stale health/breaker state: %+v", pass, id, got)
			}
		}

		gotWritable, err := dbHandle.GetStorageDestination(writableID)
		if err != nil {
			t.Fatalf("%s GetStorageDestination(writable): %v", pass, err)
		}
		if gotWritable.LastHealthCheckStatus != "failed" || gotWritable.BreakerState != "open" || gotWritable.ConsecutiveFailures != 3 {
			t.Errorf("%s writable dest health should be preserved, got %+v", pass, gotWritable)
		}
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("first reopen: %v", err)
	}
	verify(d2, "first upgrade")
	if err := d2.Close(); err != nil {
		t.Fatalf("Close d2: %v", err)
	}

	d3, err := Open(path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer func() { _ = d3.Close() }()
	verify(d3, "second upgrade")
}
