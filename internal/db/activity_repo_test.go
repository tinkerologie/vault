package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func openActivityTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// TestCreateActivityLogEnforcesCap mirrors TestAppendRunLogEnforcesPerRunCap:
// with the table already at MaxActivityLogRows, one more insert through the
// public API must trim back to the cap — oldest entry evicted, newest kept.
func TestCreateActivityLogEnforcesCap(t *testing.T) {
	d := openActivityTestDB(t)

	// Seed exactly cap rows in one transaction via the internal Exec path
	// (LogActivity would pay the prune cost on every seed row).
	tx, err := d.Begin()
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	for i := 0; i < MaxActivityLogRows; i += 500 {
		// Batch the seed with a multi-row insert to keep the test fast.
		values := ""
		args := make([]any, 0, 500*4)
		for j := 0; j < 500 && i+j < MaxActivityLogRows; j++ {
			if values != "" {
				values += ","
			}
			values += "(?, 'backup', ?, '{}')"
			args = append(args, fmt.Sprintf("info"), fmt.Sprintf("seed-%d", i+j))
		}
		if _, err := tx.Exec("INSERT INTO activity_log (level, category, message, details) VALUES "+values, args...); err != nil {
			t.Fatalf("seed batch at %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}

	// One insert through the public API must trim the table back to the cap.
	if _, err := d.CreateActivityLog(ActivityLogEntry{Level: "info", Category: "backup", Message: "newest", Details: "{}"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Single-scenario integration test: at the cap, one more insert through
	// the public API must evict the oldest row and keep the newest.
	cases := []struct {
		name string
	}{
		{name: "insert at cap trims back to MaxActivityLogRows"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var n int
			if err := d.QueryRow("SELECT COUNT(*) FROM activity_log").Scan(&n); err != nil {
				t.Fatalf("count: %v", err)
			}
			if n != MaxActivityLogRows {
				t.Fatalf("rows = %d, want cap %d", n, MaxActivityLogRows)
			}

			// The oldest seed row was evicted; the newest entry survived.
			var oldest string
			if err := d.QueryRow("SELECT message FROM activity_log ORDER BY id ASC LIMIT 1").Scan(&oldest); err != nil {
				t.Fatalf("oldest: %v", err)
			}
			if oldest == "seed-0" {
				t.Fatalf("oldest row is still seed-0; cap prune did not run")
			}
			var newest string
			if err := d.QueryRow("SELECT message FROM activity_log ORDER BY id DESC LIMIT 1").Scan(&newest); err != nil {
				t.Fatalf("newest: %v", err)
			}
			if newest != "newest" {
				t.Fatalf("newest row = %q, want \"newest\"", newest)
			}
		})
	}
}

func TestExistingJobRunIDs_QueryFailureIsReturned(t *testing.T) {
	d := openActivityTestDB(t)
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	existing, err := d.ExistingJobRunIDs([]int64{1})
	if err == nil || !strings.Contains(err.Error(), "querying existing job runs") {
		t.Errorf("err = %v, want the query failure", err)
	}
	if existing != nil {
		t.Errorf("existing = %v, want nil: a failed lookup can't say which runs exist", existing)
	}
}

// A real job_runs id is always an integer, so the scan failure takes a stand-in
// table whose matching value doesn't read back as one: the driver hands over a
// float that formats as 1e+15.
func TestExistingJobRunIDs_ScanFailureIsReturned(t *testing.T) {
	d := openActivityTestDB(t)
	for _, stmt := range []string{
		`PRAGMA foreign_keys = OFF`,
		`DROP TABLE job_runs`,
		`CREATE TABLE job_runs (id REAL)`,
		`INSERT INTO job_runs (id) VALUES (1e15)`,
	} {
		if _, err := d.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	existing, err := d.ExistingJobRunIDs([]int64{1_000_000_000_000_000})
	if err == nil || !strings.Contains(err.Error(), "scanning existing job run") {
		t.Errorf("err = %v, want the scan failure", err)
	}
	if existing != nil {
		t.Errorf("existing = %v, want nil", existing)
	}
}

func TestCountActivityLogs(t *testing.T) {
	d := openActivityTestDB(t)

	n, err := d.CountActivityLogs(context.Background())
	if err != nil {
		t.Fatalf("count empty: %v", err)
	}
	if n != 0 {
		t.Errorf("empty count = %d, want 0", n)
	}

	d.LogActivity("info", "backup", "one", "{}")
	d.LogActivity("warn", "system", "two", "{}")
	d.LogActivity("error", "health", "three", "{}")

	n, err = d.CountActivityLogs(context.Background())
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 3 {
		t.Errorf("count = %d, want 3 across every category", n)
	}
}

func TestCountActivityLogsClosedDB(t *testing.T) {
	d := openActivityTestDB(t)
	_ = d.Close()
	if _, err := d.CountActivityLogs(context.Background()); err == nil {
		t.Fatal("expected an error from a closed database")
	}
}

func TestCountActivityLogsHonoursCancelledContext(t *testing.T) {
	d := openActivityTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.CountActivityLogs(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
