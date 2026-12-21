package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/ws"
)

// Characterisation table for the two Backup Run pipelines (#952, spec #951,
// ADR 0019). Every scenario runs through the single-Destination path (one
// Destination) and the fan-out path (a Primary and one Secondary
// Destination), and pins what each path does today.
//
// A scenario's want is the behaviour both paths should share once the
// pipelines are merged. Where a path differs today, pathDiff pins the
// current value and names the ticket that removes the difference. When a
// ticket's change lands, this test fails on the pinned value: delete that
// diff entry. When #957 lands, no diffs remain and the table runs one path.
//
// VM and ZFS item metadata, staging disk peaks and Deduplicated parent
// fallbacks need fakes this table does not build; their tickets (#954,
// #956) test them directly.

type charMode string

const (
	charPerItem charMode = "per-item"
	charStopAll charMode = "stop_all"
	charGroup   charMode = "group"
)

type charOutcome string

const (
	charSuccess           charOutcome = "success"
	charSecondaryFails    charOutcome = "secondary-fails"
	charAllFail           charOutcome = "all-fail"
	charCancelled         charOutcome = "cancelled"
	charPathSingle                    = "single"
	charPathFanout                    = "fanout"
	charContainerA                    = "a"
	charContainerB                    = "b"
	charObsTimeout                    = 10 * time.Second
	charSentinelEventType             = "characterisation_sentinel"
	charStagingDir                    = ".vault-stage"
	charRunID                         = int64(1)
)

// charObs is what one Backup Run did, as the table compares it.
type charObs struct {
	Status string
	// DestOutcomes lists the stored Destination Outcomes, Primary first.
	DestOutcomes string
	// RestorePoints is the number of Restore Points per Destination that
	// received one, Primary first, e.g. "1,1" or "1,0".
	RestorePoints string
	Retry         bool
	// Stops and Starts count container stops and starts by anyone: the
	// runner's batch control or the engine's own per-item quiesce.
	Stops  int
	Starts int
	// Captures counts engine capture calls (Backup or BackupChunked).
	Captures     int
	HealthChecks int
	// DeliveredWhileStopped is true when any Destination gained files while
	// a container of the run was stopped.
	DeliveredWhileStopped bool
	RunCompletedEvent     bool
	ItemDoneEvents        int
}

// field returns one observation by name, for diff pinning.
func (o charObs) field(name string) any {
	switch name {
	case "Status":
		return o.Status
	case "DestOutcomes":
		return o.DestOutcomes
	case "RestorePoints":
		return o.RestorePoints
	case "Retry":
		return o.Retry
	case "Stops":
		return o.Stops
	case "Starts":
		return o.Starts
	case "Captures":
		return o.Captures
	case "HealthChecks":
		return o.HealthChecks
	case "DeliveredWhileStopped":
		return o.DeliveredWhileStopped
	case "RunCompletedEvent":
		return o.RunCompletedEvent
	case "ItemDoneEvents":
		return o.ItemDoneEvents
	}
	panic("unknown charObs field " + name)
}

var charFields = []string{
	"Status", "DestOutcomes", "RestorePoints", "Retry", "Stops", "Starts", "Captures",
	"HealthChecks", "DeliveredWhileStopped", "RunCompletedEvent", "ItemDoneEvents",
}

// charDiff pins one field's current value on one path, and the ticket that
// makes it match want.
type charDiff struct {
	path   string
	field  string
	got    any
	ticket string
}

type charScenario struct {
	mode    charMode
	dedup   bool
	outcome charOutcome
	// want is per path because Destination counts differ: the single path
	// has one Destination and fan-out two.
	want  map[string]charObs
	diffs []charDiff
}

func (s charScenario) name() string {
	kind := "classic"
	if s.dedup {
		kind = "dedup"
	}
	return fmt.Sprintf("%s/%s/%s", s.mode, kind, s.outcome)
}

// charDocker is Docker for the table: it counts stops and starts, and
// records whether a Destination gained files while a container was stopped.
type charDocker struct {
	mu                    sync.Mutex
	running               map[string]bool
	filesAtStop           map[string]int
	destDirs              []string
	stops, starts         int
	deliveredWhileStopped bool
}

func (d *charDocker) Close() error { return nil }

