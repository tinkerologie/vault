package runner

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
	"github.com/tinkerologie/vault/internal/snapresume"
)

// snapshotBackup is a fake container engine that records each item's
// resolved settings and returns a canned Snapshot-and-Resume report.
type snapshotBackup struct {
	mu       sync.Mutex
	settings map[string]map[string]any
	reports  map[string]engine.SnapshotResumeReport
}

func (f *snapshotBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	f.mu.Lock()
	f.settings[item.Name] = item.Settings
	f.mu.Unlock()
	p := filepath.Join(dest, "config.json")
	if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
		return nil, err
	}
	res := &engine.BackupResult{ItemName: item.Name, Success: true, Files: []engine.BackupFile{{Name: "config.json", Size: 2}}}
	if rep, ok := f.reports[item.Name]; ok {
		engine.ReportSnapshotResume(ctx, res, rep)
	}
	return res, nil
}

func (f *snapshotBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return errors.New("not used")
}
func (f *snapshotBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

func newSnapshotFixture(t *testing.T, mode string, itemSettings map[string]string) (stopAllFixture, *snapshotBackup, *int) {
	t.Helper()
	f := newStopAllFixture(t, itemSettings)
	backups := &snapshotBackup{settings: map[string]map[string]any{}, reports: map[string]engine.SnapshotResumeReport{
		"app": {Mode: engine.SnapshotModeZFS, Downtime: 1500 * time.Millisecond},
		"vpn": {Mode: engine.SnapshotModeFallback, FallbackReason: "/mnt/disk1/vpn is on a filesystem that is not ZFS or btrfs", Downtime: time.Minute},
		"db":  {Mode: engine.SnapshotModeDisabled, Downtime: 2 * time.Second},
	}}
	f.r.containerBackupHandler = func() (engine.Handler, error) { return backups, nil }
	reaps := 0
	f.r.snapshotReaper = func(context.Context) snapresume.ReapReport {
		reaps++
		return snapresume.ReapReport{Removed: []string{"cache/appdata@vault_appdata_20261212_010000_1"}, Errors: []error{errors.New("busy")}}
	}
	job, _ := f.d.GetJob(f.jobID)
	job.ContainerMode = mode
	on := true
	job.SnapshotResume = &on
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	return f, backups, &reaps
}

func TestRunRecordsSnapshotResumePerItem(t *testing.T) {
	f, backups, reaps := newSnapshotFixture(t, "one_by_one", map[string]string{"db": `{"snapshot_resume":"off"}`})
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("status = %s; a Snapshot-and-Resume fallback is informational, never a Partial Backup", run.Status)
	}
	if *reaps != 1 {
		t.Fatalf("pre-run reaper ran %d times, want 1", *reaps)
	}
	if backups.settings["app"]["snapshot_resume"] != true || backups.settings["vpn"]["snapshot_resume"] != true {
		t.Fatalf("Job toggle not passed to the engine: %v", backups.settings)
	}
	if _, set := backups.settings["db"]["snapshot_resume"]; set {
		t.Fatal("per-item off override ignored")
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(run.Log), &items); err != nil {
		t.Fatalf("run log: %v", err)
	}
	byName := map[string]map[string]any{}
	for _, it := range items {
		byName[it["name"].(string)] = it
	}
	if byName["app"]["snapshot_mode"] != "zfs" || byName["app"]["container_downtime_ms"] != float64(1500) {
		t.Errorf("app = %v", byName["app"])
	}
	if byName["vpn"]["snapshot_mode"] != "fallback" || !strings.Contains(byName["vpn"]["snapshot_fallback_reason"].(string), "not ZFS or btrfs") {
		t.Errorf("vpn = %v", byName["vpn"])
	}
	if byName["db"]["snapshot_mode"] != "disabled" {
		t.Errorf("db = %v", byName["db"])
	}
	text := f.logText(t, run.ID)
	for _, want := range []string{
		"Snapshot-and-Resume (ZFS) for app: container down for 1.5s",
		"Snapshot-and-Resume not used for vpn, archived while stopped (down for 1m0s)",
		"Removed 1 leftover Snapshot-and-Resume snapshot(s): cache/appdata@vault_appdata_20261212_010000_1",
		"Could not remove a leftover Snapshot-and-Resume snapshot: busy",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("run log missing %q:\n%s", want, text)
		}
	}
}

