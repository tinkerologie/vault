package anomaly

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// reading builds one run's reading of the same duration Anomaly.
func reading(runID int64, sev Severity, observed, expected, z float64, summary string) Anomaly {
	a := makeTestAnomaly(1, runID, "duration_seconds")
	a.Severity = sev
	a.Observed = observed
	a.Expected = &expected
	a.Deviation = &z
	a.Summary = summary
	a.Details = buildDetails(detailFields{z, observed / expected, 10, RuleMADZ, SensBalanced, sev})
	return a
}

func rowDetails(t *testing.T, row db.Anomaly) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(row.Details), &d); err != nil {
		t.Fatalf("details %q: %v", row.Details, err)
	}
	return d
}

// TestLifecycleRefreshKeepsOneRunsNumbers: refreshing an open Anomaly leaves
// summary, expected, observed and details describing the latest run, while
// the sticky severity keeps the reading that set it as peak_* (#921).
func TestLifecycleRefreshKeepsOneRunsNumbers(t *testing.T) {
	d := openTestDB(t)
	clk := NewFakeClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	hub := &recordingBroadcaster{}
	ev := newEvaluatorWithBroadcaster(d, hub, &Registry{}, clk)
	_, runID := seedJobAndRun(t, d)

	// First run: Critical at z 7.42 (11% longer than usual).
	first := reading(runID, SeverityCritical, 222, 200, 7.42, `"j" backup duration increased by 11%.`)
	ev.persist(first)

	// Latest run: only Warning at z 4.42 (33% longer than usual).
	clk.Advance(time.Hour)
	latest := reading(runID, SeverityWarning, 265, 199, 4.42, `"j" backup duration increased by 33%.`)
	ev.persist(latest)

	row, err := d.GetOpenAnomalyByFingerprint(first.Fingerprint)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if row.Severity != "critical" {
		t.Errorf("severity = %q, want critical (never goes down)", row.Severity)
	}
	if row.Summary != latest.Summary {
		t.Errorf("summary = %q, want the latest run's %q", row.Summary, latest.Summary)
	}
	if row.Observed != 265 || row.Expected == nil || *row.Expected != 199 {
		t.Errorf("observed/expected = %v/%v, want 265/199", row.Observed, row.Expected)
	}
	if row.Deviation == nil || *row.Deviation != 4.42 {
		t.Errorf("deviation = %v, want 4.42", row.Deviation)
	}
	det := rowDetails(t, row)
	if det["z_score"] != 4.42 {
		t.Errorf("details z_score = %v, want the latest run's 4.42", det["z_score"])
	}
	if det["peak_z"] != 7.42 || det["peak_rule"] != RuleMADZ || det["peak_k"] != 3.5 {
		t.Errorf("peak = %v/%v/%v, want 7.42/mad_z/3.5", det["peak_z"], det["peak_rule"], det["peak_k"])
	}

	// A third, still lower run keeps the original peak, not the second run's.
	clk.Advance(time.Hour)
	ev.persist(reading(runID, SeverityWarning, 240, 200, 3.9, "third"))
	row, _ = d.GetOpenAnomalyByFingerprint(first.Fingerprint)
	if det := rowDetails(t, row); det["peak_z"] != 7.42 || det["z_score"] != 3.9 {
		t.Errorf("third run: peak_z %v z_score %v, want 7.42 / 3.9", det["peak_z"], det["z_score"])
	}

	// A run that is Critical on its own carries no peak: it explains itself.
	clk.Advance(time.Hour)
	ev.persist(reading(runID, SeverityCritical, 300, 200, 8.1, "fourth"))
	row, _ = d.GetOpenAnomalyByFingerprint(first.Fingerprint)
	if det := rowDetails(t, row); det["peak_z"] != nil || det["z_score"] != 8.1 {
		t.Errorf("fourth run: peak_z %v z_score %v, want none / 8.1", det["peak_z"], det["z_score"])
	}
}

// TestLifecycleRefreshLegacyPeak: an open row raised before rule/k were
// recorded still keeps its z-score as the peak; non-JSON details add none.
func TestLifecycleRefreshLegacyPeak(t *testing.T) {
	d := openTestDB(t)
	clk := NewFakeClock(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
	ev := newEvaluatorWithBroadcaster(d, &recordingBroadcaster{}, &Registry{}, clk)
	_, runID := seedJobAndRun(t, d)

	legacy := reading(runID, SeverityCritical, 222, 200, 7.42, "legacy")
	legacy.Details = `{"z_score":7.42,"growth_factor":1.11,"window_size":10}`
	ev.persist(legacy)
	clk.Advance(time.Hour)
	ev.persist(reading(runID, SeverityWarning, 265, 199, 4.42, "latest"))

	row, _ := d.GetOpenAnomalyByFingerprint(legacy.Fingerprint)
	det := rowDetails(t, row)
	if det["peak_z"] != 7.42 {
		t.Errorf("peak_z = %v, want 7.42", det["peak_z"])
	}
	if _, ok := det["peak_rule"]; ok {
		t.Errorf("peak_rule = %v, want absent for a legacy row", det["peak_rule"])
	}

	// Non-JSON details on both sides are stored as the latest run's text.
	other := makeTestAnomaly(1, runID, "free_text")
	other.Severity = SeverityCritical
	ev.persist(other)
	clk.Advance(time.Hour)
	other.Severity = SeverityWarning
	other.Details = "latest text"
	ev.persist(other)
	row, _ = d.GetOpenAnomalyByFingerprint(other.Fingerprint)
	if row.Details != "latest text" {
		t.Errorf("details = %q, want latest text", row.Details)
	}
}

// TestWithPeak_NoReadingToKeep: details with no z-score, rule or k (another
// detector's) are stored as the latest run's, unchanged.
func TestWithPeak_NoReadingToKeep(t *testing.T) {
	if got := withPeak(`{"streak":4}`, `{"streak":3}`); got != `{"streak":4}` {
		t.Errorf("withPeak = %q, want the latest details unchanged", got)
	}
}
