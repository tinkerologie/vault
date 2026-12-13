package drill

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// fakeDriller records what a Docker drill kind asked for and answers with
// res (or with what run decides).
type fakeDriller struct {
	mu     sync.Mutex
	reqs   []engine.DumpDrillRequest
	res    engine.DumpDrillResult
	run    func(ctx context.Context, req engine.DumpDrillRequest) engine.DumpDrillResult
	closed int
}

func (d *fakeDriller) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed++
	return nil
}

func (d *fakeDriller) DrillDatabaseDump(ctx context.Context, req engine.DumpDrillRequest) engine.DumpDrillResult {
	d.mu.Lock()
	d.reqs = append(d.reqs, req)
	run := d.run
	d.mu.Unlock()
	if run != nil {
		return run(ctx, req)
	}
	return d.res
}

var pgImage = engine.DrillImage{Ref: "postgres:16", ID: "sha256:" + strings.Repeat("1", 64)}

// dockerFixture is a drill fixture with the Docker kinds and a container item
// whose backup holds a PostgreSQL dump of body.
func dockerFixture(t *testing.T, d *fakeDriller, kind string, body []byte) *fixture {
	t.Helper()
	var f *fixture
	open := func() (DumpDriller, error) { return d, nil }
	f = newFixture(t, append(DefaultKinds(), ContainerKinds(open, nilSettings{})...)...)
	f.host.list = func(string) (Listing, error) {
		return Listing{Files: []engine.TarIndexEntry{{Path: "/var/lib/postgresql/data/PG_VERSION", Size: 3}},
			Dump: &DumpRecord{Kind: kind, Bytes: int64(len(body)), Image: pgImage}}, nil
	}
	f.host.dump = func(_ context.Context, _ string, dir string) (string, error) {
		p := filepath.Join(dir, "database.sql")
		return p, os.WriteFile(p, body, 0o600)
	}
	return f
}

type nilSettings struct{}

func (nilSettings) GetSetting(_, def string) (string, error) { return def, nil }

type mapSettings map[string]string

func (m mapSettings) GetSetting(k, def string) (string, error) {
	if v, ok := m[k]; ok {
		return v, nil
	}
	return def, nil
}

func TestDockerDrillPassesAndStagesOnlyTheDump(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed, ImageRef: "postgres:16 (image 111111111111)", ProbeDetail: "PostgreSQL: dump replayed; pg_database lists 3 databases"}}
	f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))

	if run.Status != db.DrillStatusPassed || len(run.Items) != 1 {
		t.Fatalf("run = %+v", run)
	}
	it := run.Items[0]
	if it.DBEngine != "postgres" || it.ImageRef != "postgres:16 (image 111111111111)" || it.UsedTagFallback || !strings.Contains(it.ProbeDetail, "3 databases") {
		t.Fatalf("item = %+v", it)
	}
	// Only the dump was restored, never volume files, under the
	// Destination hold, which is released before the container runs.
	if len(f.host.extracted) != 0 {
		t.Fatalf("volume files extracted: %v", f.host.paths)
	}
	if got := strings.Join(f.host.order, ","); got != "hold,list held=1,dump held=1,release" {
		t.Fatalf("order = %s", got)
	}
	req := d.reqs[0]
	stage := filepath.Dir(f.host.dumpDirs[0])
	if filepath.Dir(req.DumpPath) != f.host.dumpDirs[0] || req.ServerDir != filepath.Join(stage, "server") || filepath.Dir(filepath.Dir(stage)) != f.stage {
		t.Fatalf("request paths = %+v (stage %s)", req, stage)
	}
	if req.Image.Ref != pgImage.Ref || req.Image.ID != pgImage.ID || req.Kind != engine.DatabasePostgres || req.Limits.MemoryBytes != engine.DefaultDrillMemoryBytes || req.Limits.Timeout != engine.DefaultDrillTimeout {
		t.Fatalf("request = %+v", req)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("staging left: %v", err)
	}
}

func TestDockerDrillOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		res       engine.DumpDrillResult
		runStatus string
		item      string
		activity  string
	}{
		{"image missing is a warning", engine.DumpDrillResult{Status: engine.DumpDrillImageMissing, ImageRef: "postgres:16", Error: "The image postgres:16 is not on this server"},
			db.DrillStatusSkipped, db.DrillItemSkippedImageMissing, "warn|restore|Restore Drill skipped db: The image postgres:16 is not on this server"},
		{"OOM kill fails", engine.DumpDrillResult{Status: engine.DumpDrillFailed, OOMKilled: true, Error: "ran out of its 1.0 GiB memory limit"},
			db.DrillStatusFailed, db.DrillItemFailed, ""},
		{"tag fallback is recorded", engine.DumpDrillResult{Status: engine.DumpDrillPassed, UsedTagFallback: true, ImageRef: "postgres:16 (image 2222)"},
			db.DrillStatusPassed, db.DrillItemPassed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDriller{res: tc.res}
			f := dockerFixture(t, d, "postgres", []byte("SELECT 1;"))
			run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
			it := run.Items[0]
			if run.Status != tc.runStatus || it.Status != tc.item || it.OOMKilled != tc.res.OOMKilled || it.UsedTagFallback != tc.res.UsedTagFallback || it.ImageRef != tc.res.ImageRef {
				t.Fatalf("run = %+v item = %+v", run, it)
			}
			if tc.activity != "" && (len(f.host.activity) < 1 || f.host.activity[0] != tc.activity) {
				t.Fatalf("activity = %v", f.host.activity)
			}
		})
	}
}

