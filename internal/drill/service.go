package drill

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// Host is what a drill needs from the Runner. *runner.Runner implements it.
type Host interface {
	// AdmitDrill reserves Runner admission, so daemon shutdown waits for the
	// drill, and returns a context cancelled when the daemon starts draining.
	// done must be called once the drill has cleaned up.
	AdmitDrill() (ctx context.Context, done func(), err error)
	// ExtractForDrill restores one Backup Item of rp into dir, a Vault-owned
	// drill staging directory, through the normal restore path in isolated
	// drill mode: it only reads from the Destination, never loads an image,
	// and never stops, creates or starts a container or VM.
	ExtractForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType, dir string) error
	// Broadcast sends a WebSocket event.
	Broadcast(msg map[string]any)
	// LogActivity records an Activity Log entry.
	LogActivity(level, category, message string, details map[string]any)
}

// Limits bound a drill. The zero value of a field means its default.
type Limits struct {
	// RunTimeout bounds a whole drill, every item included. Default 2 hours.
	RunTimeout time.Duration
	// MaxItemBytes is the largest Backup Item (its recorded backup size) a
	// drill extracts. Default 100 GiB.
	MaxItemBytes int64
	// ReserveBytes is the free space the staging filesystem keeps: a drill
	// does not start an item that would leave less, and stops one that does.
	// Default 2 GiB.
	ReserveBytes uint64
	// DiskPoll is how often a running item's staging space is checked.
	// Default 2 seconds.
	DiskPoll time.Duration
}

func (l Limits) withDefaults() Limits {
	if l.RunTimeout <= 0 {
		l.RunTimeout = 2 * time.Hour
	}
	if l.MaxItemBytes <= 0 {
		l.MaxItemBytes = 100 << 30
	}
	if l.ReserveBytes == 0 {
		l.ReserveBytes = 2 << 30
	}
	if l.DiskPoll <= 0 {
		l.DiskPoll = 2 * time.Second
	}
	return l
}

// Request asks for a drill of one Restore Point.
type Request struct {
	JobID        int64
	RestorePoint db.RestorePoint
	// Trigger is db.DrillTriggerManual (default) or db.DrillTriggerScheduled.
	Trigger string
}

// Observer is told about every finished drill, with its items. #795 hangs
// notifications and Anomalies here. It runs on the drill's goroutine after the
// staging is gone and must not block for long.
type Observer func(run db.RestoreDrillRun)

// Service runs Restore Drills, one at a time per host.
type Service struct {
	db    *db.DB
	host  Host
	kinds []Kind

	limits Limits
	// Seams for tests.
	now           func() time.Time
	createStaging func(override string) (string, func(), error)
	reapStaging   func(override string) int
	freeSpace     func(path string) (uint64, error)
	ramBacked     func(path string) bool

	sem chan struct{} // host-wide concurrency of one

	mu        sync.Mutex
	active    *activeDrill
	observers []Observer
	wg        sync.WaitGroup
}

type activeDrill struct {
	run    db.RestoreDrillRun
	cancel context.CancelFunc
}

// DefaultKinds are the drill kinds this build ships. Add a kind by passing it
// to NewService alongside these (#794).
func DefaultKinds() []Kind { return []Kind{SQLite{}} }

// NewService returns a drill service. kinds are tried in order on every item.
func NewService(database *db.DB, host Host, limits Limits, kinds ...Kind) *Service {
	return &Service{
		db:            database,
		host:          host,
		kinds:         kinds,
		limits:        limits.withDefaults(),
		now:           time.Now,
		createStaging: tempdir.CreateDrillDir,
		reapStaging:   tempdir.ReapDrillDirs,
		freeSpace: func(path string) (uint64, error) {
			u, err := fsstat.Stat(path)
			return u.Free, err
		},
		ramBacked: engine.IsRAMBackedFilesystem,
		sem:       make(chan struct{}, 1),
	}
}

// AddObserver registers fn for every finished drill. Call it during start-up.
func (s *Service) AddObserver(fn Observer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observers = append(s.observers, fn)
}

func (s *Service) stagingOverride() string {
	v, _ := s.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	return strings.TrimSpace(v)
}

// Startup recovers from a previous daemon: drills it left running are marked
// cancelled, their staging is removed, and history past retention is pruned.
// Call it once, before the API serves.
func (s *Service) Startup(ctx context.Context) {
	if n, err := s.db.CleanupStaleRestoreDrillRuns(ctx); err != nil {
		log.Printf("drill: marking interrupted Restore Drills: %v", err)
	} else if n > 0 {
		log.Printf("drill: marked %d interrupted Restore Drill(s) cancelled", n)
	}
	if n := s.reapStaging(s.stagingOverride()); n > 0 {
		log.Printf("drill: removed %d leftover Restore Drill staging director(ies)", n)
	}
	s.prune(ctx)
}

