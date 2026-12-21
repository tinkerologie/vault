package anomaly

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type dumpFixture790 struct {
	d     *db.DB
	job   db.Job
	runID int64
}

// newDumpFixture790 records the given prior dump sizes for item "pg" in runs
// 1..n and returns a fixture whose current run is n+1.
func newDumpFixture790(t *testing.T, prior ...int64) *dumpFixture790 {
	t.Helper()
	d := openReliabilityDB(t)
	jobID := seedReliabilityJob(t, d)
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	f := &dumpFixture790{d: d, job: job}
	for _, b := range prior {
		f.record(t, f.newRun(t), "pg", b)
	}
	f.runID = f.newRun(t)
	return f
}

func (f *dumpFixture790) newRun(t *testing.T) int64 {
	t.Helper()
	id, err := f.d.CreateJobRun(db.JobRun{JobID: f.job.ID, Status: "completed", BackupType: "full", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	// Finish the run: only a finished backup's dumps form an item's history (#979).
	if err := f.d.UpdateJobRun(db.JobRun{ID: id, Status: "completed", ItemsDone: 1}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *dumpFixture790) record(t *testing.T, runID int64, item string, b int64) {
	t.Helper()
	if err := f.d.RecordDBDumpSample(db.DBDumpSample{JobID: f.job.ID, RunID: runID, ItemName: item, UncompressedBytes: b}); err != nil {
		t.Fatal(err)
	}
}

func (f *dumpFixture790) evaluate(t *testing.T) []Anomaly {
	t.Helper()
	out, err := f.evaluateErr()
	if err != nil && !errors.Is(err, ErrNoSignal) {
		t.Fatal(err)
	}
	return out
}

func (f *dumpFixture790) evaluateErr() ([]Anomaly, error) {
	run := db.JobRun{ID: f.runID, JobID: f.job.ID}
	return NewDBDumpSizeDropDetector(f.d).Evaluate(EvalContext{Job: &f.job, JobRun: &run, Clock: NewFakeClock(time.Now())})
}

func repeat790(v int64, n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestDBDumpSizeDropDetectorIdentity(t *testing.T) {
	d := NewDBDumpSizeDropDetector(nil)
	if d.Name() != "db_dump_size_drop" || d.Kind() != KindPerRun {
		t.Errorf("name=%q kind=%v", d.Name(), d.Kind())
	}
	if out, err := d.Evaluate(EvalContext{}); out != nil || !errors.Is(err, ErrNoSignal) {
		t.Errorf("empty context = %v, %v, want ErrNoSignal", out, err)
	}
}

// The rolling-median rule waits for the standard 10-sample warm-up, then fires
// critical below half the median.
func TestDBDumpSizeDropRollingMedian(t *testing.T) {
	tests := []struct {
		name     string
		prior    []int64
		observed int64
		want     bool
	}{
		{name: "warming up (9 samples)", prior: repeat790(1_000_000, 9), observed: 10_000, want: false},
		{name: "warm, dropped below half", prior: repeat790(1_000_000, 10), observed: 499_999, want: true},
		{name: "warm, exactly half", prior: repeat790(1_000_000, 10), observed: 500_000, want: false},
		{name: "warm, normal", prior: repeat790(1_000_000, 10), observed: 980_000, want: false},
		{name: "warm, zero median", prior: repeat790(0, 10), observed: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDumpFixture790(t, tt.prior...)
			f.record(t, f.runID, "pg", tt.observed)
			out := f.evaluate(t)
			if got := len(out) == 1; got != tt.want {
				t.Fatalf("fired = %v (%+v), want %v", got, out, tt.want)
			}
			if !tt.want {
				return
			}
			a := out[0]
			if a.Detector != "db_dump_size_drop" || a.Severity != SeverityCritical || a.ScopeKind != ScopeJob ||
				a.ScopeID != f.job.ID || a.JobRunID == nil || *a.JobRunID != f.runID || a.Observed != float64(tt.observed) ||
				a.Expected == nil || *a.Expected != 1_000_000 {
				t.Errorf("anomaly = %+v", a)
			}
			if !strings.Contains(a.Summary, "pg") || !strings.Contains(a.Summary, "Database Dump") {
				t.Errorf("summary = %q", a.Summary)
			}
			var details map[string]any
			if err := json.Unmarshal([]byte(a.Details), &details); err != nil || details["rule"] != "rolling_median" || details["item_name"] != "pg" {
				t.Errorf("details = %s (%v)", a.Details, err)
			}
		})
	}
}

// The cold-start collapse guard fires on the very next run, with no warm-up,
// when a dump of at least 64 KiB collapses below 1 KiB.
func TestDBDumpSizeDropColdStartCollapse(t *testing.T) {
	tests := []struct {
		name     string
		prior    []int64
		observed int64
		want     bool
	}{
		{name: "no history", observed: 0, want: false},
		{name: "64 KiB to 1023 B", prior: []int64{64 << 10}, observed: 1023, want: true},
		{name: "64 KiB to exactly 1 KiB", prior: []int64{64 << 10}, observed: 1024, want: false},
		{name: "just under 64 KiB to 0", prior: []int64{64<<10 - 1}, observed: 0, want: false},
		{name: "big to small within warm-up", prior: []int64{10 << 20, 10 << 20, 10 << 20}, observed: 12, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDumpFixture790(t, tt.prior...)
			f.record(t, f.runID, "pg", tt.observed)
			out := f.evaluate(t)
			if got := len(out) == 1; got != tt.want {
				t.Fatalf("fired = %v (%+v), want %v", got, out, tt.want)
			}
			if tt.want && !strings.Contains(out[0].Details, `"rule":"cold_start_collapse"`) {
				t.Errorf("details = %s", out[0].Details)
			}
		})
	}
}

// Each item is judged against its own history, with its own fingerprint, so a
// shrinking database never hides behind another item's size.
func TestDBDumpSizeDropPerItem(t *testing.T) {
	f := newDumpFixture790(t, repeat790(1_000_000, 10)...)
	// A second item with a stable history of its own.
	for i := 0; i < 10; i++ {
		// Reuse the prior runs' ids 1..10.
		f.record(t, int64(i+1), "maria", 2_000)
	}
	f.record(t, f.runID, "pg", 100_000)
	f.record(t, f.runID, "maria", 2_000)
	out := f.evaluate(t)
	if len(out) != 1 {
		t.Fatalf("anomalies = %+v, want only pg", out)
	}
	pgFP := out[0].Fingerprint
	if pgFP != Fingerprint("db_dump_size_drop", ScopeJob, f.job.ID, "db_dump_bytes:pg") {
		t.Errorf("fingerprint not scoped to (job, item): %s", pgFP)
	}
}

// A run with no recorded dumps (no database items, or every dump failed) is
// not evaluated at all: it reports ErrNoSignal (#942).
func TestDBDumpSizeDropNoSamples(t *testing.T) {
	f := newDumpFixture790(t, repeat790(1_000_000, 10)...)
	if out, err := f.evaluateErr(); len(out) != 0 || !errors.Is(err, ErrNoSignal) {
		t.Errorf("anomalies = %+v, err = %v, want ErrNoSignal", out, err)
	}
}

// A sample with no earlier sample to compare with is not scored either (#942);
// a stable sample with history is scored clean (nil error).
func TestDBDumpSizeDropScoredOnlyWithHistory(t *testing.T) {
	f := newDumpFixture790(t)
	f.record(t, f.runID, "pg", 1_000)
	if _, err := f.evaluateErr(); !errors.Is(err, ErrNoSignal) {
		t.Errorf("first sample err = %v, want ErrNoSignal", err)
	}
	g := newDumpFixture790(t, repeat790(1_000, 10)...)
	g.record(t, g.runID, "pg", 1_000)
	if out, err := g.evaluateErr(); len(out) != 0 || err != nil {
		t.Errorf("stable sample = %+v, %v, want scored clean", out, err)
	}
}

// A history read failure is returned, so the evaluator logs it.
func TestDBDumpSizeDropClosedDB(t *testing.T) {
	f := newDumpFixture790(t)
	if err := f.d.Close(); err != nil {
		t.Fatal(err)
	}
	run := db.JobRun{ID: f.runID, JobID: f.job.ID}
	if _, err := NewDBDumpSizeDropDetector(f.d).Evaluate(EvalContext{Job: &f.job, JobRun: &run}); err == nil {
		t.Error("closed database read succeeded")
	}
}
