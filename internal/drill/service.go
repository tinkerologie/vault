package drill

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// Host is what a drill needs from the daemon. The API server builds it from
// the Runner and the Restore Point file listing.
type Host interface {
	// AdmitDrill reserves Runner admission, so daemon shutdown waits for the
	// drill, and returns a context cancelled when the daemon starts draining.
	// done must be called once the drill has cleaned up.
	AdmitDrill() (ctx context.Context, done func(), err error)
	// HoldDestinationForDrill takes rp's Destination's shared maintenance
	// lock, waiting with ctx, so garbage collection and deletion cannot
	// remove what the drill reads. The drill lists and extracts under the
	// returned context and calls release once extraction has returned.
	HoldDestinationForDrill(ctx context.Context, rp db.RestorePoint) (held context.Context, release func(), err error)
	// ListForDrill returns what the backup recorded for one Backup Item of
	// rp. It fails, never under-reports: a volume or chain step whose list
	// cannot be read is an error. A backup with no list is ErrNoListing.
	ListForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string) (Listing, error)
	// ExtractForDrill restores only paths (never the whole item; paths is
	// never empty) of one Backup Item of rp into dir, through the normal
	// restore path in isolated drill mode: it only reads from the
	// Destination, never loads an image, never stops, creates or starts a
	// container or VM, and keeps every scratch file under scratch.
	ExtractForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string, paths []string, dir, scratch string) error
	// ExtractDumpForDrill restores the Database Dump artefact of one
	// container Backup Item of rp, uncompressed, into a new file in dir and
	// returns its path. It only reads from the Destination.
	ExtractDumpForDrill(ctx context.Context, rp db.RestorePoint, itemName, dir string) (string, error)
	// Broadcast sends a WebSocket event.
	Broadcast(msg map[string]any)
	// LogActivity records an Activity Log entry.
	LogActivity(level, category, message string, details map[string]any)
}

// Limits bound a drill. The zero value of a field means its default.
type Limits struct {
	// RunTimeout bounds a whole drill, every item included. Default 2 hours.
	RunTimeout time.Duration
	// MaxItemBytes is the most one item's drill may stage: the uncompressed
	// size of the planned files plus what the restore downloads first.
	// Default 100 GiB.
	MaxItemBytes int64
	// ReserveBytes is the free space the staging filesystem keeps: a drill
	// does not start an item that would leave less, and stops one that does.
	// Default 2 GiB.
	ReserveBytes uint64
	// DiskPoll is how often a running item's staging is checked: free space,
	// the item's own usage against its budget, and that the staging is
	// intact. Default 500 ms.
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
		l.DiskPoll = 500 * time.Millisecond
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
	createStaging func(override string) (tempdir.DrillDir, error)
	reapStaging   func(override string) int
	freeSpace     func(path string) (uint64, error)
	ramBacked     func(path string) bool
	usage         func(path string) (int64, error)

	sem chan struct{} // host-wide concurrency of one
	// queued counts Run calls waiting for the slot (a seam for tests).
	queued atomic.Int32

	// reapContainers removes throwaway drill containers a crash left
	// behind (#794); nil when no container kind is wired.
	reapContainers func(ctx context.Context) (int, error)
	// restoreTarget puts back a Drill Target a crash left mid-drill (#856);
	// nil when no container kind is wired.
	restoreTarget func(ctx context.Context, rec engine.DrillTargetRecovery) error
	// journalDir is the persistent directory for Drill Target recovery
	// records ("" refuses drills into a Drill Target); journalEarlier are
	// directories earlier records may be in.
	journalDir     string
	journalEarlier []string

	// targetsMu guards heldTargets: the Drill Targets running drills hold,
	// by name, with the number of holds.
	targetsMu   sync.Mutex
	heldTargets map[string]int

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
		usage:     dirUsage,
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
	s.restoreInterruptedTargets(ctx)
	if n, err := s.db.CleanupStaleRestoreDrillRuns(ctx); err != nil {
		log.Printf("drill: marking interrupted Restore Drills: %v", err)
	} else if n > 0 {
		log.Printf("drill: marked %d interrupted Restore Drill(s) cancelled", n)
	}
	s.reapLeftoverContainers(ctx)
	if n := s.reapStaging(s.stagingOverride()); n > 0 {
		log.Printf("drill: removed %d leftover Restore Drill staging director(ies)", n)
	}
	s.prune(ctx)
}

