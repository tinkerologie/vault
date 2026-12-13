package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
)

// fakeVMHandler stands in for libvirt: it records the settings it was given
// and acts out one cold-shutdown outcome.
type fakeVMHandler struct {
	mu       sync.Mutex
	settings map[string]any
	backup   func(ctx context.Context, item engine.BackupItem, dest string) (*engine.BackupResult, error)
}

func (f *fakeVMHandler) Backup(ctx context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	f.mu.Lock()
	f.settings = item.Settings
	f.mu.Unlock()
	return f.backup(ctx, item, dest)
}

func (f *fakeVMHandler) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return errors.New("not used")
}

func (f *fakeVMHandler) ListItems() ([]engine.BackupItem, error) { return nil, nil }

func withFakeVMHandler(t *testing.T, h engine.Handler) {
	t.Helper()
	old := newVMHandler
	newVMHandler = func() (engine.Handler, error) { return h, nil }
	t.Cleanup(func() { newVMHandler = old })
}

// writeVMBackup stages what a successful VM backup leaves behind.
func writeVMBackup(t *testing.T, dest string) *engine.BackupResult {
	t.Helper()
	path := filepath.Join(dest, "domain.xml")
	if err := os.WriteFile(path, []byte("<domain/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &engine.BackupResult{ItemName: "win11", Success: true, Files: []engine.BackupFile{{Name: "domain.xml", Size: 9}},
		Meta: map[string]any{"vm_backup_type": "full"}}
}

func runVMJob(t *testing.T, job db.Job, deferred bool) (*Runner, *db.DB, *recordingNotifier, int64, string) {
	t.Helper()
	r, d := newTestRunner(t)
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	n := &recordingNotifier{}
	r.SetNotifier(n)
	destPath := t.TempDir()
	job.Name = "VM nightly"
	job.VMMode = "cold"
	job.NotifyOn = "failure"
	job.Compression, job.Encryption = "none", "none"
	job.DeferRemoteUpload = deferred
	items := []db.JobItem{{ItemType: "vm", ItemName: "win11", ItemID: "win11", Settings: "{}"}}
	var jobID int64
	if !deferred {
		jobID = d458Seed(t, d, destPath, d458Job{job: job, items: items})
	} else {
		// Deferred upload needs a remote Destination: an in-memory WebDAV
		// server backed by destPath.
		server := httptest.NewServer(&webdav.Handler{FileSystem: webdav.Dir(destPath), LockSystem: webdav.NewMemLS()})
		t.Cleanup(server.Close)
		cfg, _ := json.Marshal(map[string]any{"url": server.URL})
		destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "webdav-vm-" + nextUniqueRunner(t), Type: "webdav", Config: string(cfg)})
		if err != nil {
			t.Fatal(err)
		}
		job.StorageDestID, job.BackupTypeChain, job.Enabled = destID, "full", true
		if jobID, err = d.CreateJob(job); err != nil {
			t.Fatal(err)
		}
		items[0].JobID = jobID
		if _, err := d.AddJobItem(items[0]); err != nil {
			t.Fatal(err)
		}
	}
	r.RunJob(jobID)
	return r, d, n, jobID, destPath
}

func itemResult(t *testing.T, run db.JobRun) map[string]any {
	t.Helper()
	var results []map[string]any
	if err := json.Unmarshal([]byte(run.Log), &results); err != nil || len(results) != 1 {
		t.Fatalf("run log %q: %v", run.Log, err)
	}
	return results[0]
}

func sentEvents(n *recordingNotifier, event notify.Event) []dispatched {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []dispatched
	for _, s := range n.sent {
		if s.msg.Event == event {
			out = append(out, s)
		}
	}
	return out
}

func runLogMessages(t *testing.T, d *db.DB, runID int64) string {
	t.Helper()
	logs, err := d.TailRunLogEntries(context.Background(), runID, 200)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range logs {
		b.WriteString(e.Level + " " + e.Message + "\n")
	}
	return b.String()
}

// The Job's timeout and policy reach the engine as item settings, and a
// guest that shuts down in time leaves no warning and no notification.
func TestVMJobPassesShutdownPolicyAndGracefulShutdownIsQuiet(t *testing.T) {
	h := &fakeVMHandler{}
	h.backup = func(_ context.Context, _ engine.BackupItem, dest string) (*engine.BackupResult, error) {
		return writeVMBackup(t, dest), nil
	}
	withFakeVMHandler(t, h)
	_, d, n, jobID, _ := runVMJob(t, db.Job{VMShutdownTimeoutSeconds: 900, VMShutdownFailurePolicy: db.VMShutdownPolicyAbort}, false)

	h.mu.Lock()
	timeout, policy := h.settings["vm_shutdown_timeout_seconds"], h.settings["vm_shutdown_failure_policy"]
	h.mu.Unlock()
	if timeout != 900 || policy != "abort" {
		t.Fatalf("engine settings timeout=%v policy=%v", timeout, policy)
	}
	if got := engine.ColdShutdownPolicyFromSettings(h.settings); got.Timeout != 900*time.Second || !got.Abort {
		t.Fatalf("engine reads %+v", got)
	}
	run := d458LatestRun(t, d, jobID)
	if run.Status != "completed" {
		t.Fatalf("status = %q", run.Status)
	}
	res := itemResult(t, run)
	if _, ok := res["vm_forced_poweroff"]; ok {
		t.Fatalf("graceful shutdown recorded a forced power-off: %v", res)
	}
	if len(sentEvents(n, notify.EventVMForcedPoweroff)) != 0 || strings.Contains(runLogMessages(t, d, run.ID), "forced") {
		t.Fatal("graceful shutdown warned or notified")
	}
}

