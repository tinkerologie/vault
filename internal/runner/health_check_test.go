package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/ws"
)

// TestRunHealthChecksAllOk exercises the happy path with one local
// destination. RunHealthChecks should persist an "ok" status.
func TestRunHealthChecksAllOk(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)

	r.RunHealthChecks()

	got, err := database.GetStorageDestination(dest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "ok" {
		t.Errorf("LastHealthCheckStatus = %q, want ok (err=%q)", got.LastHealthCheckStatus, got.LastHealthCheckError)
	}
	if got.LastHealthCheckError != "" {
		t.Errorf("LastHealthCheckError = %q, want empty", got.LastHealthCheckError)
	}
}

// TestRunHealthChecksEmpty exercises the no-destination short-circuit.
// Should be a clean no-op (no panics, no logs interpreted as errors).
func TestRunHealthChecksEmpty(t *testing.T) {
	t.Parallel()
	r, _, _ := setupTestRunner(t)
	r.RunHealthChecks() // no destinations exist yet — must not panic.
}

// TestCheckStorageDestinationOK exercises the direct (one-shot) entry
// point against a healthy local destination.
func TestCheckStorageDestinationOK(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)

	status, msg := r.CheckStorageDestination(dest)
	if status != "ok" {
		t.Errorf("status = %q, want ok (msg=%q)", status, msg)
	}
	if msg != "" {
		t.Errorf("msg = %q, want empty", msg)
	}
	got, _ := database.GetStorageDestination(dest.ID)
	if got.LastHealthCheckStatus != "ok" {
		t.Errorf("LastHealthCheckStatus = %q, want ok", got.LastHealthCheckStatus)
	}
}

// TestCheckStorageDestinationAdapterConstructionFailure exercises the
// failure branch where NewAdapter itself returns an error (unknown type).
// recordBreakerOutcome should increment consecutive_failures.
func TestCheckStorageDestinationAdapterConstructionFailure(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "broken-type",
		Type:   "this-type-does-not-exist",
		Config: `{}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	dest, _ := database.GetStorageDestination(id)

	status, msg := r.CheckStorageDestination(dest)
	if status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
	if msg == "" {
		t.Errorf("msg should be populated on failure")
	}

	got, _ := database.GetStorageDestination(id)
	if got.LastHealthCheckStatus != "failed" {
		t.Errorf("persisted status = %q, want failed", got.LastHealthCheckStatus)
	}
	if got.LastHealthCheckError == "" {
		t.Errorf("LastHealthCheckError empty, want populated")
	}
	// recordBreakerOutcome failure path should have incremented the counter.
	if got.ConsecutiveFailures != 1 {
		t.Errorf("ConsecutiveFailures = %d, want 1", got.ConsecutiveFailures)
	}
}

// TestCheckStorageDestinationTestConnectionFailure exercises the path
// where adapter construction succeeds but TestConnection fails because
// the configured local path does not exist and cannot be Stat'd as a
// directory.
func TestCheckStorageDestinationTestConnectionFailure(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)

	// Point at a non-existent path. LocalAdapter.TestConnection returns an
	// error because os.Stat fails.
	missingDir := filepath.Join(t.TempDir(), "no-such-subdir-must-not-exist")
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "bad-path",
		Type:   "local",
		Config: `{"path":"` + missingDir + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	dest, _ := database.GetStorageDestination(id)

	status, msg := r.CheckStorageDestination(dest)
	if status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
	if msg == "" {
		t.Errorf("msg should be populated on failure")
	}
}

// TestCheckStorageDestinationRedactsCredentials makes sure a credential echoed
// in an adapter error never reaches the persisted, broadcast or logged message.
func TestCheckStorageDestinationRedactsCredentials(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)

	missing := filepath.Join(t.TempDir(), "password=hunter2", "share")
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "leaky",
		Type:   "local",
		Config: `{"path":"` + missing + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	dest, _ := database.GetStorageDestination(id)

	status, msg := r.CheckStorageDestination(dest)
	if status != "failed" {
		t.Fatalf("status = %q, want failed", status)
	}
	if strings.Contains(msg, "hunter2") {
		t.Errorf("returned message leaks the password: %q", msg)
	}
	got, _ := database.GetStorageDestination(id)
	if strings.Contains(got.LastHealthCheckError, "hunter2") {
		t.Errorf("persisted error leaks the password: %q", got.LastHealthCheckError)
	}
}