// RunEnder is a Kind that holds something for the length of a drill run,
// such as a Docker client, and releases it when the run ends.
type RunEnder interface {
	EndRun()
}

// endRun lets every kind release what it held for the run.
func (s *Service) endRun() {
	for _, k := range s.kinds {
		if e, ok := k.(RunEnder); ok {
			e.EndRun()
		}
	}
}

// SetContainerReaper installs the removal of throwaway drill containers left
// by a crash (engine.ContainerHandler.ReapDrillContainers). Call it during
// start-up, before Startup.
func (s *Service) SetContainerReaper(fn func(ctx context.Context) (int, error)) {
	s.reapContainers = fn
}

// containerReapTimeout bounds one reaper pass.
const containerReapTimeout = 2 * time.Minute

func (s *Service) reapLeftoverContainers(ctx context.Context) {
	if s.reapContainers == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, containerReapTimeout)
	defer cancel()
	n, err := s.reapContainers(ctx)
	if n > 0 {
		log.Printf("drill: removed %d leftover Restore Drill container(s)", n)
	}
	if err != nil {
		log.Printf("drill: removing leftover Restore Drill containers: %v", err)
	}
}

// Maintain is the periodic maintenance pass: it removes throwaway drill
// containers and staging a crash left behind. It does nothing while a drill
// runs, so it never removes that drill's container. It reports whether it
// ran.
func (s *Service) Maintain(ctx context.Context) bool {
	select {
	case s.sem <- struct{}{}:
	default:
		return false
	}
	defer func() { <-s.sem }()
	s.reapLeftoverContainers(ctx)
	s.reapStaging(s.stagingOverride())
	return true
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
	candidates := CandidatesFromRunLog(runLog, rp)
	images, targets := s.drillImages(ctx, rp.JobID)
	var designated map[string]db.DrillTarget
	var jobContainers engine.BackedUpContainers
	if len(targets) > 0 {
		designated, jobContainers = s.drillTargetFacts(ctx)
	}
	for i, c := range candidates {
		if c.Type != "container" {
			continue
		}
		candidates[i].DrillImage = images[c.Name]
		if name := targets[c.Name]; name != "" {
			candidates[i].DrillTarget = name
			candidates[i].target = designated[name]
			candidates[i].jobContainers = jobContainers
		}
	}
	return candidates, nil
}

// SettingDrillTarget is the Job item setting that names the Drill Target a
// container's Database Dump is replayed into (#856).
const SettingDrillTarget = "drill_target"

// drillTargetFacts returns the designated Drill Targets by container name
// and the name of every container any Job backs up. A read failure leaves
// both empty, so a drill into a target is refused rather than run unchecked.
func (s *Service) drillTargetFacts(ctx context.Context) (map[string]db.DrillTarget, engine.BackedUpContainers) {
	targets, err := s.db.ListDrillTargets(ctx)
	if err != nil {
		log.Printf("drill: reading the drill targets: %v", err)
		return nil, nil
	}
	items, err := s.db.ListJobItems(ctx)
	if err != nil {
		log.Printf("drill: reading the Job items: %v", err)
		return nil, nil
	}
	byName := make(map[string]db.DrillTarget, len(targets))
	for _, t := range targets {
		byName[t.ContainerName] = t
	}
	return byName, engine.BackedUpContainersFromItems(items)
}

// SettingDrillImage is the Job item setting that names a container's custom
// drill image (#855).
const SettingDrillImage = "drill_image"

