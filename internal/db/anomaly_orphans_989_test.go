package db

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/testutil"
)

// openAnomalyOn records an open anomaly for one Job or Destination.
func openAnomalyOn(t *testing.T, d *DB, fingerprint, scopeKind string, scopeID int64) int64 {
	t.Helper()
	a := makeAnomaly(fingerprint)
	a.ScopeKind, a.ScopeID = scopeKind, scopeID
	if _, err := d.InsertOpenAnomaly(a); err != nil {
		t.Fatal(err)
	}
	row, err := d.GetOpenAnomalyByFingerprint(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func wantAnomalyOpen(t *testing.T, d *DB, id int64) {
	t.Helper()
	a, err := d.GetAnomaly(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "open" || a.ResolvedAt != nil || a.AckReason != "" {
		t.Errorf("anomaly %q = state %q, resolved %v, reason %q; want it left open", a.Fingerprint, a.State, a.ResolvedAt, a.AckReason)
	}
}

func wantAnomalyResolved(t *testing.T, d *DB, id int64, reason string) {
	t.Helper()
	a, err := d.GetAnomaly(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "resolved" || a.AckReason != reason {
		t.Errorf("anomaly %q = state %q, reason %q; want resolved, %q", a.Fingerprint, a.State, a.AckReason, reason)
	}
	if a.ResolvedAt == nil || time.Since(*a.ResolvedAt).Abs() > time.Minute {
		t.Errorf("anomaly %q resolved_at = %v; want about now", a.Fingerprint, a.ResolvedAt)
	}
}

func newJobOn(t *testing.T, d *DB, name string, destID int64) int64 {
	t.Helper()
	id, err := d.CreateJob(Job{Name: name, StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newLocalDest(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	id, err := d.CreateStorageDestination(StorageDestination{Name: name, Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A deleted Job can never run again, so its open anomalies can't clear
// themselves: the delete resolves them and keeps the history (#989).
func TestDeleteJobResolvesItsOpenAnomalies(t *testing.T) {
	d := setupTestDB(t)
	dest := newLocalDest(t, d, "dest")
	gone, kept := newJobOn(t, d, "gone", dest), newJobOn(t, d, "kept", dest)

	size := openAnomalyOn(t, d, "gone-size", "job", gone)
	duration := openAnomalyOn(t, d, "gone-duration", "job", gone)
	other := openAnomalyOn(t, d, "kept-size", "job", kept)
	onDest := openAnomalyOn(t, d, "dest-capacity", "destination", dest)
	acked := openAnomalyOn(t, d, "gone-acked", "job", gone)
	if _, err := d.AckAnomaly(acked, "dismiss", "me", "known", time.Now()); err != nil {
		t.Fatal(err)
	}
	expected := openAnomalyOn(t, d, "gone-expected", "job", gone)
	if _, err := d.AckAnomaly(expected, "mark_expected", "me", "planned", time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := d.DeleteJob(gone); err != nil {
		t.Fatal(err)
	}
	wantAnomalyResolved(t, d, size, "Job deleted")
	wantAnomalyResolved(t, d, duration, "Job deleted")
	wantAnomalyOpen(t, d, other)
	wantAnomalyOpen(t, d, onDest)
	for id, want := range map[int64][2]string{acked: {"acknowledged", "known"}, expected: {"expected", "planned"}} {
		a, err := d.GetAnomaly(id)
		if err != nil {
			t.Fatal(err)
		}
		if a.State != want[0] || a.AckReason != want[1] || a.ResolvedAt != nil {
			t.Errorf("terminal anomaly = state %q, reason %q, resolved %v; want it unchanged %v", a.State, a.AckReason, a.ResolvedAt, want)
		}
	}

	if err := d.DeleteJob(gone); err != nil {
		t.Errorf("deleting a Job that is already gone: %v", err)
	}
}

func TestRefusedDeleteJobLeavesAnomaliesOpen(t *testing.T) {
	d := setupTestDB(t)
	job := newJobOn(t, d, "restoring", newLocalDest(t, d, "dest"))
	run, err := d.CreateJobRun(JobRun{JobID: job, Status: "running", RunType: "restore"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO restore_requests (id, owner_digest, requester_name, operation, status, created_at, expires_at)
		VALUES ('r1', 'o', 'n', '{}', 'running', 1, 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO restore_request_approvals (request_id, run_id, approved_at, operator_name, review_digest)
		VALUES ('r1', ?, 1, 'op', 'd')`, run); err != nil {
		t.Fatal(err)
	}
	open := openAnomalyOn(t, d, "size", "job", job)

	if err := d.DeleteJob(job); !errors.Is(err, ErrApprovedRestoreRunning) {
		t.Fatalf("DeleteJob = %v, want ErrApprovedRestoreRunning", err)
	}
	if _, err := d.GetJob(job); err != nil {
		t.Errorf("refused delete removed the Job: %v", err)
	}
	wantAnomalyOpen(t, d, open)
}

// The Job delete and the anomaly update commit together or not at all.
func TestDeleteRollsBackWhenAnomaliesCannotBeResolved(t *testing.T) {
	d := setupTestDB(t)
	dest, spare := newLocalDest(t, d, "dest"), newLocalDest(t, d, "spare")
	job := newJobOn(t, d, "job", dest)
	openAnomalyOn(t, d, "size", "job", job)
	openAnomalyOn(t, d, "capacity", "destination", spare)
	if _, err := d.Exec(`UPDATE jobs SET source_id = 7 WHERE id = ?`, job); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON anomalies BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	if err := d.DeleteJob(job); err == nil {
		t.Error("DeleteJob succeeded, want the anomaly error")
	}
	if err := d.DeleteReplicationSource(7); err == nil {
		t.Error("DeleteReplicationSource succeeded, want the anomaly error")
	}
	if err := d.DeleteStorageDestinationUnlessInUse(spare); err == nil {
		t.Error("DeleteStorageDestinationUnlessInUse succeeded, want the anomaly error")
	}
	if _, err := d.GetJob(job); err != nil {
		t.Errorf("Job after a failed delete: %v", err)
	}
	if _, err := d.GetStorageDestination(spare); err != nil {
		t.Errorf("Destination after a failed delete: %v", err)
	}
}

func TestDeleteDestinationResolvesItsOpenAnomalies(t *testing.T) {
	for name, remove := range map[string]func(*DB, int64) error{
		"forced":        func(d *DB, id int64) error { _, err := d.DeleteStorageDestination(id); return err },
		"unless in use": (*DB).DeleteStorageDestinationUnlessInUse,
	} {
		t.Run(name, func(t *testing.T) {
			d := setupTestDB(t)
			gone, kept := newLocalDest(t, d, "gone"), newLocalDest(t, d, "kept")
			job := newJobOn(t, d, "job", kept)
			capacity := openAnomalyOn(t, d, "gone-capacity", "destination", gone)
			other := openAnomalyOn(t, d, "kept-capacity", "destination", kept)
			onJob := openAnomalyOn(t, d, "job-size", "job", job)
			acked := openAnomalyOn(t, d, "gone-acked", "destination", gone)
			if _, err := d.AckAnomaly(acked, "dismiss", "me", "known", time.Now()); err != nil {
				t.Fatal(err)
			}

			if err := remove(d, gone); err != nil {
				t.Fatal(err)
			}
			wantAnomalyResolved(t, d, capacity, "Destination deleted")
			wantAnomalyOpen(t, d, other)
			wantAnomalyOpen(t, d, onJob)
			if a, err := d.GetAnomaly(acked); err != nil || a.State != "acknowledged" || a.AckReason != "known" {
				t.Errorf("acknowledged anomaly = %+v, %v; want it unchanged", a, err)
			}
		})
	}
}

func TestRefusedDeleteDestinationLeavesAnomaliesOpen(t *testing.T) {
	d := setupTestDB(t)
	dest := newLocalDest(t, d, "dest")
	newJobOn(t, d, "job", dest)
	open := openAnomalyOn(t, d, "capacity", "destination", dest)

	var inUse *StorageDestinationInUseError
	if err := d.DeleteStorageDestinationUnlessInUse(dest); !errors.As(err, &inUse) {
		t.Fatalf("delete = %v, want *StorageDestinationInUseError", err)
	}
	wantAnomalyOpen(t, d, open)
}

func TestDeleteReplicationSourceResolvesTheAnomaliesOfItsJobs(t *testing.T) {
	d := setupTestDB(t)
	dest := newLocalDest(t, d, "dest")
	replicated, local := newJobOn(t, d, "replicated", dest), newJobOn(t, d, "local", dest)
	if _, err := d.Exec(`UPDATE jobs SET source_id = 7 WHERE id = ?`, replicated); err != nil {
		t.Fatal(err)
	}
	gone := openAnomalyOn(t, d, "replicated", "job", replicated)
	kept := openAnomalyOn(t, d, "local", "job", local)

	if err := d.DeleteReplicationSource(7); err != nil {
		t.Fatal(err)
	}
	wantAnomalyResolved(t, d, gone, "Job deleted")
	wantAnomalyOpen(t, d, kept)
}

// Opening the database resolves anomalies that earlier versions left open for
// Jobs and Destinations that no longer exist.
func TestOpenResolvesOrphanedAnomalies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	dest := newLocalDest(t, d, "dest")
	job := newJobOn(t, d, "job", dest)
	testutil.EnsureScope(t, d, "job", 9001)
	testutil.EnsureScope(t, d, "destination", 9001)
	noJob := openAnomalyOn(t, d, "no-job", "job", 9001)
	noDest := openAnomalyOn(t, d, "no-dest", "destination", 9001)
	hasJob := openAnomalyOn(t, d, "has-job", "job", job)
	hasDest := openAnomalyOn(t, d, "has-dest", "destination", dest)
	acked := openAnomalyOn(t, d, "acked", "job", 9001)
	if _, err := d.AckAnomaly(acked, "dismiss", "me", "known", time.Now()); err != nil {
		t.Fatal(err)
	}
	// Earlier versions deleted the row and left its anomalies open.
	for _, del := range []string{`DELETE FROM jobs WHERE id = 9001`, `DELETE FROM storage_destinations WHERE id = 9001`} {
		if _, err := d.Exec(del); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	wantAnomalyResolved(t, d, noJob, "Job deleted")
	wantAnomalyResolved(t, d, noDest, "Destination deleted")
	wantAnomalyOpen(t, d, hasJob)
	wantAnomalyOpen(t, d, hasDest)
	if a, err := d.GetAnomaly(acked); err != nil || a.State != "acknowledged" || a.AckReason != "known" {
		t.Errorf("acknowledged anomaly = %+v, %v; want it unchanged", a, err)
	}
}

// An evaluation can still be running when its Job or Destination is deleted.
// What it raises afterwards must not become an open anomaly that nothing clears.
func TestInsertOpenAnomalyRefusesADeletedScope(t *testing.T) {
	d := setupTestDB(t)
	dest := newLocalDest(t, d, "dest")
	job := newJobOn(t, d, "job", dest)
	if err := d.DeleteJob(job); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeleteStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	for kind, id := range map[string]int64{"job": job, "destination": dest} {
		a := makeAnomaly("late-" + kind)
		a.ScopeKind, a.ScopeID = kind, id
		if inserted, err := d.InsertOpenAnomaly(a); err != nil || inserted {
			t.Errorf("deleted %s: inserted=%v err=%v; want it refused", kind, inserted, err)
		}
		if _, err := d.GetOpenAnomalyByFingerprint(a.Fingerprint); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleted %s: open anomaly lookup = %v, want ErrNotFound", kind, err)
		}
	}
}

// A delete that cannot resolve the anomalies must not delete anything.
func TestDeletesRollBackWhenAnomaliesCannotResolve(t *testing.T) {
	d := setupTestDB(t)
	dest := newLocalDest(t, d, "dest")
	job := newJobOn(t, d, "job", dest)
	unused := newLocalDest(t, d, "unused")
	if _, err := d.Exec(`UPDATE jobs SET source_id = 7 WHERE id = ?`, job); err != nil {
		t.Fatal(err)
	}
	openAnomalyOn(t, d, "job", "job", job)
	openAnomalyOn(t, d, "unused", "destination", unused)
	if _, err := d.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON anomalies BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	for name, del := range map[string]func() error{
		"DeleteJob":                func() error { return d.DeleteJob(job) },
		"DeleteReplicationSource":  func() error { return d.DeleteReplicationSource(7) },
		"DeleteStorageDestination": func() error { _, err := d.DeleteStorageDestination(unused); return err },
	} {
		if err := del(); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s = %v, want the trigger's error", name, err)
		}
	}
	if _, err := d.GetJob(job); err != nil {
		t.Errorf("the job is gone: %v", err)
	}
	if _, err := d.GetStorageDestination(unused); err != nil {
		t.Errorf("the destination is gone: %v", err)
	}
}
