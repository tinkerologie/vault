package drillops

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/ws"
)

// e2eProvider is a Notification Channel provider that records what it sends.
type e2eProvider struct {
	mu   sync.Mutex
	sent []string // "<channel name>|<event>"
	text []string // every outbound title, body and field value
}

var e2eSent = &e2eProvider{}

func init() {
	if err := notify.RegisterProvider(e2eSent); err != nil {
		panic(err)
	}
}

func (*e2eProvider) Type() string                 { return "testonly-drillops" }
func (*e2eProvider) Label() string                { return "drillops test" }
func (*e2eProvider) DestinationFields() []string  { return []string{} }
func (*e2eProvider) Validate(notify.Config) error { return nil }
func (p *e2eProvider) Send(_ context.Context, _ notify.Env, cfg notify.Config, m notify.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, cfg.String("name")+"|"+string(m.Event))
	p.text = append(p.text, m.Title, m.Subject, m.Body)
	for _, f := range m.Fields {
		p.text = append(p.text, f.Value)
	}
	return nil
}

// outbound returns everything sent so far as one string.
func (p *e2eProvider) outbound() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.text, "\n")
}

func (p *e2eProvider) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.sent
	p.sent, p.text = nil, nil
	slices.Sort(out)
	return out
}

// e2eHost stands in for the Runner: every item lists one database and
// extracts nothing.
type e2eHost struct{}

func (e2eHost) AdmitDrill() (context.Context, func(), error) {
	return context.Background(), func() {}, nil
}
func (e2eHost) HoldDestinationForDrill(ctx context.Context, _ db.RestorePoint) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (e2eHost) ListForDrill(context.Context, db.RestorePoint, string, string) (drill.Listing, error) {
	return drill.Listing{Files: []engine.TarIndexEntry{{Path: "data/db.sql", Size: 1}}}, nil
}
func (e2eHost) ExtractForDrill(context.Context, db.RestorePoint, string, string, []string, string, string) error {
	return nil
}
func (e2eHost) ExtractDumpForDrill(context.Context, db.RestorePoint, string, string) (string, error) {
	return "", nil
}
func (e2eHost) Broadcast(map[string]any)                           {}
func (e2eHost) LogActivity(string, string, string, map[string]any) {}

// switchKind is a postgres drill kind whose outcome the test sets.
type switchKind struct {
	mu     sync.Mutex
	result drill.Result
}

func (*switchKind) Engine() string { return "postgres" }
func (*switchKind) Plan(c drill.Candidate, l drill.Listing) (drill.Plan, bool) {
	if c.DumpKind != "postgres" {
		return drill.Plan{}, false
	}
	return drill.Plan{Paths: []string{"data/db.sql"}, Expected: l.Files}, true
}
func (k *switchKind) Drill(context.Context, drill.Workspace, drill.Plan) drill.Result {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.result
}
func (k *switchKind) set(r drill.Result) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.result = r
}