// drillImages returns the custom drill images and Drill Targets (#856) the
// Job's container items name, by item name. A setting that is not a valid
// image reference or container name is ignored: Job validation refuses one,
// so it can only come from an older row.
func (s *Service) drillImages(ctx context.Context, jobID int64) (images, targets map[string]string) {
	items, err := s.db.GetJobItemsContext(ctx, jobID)
	if err != nil {
		log.Printf("drill: reading the items of job %d: %v", jobID, err)
		return nil, nil
	}
	images, targets = map[string]string{}, map[string]string{}
	for _, it := range items {
		if it.ItemType != "container" {
			continue
		}
		settings, err := it.ParsedSettings()
		if err != nil {
			continue
		}
		if ref, _ := settings[SettingDrillImage].(string); ref != "" && engine.ValidateDrillImageRef(ref) == nil {
			images[it.ItemName] = ref
		}
		if name, _ := settings[SettingDrillTarget].(string); name != "" {
			targets[it.ItemName] = name
		}
	}
	return images, targets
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
	s.queued.Add(1)
	select {
	case s.sem <- struct{}{}:
		s.queued.Add(-1)
	case <-ctx.Done():
		s.queued.Add(-1)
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
	if s.db != nil && !Enabled(s.db) {
		return nil, ErrDisabled
	}
	if req.RestorePoint.JobID != req.JobID {
		return nil, ErrWrongJob
	}
	candidates, err := s.Candidates(ctx, req.RestorePoint)
	if err != nil {
		return nil, err
	}
	if err := s.checkDestination(ctx, req.RestorePoint); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, ErrNoDatabaseDumps
	}
	return candidates, nil
}

// checkDestination refuses a Restore Point on a Destination without Restore
// Drills. A Job or Destination that cannot be read is reported by the drill.
func (s *Service) checkDestination(ctx context.Context, rp db.RestorePoint) error {
	job, err := s.db.GetJobContext(ctx, rp.JobID)
	if err != nil {
		return nil //nolint:nilerr // the drill itself reports it
	}
	dest, err := s.db.GetStorageDestinationContext(ctx, db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return nil //nolint:nilerr // the drill itself reports it
	}
	return dest.Check(destsupport.RestoreDrills)
}

// LatestRestorePoint returns the Restore Point that a drill of a Job tests: the
// newest one on a Destination with Restore Drills. skipped names the Destination
// that was passed over for it, when the newest point of all is on another. When
// no Destination of the Job has Restore Drills, it returns the newest point, and
// the drill refuses it with the reason.
func LatestRestorePoint(ctx context.Context, database *db.DB, job db.Job) (rp db.RestorePoint, skipped string, err error) {
	newest, err := database.GetLastRestorePoint(job.ID)
	if err != nil {
		return db.RestorePoint{}, "", err
	}
	drillable := func(rp db.RestorePoint) (name string, ok bool) {
		dest, err := database.GetStorageDestinationContext(ctx, db.EffectiveStorageDestID(rp, job))
		return dest.Name, err != nil || dest.Supports(destsupport.RestoreDrills) // the drill reports the error
	}
	name, ok := drillable(newest)
	if ok {
		return newest, "", nil
	}
	points, err := database.ListRestorePointsContext(ctx, job.ID)
	if err != nil {
		return db.RestorePoint{}, "", err
	}
	for _, point := range points {
		if _, ok := drillable(point); ok {
			return point, name, nil
		}
	}
	return newest, "", nil
}