func (d *charDocker) destFiles() int {
	n := 0
	for _, dir := range d.destDirs {
		_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
			switch {
			case err != nil:
			case e.IsDir() && e.Name() == charStagingDir:
				// Staging beside a local Destination is capture, not delivery.
				return filepath.SkipDir
			case e.Type().IsRegular():
				n++
			}
			return nil
		})
	}
	return n
}

func (d *charDocker) stopLocked(id string) {
	d.running[id] = false
	d.stops++
	d.filesAtStop[id] = d.destFiles()
}

func (d *charDocker) startLocked(id string) {
	d.running[id] = true
	d.starts++
	if d.destFiles() > d.filesAtStop[id] {
		d.deliveredWhileStopped = true
	}
}

func (d *charDocker) StopContainersInOrder(_ context.Context, ts []engine.ContainerStopTarget) engine.BatchStopResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	var res engine.BatchStopResult
	for _, t := range ts {
		if !d.running[t.ID] {
			continue
		}
		d.stopLocked(t.ID)
		res.Stopped = append(res.Stopped, t)
	}
	return res
}

func (d *charDocker) StartContainer(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running[id] {
		d.startLocked(id)
	}
	return nil
}

// engineQuiesce stops a still-running container the way the container
// engine does around its own per-item capture, and returns its restart.
func (d *charDocker) engineQuiesce(name string) func() {
	id := "id-" + name
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running[id] {
		return func() {}
	}
	d.stopLocked(id)
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.startLocked(id)
	}
}

type charProber struct{ docker *charDocker }

func (p *charProber) Close() error { return nil }

func (p *charProber) ProbeContainer(_ context.Context, item engine.BackupItem) (engine.ContainerProbe, error) {
	p.docker.mu.Lock()
	defer p.docker.mu.Unlock()
	id := "id-" + item.Name
	return engine.ContainerProbe{ID: id, Running: p.docker.running[id], Changed: true,
		Sources: []string{"/mnt/cache/appdata/" + item.Name}}, nil
}

// charBackup is the container engine for the table: a Classic capture and a
// Deduplicated streaming capture, each quiescing the container itself when
// the runner has not stopped it.
type charBackup struct {
	docker   *charDocker
	captures atomic.Int32
	cancelOn string
	cancel   func()
}

func (b *charBackup) cancelled(item engine.BackupItem) bool {
	if item.Name == b.cancelOn && b.cancel != nil {
		b.cancel()
		return true
	}
	return false
}

func (b *charBackup) Backup(_ context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	b.captures.Add(1)
	restart := b.docker.engineQuiesce(item.Name)
	defer restart()
	if b.cancelled(item) {
		return nil, context.Canceled
	}
	if err := os.MkdirAll(dest, 0o750); err != nil {
		return nil, err
	}
	cfg := `{"Name":"/` + item.Name + `","Config":{"Image":"alpine:latest"}}`
	if err := os.WriteFile(filepath.Join(dest, "config.json"), []byte(cfg), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dest, "volumes.json"), []byte(`[]`), 0o600); err != nil {
		return nil, err
	}
	return &engine.BackupResult{ItemName: item.Name, Success: true,
		Files: []engine.BackupFile{{Name: "config.json", Size: int64(len(cfg))}}}, nil
}

func (b *charBackup) BackupChunked(_ context.Context, item engine.BackupItem, repo *dedup.Repo, _ *dedup.Manifest, _ engine.ProgressFunc) (dedup.ID, error) {
	b.captures.Add(1)
	restart := b.docker.engineQuiesce(item.Name)
	defer restart()
	if b.cancelled(item) {
		return dedup.ID{}, context.Canceled
	}
	id, err := repo.Put([]byte(`{"Name":"/` + item.Name + `"}`))
	if err != nil {
		return dedup.ID{}, err
	}
	return repo.PutManifest(item.Name, dedup.Manifest{Version: dedup.ManifestVersion, Item: item.Name,
		Files: map[string]dedup.ManifestEntry{"config.json": {Size: 1, Chunks: []dedup.ID{id}}}})
}