func TestDockerDrillFailsWithoutADump(t *testing.T) {
	t.Run("not captured", func(t *testing.T) {
		d := &fakeDriller{}
		f := dockerFixture(t, d, "postgres", nil)
		results, _ := json.Marshal([]map[string]any{{"name": "db", "type": "container", "database_dump": map[string]any{"kind": "postgres", "captured": false}}})
		rp := f.restorePoint(item{"db", "container", "postgres", 1})
		if _, err := f.db.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(results), rp.JobRunID); err != nil {
			t.Fatal(err)
		}
		run := f.drill(rp)
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "could not capture") || len(d.reqs) != 0 || len(f.host.dumpDirs) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("no dump in the point", func(t *testing.T) {
		d := &fakeDriller{}
		f := dockerFixture(t, d, "postgres", nil)
		f.host.list = func(string) (Listing, error) { return Listing{}, nil }
		run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "holds none") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("another engine's dump", func(t *testing.T) {
		d := &fakeDriller{}
		f := dockerFixture(t, d, "mysql", []byte("x"))
		run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "is mysql") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("restoring the dump fails", func(t *testing.T) {
		d := &fakeDriller{}
		f := dockerFixture(t, d, "postgres", nil)
		f.host.dump = func(context.Context, string, string) (string, error) {
			return "", errors.New("reading chunk: checksum mismatch")
		}
		run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "checksum mismatch") || len(d.reqs) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("empty SQL dump", func(t *testing.T) {
		d := &fakeDriller{}
		f := dockerFixture(t, d, "postgres", []byte{})
		run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "damaged") || len(d.reqs) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
}

func TestDockerDrillChecksArtefactsOnTheHostFirst(t *testing.T) {
	for _, kind := range []string{"mongodb", "redis", "valkey"} {
		t.Run(kind, func(t *testing.T) {
			d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
			f := dockerFixture(t, d, kind, []byte("not an archive at all"))
			run := f.drill(f.restorePoint(item{"db", "container", kind, 1}))
			if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "damaged") || len(d.reqs) != 0 {
				t.Fatalf("run = %+v", run)
			}
		})
	}
}

func TestDockerDrillDockerUnavailable(t *testing.T) {
	f := newFixture(t, ContainerKinds(func() (DumpDriller, error) { return nil, errors.New("docker socket missing") }, nil)...)
	f.host.list = func(string) (Listing, error) {
		return Listing{Dump: &DumpRecord{Kind: "redis", Bytes: 9, Image: engine.DrillImage{Ref: "redis:7"}}}, nil
	}
	rdb := validRDB()
	f.host.dump = func(_ context.Context, _ string, dir string) (string, error) {
		p := filepath.Join(dir, "database.rdb")
		return p, os.WriteFile(p, rdb, 0o600)
	}
	run := f.drill(f.restorePoint(item{"cache", "container", "redis", 1}))
	if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "docker socket missing") {
		t.Fatalf("run = %+v", run)
	}
}

// validRDB is a minimal RDB as Redis 7.2 writes it with rdbchecksum no.
func validRDB() []byte {
	return append([]byte("REDIS0011\xff"), make([]byte, 8)...)
}

func TestDockerDrillSizeBoundsCountTheServer(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
	f := dockerFixture(t, d, "postgres", []byte("x"))
	f.host.list = func(string) (Listing, error) {
		return Listing{Dump: &DumpRecord{Kind: "postgres", Bytes: 10 << 30, Image: pgImage}}, nil
	}
	// The dump (10 GiB), twice it for the server and 1 GiB headroom: 31 GiB
	// plus the 2 GiB reserve does not fit in 32 GiB.
	f.svc.freeSpace = func(string) (uint64, error) { return 32 << 30, nil }
	run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
	if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "Not enough free space to restore 31.0 GiB") || len(f.host.dumpDirs) != 0 {
		t.Fatalf("run = %+v", run)
	}
}

func TestDockerDrillGuardStopsARunawayServer(t *testing.T) {
	var started sync.Once
	ready := make(chan struct{})
	d := &fakeDriller{run: func(ctx context.Context, _ engine.DumpDrillRequest) engine.DumpDrillResult {
		started.Do(func() { close(ready) })
		<-ctx.Done()
		return engine.DumpDrillResult{Status: engine.DumpDrillCancelled, Error: "Cancelled", ImageRef: "postgres:16"}
	}}
	f := dockerFixture(t, d, "postgres", []byte("x"))
	var grow sync.Once
	f.svc.usage = func(string) (int64, error) {
		select {
		case <-ready:
			var n int64
			grow.Do(func() { n = 1 << 50 })
			return max(n, 1<<50), nil
		default:
			return 0, nil
		}
	}
	run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
	it := run.Items[0]
	if it.Status != db.DrillItemSkipped || !strings.Contains(it.ErrorSummary, "more than the backup") || it.ImageRef != "postgres:16" {
		t.Fatalf("item = %+v", it)
	}
}

func TestDockerDrillWithSQLiteSnapshotsDrillsBoth(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
	f := dockerFixture(t, d, "postgres", []byte("x"))
	f.host.list = func(string) (Listing, error) {
		return Listing{Files: []engine.TarIndexEntry{{Path: "config/app.db", Size: 1, SQLiteSnapshot: true}},
			Dump: &DumpRecord{Kind: "postgres", Bytes: 1, Image: pgImage}}, nil
	}
	f.host.fill = fillDB(2)
	run := f.drill(f.restorePoint(item{"db", "container", "postgres", 1}))
	if run.Status != db.DrillStatusPassed || len(run.Items) != 2 || len(f.host.extracted) != 1 || len(d.reqs) != 1 {
		t.Fatalf("run = %+v", run)
	}
}

func TestContainerLimitsFromSettings(t *testing.T) {
	l := ContainerLimits(mapSettings{SettingContainerMemoryMiB: "2048", SettingContainerTimeoutMinute: "30"})
	if l.MemoryBytes != 2048<<20 || l.Timeout != 30*time.Minute || l.NanoCPUs != engine.DefaultDrillNanoCPUs || l.Pids != engine.DefaultDrillPids {
		t.Fatalf("limits = %+v", l)
	}
	// Out-of-bounds stored values are ignored.
	l = ContainerLimits(mapSettings{SettingContainerMemoryMiB: "100000", SettingContainerTimeoutMinute: "1"})
	if l.MemoryBytes != engine.DefaultDrillMemoryBytes || l.Timeout != engine.DefaultDrillTimeout {
		t.Fatalf("limits = %+v", l)
	}
	if l := ContainerLimits(nil); l.MemoryBytes != engine.DefaultDrillMemoryBytes {
		t.Fatalf("nil settings = %+v", l)
	}
	for _, v := range []string{"256", "8192", " 1024 "} {
		if _, err := ParseContainerMemoryMiB(v); err != nil {
			t.Errorf("memory %q: %v", v, err)
		}
	}
	for _, v := range []string{"255", "8193", "1g", ""} {
		if _, err := ParseContainerMemoryMiB(v); err == nil {
			t.Errorf("memory %q accepted", v)
		}
	}
	for _, v := range []string{"2", "60"} {
		if _, err := ParseContainerTimeoutMinutes(v); err != nil {
			t.Errorf("timeout %q: %v", v, err)
		}
	}
	for _, v := range []string{"1", "61", "ten"} {
		if _, err := ParseContainerTimeoutMinutes(v); err == nil {
			t.Errorf("timeout %q accepted", v)
		}
	}
}

func TestContainerReaperRunsAtStartupAndMaintenanceOnly(t *testing.T) {
	f := newFixture(t)
	calls := 0
	f.svc.SetContainerReaper(func(context.Context) (int, error) { calls++; return 2, errors.New("one could not be removed") })
	f.svc.Startup(context.Background())
	if calls != 1 {
		t.Fatalf("startup reaped %d times", calls)
	}
	if !f.svc.Maintain(context.Background()) || calls != 2 {
		t.Fatalf("maintenance reaped %d times", calls)
	}
	// While a drill runs, maintenance leaves its container alone.
	f.svc.sem <- struct{}{}
	if f.svc.Maintain(context.Background()) || calls != 2 {
		t.Fatalf("maintenance ran during a drill: %d", calls)
	}
	<-f.svc.sem
	// Without a reaper, start-up still works.
	g := newFixture(t)
	g.svc.Startup(context.Background())
}

func TestContainerKindDrillGuards(t *testing.T) {
	k := ContainerKinds(func() (DumpDriller, error) { t.Fatal("Docker opened"); return nil, nil }, nil)[0].(ContainerKind)
	ctx := context.Background()
	if r := k.Drill(ctx, Workspace{}, Plan{Problem: "nothing"}); r.Status != db.DrillItemFailed || r.Error != "nothing" {
		t.Errorf("problem = %+v", r)
	}
	if r := k.Drill(ctx, Workspace{}, Plan{Dump: true}); r.Status != db.DrillItemFailed || !strings.Contains(r.Error, "not restored") {
		t.Errorf("no dump = %+v", r)
	}
	missing := Workspace{DumpPath: filepath.Join(t.TempDir(), "gone.sql"), Dump: &DumpRecord{Kind: "postgres"}}
	if r := k.Drill(ctx, missing, Plan{Dump: true}); r.Status != db.DrillItemFailed || !strings.Contains(r.Error, "damaged") {
		t.Errorf("missing file = %+v", r)
	}
	p := filepath.Join(t.TempDir(), "database.sql")
	if err := os.WriteFile(p, []byte("SELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if r := k.Drill(cancelled, Workspace{DumpPath: p, Dump: &DumpRecord{Kind: "postgres"}}, Plan{Dump: true}); r.Status != db.DrillItemCancelled {
		t.Errorf("cancelled = %+v", r)
	}
}

// One Docker client serves every container drill of a run and is closed
// when the run ends (#794 review).
func TestDockerDrillSharesOneClientPerRun(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
	opened := 0
	open := func() (DumpDriller, error) { opened++; return d, nil }
	f := newFixture(t, ContainerKinds(open, nil)...)
	f.host.list = func(string) (Listing, error) {
		return Listing{Dump: &DumpRecord{Kind: "postgres", Bytes: 9, Image: pgImage}}, nil
	}
	f.host.dump = func(_ context.Context, _ string, dir string) (string, error) {
		p := filepath.Join(dir, "database.sql")
		return p, os.WriteFile(p, []byte("SELECT 1;"), 0o600)
	}
	run := f.drill(f.restorePoint(item{"a", "container", "postgres", 1}, item{"b", "container", "postgres", 1}))
	if run.Status != db.DrillStatusPassed || len(d.reqs) != 2 || opened != 1 || d.closed != 1 {
		t.Fatalf("run = %s, drills %d, opened %d, closed %d", run.Status, len(d.reqs), opened, d.closed)
	}
	// The next run opens a new client.
	f.drill(f.restorePoint(item{"a", "container", "postgres", 1}))
	if opened != 2 || d.closed != 2 {
		t.Fatalf("second run: opened %d, closed %d", opened, d.closed)
	}
}