// begin admits the drill with the Runner and records it. The caller holds the
// semaphore. The switch is read again here: a drill that waited for the slot
// must not start after drills were turned off (#855).
func (s *Service) begin(ctx context.Context, req Request) (db.RestoreDrillRun, context.Context, func(), error) {
	if s.db != nil && !Enabled(s.db) {
		return db.RestoreDrillRun{}, nil, nil, ErrDisabled
	}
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
	if err != nil && s.restorePointGone(ctx, rpID) {
		run.RestorePointID = nil
		id, err = s.db.CreateRestoreDrillRun(ctx, run)
	}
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
		// The drill stays admitted with the Runner until its reporting is
		// done: a shutdown drains the Runner before it closes the database
		// and the notifier, and manual drills are joined nowhere else.
		defer done()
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
		<-s.sem
		s.prune(finishCtx)
		s.report(finishCtx, run, status, summary, counts, observers)
	}()
	// Kinds release what they held for the run (the Docker client) before
	// the slot is freed above, so the next run never shares it.
	defer s.endRun()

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
			if res.Status == db.DrillItemSkippedImageMissing {
				// Not a failed backup, and never an Anomaly: a warning the
				// operator can act on (#794).
				s.host.LogActivity("warn", "restore", fmt.Sprintf("Restore Drill skipped %s: %s", c.Name, res.ErrorSummary), map[string]any{
					"drill_run_id": run.ID, "job_id": run.JobID, "item_name": c.Name, "db_engine": res.DBEngine, "image_ref": res.ImageRef,
				})
			}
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

// Reasons an item is stopped while it extracts.
var (
	errLowSpace     = errors.New("the staging filesystem ran low on free space")
	errSpaceUnknown = errors.New("the staging filesystem's free space could not be read")
	errOverBudget   = errors.New("the restore wrote more than the backup's file list accounts for")
	errStagingMoved = errors.New("the drill staging directory was changed by another process")
)

// budgetSlack is the staging an item may use beyond its planned size:
// directories, sidecars the restore materialises, and rounding.
func budgetSlack(need int64) int64 { return max(64<<20, need/10) }

// kindRows records one outcome for each kind.
type kindRows struct {
	start time.Time
	now   func() time.Time
	item  string
	kinds []Kind
}

func (r kindRows) all(status, reason string) []db.RestoreDrillItem {
	out := make([]db.RestoreDrillItem, 0, len(r.kinds))
	for _, k := range r.kinds {
		out = append(out, db.RestoreDrillItem{ItemName: r.item, DBEngine: k.Engine(), Status: status,
			ErrorSummary: reason, DurationMS: elapsedMS(r.now().Sub(r.start))})
	}
	return out
}