func (b *charBackup) RestoreChunked(context.Context, engine.BackupItem, *dedup.Repo, dedup.ID, string, engine.ProgressFunc) error {
	return nil
}
func (b *charBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}
func (b *charBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

// charEvents collects WebSocket broadcasts until the sentinel the test sends
// after the run, so every event the run queued has arrived.
type charEvents struct {
	mu     sync.Mutex
	events []map[string]any
	done   chan struct{}
}

func (e *charEvents) count(typ string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev["type"] == typ {
			n++
		}
	}
	return n
}

func charCaptureEvents(t *testing.T, hub *ws.Hub) *charEvents {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)
	ev := &charEvents{done: make(chan struct{})}
	go func() {
		defer close(ev.done)
		for {
			_, raw, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			if m["type"] == charSentinelEventType {
				return
			}
			ev.mu.Lock()
			ev.events = append(ev.events, m)
			ev.mu.Unlock()
		}
	}()
	return ev
}

// charDest creates a local Destination. A broken one points below a regular
// file, so its preflight fails.
func charDest(t *testing.T, d *db.DB, name string, dedupEnabled, broken bool) (db.StorageDestination, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if broken {
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(blocker, name)
	} else if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]string{"path": dir})
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "local", Config: string(cfg), DedupEnabled: dedupEnabled})
	if err != nil {
		t.Fatalf("CreateStorageDestination(%s): %v", name, err)
	}
	dest, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	return dest, dir
}

// runCharScenario runs one scenario through one path and observes it.
func runCharScenario(t *testing.T, sc charScenario, path string) charObs {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	events := charCaptureEvents(t, hub)

	r := New(database, hub, nil)
	r.serverKey = bytes.Repeat([]byte{0x42}, 32)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"a\"\n1=\"b\"\n", "")
	r.sleep = func(context.Context, time.Duration) error { return nil }
	docker := &charDocker{running: map[string]bool{"id-a": true, "id-b": true}, filesAtStop: map[string]int{}}
	backup := &charBackup{docker: docker}
	var healthChecks atomic.Int32
	r.containerControl = func() (containerController, error) { return docker, nil }
	r.containerProbe = func() (containerProber, error) { return &charProber{docker: docker}, nil }
	r.containerBackupHandler = func() (engine.Handler, error) { return backup, nil }
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: charContainerA}, {Name: charContainerB}}, nil
	}
	r.containerHealth = func(_, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		healthChecks.Add(1)
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.snapshotReaper = func(context.Context) snapresume.ReapReport { return snapresume.ReapReport{} }

	primary, primaryDir := charDest(t, database, "primary", sc.dedup, sc.outcome == charAllFail)
	dests := []db.StorageDestination{primary}
	docker.destDirs = []string{primaryDir}
	if path == charPathFanout {
		broken := sc.outcome == charAllFail || sc.outcome == charSecondaryFails
		secondary, secondaryDir := charDest(t, database, "secondary", sc.dedup, broken)
		dests = append(dests, secondary)
		docker.destDirs = append(docker.destDirs, secondaryDir)
	}

	off := false
	containerMode := ""
	if sc.mode == charStopAll {
		containerMode = "stop_all"
	}
	jobID, err := database.CreateJob(db.Job{Name: "char-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none", RetentionCount: 5,
		ContainerMode: containerMode, ContainerOrder: db.ContainerOrderUnraid, SnapshotResume: &off})
	if err != nil {
		t.Fatal(err)
	}
	if len(dests) > 1 {
		if err := database.SetJobDestinations(context.Background(), jobID, []db.JobDestination{
			{StorageDestID: dests[1].ID, InheritRetention: true},
		}); err != nil {
			t.Fatal(err)
		}
	}
	settings := ""
	if sc.mode == charGroup {
		settings = `{"group":"stack"}`
	}
	for i, name := range []string{charContainerA, charContainerB} {
		item := ctr(name, i, settings)
		item.JobID = jobID
		if _, err := database.AddJobItem(item); err != nil {
			t.Fatal(err)
		}
	}
	if sc.outcome == charCancelled {
		backup.cancelOn = charContainerB
		backup.cancel = func() { _ = r.CancelJob(jobID) }
	}

	// Hold the run's health-check group so the background checks a run may
	// leave running (a cancelled run does not wait for them) are joined
	// before the observation is read. Each scenario has a fresh database, so
	// its only run is run 1.
	healthGroup := r.healthGroup(charRunID)
	r.RunJob(jobID)
	healthDone := make(chan struct{})
	go func() {
		healthGroup.Wait()
		close(healthDone)
	}()
	select {
	case <-healthDone:
	case <-time.After(charObsTimeout):
		t.Fatalf("background health checks did not finish")
	}
	r.broadcast(map[string]any{"type": charSentinelEventType})
	select {
	case <-events.done:
	case <-time.After(charObsTimeout):
		t.Fatalf("broadcast sentinel did not arrive")
	}

	runs, err := database.GetJobRuns(jobID, 5)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetJobRuns = %+v, %v; want one run", runs, err)
	}
	run := runs[0]
	if run.ID != charRunID {
		t.Fatalf("run ID = %d, want %d: the health-check wait joined the wrong run", run.ID, charRunID)
	}
	var outcomes []string
	for _, rd := range run.Destinations {
		outcomes = append(outcomes, rd.Status)
	}
	rps, err := database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatal(err)
	}
	var perDest []string
	for _, dest := range dests {
		n := 0
		for _, rp := range rps {
			if db.EffectiveStorageDestID(rp, db.Job{StorageDestID: primary.ID}) == dest.ID {
				n++
			}
		}
		perDest = append(perDest, fmt.Sprint(n))
	}
	docker.mu.Lock()
	defer docker.mu.Unlock()
	return charObs{
		Status:                run.Status,
		DestOutcomes:          strings.Join(outcomes, ","),
		RestorePoints:         strings.Join(perDest, ","),
		Retry:                 run.RetryNextAt != nil,
		Stops:                 docker.stops,
		Starts:                docker.starts,
		Captures:              int(backup.captures.Load()),
		HealthChecks:          int(healthChecks.Load()),
		DeliveredWhileStopped: docker.deliveredWhileStopped,
		RunCompletedEvent:     events.count("job_run_completed") > 0,
		ItemDoneEvents:        events.count("item_backup_done"),
	}
}

