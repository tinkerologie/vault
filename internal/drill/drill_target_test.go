package drill

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/network"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A container item's Drill Target (#856) reaches the driller with the
// container ID recorded when it was designated and every backed-up
// container's name; the item records the designated container.
func TestDockerDrillReplaysIntoTheItemsDrillTarget(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed, DesignatedContainer: "pg-drill", ImageRef: "postgres:16", ProbeDetail: "ok"}}
	f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	ctx := context.Background()
	if _, err := f.db.AddDrillTarget(ctx, db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"database_dump":true,"drill_target":"pg-drill"}')`, f.jobID); err != nil {
		t.Fatal(err)
	}
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
	if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || run.Items[0].DesignatedContainer != "pg-drill" {
		t.Fatalf("run = %+v", run)
	}
	got := d.reqs[0].Target
	if got.Name != "pg-drill" || got.ID != "abc" || !slices.Contains(got.JobContainers, "nextcloud-db") {
		t.Fatalf("target = %+v", got)
	}
}

// A target no longer designated, or designated for another database, is
// never handed to Docker.
func TestDockerDrillRefusesAnUndesignatedOrMismatchedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, kind, want string
	}{
		{"no longer designated", "", "no longer a drill target"},
		{"another database", "mongodb", "designated for mongodb dumps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
			f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
			if tc.kind != "" {
				if _, err := f.db.AddDrillTarget(context.Background(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: tc.kind, ConfirmedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"drill_target":"pg-drill"}')`, f.jobID); err != nil {
				t.Fatal(err)
			}
			run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
			if len(run.Items) != 1 || run.Items[0].Status != db.DrillItemSkipped || !strings.Contains(run.Items[0].ErrorSummary, tc.want) ||
				run.Items[0].DesignatedContainer != "pg-drill" {
				t.Fatalf("items = %+v", run.Items)
			}
			if len(d.reqs) != 0 {
				t.Fatalf("the driller was called: %+v", d.reqs)
			}
		})
	}
}

// designatePG designates pg-drill and points the fixture's nextcloud-db item
// at it.
func designatePG(t *testing.T, f *fixture) {
	t.Helper()
	if _, err := f.db.AddDrillTarget(context.Background(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"database_dump":true,"drill_target":"pg-drill"}')`, f.jobID); err != nil {
		t.Fatal(err)
	}
}

// The drill holds its target right before touching it: the hold rechecks
// the designation and reads the Jobs afresh, and while it is held the target
// cannot be removed (#856).
func TestDockerDrillHoldsItsTarget(t *testing.T) {
	var f *fixture
	var inUse, holdErr error
	var jobs []string
	d := &fakeDriller{run: func(ctx context.Context, req engine.DumpDrillRequest) engine.DumpDrillResult {
		if req.Target.Hold == nil || req.Target.Journal == nil {
			t.Error("no hold or journal on the request")
			return engine.DumpDrillResult{Status: engine.DumpDrillFailed}
		}
		var release func()
		jobs, release, holdErr = req.Target.Hold(ctx)
		if holdErr == nil {
			inUse = f.svc.WithDrillTargetFree("pg-drill", "", func() error { return nil })
			release()
		}
		return engine.DumpDrillResult{Status: engine.DumpDrillPassed, DesignatedContainer: "pg-drill", TargetChanged: true}
	}}
	f = dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	designatePG(t, f)
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
	if holdErr != nil || !slices.Contains(jobs, "nextcloud-db") || !errors.Is(inUse, ErrDrillTargetInUse) {
		t.Fatalf("hold = %v %v, removal while held = %v", jobs, holdErr, inUse)
	}
	if run.Status != db.DrillStatusPassed || !run.Items[0].TargetChanged {
		t.Fatalf("run = %+v", run)
	}
	removed := false
	if err := f.svc.WithDrillTargetFree("pg-drill", "", func() error { removed = true; return nil }); err != nil || !removed {
		t.Fatalf("removal after release = %v, ran %v", err, removed)
	}
}