// drillItem drills one Backup Item: it reads what the backup recorded,
// restores only the files the applicable kinds need into fresh staging, runs
// each of those kinds and removes the staging, whatever happens.
func (s *Service) drillItem(ctx context.Context, override string, rp db.RestorePoint, c Candidate) []db.RestoreDrillItem {
	start := s.now()
	// Before the list is read, outcomes are recorded against the kind of the
	// recorded Database Dump.
	recorded := kindRows{start: start, now: s.now, item: c.Name}
	var dumpKind Kind
	for _, k := range s.kinds {
		if k.Engine() == c.DumpKind {
			dumpKind = k
			recorded.kinds = []Kind{k}
		}
	}
	unavailable := db.RestoreDrillItem{ItemName: c.Name, DBEngine: c.DumpKind, Status: db.DrillItemSkipped,
		ErrorSummary: fmt.Sprintf("Restore Drills for %s Database Dumps are not available in this version", c.DumpKind)}
	early := func(status, reason string) []db.RestoreDrillItem {
		if dumpKind == nil {
			row := unavailable
			row.Status, row.ErrorSummary = status, reason
			return []db.RestoreDrillItem{row}
		}
		return recorded.all(status, reason)
	}
	if ctx.Err() != nil {
		return early(db.DrillItemCancelled, "Not tested: the Restore Drill stopped first")
	}
	if c.Type != "container" && c.Type != "folder" {
		return early(db.DrillItemSkipped, fmt.Sprintf("%s Backup Items cannot be drilled", c.Type))
	}

	// The file list is read and the item extracted under one hold of the
	// Destination's lock, so nothing can remove the point in between.
	heldCtx, release, err := s.host.HoldDestinationForDrill(ctx, rp)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return early(db.DrillItemCancelled, "Cancelled while waiting for Destination maintenance to finish")
		case s.restorePointGone(ctx, rp.ID):
			return early(db.DrillItemSkipped, "The Restore Point was removed while the drill ran")
		}
		return early(db.DrillItemFailed, "Could not hold the Destination for the drill: "+sanitize(err.Error()))
	}
	var releaseOnce sync.Once
	releaseDest := func() { releaseOnce.Do(release) }
	defer releaseDest()

	if s.restorePointGone(ctx, rp.ID) {
		return early(db.DrillItemSkipped, "The Restore Point was removed while the drill ran")
	}

	listing, err := s.host.ListForDrill(heldCtx, rp, c.Name, c.Type)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return early(db.DrillItemCancelled, "Cancelled while reading the backup's file list")
		case s.restorePointGone(ctx, rp.ID):
			return early(db.DrillItemSkipped, "The Restore Point was removed while the drill ran")
		case errors.Is(err, ErrNoListing):
			return early(db.DrillItemSkipped, ErrNoListing.Error())
		}
		return early(db.DrillItemFailed, "Could not read the backup's file list: "+sanitize(err.Error()))
	}

	// Which kinds run is decided from what the backup recorded.
	var plans []planned
	for _, k := range s.kinds {
		if p, ok := k.Plan(c, listing); ok {
			plans = append(plans, planned{k, p})
		}
	}
	var extra []db.RestoreDrillItem
	if dumpKind == nil {
		// The recorded dump has no kind here: the item cannot be proven
		// restorable, whatever else is drilled on it.
		extra = append(extra, unavailable)
	}
	if len(plans) == 0 {
		if dumpKind != nil {
			return recorded.all(db.DrillItemFailed, fmt.Sprintf("The backup recorded a %s Database Dump, but its file list holds nothing to drill", c.DumpKind))
		}
		return extra
	}
	applicable := kindRows{start: start, now: s.now, item: c.Name}
	for _, p := range plans {
		applicable.kinds = append(applicable.kinds, p.kind)
	}
	every := func(status, reason string) []db.RestoreDrillItem {
		return append(applicable.all(status, reason), extra...)
	}

	paths, selectedBytes := selection(listing, plans)
	need := selectedBytes
	if len(paths) > 0 {
		need += listing.DownloadBytesFor(paths)
		need += listing.ChainMergeBytesFor(paths, selectedBytes)
	}
	wantDump := false
	for _, p := range plans {
		need += max(p.plan.StageBytes, 0)
		wantDump = wantDump || (p.plan.Dump && listing.Dump != nil)
	}
	if wantDump {
		need += max(listing.Dump.Bytes, 0)
	}
	if need > s.limits.MaxItemBytes {
		return every(db.DrillItemSkipped, fmt.Sprintf("Restoring the databases of this item needs %s; Restore Drills stage at most %s",
			humanBytes(need), humanBytes(s.limits.MaxItemBytes)))
	}

	staging, err := s.createStaging(override)
	if err != nil {
		return every(db.DrillItemSkipped, "No drill staging: "+sanitize(err.Error()))
	}
	defer staging.Cleanup()
	stage := staging.Path
	if s.ramBacked(stage) {
		return every(db.DrillItemSkipped, "Drill staging would be in RAM; set a staging directory on a disk or cache pool")
	}
	data, scratch := filepath.Join(stage, "data"), filepath.Join(stage, "scratch")
	dumpDir, serverDir := filepath.Join(stage, "dump"), filepath.Join(stage, "server")
	for _, d := range []string{data, scratch, dumpDir, serverDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return every(db.DrillItemSkipped, "No drill staging: "+sanitize(err.Error(), stage))
		}
	}
	free, err := s.freeSpace(stage)
	if err != nil {
		return every(db.DrillItemSkipped, "Could not read the free space of the drill staging, so nothing was restored")
	}
	if free < uint64(need)+s.limits.ReserveBytes { // #nosec G115 -- need is non-negative
		return every(db.DrillItemSkipped, fmt.Sprintf("Not enough free space to restore %s and keep %s free",
			humanBytes(need), humanBytes(int64(s.limits.ReserveBytes)))) // #nosec G115 -- a reserve fits in int64
	}

	itemCtx, cancel := context.WithCancelCause(heldCtx)
	defer cancel(nil)
	// The guard watches the staging for the whole item: extraction and any
	// throwaway server the kinds run (#794), whose data lives there too.
	stopGuard := s.guard(itemCtx, cancel, staging, need+budgetSlack(need))
	defer stopGuard()
	stopped := func(err error) ([]db.RestoreDrillItem, bool) {
		cause := context.Cause(itemCtx)
		if err == nil && cause == nil {
			return nil, false
		}
		switch {
		case errors.Is(cause, errLowSpace), errors.Is(cause, errSpaceUnknown), errors.Is(cause, errOverBudget):
			return every(db.DrillItemSkipped, "Stopped: "+cause.Error()), true
		case errors.Is(cause, errStagingMoved):
			return every(db.DrillItemFailed, "Stopped: "+errStagingMoved.Error()+"; nothing it restored was tested"), true
		case ctx.Err() != nil:
			return every(db.DrillItemCancelled, "Cancelled while restoring the item into drill staging"), true
		case s.restorePointGone(ctx, rp.ID):
			return every(db.DrillItemSkipped, "The Restore Point was removed while the drill ran"), true
		case errors.Is(err, engine.ErrRestoreNeedsApproval):
			return every(db.DrillItemSkipped, "This backup was imported or replicated and grants host access, so it can only be restored with approval in the Restore page"), true
		}
		if err == nil {
			err = cause
		}
		return every(db.DrillItemFailed, "Restoring the item failed: "+sanitize(err.Error(), stage)), true
	}
	if len(paths) > 0 {
		if rows, stop := stopped(s.host.ExtractForDrill(itemCtx, rp, c.Name, c.Type, paths, data, scratch)); stop {
			return rows
		}
	}
	var dumpPath string
	if wantDump {
		dumpPath, err = s.host.ExtractDumpForDrill(itemCtx, rp, c.Name, dumpDir)
		if rows, stop := stopped(err); stop {
			return rows
		}
	}
	if len(paths) > 0 || wantDump {
		if s.restorePointGone(ctx, rp.ID) {
			return every(db.DrillItemSkipped, "The Restore Point was removed while the drill ran")
		}
		if err := staging.Intact(); err != nil {
			return every(db.DrillItemFailed, "Stopped: "+errStagingMoved.Error()+"; nothing it restored was tested")
		}
	}
	// Kinds run after the Destination is released: one that starts a
	// container (#794) must never do so while holding it.
	releaseDest()

	ws := Workspace{Dir: data, Item: c, RestorePoint: rp, DumpPath: dumpPath, Dump: listing.Dump, ServerDir: serverDir,
		holdTarget: s.HoldDrillTarget, targetJournal: s}
	var out []db.RestoreDrillItem
	for _, p := range plans {
		res := p.kind.Drill(itemCtx, ws, p.plan)
		if res.Status == "" {
			res = Result{Status: db.DrillItemFailed, Error: fmt.Sprintf("The %s drill reported no result", p.kind.Engine())}
		}
		res = guardOverride(context.Cause(itemCtx), res)
		out = append(out, db.RestoreDrillItem{
			ItemName: c.Name, DBEngine: p.kind.Engine(), Status: res.Status, ImageRef: res.ImageRef,
			UsedTagFallback: res.UsedTagFallback, CustomImage: res.CustomImage, DesignatedContainer: res.DesignatedContainer, TargetChanged: res.TargetChanged, TargetCleanupFailed: res.TargetCleanupFailed, OOMKilled: res.OOMKilled,
			ProbeDetail: sanitize(res.ProbeDetail, stage), ErrorSummary: sanitize(res.Error, stage),
			DurationMS: elapsedMS(s.now().Sub(start)),
		})
	}
	return append(out, extra...)
}

