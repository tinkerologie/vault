package anomaly

import "fmt"

// Rule thresholds for duration anomaly detection.
const (
	// durationGrowthMultiplier is Rule B's trigger: observed > 5× median is
	// flagged as anomalously long.
	durationGrowthMultiplier = 5.0
)

// DurationDriftDetector flags anomalies when a job run's duration deviates
// significantly from the historical baseline. It applies two rules:
//
//   - Rule A (MAD z-score, high side only): fires when |ModifiedZScore| exceeds
//     k (warning) or 2k (critical). Disabled when mad == 0 to avoid spurious
//     ±Inf z-scores; in that case only Rule B applies.
//   - Rule B (median multiplier, growth): fires when observed > 5 × median.
//
// A run that performed no work (ItemsDone == 0) carries no meaningful
// duration signal and is skipped. The evaluator runs this detector only on
// Anomaly Sample Runs, so it never sees a cancelled run (#979); a
// stall-watchdog cancel is reported by the run's "stalled" notification.
//
// There is intentionally no shrinkage rule: short runs are not suspicious.
// The high side fires ONLY on a real rule (A or B); the user-acknowledged
// floor is a pure suppressor, never a trigger.
type DurationDriftDetector struct{}

// NewDurationDriftDetector constructs a DurationDriftDetector. No DB handle is
// needed; all data is consumed from the EvalContext.
func NewDurationDriftDetector() *DurationDriftDetector { return &DurationDriftDetector{} }

func (d *DurationDriftDetector) Name() string    { return "duration_drift" }
func (d *DurationDriftDetector) Kind() Kind      { return KindPerRun }
func (d *DurationDriftDetector) measuresSample() {}

// Evaluate scores the run's duration against the stored baseline using the
// rules described above. Returns ErrNoSignal when:
//   - The baseline is absent or has fewer than 10 samples (cold start).
//   - The baseline median is 0.
//   - DurationSeconds is nil (run not yet completed).
//   - ItemsDone == 0 (no work was performed — not a meaningful duration signal).
//   - The user marked this level expected (floor suppression).
func (d *DurationDriftDetector) Evaluate(ec EvalContext) ([]Anomaly, error) {
	// Nil guard: EvalContext fields must be populated before dereferencing.
	if ec.Job == nil || ec.JobRun == nil {
		return nil, ErrNoSignal
	}

	// Cold-start guard.
	if ec.Baseline == nil || ec.Baseline.SampleCount < 10 {
		return nil, ErrNoSignal
	}

	median := ec.Baseline.DurationMedian
	mad := ec.Baseline.DurationMAD
	sampleCount := ec.Baseline.SampleCount

	// No signal possible without a positive median.
	if median == 0 {
		return nil, ErrNoSignal
	}

	// DurationSeconds is nil for in-progress or never-completed runs.
	if ec.JobRun.DurationSeconds == nil {
		return nil, ErrNoSignal
	}

	// ItemsDone == 0 means the run performed no actual work. A zero-work run
	// has an artificially short (or irrelevant) duration and carries no useful
	// signal. We use ItemsDone (completed items) rather than ItemsTotal because
	// total counts planned items, not processed ones.
	if ec.JobRun.ItemsDone == 0 {
		return nil, ErrNoSignal
	}

	jobID := ec.Job.ID
	observed := float64(*ec.JobRun.DurationSeconds)
	runID := ec.JobRun.ID
	sens := ec.Sensitivity()
	k := sens.K()

	const metric = "duration_seconds"
	fp := Fingerprint("duration_drift", ScopeJob, jobID, metric)
	growthFactor := observed / median

	// --- Rules A + B: high-side anomaly detection ---
	// The high side fires ONLY on a real rule. The floor is a pure suppressor
	// applied after a rule fires, never a trigger.
	severity, zA, rule := evaluateHighSide(observed, median, mad, k, durationGrowthMultiplier)
	if severity == "" {
		return nil, nil
	}

	// Floor suppression: if the user previously marked this level "expected"
	// (raising the floor), suppress re-firing while observed stays within
	// floor + k*mad.
	if floor := ec.ExpectedFloor(fp); floor > 0 && observed <= floor+k*mad {
		return nil, ErrNoSignal
	}

	// Use zA as the deviation; if mad==0 fall back to growthFactor.
	var dev float64
	if mad != 0 {
		dev = zA
	} else {
		dev = growthFactor
	}

	details := buildDetails(detailFields{zA, growthFactor, sampleCount, rule, sens, severity})

	return []Anomaly{
		{
			Fingerprint: fp,
			Detector:    "duration_drift",
			Severity:    severity,
			ScopeKind:   ScopeJob,
			ScopeID:     jobID,
			Metric:      metric,
			Observed:    observed,
			Expected:    &median,
			Deviation:   &dev,
			JobRunID:    &runID,
			Summary: fmt.Sprintf(
				"%q backup duration %s.",
				ec.Job.Name, humanizePercentChange(growthFactor),
			),
			Details: details,
		},
	}, nil
}