func (s *Service) prune(ctx context.Context) {
	if n, err := s.db.PruneRestoreDrillHistory(ctx, s.now(), db.RestoreDrillRetention); err != nil {
		log.Printf("drill: pruning Restore Drill history: %v", err)
	} else if n > 0 {
		log.Printf("drill: pruned %d Restore Drill(s) past retention", n)
	}
}

// Candidates returns the DB-backed Backup Items of rp.
func (s *Service) Candidates(ctx context.Context, rp db.RestorePoint) ([]Candidate, error) {
	if rp.IsLegacy() {
		return nil, ErrLegacyRestorePoint
	}
	if rp.JobRunID <= 0 {
		return nil, nil
	}
	runLog, err := s.db.GetJobRunLogContext(ctx, rp.JobRunID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the Backup Run of Restore Point %d: %w", rp.ID, err)
	}
	return CandidatesFromRunLog(runLog, rp), nil
}

// Start begins a drill in the background and returns its running record. It
// refuses with ErrBusy while another drill runs and never queues.
func (s *Service) Start(ctx context.Context, req Request) (db.RestoreDrillRun, error) {
	candidates, err := s.prepare(ctx, req)
	if err != nil {
		return db.RestoreDrillRun{}, err
	}
	select {
	case s.sem <- struct{}{}:
	default:
		return db.RestoreDrillRun{}, ErrBusy
	}
	run, runCtx, done, err := s.begin(ctx, req)
	if err != nil {
		<-s.sem
		return db.RestoreDrillRun{}, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.execute(runCtx, run, req, candidates, done)
	}()
	return run, nil
}

// Run drills and waits for the outcome, waiting first for any running drill
// to finish. It is for the scheduler (#795).
func (s *Service) Run(ctx context.Context, req Request) (db.RestoreDrillRun, error) {
	candidates, err := s.prepare(ctx, req)
	if err != nil {
		return db.RestoreDrillRun{}, err
	}
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return db.RestoreDrillRun{}, ctx.Err()
	}
	run, runCtx, done, err := s.begin(ctx, req)
	if err != nil {
		<-s.sem
		return db.RestoreDrillRun{}, err
	}
	s.execute(runCtx, run, req, candidates, done)
	return s.db.GetRestoreDrillRun(context.WithoutCancel(ctx), run.ID)
}

func (s *Service) prepare(ctx context.Context, req Request) ([]Candidate, error) {
	if req.Trigger == "" {
		req.Trigger = db.DrillTriggerManual
	}
	if !knownTrigger(req.Trigger) {
		return nil, fmt.Errorf("unknown Restore Drill trigger %q", req.Trigger)
	}
	if req.RestorePoint.JobID != req.JobID {
		return nil, ErrWrongJob
	}
	candidates, err := s.Candidates(ctx, req.RestorePoint)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, ErrNoDatabaseDumps
	}
	return candidates, nil
}

// begin admits the drill with the Runner and records it. The caller holds the
// semaphore.
func (s *Service) begin(ctx context.Context, req Request) (db.RestoreDrillRun, context.Context, func(), error) {
	hostCtx, done, err := s.host.AdmitDrill()
	if err != nil {
		return db.RestoreDrillRun{}, nil, nil, err
	}
	trigger := req.Trigger
	if trigger == "" {
		trigger = db.DrillTriggerManual
	}
	rpID := req.RestorePoint.ID
	rpAt := req.RestorePoint.CreatedAt
	run := db.RestoreDrillRun{
		JobID: req.JobID, RestorePointID: &rpID, RestorePointCreatedAt: &rpAt,
		Trigger: trigger, Status: db.DrillStatusRunning, StartedAt: s.now(),
	}
	id, err := s.db.CreateRestoreDrillRun(ctx, run)
	if err != nil {
		done()
		return db.RestoreDrillRun{}, nil, nil, err
	}
	run.ID = id
	runCtx, cancel := context.WithTimeout(hostCtx, s.limits.RunTimeout)
	s.mu.Lock()
	s.active = &activeDrill{run: run, cancel: cancel}
	s.mu.Unlock()
	return run, runCtx, func() { cancel(); done() }, nil
}

// Active returns the running drill, if any.
func (s *Service) Active() (db.RestoreDrillRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return db.RestoreDrillRun{}, false
	}
	return s.active.run, true
}

// Cancel stops the running drill if its ID is id. It reports whether it did.
func (s *Service) Cancel(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.run.ID != id {
		return false
	}
	s.active.cancel()
	return true
}