// guardOverride replaces what a kind made of its cancelled ctx with the guard
// stop that cancelled it. A Drill Target that was not put back stays failed,
// its warning first: the stop never hides it (#856).
func guardOverride(cause error, res Result) Result {
	var out Result
	switch {
	case errors.Is(cause, errLowSpace), errors.Is(cause, errSpaceUnknown), errors.Is(cause, errOverBudget):
		out = Result{Status: db.DrillItemSkipped, Error: "Stopped: " + cause.Error(), UsedTagFallback: res.UsedTagFallback}
	case errors.Is(cause, errStagingMoved):
		out = Result{Status: db.DrillItemFailed, Error: "Stopped: " + errStagingMoved.Error() + "; the result was not trusted"}
	default:
		return res
	}
	out.ImageRef, out.CustomImage = res.ImageRef, res.CustomImage
	out.DesignatedContainer, out.TargetChanged, out.TargetCleanupFailed = res.DesignatedContainer, res.TargetChanged, res.TargetCleanupFailed
	if res.TargetCleanupFailed {
		out.Status = db.DrillItemFailed
		out.Error = res.Error + ". " + out.Error
	}
	return out
}

// planned is one applicable kind and its plan for an item.
type planned struct {
	kind Kind
	plan Plan
}

// SetRAMCheck replaces the check that refuses drill staging on a RAM-backed
// filesystem. Tests that run where the system temp directory is in RAM (an
// Unraid host) use it to stage there anyway.
func (s *Service) SetRAMCheck(ramBacked func(path string) bool) { s.ramBacked = ramBacked }