// TestBackupRunPipelineCharacterisation runs every scenario through both
// Backup Run paths. Set VAULT_CHARACTERISATION_PRINT=1 to print each
// observation as a Go literal.
func TestBackupRunPipelineCharacterisation(t *testing.T) {
	print := os.Getenv("VAULT_CHARACTERISATION_PRINT") != ""
	for _, sc := range charScenarios() {
		for _, path := range []string{charPathSingle, charPathFanout} {
			want, ok := sc.want[path]
			if !ok {
				continue
			}
			t.Run(sc.name()+"/"+path, func(t *testing.T) {
				got := runCharScenario(t, sc, path)
				if print {
					t.Logf("OBS %s/%s: %#v", sc.name(), path, got)
				}
				pinned := map[string]charDiff{}
				for _, d := range sc.diffs {
					if d.path == path {
						pinned[d.field] = d
					}
				}
				var problems []string
				for _, f := range charFields {
					g := got.field(f)
					if d, ok := pinned[f]; ok {
						if g != d.got {
							problems = append(problems, fmt.Sprintf(
								"%s = %v, pinned %v for %s: if %s landed, delete this diff (want %v)",
								f, g, d.got, d.ticket, d.ticket, want.field(f)))
						}
						continue
					}
					if w := want.field(f); g != w {
						problems = append(problems, fmt.Sprintf("%s = %v, want %v", f, g, w))
					}
				}
				sort.Strings(problems)
				for _, p := range problems {
					t.Error(p)
				}
			})
		}
	}
}

// charScenarios is the table: the target behaviour of every scenario on
// each path, and today's differences from it.
func charScenarios() []charScenario {
	var out []charScenario
	for _, mode := range []charMode{charPerItem, charStopAll, charGroup} {
		for _, dedupEnabled := range []bool{false, true} {
			for _, outcome := range []charOutcome{charSuccess, charSecondaryFails, charAllFail, charCancelled} {
				sc := charScenario{mode: mode, dedup: dedupEnabled, outcome: outcome, want: map[string]charObs{}}
				for _, path := range []string{charPathSingle, charPathFanout} {
					if path == charPathSingle && outcome == charSecondaryFails {
						continue // one Destination has no Secondary
					}
					sc.want[path] = charWant(mode, dedupEnabled, outcome, path)
				}
				sc.diffs = charDiffs(mode, dedupEnabled, outcome)
				out = append(out, sc)
			}
		}
	}
	return out
}