// Wait blocks until every background drill has finished.
func (s *Service) Wait() { s.wg.Wait() }

// execute runs a recorded drill to its end. It owns the semaphore and done.
func (s *Service) execute(ctx context.Context, run db.RestoreDrillRun, req Request, candidates []Candidate, done func()) {
	start := s.now()
	var items []db.RestoreDrillItem
	finishCtx := context.WithoutCancel(ctx)
	defer func() {
		panicked := recover()
		status, counts := Rollup(items, ctx.Err() != nil)
		summary := summarize(status, counts, ctx)
		if panicked != nil {
			log.Printf("drill: Restore Drill %d panicked: %v", run.ID, panicked)
			status, summary = db.DrillStatusFailed, "Internal error during the Restore Drill"
		}
		if err := s.db.FinishRestoreDrillRun(finishCtx, run.ID, status, summary, counts, s.now(), s.now().Sub(start)); err != nil {
			log.Printf("drill: recording Restore Drill %d: %v", run.ID, err)
		}
		s.mu.Lock()
		s.active = nil
		observers := append([]Observer(nil), s.observers...)
		s.mu.Unlock()
		done()
		<-s.sem
		s.prune(finishCtx)
		s.report(finishCtx, run, status, summary, counts, observers)
	}()

	s.host.Broadcast(map[string]any{
		"type": "restore_drill_started", "drill_run_id": run.ID, "job_id": run.JobID,
		"restore_point_id": req.RestorePoint.ID, "items_total": len(candidates),
	})
	// Only this drill can be running: anything under a drill- prefix is a
	// leftover of a crash.
	override := s.stagingOverride()
	s.reapStaging(override)
	for _, c := range candidates {
		for _, res := range s.drillItem(ctx, override, req.RestorePoint, c) {
			res.DrillRunID = run.ID
			if _, err := s.db.AddRestoreDrillItem(finishCtx, res); err != nil {
				log.Printf("drill: recording item %q of Restore Drill %d: %v", c.Name, run.ID, err)
			}
			items = append(items, res)
		}
	}
}

func summarize(status string, c db.RestoreDrillCounts, ctx context.Context) string {
	switch status {
	case db.DrillStatusCancelled:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "Stopped: the Restore Drill reached its time limit"
		}
		return "Cancelled before every Database Dump was tested"
	case db.DrillStatusSkipped:
		return "Nothing could be tested"
	}
	parts := []string{fmt.Sprintf("%d of %d passed", c.Passed, c.Total)}
	if c.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", c.Failed))
	}
	if c.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", c.Skipped))
	}
	return strings.Join(parts, ", ")
}

func (s *Service) report(ctx context.Context, run db.RestoreDrillRun, status, summary string, c db.RestoreDrillCounts, observers []Observer) {
	s.host.Broadcast(map[string]any{
		"type": "restore_drill_completed", "drill_run_id": run.ID, "job_id": run.JobID,
		"restore_point_id": run.RestorePointID, "status": status,
		"items_passed": c.Passed, "items_failed": c.Failed, "items_skipped": c.Skipped,
	})
	level := "info"
	switch status {
	case db.DrillStatusFailed, db.DrillStatusPartial:
		level = "error"
	case db.DrillStatusSkipped, db.DrillStatusCancelled:
		level = "warn"
	}
	s.host.LogActivity(level, "restore", fmt.Sprintf("Restore Drill %s: %s", status, summary), map[string]any{
		"drill_run_id": run.ID, "job_id": run.JobID, "restore_point_id": run.RestorePointID,
		"trigger": run.Trigger, "status": status,
	})
	if len(observers) == 0 {
		return
	}
	full, err := s.db.GetRestoreDrillRun(ctx, run.ID)
	if err != nil {
		log.Printf("drill: reading finished Restore Drill %d: %v", run.ID, err)
		return
	}
	for _, fn := range observers {
		fn(full)
	}
}

// errLowSpace stops an item whose staging filesystem ran low on space.
var errLowSpace = errors.New("the staging filesystem ran low on free space")

