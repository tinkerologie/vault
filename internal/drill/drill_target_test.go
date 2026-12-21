package drill

import (
	"context"
	"errors"
	"net"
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
			inUse = f.svc.WithDrillTargetFree("pg-drill", func() error { return nil })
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
	if err := f.svc.WithDrillTargetFree("pg-drill", func() error { removed = true; return nil }); err != nil || !removed {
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
	if err := f.svc.WithDrillTargetFree("pg-drill", func() error { return nil }); !errors.Is(err, ErrDrillTargetInUse) {
		t.Fatalf("free while one hold remains = %v", err)
	}
	release2()
	release2() // a second release is harmless
	if err := f.svc.WithDrillTargetFree("pg-drill", func() error { return errors.New("boom") }); err == nil || err.Error() != "boom" {
		t.Fatalf("fn error = %v", err)
	}
}

// The recovery records round-trip through the database, and start-up puts
// back every target a crash left, keeping a record it could not finish.
func TestDrillTargetRecoveryAtStartup(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	mac, _ := net.ParseMAC("02:42:c0:a8:01:32")
	rec := engine.DrillTargetRecovery{ContainerID: "abc", ContainerName: "pg-drill", WasRunning: true,
		Networks: map[string]*network.EndpointSettings{"br0": {MacAddress: network.HardwareAddr(mac), Aliases: []string{"pg"}}}}
	if err := f.svc.BeginDrillTargetRecovery(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.BeginDrillTargetRecovery(ctx, rec); !errors.Is(err, db.ErrDrillTargetRecoveryPending) {
		t.Fatalf("second begin = %v", err)
	}
	rec.WasRunning = false
	if err := f.svc.UpdateDrillTargetRecovery(ctx, rec); err != nil {
		t.Fatal(err)
	}
	other := engine.DrillTargetRecovery{ContainerID: "def", ContainerName: "mongo-drill"}
	if err := f.svc.BeginDrillTargetRecovery(ctx, other); err != nil {
		t.Fatal(err)
	}
	// A record the daemon cannot read is kept for the operator, not lost.
	if err := f.db.BeginDrillTargetRecovery(ctx, db.DrillTargetRecoveryRecord{ContainerID: "bad", ContainerName: "x", Networks: "{"}); err != nil {
		t.Fatal(err)
	}

	var got []engine.DrillTargetRecovery
	f.svc.SetDrillTargetRestorer(func(_ context.Context, r engine.DrillTargetRecovery) error {
		got = append(got, r)
		if r.ContainerID == "def" {
			return errors.New("docker down")
		}
		return nil
	})
	f.svc.Startup(ctx)
	if len(got) != 2 || got[0].ContainerID != "abc" || got[0].WasRunning || got[0].Networks["br0"].MacAddress.String() != "02:42:c0:a8:01:32" ||
		!slices.Equal(got[0].Networks["br0"].Aliases, []string{"pg"}) {
		t.Fatalf("restored = %+v", got)
	}
	left, err := f.db.ListDrillTargetRecoveries(ctx)
	if err != nil || len(left) != 2 || left[0].ContainerID != "def" && left[1].ContainerID != "def" {
		t.Fatalf("left = %+v, %v", left, err)
	}
	if err := f.svc.EndDrillTargetRecovery(ctx, "def"); err != nil {
		t.Fatal(err)
	}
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
		!strings.Contains(it.ErrorSummary, "more than the backup") || !it.TargetChanged || it.DesignatedContainer != "pg-drill" {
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
	f.svc.SetDrillTargetRestorer(func(context.Context, engine.DrillTargetRecovery) error { return nil })
	f.svc.restoreInterruptedTargets(context.Background()) // logs and returns
}