func TestHoldDrillTargetRechecks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.AddDrillTarget(ctx, db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target, id string
		kind             engine.DatabaseKind
		want             string
	}{
		{"removed", "gone", "abc", engine.DatabasePostgres, "no longer a drill target"},
		{"designated again for a new container", "pg-drill", "old", engine.DatabasePostgres, "designated again"},
		{"another database", "pg-drill", "abc", engine.DatabaseMongoDB, "designated for postgres dumps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := f.svc.HoldDrillTarget(ctx, tc.target, tc.id, tc.kind); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("hold = %v; want %q", err, tc.want)
			}
		})
	}
	_, release, err := f.svc.HoldDrillTarget(ctx, "pg-drill", "abc", engine.DatabasePostgres)
	if err != nil {
		t.Fatal(err)
	}
	// Two drills may hold it; it is free once both release.
	_, release2, err := f.svc.HoldDrillTarget(ctx, "pg-drill", "abc", engine.DatabasePostgres)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := f.svc.WithDrillTargetFree("pg-drill", "", func() error { return nil }); !errors.Is(err, ErrDrillTargetInUse) {
		t.Fatalf("free while one hold remains = %v", err)
	}
	release2()
	release2() // a second release is harmless
	if err := f.svc.WithDrillTargetFree("pg-drill", "", func() error { return errors.New("boom") }); err == nil || err.Error() != "boom" {
		t.Fatalf("fn error = %v", err)
	}
}

const recID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func recoveryFor(id string) engine.DrillTargetRecovery {
	mac, _ := net.ParseMAC("02:42:c0:a8:01:32")
	return engine.DrillTargetRecovery{ContainerID: id, ContainerName: "pg-drill", WasRunning: true,
		Networks: map[string]*network.EndpointSettings{"br0": {MacAddress: network.HardwareAddr(mac), Aliases: []string{"pg"}}}}
}

