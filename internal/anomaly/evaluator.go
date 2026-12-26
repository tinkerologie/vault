package anomaly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/ws"
)

const queueCap = 64

// minBaselineSamples is the minimum number of completed runs needed before
// we compute (or refresh) a baseline. Fewer samples produce unreliable stats.
const minBaselineSamples = 3

// recentRunsWindow is how many of a job's most recent runs buildContext loads
// for the EvalContext (newest first).
const recentRunsWindow = 10

// broadcaster is the subset of *ws.Hub used by the Evaluator. Defined as an
// interface so tests can inject a recording stub without spinning up a real hub.
type broadcaster interface {
	Broadcast(msg []byte)
}

// Evaluator is the async worker that runs per-run anomaly detectors after
// each backup run completes. It operates on a bounded channel to decouple
// the caller (runner) from the (potentially slow) detection work.
//
// Concurrency contract:
//   - A single goroutine is spawned by Start(); all db/detector calls happen
//     inside that goroutine so no additional locking is required for those.
//   - EnqueueRun may be called from any goroutine concurrently; it only
//     touches the buffered ch channel which is safe by design.
//   - Start is guarded by startOnce so the single-worker invariant holds even
//     if Start is called more than once.
//   - Drain closes the done channel exactly once via drainOnce.
type Evaluator struct {
	db       *db.DB
	hub      broadcaster
	reg      *Registry
	clock    Clock
	notifier AnomalyNotifier

	ch   chan int64
	done chan struct{}
	wg   sync.WaitGroup

	startOnce sync.Once
	drainOnce sync.Once
}

// NewEvaluator constructs an Evaluator backed by a real *ws.Hub.
// Call Start() to begin processing.
func NewEvaluator(d *db.DB, h *ws.Hub, r *Registry, c Clock) *Evaluator {
	return &Evaluator{
		db:    d,
		hub:   h,
		reg:   r,
		clock: c,
		ch:    make(chan int64, queueCap),
		done:  make(chan struct{}),
	}
}

// EnqueueRun enqueues runID for anomaly evaluation. It is non-blocking: if
// the channel is already full, the OLDEST pending id is dropped (with a WARN
// log) and the new id is placed at the tail.
func (e *Evaluator) EnqueueRun(runID int64) {
	select {
	case e.ch <- runID:
		// Fast path: channel has room.
	default:
		// Channel full — drain the oldest pending id to make room.
		select {
		case dropped := <-e.ch:
			log.Printf("WARN anomaly: queue full, dropped run %d", dropped)
		default:
			// A concurrent goroutine already drained; proceed.
		}
		// Non-blocking re-attempt: if another concurrent EnqueueRun filled the
		// slot we just opened, drop the new id rather than blocking.
		select {
		case e.ch <- runID:
		default:
			log.Printf("WARN anomaly: queue full, dropped run %d", runID)
		}
	}
}

// Start spawns the single worker goroutine. It is guarded by startOnce, so a
// second call is a no-op and the single-worker invariant is preserved.
func (e *Evaluator) Start() {
	e.startOnce.Do(func() {
		e.wg.Go(func() {
			for {
				select {
				case <-e.done:
					return
				case runID := <-e.ch:
					e.evaluateRun(runID)
				}
			}
		})
	})
}

// Drain signals the worker to stop and waits for it to exit, or until ctx is
// cancelled.
//
// drainOnce closes the done channel exactly once, so concurrent or repeated
// calls are safe. Each call spawns a short-lived waiter goroutine that blocks
// on wg.Wait(); once the worker has already exited (wg zero) this returns
// promptly. On ctx timeout, Drain returns ctx.Err() and the waiter goroutine
// is orphaned until the in-flight evaluateRun finishes and the worker exits;
// the caller cannot observe that later completion.
func (e *Evaluator) Drain(ctx context.Context) error {
	e.drainOnce.Do(func() { close(e.done) })

	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// On timeout the wg.Wait() goroutine is orphaned until the in-flight
		// evaluateRun finishes; the caller cannot observe that completion.
		return ctx.Err()
	}
}

// evaluateRun is the main per-run pipeline: build context, resolve
// anomalies whose evidence measured nothing, run detectors, resolve stale
// soft anomalies on a clean pass, then refresh baseline.
// All errors are logged; none propagate to the caller.
func (e *Evaluator) evaluateRun(runID int64) {
	ec, err := e.buildContext(runID)
	if err != nil {
		log.Printf("ERROR anomaly: buildContext(run %d): %v", runID, err)
		return
	}

	// An anomaly whose evidence is a run that measured nothing, such as a
	// cancelled one, was never real: resolve it, whatever its severity,
	// before this run is scored, so a real finding on the same fingerprint
	// opens a fresh row instead of inheriting its severity (#979).
	perRun := e.reg.PerRun()
	var measuring []string
	for _, det := range perRun {
		if _, measures := det.(sampleDetector); measures {
			measuring = append(measuring, det.Name())
		}
	}
	e.resolveNonSampleAnomalies(ec, measuring)

	var raised int
	var evaluated []string
	for _, det := range perRun {
		if _, measures := det.(sampleDetector); measures && !ec.sample {
			continue
		}
		out, ok := e.runDetector(det, ec)
		raised += len(out)
		if ok {
			evaluated = append(evaluated, det.Name())
		}
	}

	// Auto-resolve stale info/warning anomalies only when this pass was clean
	// (no detector raised a new anomaly). A run that fires detectors is not
	// clean, so we preserve the newly-raised rows. Only the detectors that
	// scored this run without error, panic or ErrNoSignal vouch for it, and a
	// failed or cancelled run vouches for nothing (#942).
	if raised == 0 && !isFailedRun(*ec.JobRun) && ec.JobRun.Status != "cancelled" {
		e.resolveSoftAnomalies(ec, evaluated)
	}

	e.refreshBaseline(ec)
}