// A scheduled drill runs through the real drill service; its failure
// reaches drill.failure channels (honouring the Job's channel selection) and
// raises restore_drill_failed; the next passed drill resolves the Anomaly
// and reaches only channels that opted in to drill.success.
func TestScheduledDrillAlertsEndToEnd(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	t.Cleanup(tempdir.SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	stage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("staging_dir_override", stage); err != nil {
		t.Fatal(err)
	}

	job, _ := scheduledJob(t, d, "Databases", false)
	// A Backup Run whose item results record a PostgreSQL Database Dump.
	runLog, _ := json.Marshal([]map[string]any{{"name": "postgres", "type": "container", "status": "ok",
		"database_dump": map[string]any{"captured": true, "kind": "postgres"}}})
	runID, _ := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed", RunType: "backup"})
	if _, err := d.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(runLog), runID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: job.ID, BackupType: "full", StoragePath: "x"}); err != nil {
		t.Fatal(err)
	}

	// Channels: "ops" gets the defaults of a new channel, "chat" opted in
	// to drill.success, "watch" takes only Anomalies, "other" is not
	// selected by the Job.
	newChannel := func(name string, events []string) db.NotificationChannel {
		ch, err := d.CreateNotificationChannel(db.NotificationChannel{Name: name, Type: "testonly-drillops", Enabled: true, Events: events, Config: `{"name":"` + name + `"}`})
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	ops := newChannel("ops", notify.DefaultEventKeys())
	chat := newChannel("chat", []string{string(notify.EventDrillFailure), string(notify.EventDrillSuccess)})
	watch := newChannel("watch", []string{string(notify.EventAnomaly)})
	newChannel("other", notify.DefaultEventKeys())
	for _, id := range []int64{ops.ID, chat.ID, watch.ID} {
		if _, err := d.Exec(`INSERT INTO job_notification_channels (job_id, channel_id) VALUES (?, ?)`, job.ID, id); err != nil {
			t.Fatal(err)
		}
	}

	kind := &switchKind{}
	svc := drill.NewService(d, e2eHost{}, drill.Limits{ReserveBytes: 1, DiskPoll: 5 * time.Millisecond}, kind)
	svc.SetRAMCheck(func(string) bool { return false })
	dispatcher := notify.NewDispatcher(d, notify.Env{})
	evaluator := anomaly.NewEvaluator(d, ws.NewHub(), &anomaly.Registry{}, anomaly.RealClock{})
	evaluator.SetNotifier(anomaly.NewRealNotifier(dispatcher))
	svc.AddObserver(Alerts(d, dispatcher, evaluator))

	schedule := NewSchedule(d, svc, Options{})
	schedule.wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	fp := anomaly.RestoreDrillFailedFingerprint(job.ID, "postgres")

	// The error text names a remote path; it stays inside Vault.
	kind.set(drill.Result{Status: db.DrillItemFailed, OOMKilled: true, Error: "replay was killed reading sftp://nas.lan/backups/pg"})
	schedule.Trigger(job.ID)
	schedule.Wait()
	dispatcher.Wait()
	// A channel that got drill.failure does not also get the Anomaly for
	// the same failure; a channel that takes only Anomalies does.
	out := e2eSent.outbound()
	if got := e2eSent.take(); !slices.Equal(got, []string{"chat|drill.failure", "ops|drill.failure", "watch|anomaly"}) {
		t.Fatalf("failure sent to %v", got)
	}
	if strings.Contains(out, "nas.lan") || strings.Contains(out, "replay was killed") {
		t.Fatalf("raw error text sent outbound: %q", out)
	}
	if !strings.Contains(out, "postgres (postgres): ran out of memory") {
		t.Fatalf("no reason category sent: %q", out)
	}
	open, err := d.GetOpenAnomalyByFingerprint(fp)
	if err != nil || open.Severity != "critical" {
		t.Fatalf("restore_drill_failed = %+v, %v", open, err)
	}
	runs, _ := d.ListRestoreDrillRunsForJob(context.Background(), job.ID, 10)
	if len(runs) != 1 || runs[0].Trigger != db.DrillTriggerScheduled || runs[0].Status != db.DrillStatusFailed {
		t.Fatalf("drill runs = %+v", runs)
	}

	kind.set(drill.Result{Status: db.DrillItemPassed, ProbeDetail: "replayed"})
	schedule.Trigger(job.ID)
	schedule.Wait()
	dispatcher.Wait()
	if got := e2eSent.take(); !slices.Equal(got, []string{"chat|drill.success"}) {
		t.Fatalf("success sent to %v", got)
	}
	if _, err := d.GetOpenAnomalyByFingerprint(fp); err != db.ErrNotFound {
		t.Fatalf("Anomaly still open: %v", err)
	}

	// A pruned local image is a warning on the card, not an Anomaly.
	kind.set(drill.Result{Status: db.DrillItemSkippedImageMissing, Error: "image not found locally"})
	schedule.Trigger(job.ID)
	schedule.Wait()
	dispatcher.Wait()
	if got := e2eSent.take(); len(got) != 0 {
		t.Fatalf("skipped drill sent %v", got)
	}
	if _, err := d.GetOpenAnomalyByFingerprint(fp); err != db.ErrNotFound {
		t.Fatalf("skipped_image_missing raised an Anomaly: %v", err)
	}
}

