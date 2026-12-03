package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func readDBPageStats(t *testing.T, d *DB) (freelist, pages, pageSize int64) {
	t.Helper()
	conn, err := d.Conn(t.Context())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer conn.Close()
	if err := conn.QueryRowContext(t.Context(), "PRAGMA freelist_count").Scan(&freelist); err != nil {
		t.Fatalf("freelist_count: %v", err)
	}
	if err := conn.QueryRowContext(t.Context(), "PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatalf("page_count: %v", err)
	}
	if err := conn.QueryRowContext(t.Context(), "PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	return freelist, pages, pageSize
}

func seedAndDeletePayload(t *testing.T, d *DB, totalRows, keepRows int) {
	t.Helper()
	payload := strings.Repeat("v", 4096)
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range totalRows {
		if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`,
			fmt.Sprintf("vac-row-%05d", i), payload); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Exec(`DELETE FROM settings WHERE key LIKE 'vac-row-%' AND key >= ?`,
		fmt.Sprintf("vac-row-%05d", keepRows)); err != nil {
		t.Fatal(err)
	}
}

func TestShouldVacuumPagesBoundaries(t *testing.T) {
	const ps = 4096
	const minPagesFor16MiB = (16 << 20) / ps // 4096 pages

	tests := []struct {
		name      string
		freelist  int64
		pageCount int64
		pageSize  int64
		want      bool
	}{
		{name: "zero pages", freelist: 0, pageCount: 0, pageSize: ps, want: false},
		{name: "zero freelist", freelist: 0, pageCount: 10000, pageSize: ps, want: false},
		{name: "just below 16 MiB despite 50%", freelist: minPagesFor16MiB - 1, pageCount: (minPagesFor16MiB - 1) * 2, pageSize: ps, want: false},
		{name: "exact 16 MiB and exact 10%", freelist: minPagesFor16MiB, pageCount: minPagesFor16MiB * 10, pageSize: ps, want: true},
		{name: "above 16 MiB but just below 10%", freelist: minPagesFor16MiB, pageCount: minPagesFor16MiB*10 + 1, pageSize: ps, want: false},
		{name: "above both thresholds", freelist: minPagesFor16MiB * 2, pageCount: minPagesFor16MiB * 10, pageSize: ps, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldVacuumPages(tc.freelist, tc.pageCount, tc.pageSize); got != tc.want {
				t.Errorf("shouldVacuumPages(%d, %d, %d) = %v, want %v",
					tc.freelist, tc.pageCount, tc.pageSize, got, tc.want)
			}
		})
	}
}

func TestVacuumIfNeeded(t *testing.T) {
	t.Run("skips when freelist below threshold", func(t *testing.T) {
		d, err := Open(filepath.Join(t.TempDir(), "low.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		// Seed ~1 MiB and delete most of it: high percentage, but well under 16 MiB.
		seedAndDeletePayload(t, d, 250, 10)
		freeBefore, _, _ := readDBPageStats(t, d)
		if freeBefore == 0 {
			t.Fatal("test premise: expected non-zero freelist after delete")
		}

		vacuumed, err := d.VacuumIfNeeded(t.Context())
		if err != nil {
			t.Fatalf("VacuumIfNeeded: %v", err)
		}
		if vacuumed {
			t.Fatal("VacuumIfNeeded = true, want false when reclaimable bytes < 16 MiB")
		}
		freeAfter, _, _ := readDBPageStats(t, d)
		if freeAfter == 0 {
			t.Fatal("freelist dropped to 0; VACUUM unexpectedly ran")
		}
	})

	t.Run("runs when freelist meets both byte and ratio thresholds", func(t *testing.T) {
		d, err := Open(filepath.Join(t.TempDir(), "high.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		// Seed ~22 MiB (5500 * 4 KiB) and delete ~20 MiB (keep 500 rows).
		seedAndDeletePayload(t, d, 5500, 500)
		freeBefore, pagesBefore, pageSize := readDBPageStats(t, d)
		if freeBefore*pageSize < 16<<20 || freeBefore*100 < pagesBefore*10 {
			t.Fatalf("test premise unmet: freelist=%d pages=%d pageSize=%d", freeBefore, pagesBefore, pageSize)
		}

		vacuumed, err := d.VacuumIfNeeded(t.Context())
		if err != nil {
			t.Fatalf("VacuumIfNeeded: %v", err)
		}
		if !vacuumed {
			t.Fatal("VacuumIfNeeded = false, want true")
		}
		freeAfter, pagesAfter, _ := readDBPageStats(t, d)
		if freeAfter != 0 {
			t.Fatalf("freelist after VACUUM = %d, want 0", freeAfter)
		}
		if pagesAfter >= pagesBefore {
			t.Fatalf("page_count did not shrink: before=%d after=%d", pagesBefore, pagesAfter)
		}
		var retained int
		if err := d.QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'vac-row-%'`).Scan(&retained); err != nil {
			t.Fatal(err)
		}
		if retained != 500 {
			t.Fatalf("retained rows = %d, want 500", retained)
		}
	})

	t.Run("returns error on closed database", func(t *testing.T) {
		d := closedTestDB(t)
		if vacuumed, err := d.VacuumIfNeeded(t.Context()); err == nil || vacuumed {
			t.Fatalf("VacuumIfNeeded on closed DB = (%v, %v), want (false, error)", vacuumed, err)
		}
	})

	t.Run("honors canceled context", func(t *testing.T) {
		d, err := Open(filepath.Join(t.TempDir(), "cancel.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if vacuumed, err := d.VacuumIfNeeded(ctx); !errors.Is(err, context.Canceled) || vacuumed {
			t.Fatalf("VacuumIfNeeded(canceled) = (%v, %v), want (false, context.Canceled)", vacuumed, err)
		}
	})
}