// runDetector calls a single detector, recovering from panics so that one
// broken detector cannot prevent the others from running.
// Returns the anomalies Evaluate() raised and ok=true when the detector
// scored the run; nil and ok=false on ErrNoSignal, error or panic.
func (e *Evaluator) runDetector(det Detector, ec EvalContext) (raised []Anomaly, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ERROR anomaly: detector %q panicked: %v\n%s",
				det.Name(), r, debug.Stack())
			raised, ok = nil, false
		}
	}()

	anomalies, err := det.Evaluate(ec)
	if errors.Is(err, ErrNoSignal) {
		return nil, false
	}
	if err != nil {
		log.Printf("WARN anomaly: detector %q: %v", det.Name(), err)
		return nil, false
	}
	for _, a := range anomalies {
		e.persist(a)
	}
	return anomalies, true
}

// broadcastAnomaly broadcasts a single-anomaly event to the WebSocket hub, in
// the JSON shape of GET /anomalies (#1028).
func (e *Evaluator) broadcastAnomaly(eventType string, a Anomaly) {
	e.broadcastData(eventType, ToDB(a))
}

// ScopeDeletedEvent is the WebSocket message to send after deleting a Job, a
// Destination or a replication source. The delete resolved its open Anomalies
// in the database (#989), so clients that show them must refetch. scope names
// the deleted record's id field, such as "job_id".
func ScopeDeletedEvent(scope string, id int64) map[string]any {
	return map[string]any{
		"type": "anomaly.bulk_resolved",
		"data": map[string]any{scope: id},
	}
}

// broadcastData marshals an arbitrary event payload as {"type": eventType,
// "data": data} and sends it to the WebSocket hub. Used for both single-anomaly
// events and summary events (e.g. bulk acknowledge/resolve) so the latter don't
// have to ship a mostly-empty Anomaly struct.
//
// The real *ws.Hub.Broadcast sends on a buffered channel (cap 256); it only
// blocks when 256 messages are already queued, an extremely rare scenario.
// In tests, the stub broadcaster is always non-blocking.
func (e *Evaluator) broadcastData(eventType string, data any) {
	if e.hub == nil {
		return
	}

	payload := map[string]any{
		"type": eventType,
		"data": data,
	}
	msg, err := json.Marshal(payload)
	if err != nil {
		log.Printf("WARN anomaly: broadcast marshal %q: %v", eventType, err)
		return
	}

	e.hub.Broadcast(msg)
}

// globalSensitivity returns the configured global anomaly sensitivity,
// falling back to the docsmeta default when the setting read fails.
func (e *Evaluator) globalSensitivity() string {
	def := docsmeta.DefaultFor("anomaly_sensitivity_default")
	v, err := e.db.GetSetting("anomaly_sensitivity_default", def)
	if err != nil {
		return def
	}
	return v
}

// buildContext loads all data needed for evaluation and assembles an EvalContext.
func (e *Evaluator) buildContext(runID int64) (EvalContext, error) {
	run, err := e.db.GetJobRun(runID)
	if err != nil {
		return EvalContext{}, fmt.Errorf("get job run %d: %w", runID, err)
	}

	job, err := e.db.GetJob(run.JobID)
	if err != nil {
		return EvalContext{}, fmt.Errorf("get job %d: %w", run.JobID, err)
	}

	// Destination: tolerate not-found (job may have had its dest deleted).
	dest, err := e.db.GetStorageDestination(job.StorageDestID)
	var destPtr *db.StorageDestination
	if err == nil {
		destPtr = &dest
	} else if !errors.Is(err, db.ErrNotFound) {
		return EvalContext{}, fmt.Errorf("get storage destination %d: %w", job.StorageDestID, err)
	}

	// Most recent runs for this job, newest first.
	recentRuns, err := e.db.GetJobRuns(run.JobID, recentRunsWindow)
	if err != nil {
		return EvalContext{}, fmt.Errorf("get job runs for job %d: %w", run.JobID, err)
	}

	// Anomaly Sample Runs: the run is scored, and the baseline refreshed,
	// only when it measured the whole Job (#979).
	sample, err := e.db.IsAnomalySampleRun(runID)
	if err != nil {
		return EvalContext{}, fmt.Errorf("check anomaly sample run %d: %w", runID, err)
	}
	sampleRuns, err := e.db.ListAnomalySampleRuns(run.JobID, recentRunsWindow)
	if err != nil {
		return EvalContext{}, fmt.Errorf("list anomaly sample runs for job %d: %w", run.JobID, err)
	}

	// The run is scored against a baseline of the sample runs that started
	// before it, computed here rather than read back, so a baseline stored by
	// an older Vault from cancelled or failed runs never scores a run, and a
	// later run that already finished is not part of its history (#979).
	prior, err := e.db.ListAnomalySampleRunsBefore(runID, recentRunsWindow)
	if err != nil {
		return EvalContext{}, fmt.Errorf("list anomaly sample runs before run %d: %w", runID, err)
	}
	var baselinePtr *db.JobBaseline
	if len(prior) >= minBaselineSamples {
		b := sampleBaseline(job.ID, prior)
		baselinePtr = &b
	}

	// Global sensitivity setting (default sourced from docsmeta).
	sensitivity := e.globalSensitivity()

	return EvalContext{
		JobRun:            &run,
		Job:               &job,
		Destination:       destPtr,
		RecentRuns:        recentRuns,
		Baseline:          baselinePtr,
		CapacitySamples:   nil, // per-run detectors don't need capacity samples
		GlobalSensitivity: sensitivity,
		Clock:             e.clock,
		floorLookup:       e.floorLookupFunc(),
		sample:            sample,
		sampleRuns:        sampleRuns,
	}, nil
}