// The recovery record is a file in the persistent directory, written before
// the target changes, so it survives a hybrid-mode restart that restores the
// database from an older snapshot (#856).
func TestDrillTargetJournalFile(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if err := f.svc.BeginDrillTargetRecovery(ctx, recoveryFor(recID)); err == nil || !strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("begin without a directory = %v", err)
	}
	dir := t.TempDir()
	f.svc.SetDrillTargetJournalDir(dir)
	if err := f.svc.BeginDrillTargetRecovery(ctx, recoveryFor("../x")); err == nil {
		t.Fatal("a bad container ID was accepted")
	}
	rec := recoveryFor(recID)
	if err := f.svc.BeginDrillTargetRecovery(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.BeginDrillTargetRecovery(ctx, rec); !errors.Is(err, ErrDrillTargetRecoveryPending) {
		t.Fatalf("second begin = %v", err)
	}
	rec.WasRunning = false
	if err := f.svc.UpdateDrillTargetRecovery(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got := f.svc.readTargetRecords()
	if len(got) != 1 || got[0].WasRunning || got[0].Networks["br0"].MacAddress.String() != "02:42:c0:a8:01:32" {
		t.Fatalf("records = %+v", got)
	}
	if err := f.svc.EndDrillTargetRecovery(ctx, recID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.EndDrillTargetRecovery(ctx, recID); err != nil {
		t.Fatalf("second end = %v", err)
	}
	if err := f.svc.UpdateDrillTargetRecovery(ctx, rec); err == nil {
		t.Fatal("update without a record")
	}
	if left, _ := os.ReadDir(filepath.Join(dir, targetJournalDirName)); len(left) != 0 {
		t.Fatalf("left = %v", left)
	}
}

// writeRecord writes a recovery record as a drill of run would.
func writeRecord(t *testing.T, svc *Service, rec engine.DrillTargetRecovery, run int64) {
	t.Helper()
	svc.mu.Lock()
	if run != 0 {
		svc.active = &activeDrill{run: db.RestoreDrillRun{ID: run}}
	}
	svc.mu.Unlock()
	if err := svc.BeginDrillTargetRecovery(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.active = nil
	svc.mu.Unlock()
}

// Start-up puts back every target with a record, whatever the database
// says of its drill, and keeps the record until the target is back (#856).
func TestDrillTargetRecoveryAtStartup(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, setup func(f *fixture) engine.DrillTargetRecovery, restorer func(engine.DrillTargetRecovery) error) (called []string, left int) {
		t.Helper()
		f := newFixture(t)
		dir := t.TempDir()
		f.svc.SetDrillTargetJournalDir(dir)
		setup(f)
		f.svc.SetDrillTargetRestorer(func(_ context.Context, r engine.DrillTargetRecovery) error {
			called = append(called, r.ContainerID)
			return restorer(r)
		})
		f.svc.Startup(ctx)
		entries, _ := os.ReadDir(filepath.Join(dir, targetJournalDirName))
		return called, len(entries)
	}
	putBack := func(engine.DrillTargetRecovery) error { return nil }

	t.Run("lost database: the record outlives it", func(t *testing.T) {
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			// Run 41 is not in this (restored, older) database.
			rec := recoveryFor(recID)
			writeRecord(t, f.svc, rec, 41)
			return rec
		}, putBack)
		if !slices.Equal(called, []string{recID}) || left != 0 {
			t.Fatalf("called %v, left %d", called, left)
		}
	})
	t.Run("the drill was still running", func(t *testing.T) {
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			runID, err := f.db.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: f.jobID})
			if err != nil {
				t.Fatal(err)
			}
			rec := recoveryFor(recID)
			writeRecord(t, f.svc, rec, runID)
			return rec
		}, putBack)
		if len(called) != 1 || left != 0 {
			t.Fatalf("called %v, left %d", called, left)
		}
	})
	// Whether the drill ended says nothing about the target: a failed
	// cleanup ends it as failed, and a start without Docker marks it
	// cancelled. The record goes only once the target is back (#856).
	t.Run("its drill finished: still put back", func(t *testing.T) {
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			runID, err := f.db.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: f.jobID})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.FinishRestoreDrillRun(ctx, runID, db.DrillStatusFailed, "cleanup failed", db.RestoreDrillCounts{}, time.Now(), time.Second); err != nil {
				t.Fatal(err)
			}
			rec := recoveryFor(recID)
			writeRecord(t, f.svc, rec, runID)
			return rec
		}, putBack)
		if len(called) != 1 || left != 0 {
			t.Fatalf("called %v, left %d", called, left)
		}
	})
	t.Run("Docker failed: kept for the next start", func(t *testing.T) {
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			rec := recoveryFor(recID)
			writeRecord(t, f.svc, rec, 0)
			return rec
		}, func(engine.DrillTargetRecovery) error { return errors.New("docker down") })
		if len(called) != 1 || left != 1 {
			t.Fatalf("called %v, left %d", called, left)
		}
	})
	// A read error may pass: the record is kept for the next start (#856).
	t.Run("read error: kept", func(t *testing.T) {
		old := readRecordFile
		readRecordFile = func(string) ([]byte, error) { return nil, errors.New("input/output error") }
		t.Cleanup(func() { readRecordFile = old })
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			rec := recoveryFor(recID)
			writeRecord(t, f.svc, rec, 0)
			return rec
		}, putBack)
		if len(called) != 0 || left != 1 {
			t.Fatalf("called %v, left %d", called, left)
		}
	})
	// A malformed record is set aside, never deleted, and a good copy in an
	// earlier directory is still used (#856).
	t.Run("malformed: set aside", func(t *testing.T) {
		f := newFixture(t)
		cur, old := t.TempDir(), t.TempDir()
		f.svc.SetDrillTargetJournalDir(old)
		writeRecord(t, f.svc, recoveryFor(recID), 0)
		f.svc.SetDrillTargetJournalDir(cur, old)
		d := filepath.Join(cur, targetJournalDirName)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, recID+".json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		called := 0
		f.svc.SetDrillTargetRestorer(func(context.Context, engine.DrillTargetRecovery) error { called++; return nil })
		f.svc.Startup(context.Background())
		if called != 1 {
			t.Fatalf("restorer called %d times", called)
		}
		if _, err := os.Stat(filepath.Join(d, recID+".json.bad")); err != nil {
			t.Fatalf("malformed record not set aside: %v", err)
		}
	})
	t.Run("unreadable: set aside", func(t *testing.T) {
		called, left := run(t, func(f *fixture) engine.DrillTargetRecovery {
			d := filepath.Join(f.svc.journalDir, targetJournalDirName)
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, recID+".json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "notes.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return engine.DrillTargetRecovery{}
		}, putBack)
		if len(called) != 0 || left != 2 {
			t.Fatalf("called %v, left %d (the unrelated file and the set-aside record)", called, left)
		}
	})
}