// TestBroadcastStorageHealthDoesNotPanic verifies the WS broadcast helper
// is safe with a live hub and no subscribers, and is a clean no-op with
// nil hub (the New() constructor accepts nil hub).
func TestBroadcastStorageHealthDoesNotPanic(t *testing.T) {
	t.Parallel()

	t.Run("with live hub", func(t *testing.T) {
		t.Parallel()
		hub := ws.NewHub()
		go hub.Run()
		dbPath := filepath.Join(t.TempDir(), "vault.db")
		d, err := db.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		r := New(d, hub, nil)
		r.broadcastStorageHealth(1, "ok", "")
		r.broadcastStorageHealth(2, "failed", "synthetic")
	})

	t.Run("with nil hub", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "vault.db")
		d, err := db.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		r := New(d, nil, nil)
		// broadcast() short-circuits on r.hub == nil; this exercises that
		// branch through broadcastStorageHealth.
		r.broadcastStorageHealth(1, "ok", "")
	})
}

// TestRecordBreakerOutcomeNilBreaker verifies the nil-breaker guard so the
// daemon can run without a configured breaker (defensive; New() always
// constructs one, but the field is documented as optional).
func TestRecordBreakerOutcomeNilBreaker(t *testing.T) {
	t.Parallel()
	r, _, _ := setupTestRunner(t)
	r.breaker = nil // forcibly drop the breaker
	// Should be a clean no-op — no panic, no DB write.
	r.recordBreakerOutcome(123, true)
	r.recordBreakerOutcome(123, false)
}

// TestRecordBreakerOutcomeMissingDest covers the fetch-failure log path.
func TestRecordBreakerOutcomeMissingDest(t *testing.T) {
	t.Parallel()
	r, _, _ := setupTestRunner(t)
	// dest 99999 doesn't exist — recordBreakerOutcome logs and returns
	// without panicking.
	r.recordBreakerOutcome(99999, true)
	r.recordBreakerOutcome(99999, false)
}

// TestRunHealthChecksSkipsReadOnlyLegacyDestinations verifies that daily
// health checks never write probe files into read-only legacy AppData Backup
// folders and never record health-check failures or trip circuit breakers when
// the legacy folder is removed from disk, while still checking normal writable
// destinations.
func TestRunHealthChecksSkipsReadOnlyLegacyDestinations(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)

	writableDest := createLocalDest(t, database, storageDir)

	// Existing legacy folder that must never receive probe files.
	legacyDir := filepath.Join(t.TempDir(), "appdata-legacy")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "AppData Legacy",
		Type:            "local",
		Config:          `{"path":"` + legacyDir + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Already-removed legacy folder with only MigrationSource set.
	removedDir := filepath.Join(t.TempDir(), "deleted-appdata-legacy")
	legacySourceOnlyID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "AppData Source Only",
		Type:            "local",
		Config:          `{"path":"` + removedDir + `"}`,
		ReadOnly:        false,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Already-removed folder with only ReadOnly set.
	legacyROOnlyID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:     "Legacy RO Only",
		Type:     "local",
		Config:   `{"path":"` + removedDir + `"}`,
		ReadOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run health checks before and after removing the legacy folder from disk.
	r.RunHealthChecks()

	entries, err := os.ReadDir(legacyDir)
	if err != nil {
		t.Fatalf("ReadDir(legacyDir): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero probe files in legacyDir, found %d entries", len(entries))
	}

	// Remove the legacy folder from disk and run several sweeps (enough to trip a breaker).
	if err := os.RemoveAll(legacyDir); err != nil {
		t.Fatalf("RemoveAll(legacyDir): %v", err)
	}
	for range 5 {
		r.RunHealthChecks()
	}

	// Writable destination must still be checked and marked ok.
	gotWritable, err := database.GetStorageDestination(writableDest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotWritable.LastHealthCheckStatus != "ok" {
		t.Errorf("writable LastHealthCheckStatus = %q, want ok (err=%q)", gotWritable.LastHealthCheckStatus, gotWritable.LastHealthCheckError)
	}

	// Every read-only legacy destination must remain untouched with zero failures / breaker trips.
	for _, id := range []int64{legacyID, legacySourceOnlyID, legacyROOnlyID} {
		got, err := database.GetStorageDestination(id)
		if err != nil {
			t.Fatalf("GetStorageDestination(%d): %v", id, err)
		}
		if got.LastHealthCheckStatus != "" {
			t.Errorf("dest %d LastHealthCheckStatus = %q, want empty", id, got.LastHealthCheckStatus)
		}
		if got.LastHealthCheckError != "" {
			t.Errorf("dest %d LastHealthCheckError = %q, want empty", id, got.LastHealthCheckError)
		}
		if got.LastHealthCheckAt != nil {
			t.Errorf("dest %d LastHealthCheckAt = %v, want nil", id, got.LastHealthCheckAt)
		}
		if got.ConsecutiveFailures != 0 {
			t.Errorf("dest %d ConsecutiveFailures = %d, want 0", id, got.ConsecutiveFailures)
		}
		if got.BreakerState == "open" {
			t.Errorf("dest %d BreakerState = %q, want not open", id, got.BreakerState)
		}
	}
}

