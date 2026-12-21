package anomaly

import (
	"encoding/json"
	"fmt"

	"github.com/tinkerologie/vault/internal/db"
)

// db_dump_size_drop thresholds (#790).
const (
	// dbDumpWarmupSamples is the standard warm-up: the rolling-median rule
	// needs this many prior samples for the item, matching size_drift.
	dbDumpWarmupSamples = 10
	// dbDumpShrinkFraction: a dump below this fraction of the rolling median
	// is a likely empty or truncated dump.
	dbDumpShrinkFraction = 0.5
	// The cold-start collapse guard fires without any warm-up when the
	// previous dump was at least dbDumpCollapseFrom bytes and this one is
	// below dbDumpCollapseTo — a dump that went from real data to nothing.
	dbDumpCollapseFrom = 64 << 10
	dbDumpCollapseTo   = 1 << 10
)

const dbDumpSizeDropName = "db_dump_size_drop"

// DBDumpSizeDropDetector raises a critical anomaly when a Job Item's total
// uncompressed Database Dump bytes shrink suddenly:
//
//   - Rolling median: after dbDumpWarmupSamples prior samples, observed <
//     0.5 × the median of the last dbDumpWarmupSamples samples.
//   - Cold-start collapse: previous sample >= 64 KiB and observed < 1 KiB,
//     with no warm-up.
//
// Each (job_id, item_name) is judged against its own history and has its own
// fingerprint. Samples come from db_dump_samples, which the runner fills only
// for dumps it captured — a failed dump is a Partial Backup instead. Only
// samples of Anomaly Sample Runs form the history (#979).
type DBDumpSizeDropDetector struct {
	d *db.DB
}

// NewDBDumpSizeDropDetector constructs the detector over the sample history.
func NewDBDumpSizeDropDetector(d *db.DB) *DBDumpSizeDropDetector {
	return &DBDumpSizeDropDetector{d: d}
}

func (x *DBDumpSizeDropDetector) Name() string    { return dbDumpSizeDropName }
func (x *DBDumpSizeDropDetector) Kind() Kind      { return KindPerRun }
func (x *DBDumpSizeDropDetector) measuresSample() {}

// Evaluate checks every Database Dump sample recorded by the run. It returns
// ErrNoSignal when the run recorded no sample with an earlier one to compare.
func (x *DBDumpSizeDropDetector) Evaluate(ec EvalContext) ([]Anomaly, error) {
	if ec.Job == nil || ec.JobRun == nil || x.d == nil {
		return nil, ErrNoSignal
	}
	samples, err := x.d.ListDBDumpSamplesForRun(ec.JobRun.ID)
	if err != nil {
		return nil, err
	}
	var out []Anomaly
	scored := false
	for _, s := range samples {
		prior, err := x.d.ListDBDumpSampleHistory(ec.Job.ID, s.ItemName, ec.JobRun.ID, dbDumpWarmupSamples)
		if err != nil {
			return out, err
		}
		scored = scored || len(prior) > 0
		if a := dbDumpSizeDrop(ec, s, prior); a != nil {
			out = append(out, *a)
		}
	}
	if !scored {
		// No sample had an earlier one to compare with (#942).
		return nil, ErrNoSignal
	}
	return out, nil
}

// dbDumpSizeDrop applies both rules to one sample; prior is newest first.
func dbDumpSizeDrop(ec EvalContext, s db.DBDumpSample, prior []db.DBDumpSample) *Anomaly {
	if len(prior) == 0 {
		return nil
	}
	observed := float64(s.UncompressedBytes)

	var rule string
	var expected float64
	if len(prior) >= dbDumpWarmupSamples {
		vals := make([]float64, len(prior))
		for i, p := range prior {
			vals[i] = float64(p.UncompressedBytes)
		}
		if median := Median(vals); median > 0 && observed < dbDumpShrinkFraction*median {
			rule, expected = "rolling_median", median
		}
	}
	if rule == "" && prior[0].UncompressedBytes >= dbDumpCollapseFrom && s.UncompressedBytes < dbDumpCollapseTo {
		rule, expected = "cold_start_collapse", float64(prior[0].UncompressedBytes)
	}
	if rule == "" {
		return nil
	}

	factor := observed / expected
	runID := ec.JobRun.ID
	return &Anomaly{
		Fingerprint: Fingerprint(dbDumpSizeDropName, ScopeJob, ec.Job.ID, "db_dump_bytes:"+s.ItemName),
		Detector:    dbDumpSizeDropName,
		Severity:    SeverityCritical,
		ScopeKind:   ScopeJob,
		ScopeID:     ec.Job.ID,
		Metric:      "db_dump_bytes",
		Observed:    observed,
		Expected:    &expected,
		Deviation:   &factor,
		JobRunID:    &runID,
		Summary: fmt.Sprintf("%q Database Dump for %s %s — the dump may be empty or truncated.",
			ec.Job.Name, s.ItemName, humanizePercentChange(factor)),
		Details: dbDumpDetails(s.ItemName, rule, factor, len(prior)),
	}
}

func dbDumpDetails(item, rule string, factor float64, window int) string {
	// Scalar fields with a finite factor (expected is always > 0): Marshal
	// cannot fail.
	b, _ := json.Marshal(struct {
		ItemName     string  `json:"item_name"`
		Rule         string  `json:"rule"`
		GrowthFactor float64 `json:"growth_factor"`
		WindowSize   int     `json:"window_size"`
	}{item, rule, roundTo(factor, 2), window})
	return string(b)
}