// Force: the backup succeeds, and the forced power-off is a run-log
// warning, item metadata and a vm.forced_poweroff notification on the
// Job's route.
func TestVMJobForcedPoweroffIsWarnedRecordedAndNotified(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		h := &fakeVMHandler{}
		h.backup = func(ctx context.Context, item engine.BackupItem, dest string) (*engine.BackupResult, error) {
			engine.ReportVMForcedPoweroff(ctx, engine.VMForcedPoweroff{VM: item.Name, Timeout: 5 * time.Minute, Reason: "did not shut down within 5m0s"})
			return writeVMBackup(t, dest), nil
		}
		withFakeVMHandler(t, h)
		_, d, n, jobID, _ := runVMJob(t, db.Job{}, deferred)

		run := d458LatestRun(t, d, jobID)
		if run.Status != "completed" {
			t.Fatalf("deferred=%v: status = %q", deferred, run.Status)
		}
		forced, ok := itemResult(t, run)["vm_forced_poweroff"].(map[string]any)
		if !ok || forced["timeout_seconds"] != float64(300) || forced["reason"] != "did not shut down within 5m0s" {
			t.Fatalf("deferred=%v: item metadata = %v", deferred, itemResult(t, run))
		}
		if logs := runLogMessages(t, d, run.ID); !strings.Contains(logs, "warn Forced power-off: VM win11 did not shut down within 5m0s") {
			t.Fatalf("deferred=%v: run log = %s", deferred, logs)
		}
		sent := sentEvents(n, notify.EventVMForcedPoweroff)
		if len(sent) != 1 || sent[0].route.JobID != jobID || !strings.Contains(sent[0].msg.Subject, `"win11"`) {
			t.Fatalf("deferred=%v: notifications = %+v", deferred, sent)
		}
		// The route carries no Notify On: the warning is sent even though
		// this Job notifies on failures only and the run succeeded.
		if sent[0].route.NotifyOn != "" {
			t.Fatalf("deferred=%v: route = %+v", deferred, sent[0].route)
		}
	}
}

// A forced power-off is reported even when the backup then fails.
func TestVMJobForcedPoweroffIsNotifiedWhenTheBackupFails(t *testing.T) {
	h := &fakeVMHandler{}
	h.backup = func(ctx context.Context, item engine.BackupItem, _ string) (*engine.BackupResult, error) {
		engine.ReportVMForcedPoweroff(ctx, engine.VMForcedPoweroff{VM: item.Name, Timeout: time.Minute, Reason: "refused the shutdown request: x"})
		return nil, errors.New("starting paused domain for cold backup: boom")
	}
	withFakeVMHandler(t, h)
	_, d, n, jobID, _ := runVMJob(t, db.Job{}, false)
	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" {
		t.Fatalf("status = %q", run.Status)
	}
	if _, ok := itemResult(t, run)["vm_forced_poweroff"]; !ok {
		t.Fatalf("item = %v", itemResult(t, run))
	}
	if len(sentEvents(n, notify.EventVMForcedPoweroff)) != 1 || len(sentEvents(n, notify.EventBackupFailure)) != 1 {
		t.Fatalf("sent = %+v", n.sent)
	}
	// An ordinary failure still gets the automatic retry.
	if run.RetryNextAt == nil {
		t.Fatal("no retry scheduled for an ordinary VM failure")
	}
}

// A run whose only failures are aborted cold shutdowns is not retried: the
// abort is the Job's chosen outcome, and a retry would send the guest
// another shutdown request it just ignored.
func TestVMJobShutdownAbortIsNotRetried(t *testing.T) {
	h := &fakeVMHandler{}
	h.backup = func(_ context.Context, item engine.BackupItem, _ string) (*engine.BackupResult, error) {
		return nil, &engine.VMShutdownAbortedError{VM: item.Name, Timeout: 5 * time.Minute, FinalState: "running", Watched: 5 * time.Minute}
	}
	withFakeVMHandler(t, h)
	_, d, _, jobID, _ := runVMJob(t, db.Job{VMShutdownFailurePolicy: db.VMShutdownPolicyAbort}, false)
	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" || run.RetryNextAt != nil {
		t.Fatalf("status = %q retry = %v", run.Status, run.RetryNextAt)
	}
	if logs := runLogMessages(t, d, run.ID); !strings.Contains(logs, "No automatic retry") {
		t.Fatalf("run log = %s", logs)
	}
}