// TestRunHealthChecksOnlyReadOnlyLegacyDestinations verifies the early return
// when all configured destinations are read-only legacy destinations.
func TestRunHealthChecksOnlyReadOnlyLegacyDestinations(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	missingDir := filepath.Join(t.TempDir(), "missing-legacy")
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Only Legacy",
		Type:            "local",
		Config:          `{"path":"` + missingDir + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}

	r.RunHealthChecks()

	got, err := database.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "" || got.ConsecutiveFailures != 0 {
		t.Errorf("expected untouched legacy dest, got status=%q failures=%d", got.LastHealthCheckStatus, got.ConsecutiveFailures)
	}
}

// TestCheckStorageDestinationSkipsReadOnlyLegacy verifies that a direct
// one-shot health check against a read-only legacy destination skips probing
// without mutating DB health state or tripping the circuit breaker.
func TestCheckStorageDestinationSkipsReadOnlyLegacy(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	missingDir := filepath.Join(t.TempDir(), "removed-legacy")
	id, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Legacy One-Shot",
		Type:            "local",
		Config:          `{"path":"` + missingDir + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}
	dest, err := database.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}

	status, msg := r.CheckStorageDestination(dest)
	if status != "skipped" {
		t.Errorf("status = %q, want skipped", status)
	}
	if msg == "" {
		t.Errorf("expected explanatory message for skipped read-only legacy destination")
	}

	got, err := database.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "" || got.ConsecutiveFailures != 0 || got.BreakerState == "open" {
		t.Errorf("expected untouched DB health/breaker state, got status=%q failures=%d breaker=%q",
			got.LastHealthCheckStatus, got.ConsecutiveFailures, got.BreakerState)
	}
}

// TestHealthChecksClearStaleLegacyFailureState verifies that if a read-only
// legacy destination already has persisted failed health or open circuit-breaker
// state from before the upgrade, both RunHealthChecks and CheckStorageDestination
// clear that stale state without probing disk.
func TestHealthChecksClearStaleLegacyFailureState(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	missingDir := filepath.Join(t.TempDir(), "stale-legacy")

	sweepID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Stale Legacy Sweep",
		Type:            "local",
		Config:          `{"path":"` + missingDir + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}
	oneShotID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Stale Legacy One-Shot",
		Type:            "local",
		Config:          `{"path":"` + missingDir + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []int64{sweepID, oneShotID} {
		if err := database.UpdateStorageDestinationHealth(id, "failed", "folder removed"); err != nil {
			t.Fatalf("seed failed health for %d: %v", id, err)
		}
		if err := database.OpenBreaker(id, 4); err != nil {
			t.Fatalf("seed open breaker for %d: %v", id, err)
		}
	}

	// 1. CheckStorageDestination clears stale state on one-shot check.
	oneShotDest, err := database.GetStorageDestination(oneShotID)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := r.CheckStorageDestination(oneShotDest)
	if status != "skipped" {
		t.Fatalf("CheckStorageDestination status = %q, want skipped", status)
	}
	gotOneShot, err := database.GetStorageDestination(oneShotID)
	if err != nil {
		t.Fatal(err)
	}
	if gotOneShot.LastHealthCheckStatus != "" || gotOneShot.LastHealthCheckError != "" ||
		gotOneShot.LastHealthCheckAt != nil || gotOneShot.ConsecutiveFailures != 0 ||
		gotOneShot.BreakerState != "closed" || gotOneShot.BreakerOpenedAt != nil {
		t.Errorf("one-shot stale legacy health not cleared: %+v", gotOneShot)
	}

	// 2. RunHealthChecks clears stale state during sweep.
	r.RunHealthChecks()
	gotSweep, err := database.GetStorageDestination(sweepID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSweep.LastHealthCheckStatus != "" || gotSweep.LastHealthCheckError != "" ||
		gotSweep.LastHealthCheckAt != nil || gotSweep.ConsecutiveFailures != 0 ||
		gotSweep.BreakerState != "closed" || gotSweep.BreakerOpenedAt != nil {
		t.Errorf("sweep stale legacy health not cleared: %+v", gotSweep)
	}
}