// A guard stop never hides a target that was not put back: the item stays
// failed, with the warning first (#856).
func TestDockerDrillGuardKeepsATargetCleanupFailure(t *testing.T) {
	var started sync.Once
	ready := make(chan struct{})
	d := &fakeDriller{run: func(ctx context.Context, _ engine.DumpDrillRequest) engine.DumpDrillResult {
		started.Do(func() { close(ready) })
		<-ctx.Done()
		return engine.DumpDrillResult{Status: engine.DumpDrillFailed, DesignatedContainer: "pg-drill", TargetChanged: true, TargetCleanupFailed: true,
			Error: "Putting the drill target pg-drill back failed (address in use); check its networks and state"}
	}}
	f := dockerFixture(t, d, "postgres", []byte("x"))
	designatePG(t, f)
	f.svc.usage = func(string) (int64, error) {
		select {
		case <-ready:
			return 1 << 50, nil
		default:
			return 0, nil
		}
	}
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1}))
	it := run.Items[0]
	if it.Status != db.DrillItemFailed || !strings.HasPrefix(it.ErrorSummary, "Putting the drill target pg-drill back failed") ||
		!strings.Contains(it.ErrorSummary, "more than the backup") || !it.TargetChanged || !it.TargetCleanupFailed || it.DesignatedContainer != "pg-drill" {
		t.Fatalf("item = %+v", it)
	}
}

// A guard stop replaces a plain result, and is ignored without a cause.
func TestGuardOverride(t *testing.T) {
	res := Result{Status: db.DrillItemPassed, ImageRef: "postgres:16", DesignatedContainer: "pg-drill", TargetChanged: true}
	if got := guardOverride(nil, res); got != res {
		t.Errorf("no cause = %+v", got)
	}
	got := guardOverride(errStagingMoved, res)
	if got.Status != db.DrillItemFailed || !strings.Contains(got.Error, "not trusted") || !got.TargetChanged || got.ImageRef != "postgres:16" {
		t.Errorf("staging moved = %+v", got)
	}
}

// Without the drill targets or Job items the target facts are empty, so a
// drill into a target is refused rather than run unchecked.
func TestDrillTargetFactsReadErrors(t *testing.T) {
	f := newFixture(t)
	_ = f.db.Close()
	if targets, jobs := f.svc.drillTargetFacts(context.Background()); targets != nil || jobs != nil {
		t.Fatalf("facts = %v %v", targets, jobs)
	}
	if _, _, err := f.svc.HoldDrillTarget(context.Background(), "pg-drill", "abc", engine.DatabasePostgres); err == nil {
		t.Fatal("hold on a closed database")
	}
	// Without the drill history the record is judged by the container alone.
	f.svc.SetDrillTargetJournalDir(t.TempDir())
	writeRecord(t, f.svc, recoveryFor(recID), 7)
	called := 0
	f.svc.SetDrillTargetRestorer(func(context.Context, engine.DrillTargetRecovery) error { called++; return nil })
	f.svc.restoreInterruptedTargets(context.Background())
	if called != 1 {
		t.Fatalf("restorer called %d times", called)
	}
}

