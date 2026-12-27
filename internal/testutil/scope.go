package testutil

import (
	"database/sql"
	"testing"
)

// EnsureScope creates a minimal Job or Destination with the given id unless it
// already exists. An Anomaly can only be opened on a scope that exists (#989).
func EnsureScope(t testing.TB, d interface {
	Exec(query string, args ...any) (sql.Result, error)
}, kind string, id int64) {
	t.Helper()
	destID := id
	if kind == "job" {
		destID = 1
	}
	if _, err := d.Exec(`INSERT INTO storage_destinations (id, name, type, config)
		SELECT ?, 'scope-' || ?, 'local', '{}'
		WHERE NOT EXISTS (SELECT 1 FROM storage_destinations WHERE id = ?)`, destID, destID, destID); err != nil {
		t.Fatalf("create destination %d: %v", destID, err)
	}
	if kind != "job" {
		return
	}
	if _, err := d.Exec(`INSERT INTO jobs (id, name, storage_dest_id)
		SELECT ?, 'scope-' || ?, ? WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`, id, id, destID, id); err != nil {
		t.Fatalf("create job %d: %v", id, err)
	}
}

// AddReplicationSource records a replication source with the given ID, so that a
// replicated job can name it.
func AddReplicationSource(t testing.TB, d interface {
	Exec(query string, args ...any) (sql.Result, error)
}, id int64) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO replication_sources (id, name, url) VALUES (?, 'source-' || ?, 'http://fixture.invalid')`, id, id); err != nil {
		t.Fatalf("create replication source %d: %v", id, err)
	}
}