// drillItem extracts one Backup Item into fresh staging, runs every kind on
// it and removes the staging, whatever happens. It returns the item's results.
func (s *Service) drillItem(ctx context.Context, override string, rp db.RestorePoint, c Candidate) []db.RestoreDrillItem {
	start := s.now()
	var wanted []Kind
	for _, k := range s.kinds {
		if k.Wants(c) {
			wanted = append(wanted, k)
		}
	}
	// every records the same outcome for each kind that wanted the item.
	every := func(status, reason string) []db.RestoreDrillItem {
		out := make([]db.RestoreDrillItem, 0, len(wanted))
		for _, k := range wanted {
			out = append(out, db.RestoreDrillItem{ItemName: c.Name, DBEngine: k.Engine(), Status: status,
				ErrorSummary: reason, DurationMS: elapsedMS(s.now().Sub(start))})
		}
		return out
	}
	if len(wanted) == 0 {
		return []db.RestoreDrillItem{{ItemName: c.Name, DBEngine: c.DumpKind, Status: db.DrillItemSkipped,
			ErrorSummary: fmt.Sprintf("Restore Drills for %s Database Dumps are not available in this version", c.DumpKind)}}
	}
	if ctx.Err() != nil {
		return every(db.DrillItemCancelled, "Not tested: the Restore Drill stopped first")
	}
	if c.Type != "container" && c.Type != "folder" {
		return every(db.DrillItemSkipped, fmt.Sprintf("%s Backup Items cannot be drilled", c.Type))
	}
	size := int64(-1)
	if sizes, ok := rp.ItemSizes(); ok {
		if n, found := sizes[c.Name]; found {
			size = n
		}
	}
	if size > s.limits.MaxItemBytes {
		return every(db.DrillItemSkipped, fmt.Sprintf("The Backup Item is %s; Restore Drills extract at most %s",
			humanBytes(size), humanBytes(s.limits.MaxItemBytes)))
	}

	stage, cleanup, err := s.createStaging(override)
	if err != nil {
		return every(db.DrillItemSkipped, "No drill staging: "+sanitize(err.Error()))
	}
	defer cleanup()
	if s.ramBacked(stage) {
		return every(db.DrillItemSkipped, "Drill staging would be in RAM; set a staging directory on a disk or cache pool")
	}
	if free, err := s.freeSpace(stage); err == nil && size >= 0 && free < uint64(size)+s.limits.ReserveBytes { // #nosec G115 -- size is non-negative here
		return every(db.DrillItemSkipped, fmt.Sprintf("Not enough free space to extract %s and keep %s free",
			humanBytes(size), humanBytes(int64(s.limits.ReserveBytes)))) // #nosec G115 -- a reserve fits in int64
	}

	itemCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopGuard := s.guardSpace(itemCtx, cancel, stage)
	defer stopGuard()

	if err := s.host.ExtractForDrill(itemCtx, rp, c.Name, c.Type, stage); err != nil {
		stopGuard()
		switch {
		case errors.Is(context.Cause(itemCtx), errLowSpace):
			return every(db.DrillItemSkipped, "Stopped: "+errLowSpace.Error())
		case ctx.Err() != nil:
			return every(db.DrillItemCancelled, "Cancelled while restoring the item into drill staging")
		case s.restorePointGone(ctx, rp.ID):
			return every(db.DrillItemSkipped, "The Restore Point was removed while the drill ran")
		case errors.Is(err, engine.ErrRestoreNeedsApproval):
			return every(db.DrillItemSkipped, "This backup was imported or replicated and grants host access, so it can only be restored with approval in the Restore page")
		}
		return every(db.DrillItemFailed, "Restoring the item failed: "+sanitize(err.Error(), stage))
	}

	ws := Workspace{Dir: stage, Item: c, RestorePoint: rp}
	var out []db.RestoreDrillItem
	for _, k := range s.kinds {
		res, ok := k.Drill(itemCtx, ws)
		if !ok {
			continue
		}
		if errors.Is(context.Cause(itemCtx), errLowSpace) && res.Status != db.DrillItemPassed {
			res.Status, res.Error = db.DrillItemSkipped, "Stopped: "+errLowSpace.Error()
		}
		out = append(out, db.RestoreDrillItem{
			ItemName: c.Name, DBEngine: k.Engine(), Status: res.Status, ImageRef: res.ImageRef,
			UsedTagFallback: res.UsedTagFallback, OOMKilled: res.OOMKilled,
			ProbeDetail: sanitize(res.ProbeDetail, stage), ErrorSummary: sanitize(res.Error, stage),
			DurationMS: elapsedMS(s.now().Sub(start)),
		})
	}
	return out
}

// guardSpace cancels an item when its staging filesystem drops below the
// reserve, checking every DiskPoll while the item runs. The returned stop is
// safe to call more than once.
func (s *Service) guardSpace(ctx context.Context, cancel context.CancelCauseFunc, stage string) func() {
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(s.limits.DiskPoll)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if free, err := s.freeSpace(stage); err == nil && free < s.limits.ReserveBytes {
					cancel(errLowSpace)
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-finished
	}
}

func (s *Service) restorePointGone(ctx context.Context, id int64) bool {
	_, err := s.db.GetRestorePointContext(context.WithoutCancel(ctx), id)
	return errors.Is(err, db.ErrNotFound)
}