// A record that cannot be written refuses the drill; a journal that cannot
// be read changes nothing; a record naming another container is dropped.
func TestDrillTargetJournalFailures(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.svc.SetDrillTargetJournalDir(notDir)
	if err := f.svc.BeginDrillTargetRecovery(ctx, recoveryFor(recID)); err == nil {
		t.Fatal("a record was written under a file")
	}
	called := 0
	f.svc.SetDrillTargetRestorer(func(context.Context, engine.DrillTargetRecovery) error { called++; return nil })
	f.svc.restoreInterruptedTargets(ctx)

	dir := t.TempDir()
	f.svc.SetDrillTargetJournalDir(dir)
	sub := filepath.Join(dir, targetJournalDirName)
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("f", 64)
	if err := os.WriteFile(filepath.Join(sub, other+".json"), []byte(`{"container_id":"`+recID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.svc.restoreInterruptedTargets(ctx)
	if called != 0 {
		t.Fatalf("restorer called %d times", called)
	}
	if _, err := os.Stat(filepath.Join(sub, other+".json")); !os.IsNotExist(err) {
		t.Fatalf("a record naming another container was kept: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(sub, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
		if err := f.svc.BeginDrillTargetRecovery(ctx, recoveryFor(recID)); err == nil {
			t.Fatal("a record was written into a read-only directory")
		}
	}
}

// A target whose recovery record is pending cannot be removed: start-up
// would still act on it (#856).
func TestWithDrillTargetFreeRefusesAPendingRecovery(t *testing.T) {
	f := newFixture(t)
	f.svc.SetDrillTargetJournalDir(t.TempDir())
	writeRecord(t, f.svc, recoveryFor(recID), 0)
	ran := false
	if err := f.svc.WithDrillTargetFree("pg-drill", recID, func() error { ran = true; return nil }); !errors.Is(err, ErrDrillTargetRecoveryPending) || ran {
		t.Fatalf("free = %v, ran %v", err, ran)
	}
	if err := f.svc.EndDrillTargetRecovery(context.Background(), recID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.WithDrillTargetFree("pg-drill", recID, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("free = %v, ran %v", err, ran)
	}
	// An ID that is not a full container ID has no record to check.
	if err := f.svc.WithDrillTargetFree("pg-drill", "short", func() error { return nil }); err != nil {
		t.Fatalf("free = %v", err)
	}
}

// Records written before the journal moved are still found (#856).
func TestDrillTargetJournalScansEarlierDirectories(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	old := t.TempDir()
	f.svc.SetDrillTargetJournalDir(old)
	writeRecord(t, f.svc, recoveryFor(recID), 0)
	f.svc.SetDrillTargetJournalDir(t.TempDir(), old)
	if err := f.svc.BeginDrillTargetRecovery(ctx, recoveryFor(recID)); !errors.Is(err, ErrDrillTargetRecoveryPending) {
		t.Fatalf("begin over an earlier record = %v", err)
	}
	called := 0
	f.svc.SetDrillTargetRestorer(func(context.Context, engine.DrillTargetRecovery) error { called++; return nil })
	f.svc.Startup(ctx)
	if called != 1 {
		t.Fatalf("restorer called %d times", called)
	}
	if entries, _ := os.ReadDir(filepath.Join(old, targetJournalDirName)); len(entries) != 0 {
		t.Fatalf("earlier record left: %v", entries)
	}
}

// The journal folder's own entry is synced when it is created, so a power
// loss cannot drop the folder with the record (#856).
func TestDrillTargetJournalSyncsANewFolder(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.svc.SetDrillTargetJournalDir(dir)
	var synced []string
	old := syncDir
	syncDir = func(d string) error { synced = append(synced, d); return old(d) }
	t.Cleanup(func() { syncDir = old })
	writeRecord(t, f.svc, recoveryFor(recID), 0)
	if !slices.Contains(synced, dir) || !slices.Contains(synced, filepath.Join(dir, targetJournalDirName)) {
		t.Fatalf("synced %v", synced)
	}
}