// TestRestorePointRemovedMidDrillSendsNoFailureOrAnomaly verifies #850 end to
// end: when the drilled Restore Point is removed while the drill runs, the
// drill records DrillStatusSkipped and neither dispatches drill.failure nor
// raises a restore_drill_failed Anomaly.
func TestRestorePointRemovedMidDrillSendsNoFailureOrAnomaly(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	t.Cleanup(tempdir.SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	stage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("staging_dir_override", stage); err != nil {
		t.Fatal(err)
	}

	job, _ := scheduledJob(t, d, "KeepOne", false)
	runLog, _ := json.Marshal([]map[string]any{{"name": "postgres", "type": "container", "status": "ok",
		"database_dump": map[string]any{"captured": true, "kind": "postgres"}}})
	runID, _ := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed", RunType: "backup"})
	if _, err := d.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(runLog), runID); err != nil {
		t.Fatal(err)
	}
	rpID, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: job.ID, BackupType: "full", StoragePath: "x"})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatal(err)
	}

	ch, err := d.CreateNotificationChannel(db.NotificationChannel{
		Name: "ops-850", Type: "testonly-drillops", Enabled: true,
		Events: []string{string(notify.EventDrillFailure), string(notify.EventAnomaly)},
		Config: `{"name":"ops-850"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO job_notification_channels (job_id, channel_id) VALUES (?, ?)`, job.ID, ch.ID); err != nil {
		t.Fatal(err)
	}
	e2eSent.take() // clear any prior test entries

	host := deleteMidDrillHost{db: d, rpID: rp.ID}
	svc := drill.NewService(d, host, drill.Limits{ReserveBytes: 1, DiskPoll: 5 * time.Millisecond}, &switchKind{})
	svc.SetRAMCheck(func(string) bool { return false })
	dispatcher := notify.NewDispatcher(d, notify.Env{})
	evaluator := anomaly.NewEvaluator(d, ws.NewHub(), &anomaly.Registry{}, anomaly.RealClock{})
	evaluator.SetNotifier(anomaly.NewRealNotifier(dispatcher))
	svc.AddObserver(Alerts(d, dispatcher, evaluator))

	got, err := svc.Run(context.Background(), drill.Request{JobID: job.ID, RestorePoint: rp, Trigger: db.DrillTriggerScheduled})
	if err != nil {
		t.Fatalf("svc.Run: %v", err)
	}
	dispatcher.Wait()

	if got.Status != db.DrillStatusSkipped {
		t.Fatalf("status = %q, want %q (run=%+v)", got.Status, db.DrillStatusSkipped, got)
	}
	if sent := e2eSent.take(); len(sent) != 0 {
		t.Fatalf("unexpected notifications sent for removed Restore Point: %v", sent)
	}
	fp := anomaly.RestoreDrillFailedFingerprint(job.ID, "postgres")
	if _, err := d.GetOpenAnomalyByFingerprint(fp); err != db.ErrNotFound {
		t.Fatalf("unexpected restore_drill_failed Anomaly raised: %v", err)
	}
}

type deleteMidDrillHost struct {
	e2eHost
	db   *db.DB
	rpID int64
}

func (h deleteMidDrillHost) ExtractForDrill(context.Context, db.RestorePoint, string, string, []string, string, string) error {
	if err := h.db.DeleteRestorePoint(h.rpID); err != nil {
		return err
	}
	return context.DeadlineExceeded // any extraction error after point disappears
}
