package recovery

import (
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/runner"
)

// TestFindPointLatestRefusesLockedNewest checks "<job>/latest" never falls
// back to an older backup when the newest one cannot be opened.
func TestFindPointLatestRefusesLockedNewest(t *testing.T) {
	s := &Session{points: []Point{
		{Job: "J", StoragePath: "J/2026-10-01_020000", CreatedAt: time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)},
		{Job: "J", StoragePath: "J/2026-10-02_020000", CreatedAt: time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC), Locked: true, LockedBy: "age"},
		{Job: "K", StoragePath: "K/2026-10-02_020000", CreatedAt: time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)},
	}}
	if _, err := s.FindPoint("J/latest"); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("J/latest = %v, want the locked-newest passphrase error", err)
	}
	p, err := s.FindPoint("K/latest")
	if err != nil || p.StoragePath != "K/2026-10-02_020000" {
		t.Fatalf("K/latest = %+v, %v", p, err)
	}
	if _, err := s.FindPoint("J/2026-10-01_020000"); err != nil {
		t.Fatalf("an explicit older point must still open: %v", err)
	}
	if _, err := s.FindPoint("missing/latest"); err == nil {
		t.Fatal("missing job resolved")
	}
}

// TestRunFolderTime checks both run-folder layouts parse, so locked runs
// (whose manifests are unreadable) still sort by time.
func TestRunFolderTime(t *testing.T) {
	for _, sp := range []string{"Job/2026-09-21_154834", "Job/35_2026-09-21_154834", "Job/2026-09-21_154834-2", "Job/2026-09-21_154834-r35"} {
		got, ok := runFolderTime(sp)
		if !ok || got.Year() != 2026 || got.Minute() != 48 {
			t.Errorf("runFolderTime(%q) = %v, %v", sp, got, ok)
		}
	}
	if _, ok := runFolderTime("Job/latest"); ok {
		t.Error("non-timestamp folder parsed")
	}
	p := pointFromManifest(map[string]any{"storage_path": "Job/2026-09-21_154834", "encrypted": true, "key": "dedup"})
	if p.CreatedAt.IsZero() || !p.Locked || p.LockedBy != "dedup" {
		t.Fatalf("locked point = %+v", p)
	}
}

// A backup the scan could not read is named with its reason, and "latest"
// never falls back past it without a word (#1015).
func TestFindPointExplainsSkippedBackups(t *testing.T) {
	s := &Session{
		storageType: "s3",
		points: []Point{
			{Job: "J", StoragePath: "J/2026-10-02_020000", CreatedAt: time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)},
			{Job: "K", StoragePath: "K/2026-10-02_020000", CreatedAt: time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)},
			{Job: "My Job", StoragePath: "My_Job/2026-10-02_020000", CreatedAt: time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)},
		},
		skipped: []runner.ImportOutcome{
			{StoragePath: "J/2026-10-03_020000", JobName: "J", Message: "Upgrade Vault."},
			{StoragePath: "K/2026-10-01_020000", JobName: "K", Message: "Upgrade Vault."},
			{StoragePath: "L/2026-10-01_020000", JobName: "L", Message: "Upgrade Vault."},
			// S3 stores the Job "My Job" in the folder "My_Job".
			{StoragePath: "My_Job/2026-10-03_020000", JobName: "My_Job", Message: "Upgrade Vault."},
			// A Job folder that could not be listed.
			{StoragePath: "Locked_Dir", JobName: "Locked_Dir", Message: "Upgrade Vault."},
		},
	}
	for _, ref := range []string{"J/latest", "J/2026-10-03_020000", "L/latest", "My Job/latest", "Locked Dir/latest"} {
		if _, err := s.FindPoint(ref); err == nil || !strings.Contains(err.Error(), "Upgrade Vault.") {
			t.Errorf("%s = %v, want the reason", ref, err)
		}
	}
	for _, ref := range []string{"J/2026-10-02_020000", "K/latest"} {
		if _, err := s.FindPoint(ref); err != nil {
			t.Errorf("%s = %v, want the readable backup", ref, err)
		}
	}
}

// Only S3 stores "My Job" as "My_Job": elsewhere they are two Jobs.
func TestFindPointKeepsLocalJobsApart(t *testing.T) {
	s := &Session{
		storageType: "local",
		points:      []Point{{Job: "My Job", StoragePath: "My Job/2026-10-02_020000"}},
		skipped:     []runner.ImportOutcome{{StoragePath: "My_Job/2026-10-03_020000", JobName: "My_Job", Message: "Upgrade Vault."}},
	}
	if _, err := s.FindPoint("My Job/latest"); err != nil {
		t.Errorf("another Job's backup blocks this one: %v", err)
	}
}

// Runs that started in the same second have a suffix, and still have an order.
func TestFindPointOrdersRunsOfOneSecond(t *testing.T) {
	const second = "J/2026-10-02_020000"
	for _, tc := range []struct {
		good, skipped string
		refused       bool
	}{
		{second, second + "-2", true},
		{second + "-2", second, false},
		{second + "-2", second + "-10", true},
		{second, second + "-r7", true},
		{second + "-r7", "J/2026-10-01_020000", false},
		{second, "J/2026-10-03_020000-2", true},
	} {
		s := &Session{
			points:  []Point{{Job: "J", StoragePath: tc.good}},
			skipped: []runner.ImportOutcome{{StoragePath: tc.skipped, JobName: "J", Message: "Upgrade Vault."}},
		}
		if _, err := s.FindPoint("J/latest"); (err != nil) != tc.refused {
			t.Errorf("good %s, skipped %s: err = %v, want refused = %v", tc.good, tc.skipped, err, tc.refused)
		}
	}
	// A folder with a name of its own is ordered by the manifest's time.
	s := &Session{
		points:  []Point{{Job: "J", StoragePath: "J/custom", CreatedAt: time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)}},
		skipped: []runner.ImportOutcome{{StoragePath: second, JobName: "J", Message: "Upgrade Vault."}},
	}
	if _, err := s.FindPoint("J/latest"); err != nil {
		t.Errorf("an older skipped backup blocks a newer one: %v", err)
	}
}