// charWant is the behaviour both paths share after #951.
func charWant(mode charMode, dedupEnabled bool, outcome charOutcome, path string) charObs {
	dests := 1
	if path == charPathFanout {
		dests = 2
	}
	repeat := func(v string) string { return strings.TrimSuffix(strings.Repeat(v+",", dests), ",") }
	// A Stop Unit restarts before delivery (ADR 0019), except when the only
	// target is one Deduplicated Destination, which streams while the Stop
	// Unit is stopped. In per-item mode the engine restarts the container
	// before the runner flushes the stream, so nothing lands while stopped.
	streaming := path == charPathSingle && dedupEnabled && mode != charPerItem
	switch outcome {
	case charSecondaryFails:
		return charObs{Status: "partial", DestOutcomes: "completed,failed", RestorePoints: "1,0",
			Stops: 2, Starts: 2, Captures: 2, HealthChecks: 2, RunCompletedEvent: true, ItemDoneEvents: 2}
	case charAllFail:
		// Every Destination fails preflight: nothing is stopped and the
		// scheduled run retries.
		return charObs{Status: "skipped", DestOutcomes: repeat("failed"), RestorePoints: repeat("0"),
			Retry: true, RunCompletedEvent: true}
	case charCancelled:
		// Container b cancels the run during its capture, and Cancel stops
		// at once: nothing is uploaded after it. A Restore Point keeps only
		// items that fully reached a Destination before the cancel. In
		// per-item mode container a is its own Stop Unit and was delivered
		// before b's capture. In stop_all and group modes a and b share one
		// Stop Unit, which is delivered only after it is captured and
		// restarted (ADR 0019), so nothing was delivered, unless a single
		// Deduplicated Destination streamed a in. In per-item mode
		// only a was health-checked. A cancelled run skips the checks after
		// a stop_all restart (#959); a Container Group is still checked
		// when it restarts.
		healthChecks := 2
		switch mode {
		case charPerItem:
			healthChecks = 1
		case charStopAll:
			healthChecks = 0
		}
		restorePoints := repeat("0")
		if mode == charPerItem || streaming {
			restorePoints = repeat("1")
		}
		return charObs{Status: "cancelled", DestOutcomes: repeat("cancelled"), RestorePoints: restorePoints,
			Stops: 2, Starts: 2, Captures: 2, HealthChecks: healthChecks, DeliveredWhileStopped: streaming,
			RunCompletedEvent: true, ItemDoneEvents: 1}
	default:
		return charObs{Status: "completed", DestOutcomes: repeat("completed"), RestorePoints: repeat("1"),
			Stops: 2, Starts: 2, Captures: 2, HealthChecks: 2, DeliveredWhileStopped: streaming,
			RunCompletedEvent: true, ItemDoneEvents: 2}
	}
}

// charDiffs pins where a path differs from charWant today. Delete an entry
// when its ticket lands.
func charDiffs(mode charMode, dedupEnabled bool, outcome charOutcome) []charDiff {
	var diffs []charDiff
	// The single path delivers to a Classic Destination while a stop_all
	// batch or Container Group is still stopped.
	if mode != charPerItem && !dedupEnabled && (outcome == charSuccess || outcome == charCancelled) {
		diffs = append(diffs, charDiff{path: charPathSingle, field: "DeliveredWhileStopped", got: true, ticket: "#957"})
	}
	// Having uploaded container a while the Stop Unit was still stopped,
	// the single path keeps a Restore Point for it on a cancel.
	if mode != charPerItem && !dedupEnabled && outcome == charCancelled {
		diffs = append(diffs, charDiff{path: charPathSingle, field: "RestorePoints", got: "1", ticket: "#957"})
	}
	// Fan-out delivers only after every item is captured, so a per-item
	// run cancelled during container b's capture has delivered nothing yet.
	// Stop Unit capture delivers container a before b is stopped.
	if mode == charPerItem && outcome == charCancelled {
		diffs = append(diffs, charDiff{path: charPathFanout, field: "RestorePoints", got: "0,0", ticket: "#956"})
	}
	return diffs
}