// stop_all now shares batch snapshots (#800), so it reaps leftovers first;
// a batch that cannot inspect its containers says so and archives stopped.
func TestStopAllReapsAndFallsBackWhenContainersCannotBeInspected(t *testing.T) {
	f, _, reaps := newSnapshotFixture(t, "stop_all", nil)
	f.r.containerProbe = func() (containerProber, error) { return nil, errors.New("no docker socket") }
	run := f.run(t)
	if *reaps != 1 {
		t.Fatalf("pre-run reaper ran %d times, want 1", *reaps)
	}
	if !strings.Contains(f.logText(t, run.ID), "Snapshot-and-Resume not used: could not inspect the containers: no docker socket") {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
	if got := strings.Join(f.docker.starts, ","); got != "id-db,id-vpn,id-app" {
		t.Errorf("everything restarts after archiving: %s", got)
	}
}

func TestEffectiveSnapshotResume(t *testing.T) {
	on, off := true, false
	jobOn, jobOff := db.Job{SnapshotResume: &on}, db.Job{SnapshotResume: &off}
	cases := []struct {
		job  db.Job
		item any
		want bool
	}{
		{jobOn, nil, true}, {jobOn, "inherit", true}, {jobOn, "off", false},
		{jobOff, "on", true}, {jobOff, "inherit", false}, {db.Job{}, nil, false},
	}
	for _, c := range cases {
		settings := map[string]any{}
		if c.item != nil {
			settings["snapshot_resume"] = c.item
		}
		if got := effectiveSnapshotResume(c.job, settings); got != c.want {
			t.Errorf("job=%v item=%v: got %v", c.job.SnapshotResumeEnabled(), c.item, got)
		}
	}
	items := []db.JobItem{{ItemType: "folder"}, {ItemType: "container", Settings: "{bad"}, {ItemType: "container", Settings: `{"snapshot_resume":"on"}`}}
	if !anySnapshotResume(jobOff, items) || anySnapshotResume(jobOff, items[:2]) {
		t.Fatal("anySnapshotResume")
	}
}

func TestCaptureSnapshotResumeReport(t *testing.T) {
	ctx, attach := captureSnapshotResumeReport(context.Background())
	res := &engine.BackupResult{}
	attach(res) // nothing reported yet
	if _, ok := engine.SnapshotResumeReportFrom(res); ok {
		t.Fatal("report attached before one was made")
	}
	engine.ReportSnapshotResume(ctx, nil, engine.SnapshotResumeReport{Mode: engine.SnapshotModeBtrfs})
	attach(res)
	if rep, ok := engine.SnapshotResumeReportFrom(res); !ok || rep.Mode != engine.SnapshotModeBtrfs {
		t.Fatalf("report = %+v", rep)
	}
	r, _ := newTestRunner(t)
	entry := map[string]any{}
	r.noteSnapshotResume(0, "x", entry, res)
	if entry["snapshot_mode"] != "btrfs" {
		t.Fatalf("entry = %v", entry)
	}
	r.noteSnapshotResume(0, "x", map[string]any{}, nil)
	failed := &engine.BackupResult{}
	engine.ReportSnapshotResume(context.Background(), failed, engine.SnapshotResumeReport{Mode: engine.SnapshotModeFallback, CreateFailed: true, FallbackReason: "out of space"})
	entry = map[string]any{}
	r.noteSnapshotResume(0, "x", entry, failed)
	if entry["snapshot_fallback_reason"] != "out of space" {
		t.Fatalf("entry = %v", entry)
	}
	r.reapSnapshots(context.Background(), 0) // the real reaper: nothing to remove on a test host
}