// floorLookupFunc returns the closure used to populate EvalContext.floorLookup.
// Shared by buildContext (per-run) and EvaluateTrendDetectors (trend) so both
// paths resolve the user-acknowledged "expected" floor identically.
func (e *Evaluator) floorLookupFunc() func(string) float64 {
	return func(fp string) float64 {
		f, _ := e.db.ExpectedFloor(fp)
		return f
	}
}

// refreshBaseline recomputes and upserts the job baseline from the Job's
// newest Anomaly Sample Runs (#979). It runs only after a sample run, so a
// cancelled, failed or restore run leaves the baseline untouched. With fewer
// than minBaselineSamples sample runs it drops any stored baseline, such as
// one an older Vault built from cancelled or failed runs.
//
// Fields used from db.JobRun:
//   - SizeBytes       — bytes transferred (total archive size for this run)
//   - DurationSeconds — wall-clock seconds
//   - Status          — FailureRate counts, over the finished runs in
//     RecentRuns that were not cancelled, those with Status=="failed" OR
//     ItemsFailed>0, matching the reliability detector. (The runner never
//     writes "success"; successful runs are "completed" — issue #181.)
func (e *Evaluator) refreshBaseline(ec EvalContext) {
	if ec.Job == nil || !ec.sample {
		return
	}
	if len(ec.sampleRuns) < minBaselineSamples {
		if err := e.db.DeleteJobBaseline(ec.Job.ID); err != nil {
			log.Printf("WARN anomaly: delete baseline for job %d: %v", ec.Job.ID, err)
		}
		return
	}

	finished, failCount := 0, 0
	for _, r := range ec.RecentRuns {
		if r.DurationSeconds == nil || r.Status == "cancelled" {
			continue
		}
		finished++
		if isFailedRun(r) {
			failCount++
		}
	}
	failureRate := 0.0
	if finished > 0 {
		failureRate = float64(failCount) / float64(finished)
	}

	baseline := sampleBaseline(ec.Job.ID, ec.sampleRuns)
	baseline.FailureRate = failureRate
	baseline.UpdatedAt = e.clock.Now()

	if err := e.db.UpsertJobBaseline(baseline); err != nil {
		log.Printf("WARN anomaly: upsert baseline for job %d: %v", ec.Job.ID, err)
		return
	}
	e.broadcastData("baseline.updated", map[string]any{
		"job_id":   ec.Job.ID,
		"baseline": baseline,
	})
}

// sampleBaseline summarises the size and duration of jobID's sample runs.
func sampleBaseline(jobID int64, runs []db.JobRun) db.JobBaseline {
	bytesVals := make([]float64, len(runs))
	durVals := make([]float64, len(runs))
	for i, r := range runs {
		bytesVals[i] = float64(r.SizeBytes)
		if r.DurationSeconds != nil {
			durVals[i] = float64(*r.DurationSeconds)
		}
	}
	return db.JobBaseline{
		JobID:          jobID,
		SampleCount:    len(runs),
		BytesMedian:    Median(bytesVals),
		BytesMAD:       MAD(bytesVals),
		DurationMedian: Median(durVals),
		DurationMAD:    MAD(durVals),
	}
}

// isFailedRun reports whether a run should be counted as failed: explicit
// "failed" status or any failed items. Shared by the baseline refresher and
// the reliability streak detector so the two predicates cannot drift (the
// runner never writes "success"; successful runs are "completed" — #181).
func isFailedRun(r db.JobRun) bool {
	return r.Status == "failed" || r.ItemsFailed > 0
}

// Ensure *ws.Hub satisfies the broadcaster interface at compile time.
var _ broadcaster = (*ws.Hub)(nil)