// selection is the union of the plans' paths, in listing order, and the
// uncompressed size the listing records for them.
func selection(l Listing, plans []planned) ([]string, int64) {
	want := map[string]bool{}
	for _, p := range plans {
		for _, path := range p.plan.Paths {
			want[path] = true
		}
	}
	var paths []string
	var bytes int64
	for _, f := range l.Files {
		if want[f.Path] {
			paths = append(paths, f.Path)
			bytes += max(f.Size, 0)
			delete(want, f.Path)
		}
	}
	// A planned path the listing does not hold has no size to count, but is
	// still asked for, so the kind reports it missing.
	for path := range want {
		paths = append(paths, path)
	}
	return paths, bytes
}

// guard stops an item, every DiskPoll while it extracts, when the staging
// filesystem drops below the reserve or its free space cannot be read, when
// the item's staging outgrows budget, or when the staging stops being the
// directory Vault created. The returned stop is safe to call more than once.
func (s *Service) guard(ctx context.Context, cancel context.CancelCauseFunc, staging tempdir.DrillDir, budget int64) func() {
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
			}
			free, err := s.freeSpace(staging.Path)
			switch {
			case err != nil:
				cancel(errSpaceUnknown)
				return
			case free < s.limits.ReserveBytes:
				cancel(errLowSpace)
				return
			}
			if used, err := s.usage(staging.Path); err != nil || used > budget {
				cancel(errOverBudget)
				return
			}
			if staging.Intact() != nil {
				cancel(errStagingMoved)
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-finished
	}
}

// dirUsage sums the sizes of the regular files under dir, without following
// links. An entry removed while the walk runs, such as a SQLite rollback
// journal or a throwaway server's temp file, uses no space and is skipped:
// failing the walk would stop a healthy drill as over budget (#901). The
// staging itself going missing is still an error.
func dirUsage(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, usageVisitor(dir, &total))
	return total, err
}

// usageVisitor adds each regular file's size under root to total. It is
// separate from dirUsage so a test can hand it the vanished-entry errors
// directly, without racing a writer.
func usageVisitor(root string, total *int64) fs.WalkDirFunc {
	return func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			*total += info.Size()
		}
		return nil
	}
}

func (s *Service) restorePointGone(ctx context.Context, id int64) bool {
	if id <= 0 {
		return false
	}
	_, err := s.db.GetRestorePointContext(context.WithoutCancel(ctx), id)
	return errors.Is(err, db.ErrNotFound)
}
