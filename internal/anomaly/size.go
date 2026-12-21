package anomaly

import (
	"encoding/json"
	"fmt"
	"log"
)

// Rule thresholds.
const (
	// sizeGrowthMultiplier is Rule B's trigger: observed > 5× median is flagged
	// as anomalous growth.
	sizeGrowthMultiplier = 5.0
	// sizeShrinkFraction is Rule C's trigger: observed < 0.5× median is flagged
	// critical as a potential data-loss signal.
	sizeShrinkFraction = 0.5
)

// SizeDriftDetector flags anomalies when a job run's backup size deviates
// significantly from the historical baseline.  It applies three rules:
//
//   - Rule A (MAD z-score): fires when |ModifiedZScore| exceeds k (warning) or
//     2k (critical).  Disabled when mad == 0 to avoid spurious ±Inf z-scores;
//     in that case only Rule B / C apply.
//   - Rule B (median multiplier, growth): fires when observed > 5 × median.
//   - Rule C (asymmetric shrinkage): fires critical when observed < 0.5 × median.
//
// The detector returns at most one Anomaly per evaluation.  If Rule C fires
// (shrinkage) it is always returned; otherwise the highest-severity result
// from Rules A and B is returned.  The high side fires ONLY on a real rule
// (A or B); the user-acknowledged floor is a pure suppressor, never a trigger.
type SizeDriftDetector struct{}

// NewSizeDriftDetector constructs a SizeDriftDetector.  No DB handle is needed;
// all data is consumed from the EvalContext.
func NewSizeDriftDetector() *SizeDriftDetector { return &SizeDriftDetector{} }

func (d *SizeDriftDetector) Name() string    { return "size_drift" }
func (d *SizeDriftDetector) Kind() Kind      { return KindPerRun }
func (d *SizeDriftDetector) measuresSample() {}

// Evaluate scores the run's size against the stored baseline using the three
// rules described above. Returns ErrNoSignal when the baseline is absent,
// has fewer than 10 samples, the median is 0, or the user marked the level
// expected.
func (d *SizeDriftDetector) Evaluate(ec EvalContext) ([]Anomaly, error) {
	// Nil guard: EvalContext fields must be populated before dereferencing.
	if ec.Job == nil || ec.JobRun == nil {
		return nil, ErrNoSignal
	}

	// Cold-start guard.
	if ec.Baseline == nil || ec.Baseline.SampleCount < 10 {
		return nil, ErrNoSignal
	}

	median := ec.Baseline.BytesMedian
	mad := ec.Baseline.BytesMAD
	sampleCount := ec.Baseline.SampleCount

	// No signal possible without a positive median.
	if median == 0 {
		return nil, ErrNoSignal
	}

	jobID := ec.Job.ID
	observed := float64(ec.JobRun.SizeBytes)
	runID := ec.JobRun.ID

	sens := ec.Sensitivity()
	k := sens.K()

	// Pre-compute fingerprint and growth factor for all rules.
	fp := Fingerprint("size_drift", ScopeJob, jobID, "total_bytes")
	growthFactor := observed / median

	// --- Rule C: asymmetric shrinkage (always takes priority) ---
	if observed < sizeShrinkFraction*median {
		fpLow := Fingerprint("size_drift", ScopeJob, jobID, "total_bytes_low")
		// Only compute z when mad!=0; otherwise ModifiedZScore returns ±Inf
		// which would corrupt the Details JSON. Fall back to growthFactor.
		var z, dev float64
		if mad != 0 {
			z = ModifiedZScore(observed, median, mad)
			dev = z
		} else {
			dev = growthFactor
		}
		details := buildDetails(detailFields{z, growthFactor, sampleCount, RuleShrink, sens, SeverityCritical})
		return []Anomaly{
			{
				Fingerprint: fpLow,
				Detector:    "size_drift",
				Severity:    SeverityCritical,
				ScopeKind:   ScopeJob,
				ScopeID:     jobID,
				Metric:      "total_bytes_low",
				Observed:    observed,
				Expected:    &median,
				Deviation:   &dev,
				JobRunID:    &runID,
				Summary: fmt.Sprintf("%q backup size %s — this can signal missing or corrupted data.",
					ec.Job.Name, humanizePercentChange(growthFactor)),
				Details: details,
			},
		}, nil
	}

	// --- Rules A + B: high-side anomaly detection ---
	// The high side fires ONLY on a real rule. The floor is a pure suppressor
	// applied after a rule fires, never a trigger.
	severity, zA, rule := evaluateHighSide(observed, median, mad, k, sizeGrowthMultiplier)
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
			Detector:    "size_drift",
			Severity:    severity,
			ScopeKind:   ScopeJob,
			ScopeID:     jobID,
			Metric:      "total_bytes",
			Observed:    observed,
			Expected:    &median,
			Deviation:   &dev,
			JobRunID:    &runID,
			Summary:     sizeDriftSummary(ec.Job.Name, growthFactor),
			Details:     details,
		},
	}, nil
}

// sizeDriftSummary phrases the high-side size anomaly using the direction the
// numbers actually show. The percent phrase comes from humanizePercentChange,
// which derives "increased"/"decreased" from the factor itself, so the
// sentence can never disagree with its own figures (the original QA bug: a
// high-side rule firing marginally BELOW the median once rendered as "grew").
func sizeDriftSummary(jobName string, growthFactor float64) string {
	return fmt.Sprintf("%q backup size %s.", jobName, humanizePercentChange(growthFactor))
}

// detailFields are the standard detail fields of a size or duration Anomaly.
// Rule names the rule that set the severity and Sensitivity the level whose k
// it was judged against, so the UI can say why without hard-coding k (#921).
type detailFields struct {
	ZScore       float64
	GrowthFactor float64
	WindowSize   int
	Rule         string
	Sensitivity  Sensitivity
	// RuleSeverity is the severity Rule gave this run. The stored row may
	// keep a higher one an earlier run set, and z_score is rounded, so the
	// UI reads this rather than re-deriving it from z_score (#924).
	RuleSeverity Severity
}

// buildDetails marshals the standard detail fields to a JSON string. z_score is
// 0 when mad == 0 (rule A was disabled). Callers must never pass a non-finite
// z (Inf/NaN) — json.Marshal cannot encode those; if it ever errors we log a
// WARN and fall back to "{}" so Details is always valid non-empty JSON.
// Floats are rounded to 2 decimals so notifications and the UI show
// human-friendly values (issue #134).
func buildDetails(f detailFields) string {
	type detailsPayload struct {
		ZScore       float64 `json:"z_score"`
		GrowthFactor float64 `json:"growth_factor"`
		WindowSize   int     `json:"window_size"`
		Rule         string  `json:"rule"`
		K            float64 `json:"k"`
		Sensitivity  string  `json:"sensitivity"`
		RuleSeverity string  `json:"rule_severity"`
	}
	b, err := json.Marshal(detailsPayload{
		ZScore:       roundTo(f.ZScore, 2),
		GrowthFactor: roundTo(f.GrowthFactor, 2),
		WindowSize:   f.WindowSize,
		Rule:         f.Rule,
		K:            f.Sensitivity.K(),
		Sensitivity:  string(f.Sensitivity),
		RuleSeverity: string(f.RuleSeverity),
	})
	if err != nil {
		log.Printf("WARN anomaly: buildDetails marshal: %v", err)
		return "{}"
	}
	return string(b)
}