// Abort: no data is written for the VM, the item fails with the reason, the
// run fails, and the failure notification explains it, including a failed
// return to running.
func TestVMJobAbortFailsTheItemAndNotifies(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "deferred"}[deferred], func(t *testing.T) { testVMJobAbort(t, deferred) })
	}
}

func testVMJobAbort(t *testing.T, deferred bool) {
	h := &fakeVMHandler{}
	h.backup = func(_ context.Context, item engine.BackupItem, dest string) (*engine.BackupResult, error) {
		// The engine wrote its XML before shutting down; the runner must
		// throw it away.
		if err := os.WriteFile(filepath.Join(dest, "domain.xml"), []byte("<domain/>"), 0o600); err != nil {
			t.Fatal(err)
		}
		return nil, &engine.VMShutdownAbortedError{VM: item.Name, Timeout: 5 * time.Minute, FinalState: "shutoff",
			RestoreErr: errors.New("restarting VM: denied")}
	}
	withFakeVMHandler(t, h)
	_, d, n, jobID, destPath := runVMJob(t, db.Job{VMShutdownFailurePolicy: db.VMShutdownPolicyAbort}, deferred)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" || run.ItemsFailed != 1 {
		t.Fatalf("status = %q failed = %d", run.Status, run.ItemsFailed)
	}
	res := itemResult(t, run)
	if res["status"] != "failed" || !strings.Contains(res["error"].(string), "did not shut down within 5m0s") {
		t.Fatalf("item = %v", res)
	}
	aborted, ok := res["vm_shutdown_aborted"].(map[string]any)
	if !ok || aborted["final_state"] != "shutoff" || aborted["timeout_seconds"] != float64(300) || aborted["restarted"] != false ||
		aborted["restore_error"] != "restarting VM: denied" {
		t.Fatalf("abort metadata = %v", res)
	}
	var files []string
	_ = filepath.Walk(destPath, func(p string, info os.FileInfo, _ error) error {
		if info != nil && !info.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	for _, f := range files {
		if strings.Contains(f, "win11") {
			t.Fatalf("backup data written for an aborted VM: %v", files)
		}
	}
	if logs := runLogMessages(t, d, run.ID); !strings.Contains(logs, "error Could not return VM win11 to running: restarting VM: denied") {
		t.Fatalf("run log = %s", logs)
	}
	failure := sentEvents(n, notify.EventBackupFailure)
	if len(failure) != 1 || len(sentEvents(n, notify.EventVMForcedPoweroff)) != 0 {
		t.Fatalf("sent = %+v", n.sent)
	}
	var notes string
	for _, f := range failure[0].msg.Fields {
		if f.Name == "Notes" {
			notes = f.Value
		}
	}
	if !strings.Contains(notes, "win11 did not shut down") || !strings.Contains(notes, "restarting VM: denied") {
		t.Fatalf("failure notification notes = %q", notes)
	}
}

// End to end through the real dispatcher: the seeded Unraid channel is
// subscribed to vm.forced_poweroff, so the warning arrives even though the
// Job notifies on failures only and the backup succeeded.
func TestVMForcedPoweroffReachesTheUnraidChannel(t *testing.T) {
	h := &fakeVMHandler{}
	h.backup = func(ctx context.Context, item engine.BackupItem, dest string) (*engine.BackupResult, error) {
		engine.ReportVMForcedPoweroff(ctx, engine.VMForcedPoweroff{VM: item.Name, Timeout: 5 * time.Minute, Reason: "did not shut down within 5m0s"})
		return writeVMBackup(t, dest), nil
	}
	withFakeVMHandler(t, h)
	r, d := newTestRunner(t)
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	var mu sync.Mutex
	var subjects []string
	dispatcher := notify.NewDispatcher(d, notify.Env{Unraid: func(_, subject, _ string, _ notify.Importance) error {
		mu.Lock()
		defer mu.Unlock()
		subjects = append(subjects, subject)
		return nil
	}})
	r.SetNotifier(dispatcher)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Name: "VMs", VMMode: "cold", NotifyOn: "failure", Compression: "none", Encryption: "none"},
		items: []db.JobItem{{ItemType: "vm", ItemName: "win11", ItemID: "win11", Settings: "{}"}},
	})
	r.RunJob(jobID)
	dispatcher.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(subjects) != 1 || subjects[0] != `VM "win11" was forced off during backup job "VMs"` {
		t.Fatalf("Unraid subjects = %v", subjects)
	}
}

// Any other failure in the run keeps the automatic retry.
func TestSkipRetryOnlyWhenEveryFailureIsAShutdownAbort(t *testing.T) {
	r, _ := newTestRunner(t)
	for _, tc := range []struct {
		failed, aborts int
		want           bool
	}{{0, 0, false}, {2, 1, false}, {1, 1, true}, {2, 2, true}} {
		if got := r.skipRetryForShutdownAborts(0, tc.failed, tc.aborts); got != tc.want {
			t.Errorf("failed=%d aborts=%d: skip = %v, want %v", tc.failed, tc.aborts, got, tc.want)
		}
	}
}
