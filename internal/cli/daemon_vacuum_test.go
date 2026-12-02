package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func freelistCountForTest(t *testing.T, path string) int64 {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer d.Close()
	conn, err := d.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var free int64
	if err := conn.QueryRowContext(t.Context(), "PRAGMA freelist_count").Scan(&free); err != nil {
		t.Fatal(err)
	}
	return free
}

func seedFreelistDB(t *testing.T, path string, totalRows, keepRows int) {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Mark older copies already scrubbed so SealSecretsAtRest does not run its
	// own scrub VACUUM on this already-sealed fixture.
	if err := d.SetSetting("secrets_seal_copies_done", "1"); err != nil {
		t.Fatal(err)
	}

	payload := strings.Repeat("d", 4096)
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range totalRows {
		if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`,
			fmt.Sprintf("boot-vac-%05d", i), payload); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM settings WHERE key LIKE 'boot-vac-%' AND key >= ?`,
		fmt.Sprintf("boot-vac-%05d", keepRows)); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonStartupConditionalVacuum(t *testing.T) {
	t.Run("skips VACUUM on boot when freelist is below threshold", func(t *testing.T) {
		e := newDaemonEnv458(t)
		seedFreelistDB(t, e.dbPath, 200, 10)
		if free := freelistCountForTest(t, e.dbPath); free == 0 {
			t.Fatal("test premise: expected non-zero freelist before startup")
		}

		if err := e.run(t); err != nil {
			t.Fatalf("daemon run: %v", err)
		}

		if free := freelistCountForTest(t, e.dbPath); free == 0 {
			t.Fatal("daemon startup ran VACUUM despite low freelist; expected skip")
		}
	})

	t.Run("runs VACUUM on boot when freelist exceeds threshold", func(t *testing.T) {
		e := newDaemonEnv458(t)
		seedFreelistDB(t, e.dbPath, 5500, 500)
		if free := freelistCountForTest(t, e.dbPath); free == 0 {
			t.Fatal("test premise: expected non-zero freelist before startup")
		}

		if err := e.run(t); err != nil {
			t.Fatalf("daemon run: %v", err)
		}

		if free := freelistCountForTest(t, e.dbPath); free != 0 {
			t.Fatalf("freelist after daemon startup = %d, want 0 (VACUUM should have run)", free)
		}
	})
}
