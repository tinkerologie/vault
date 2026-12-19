package anomaly

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// trendStubDetector is a KindTrend detector returning fixed results.
type trendStubDetector struct {
	name string
	err  error
}

func (s *trendStubDetector) Name() string                              { return s.name }
func (s *trendStubDetector) Kind() Kind                                { return KindTrend }
func (s *trendStubDetector) Evaluate(_ EvalContext) ([]Anomaly, error) { return nil, s.err }

var trend943Now = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

func newTrend943(t *testing.T, dets ...Detector) (*db.DB, *Evaluator, *recordingBroadcaster) {
	t.Helper()
	d := openTestDB(t)
	hub := &recordingBroadcaster{}
	reg := &Registry{}
	reg.Register(NewCapacityTrajectoryDetector(d))
	for _, det := range dets {
		reg.Register(det)
	}
	return d, newEvaluatorWithBroadcaster(d, hub, reg, NewFakeClock(trend943Now)), hub
}

func createDest943(t *testing.T, d *db.DB, name string) int64 {
	t.Helper()
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "local", Config: `{"path":"/tmp/x"}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	return id
}

// seedSamples943 inserts 20 daily samples ending now. free(i) and total(i)
// give each sample's bytes, oldest first.
func seedSamples943(t *testing.T, d *db.DB, destID int64, free, total func(i int) int64) {
	t.Helper()
	t0 := trend943Now.AddDate(0, 0, -20)
	for i := range 20 {
		if err := d.InsertCapacitySample(db.CapacitySample{
			DestID:     destID,
			SampledAt:  t0.Add(time.Duration(i) * 24 * time.Hour),
			TotalBytes: total(i),
			FreeBytes:  free(i),
		}); err != nil {
			t.Fatalf("InsertCapacitySample: %v", err)
		}
	}
}

const tib = int64(1 << 40)

func constTotal(int) int64 { return tib }

// healthyFree is flat at half the disk: no ETA, no low-space signal.
func healthyFree(int) int64 { return tib / 2 }

// seedDestAnomaly opens an Anomaly on destID as an earlier trend pass would.
func seedDestAnomaly(t *testing.T, d *db.DB, detector string, destID int64, metric string, sev Severity) string {
	t.Helper()
	earlier := trend943Now.Add(-time.Hour)
	a := Anomaly{
		Fingerprint: Fingerprint(detector, ScopeDestination, destID, metric),
		Detector:    detector,
		Severity:    sev,
		ScopeKind:   ScopeDestination,
		ScopeID:     destID,
		Metric:      metric,
		Observed:    1,
		Summary:     "s",
		Details:     "{}",
		State:       StateOpen,
		FirstSeenAt: earlier,
		LastSeenAt:  earlier,
	}
	if _, err := d.InsertOpenAnomaly(ToDB(a)); err != nil {
		t.Fatalf("InsertOpenAnomaly: %v", err)
	}
	return a.Fingerprint
}

// openID returns the id of the open row for fp, failing if none.
func openID(t *testing.T, d *db.DB, fp string) int64 {
	t.Helper()
	row, err := d.GetOpenAnomalyByFingerprint(fp)
	if err != nil {
		t.Fatalf("GetOpenAnomalyByFingerprint(%s): %v", fp, err)
	}
	return row.ID
}

// bulkResolvedPayloads decodes the data of every anomaly.bulk_resolved event.
func bulkResolvedPayloads(t *testing.T, hub *recordingBroadcaster) []map[string]float64 {
	t.Helper()
	var out []map[string]float64
	for _, m := range hub.messages() {
		var ev struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(m, &ev); err != nil {
			t.Fatalf("unmarshal broadcast: %v", err)
		}
		if ev.Type != "anomaly.bulk_resolved" {
			continue
		}
		var data map[string]float64
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal bulk_resolved data: %v", err)
		}
		out = append(out, data)
	}
	return out
}

// TestEvaluateTrend943_CleanPassResolvesSoftAnomalies: a warning on
// Destination D resolves after a pass that scores D and raises nothing; a
// warning on Destination E, which the pass could not score, stays open (#943).
func TestEvaluateTrend943_CleanPassResolvesSoftAnomalies(t *testing.T) {
	for _, metric := range []string{"free_bytes_low", "free_bytes_eta_days"} {
		t.Run(metric, func(t *testing.T) {
			d, ev, hub := newTrend943(t)
			destD := createDest943(t, d, "dest-d")
			destE := createDest943(t, d, "dest-e") // no samples → ErrNoSignal
			seedSamples943(t, d, destD, healthyFree, constTotal)
			fpD := seedDestAnomaly(t, d, "capacity_trajectory", destD, metric, SeverityWarning)
			fpE := seedDestAnomaly(t, d, "capacity_trajectory", destE, metric, SeverityWarning)
			idD := openID(t, d, fpD)
			logBuf := captureLog(t)

			ev.EvaluateTrendDetectors()

			row, err := d.GetAnomaly(idD)
			if err != nil {
				t.Fatalf("GetAnomaly: %v", err)
			}
			if row.State != string(StateResolved) {
				t.Errorf("D %s state = %q, want resolved", metric, row.State)
			}
			if row.ResolvedAt == nil || !row.ResolvedAt.Equal(trend943Now) {
				t.Errorf("D %s resolved_at = %v, want %v", metric, row.ResolvedAt, trend943Now)
			}
			if !isOpen(t, d, fpE) {
				t.Errorf("E %s was resolved by a pass that could not score E", metric)
			}
			got := bulkResolvedPayloads(t, hub)
			if len(got) != 1 {
				t.Fatalf("anomaly.bulk_resolved events = %d, want 1", len(got))
			}
			if got[0]["destination_id"] != float64(destD) || got[0]["count"] != 1 {
				t.Errorf("bulk_resolved data = %v, want destination_id=%d count=1", got[0], destD)
			}
			if strings.Contains(logBuf.String(), "WARN") {
				t.Errorf("skipped destination logged a warning:\n%s", logBuf.String())
			}
		})
	}
}

// TestEvaluateTrend943_CriticalResolvesAfterRecovery: free space is a measured
// fact, so a critical low-space alert resolves once a pass that scored the
// Destination no longer raises it.
func TestEvaluateTrend943_CriticalResolvesAfterRecovery(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-d")
	seedSamples943(t, d, dest, healthyFree, constTotal)
	fp := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_low", SeverityCritical)

	ev.EvaluateTrendDetectors()

	if isOpen(t, d, fp) {
		t.Error("critical free_bytes_low still open after free space recovered")
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 1 || got[0]["count"] != 1 {
		t.Errorf("bulk_resolved events = %v, want one with count=1", got)
	}
}

// TestEvaluateTrend943_SkippedPassKeepsCritical: a pass that could not score
// the Destination (resize leaves fewer than 14 samples) keeps a critical open.
func TestEvaluateTrend943_SkippedPassKeepsCritical(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-d")
	seedSamples943(t, d, dest, healthyFree, func(i int) int64 {
		if i >= 15 {
			return 2 * tib
		}
		return tib
	})
	fp := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_low", SeverityCritical)

	ev.EvaluateTrendDetectors()

	if !isOpen(t, d, fp) {
		t.Error("critical free_bytes_low resolved by a pass that skipped the Destination")
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 0 {
		t.Errorf("anomaly.bulk_resolved events = %v, want none", got)
	}
}

// TestEvaluateTrend943_SkippedPassAfterResizeResolvesNothing: a disk resize
// leaves fewer than 14 samples in the window, so the detector skips the pass
// and the warning stays open.
func TestEvaluateTrend943_SkippedPassAfterResizeResolvesNothing(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-d")
	seedSamples943(t, d, dest, healthyFree, func(i int) int64 {
		if i >= 15 {
			return 2 * tib
		}
		return tib
	})
	fp := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_eta_days", SeverityWarning)
	logBuf := captureLog(t)

	ev.EvaluateTrendDetectors()

	if !isOpen(t, d, fp) {
		t.Error("warning resolved by a pass that skipped the destination after a resize")
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 0 {
		t.Errorf("anomaly.bulk_resolved events = %v, want none", got)
	}
	if strings.Contains(logBuf.String(), "WARN") {
		t.Errorf("ErrNoSignal logged as a warning:\n%s", logBuf.String())
	}
}

// TestEvaluateTrend943_FailedDetectorResolvesNothing: a detector that errors
// or panics vouches for nothing, while the capacity detector that scored the
// same pass still resolves its own warning.
func TestEvaluateTrend943_FailedDetectorResolvesNothing(t *testing.T) {
	for name, det := range map[string]Detector{
		"error": &trendStubDetector{name: "broken_trend", err: errors.New("boom")},
		"panic": &trendPanicDetector{name: "broken_trend"},
	} {
		t.Run(name, func(t *testing.T) {
			d, ev, hub := newTrend943(t, det)
			dest := createDest943(t, d, "dest-d")
			seedSamples943(t, d, dest, healthyFree, constTotal)
			broken := seedDestAnomaly(t, d, "broken_trend", dest, "m", SeverityWarning)
			capacity := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_eta_days", SeverityWarning)
			logBuf := captureLog(t)

			ev.EvaluateTrendDetectors()

			if !isOpen(t, d, broken) {
				t.Errorf("warning from a detector that hit %s was resolved", name)
			}
			if isOpen(t, d, capacity) {
				t.Error("capacity warning still open after the capacity detector scored the pass")
			}
			got := bulkResolvedPayloads(t, hub)
			if len(got) != 1 || got[0]["count"] != 1 {
				t.Errorf("bulk_resolved events = %v, want one with count=1", got)
			}
			if name == "panic" && !strings.Contains(logBuf.String(), "goroutine") {
				t.Errorf("panic log has no stack trace:\n%s", logBuf.String())
			}
		})
	}
}

// TestEvaluateTrend943_RaisedFingerprintStaysOpen: the pass raises a
// free_bytes_low critical (under 5% free, flat), so that fingerprint is not
// resolved, while the earlier free_bytes_eta_days warning it no longer
// raises resolves.
func TestEvaluateTrend943_RaisedFingerprintStaysOpen(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-d")
	seedSamples943(t, d, dest, func(int) int64 { return tib / 100 }, constTotal)
	eta := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_eta_days", SeverityWarning)

	ev.EvaluateTrendDetectors()

	if isOpen(t, d, eta) {
		t.Error("free_bytes_eta_days warning still open though this pass did not raise it")
	}
	low := Fingerprint("capacity_trajectory", ScopeDestination, dest, "free_bytes_low")
	if !isOpen(t, d, low) {
		t.Error("free_bytes_low raised by this pass is not open")
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 1 || got[0]["count"] != 1 {
		t.Errorf("bulk_resolved events = %v, want one with count=1", got)
	}
}

// TestEvaluateTrend943_RefreshedWarningStaysOpen: a warning the pass raises
// again is refreshed, not resolved.
func TestEvaluateTrend943_RefreshedWarningStaysOpen(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-d")
	// Drains 40 GB/day to 400 GB free: ETA ≈ 10 days, a warning under
	// Balanced (warn under 14 days, critical under 7).
	seedSamples943(t, d, dest, func(i int) int64 { return int64(1160e9) - int64(i)*int64(40e9) }, constTotal)
	eta := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_eta_days", SeverityWarning)

	ev.EvaluateTrendDetectors()

	row, err := d.GetOpenAnomalyByFingerprint(eta)
	if err != nil {
		t.Fatalf("raised free_bytes_eta_days warning was resolved: %v", err)
	}
	if row.Severity != string(SeverityWarning) {
		t.Fatalf("severity = %q, want warning (test data drifted)", row.Severity)
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 0 {
		t.Errorf("anomaly.bulk_resolved events = %v, want none", got)
	}
}

// TestEvaluateTrend943_StaleHistoryDoesNotResolve: when the capacity probes
// stop recording, the 90-day window can still hold enough flat samples to fit
// a line. A pass over that stale history is no measured recovery, so the
// Destination's open free_bytes_eta_days Anomaly stays open (#943).
func TestEvaluateTrend943_StaleHistoryDoesNotResolve(t *testing.T) {
	d, ev, hub := newTrend943(t)
	dest := createDest943(t, d, "dest-stale")
	// 20 flat daily samples ending ten days ago.
	t0 := trend943Now.AddDate(0, 0, -30)
	for i := range 20 {
		if err := d.InsertCapacitySample(db.CapacitySample{
			DestID:     dest,
			SampledAt:  t0.Add(time.Duration(i) * 24 * time.Hour),
			TotalBytes: tib,
			FreeBytes:  tib / 2,
		}); err != nil {
			t.Fatalf("InsertCapacitySample: %v", err)
		}
	}
	fp := seedDestAnomaly(t, d, "capacity_trajectory", dest, "free_bytes_eta_days", SeverityWarning)
	id := openID(t, d, fp)

	ev.EvaluateTrendDetectors()

	row, err := d.GetAnomaly(id)
	if err != nil {
		t.Fatalf("GetAnomaly: %v", err)
	}
	if row.State != string(StateOpen) {
		t.Errorf("state = %q, want open: stale history must not resolve", row.State)
	}
	if got := bulkResolvedPayloads(t, hub); len(got) != 0 {
		t.Errorf("bulk_resolved events = %v, want none", got)
	}
}
