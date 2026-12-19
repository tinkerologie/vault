package anomaly

import (
	"encoding/json"
	"math"
	"testing"
)

// decodeDetails parses an Anomaly's Details JSON for assertions.
func decodeDetails(t *testing.T, a Anomaly) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(a.Details), &d); err != nil {
		t.Fatalf("Details not valid JSON: %v (%q)", err, a.Details)
	}
	return d
}

func assertReason(t *testing.T, a Anomaly, wantRule string, wantSens Sensitivity) {
	t.Helper()
	d := decodeDetails(t, a)
	if d["rule"] != wantRule {
		t.Errorf("rule = %v, want %q", d["rule"], wantRule)
	}
	if d["sensitivity"] != string(wantSens) {
		t.Errorf("sensitivity = %v, want %q", d["sensitivity"], wantSens)
	}
	if d["k"] != wantSens.K() {
		t.Errorf("k = %v, want %v", d["k"], wantSens.K())
	}
	if d["rule_severity"] != string(a.Severity) {
		t.Errorf("rule_severity = %v, want the detector's %q", d["rule_severity"], a.Severity)
	}
}

// TestDetails_RecordSeverityAtRoundedBoundary: z_score is rounded to two
// places, so a reading just past a threshold can be stored on it. The
// severity the rule gave is stored too, so the UI never infers it from the
// rounded z_score (#924).
func TestDetails_RecordSeverityAtRoundedBoundary(t *testing.T) {
	k := SensBalanced.K()
	// Sizes are whole bytes: with this MAD, z = (observed - median) / 1000.
	const median, mad = 1_000_000.0, 0.6745 * 1000
	for _, tc := range []struct {
		z     float64
		wantZ float64
	}{
		{k + 0.001, k},       // 3.501: a Warning stored as z 3.5
		{2*k - 0.001, 2 * k}, // 6.999: a Warning stored as z 7
	} {
		out, _ := NewSizeDriftDetector().Evaluate(buildSizeEC(median+math.Round(tc.z*1000), median, mad, 10, string(SensBalanced)))
		if len(out) != 1 || out[0].Severity != SeverityWarning {
			t.Fatalf("z=%v: got %+v", tc.z, out)
		}
		d := decodeDetails(t, out[0])
		if d["z_score"] != tc.wantZ || d["rule_severity"] != string(SeverityWarning) {
			t.Errorf("z=%v: z_score %v rule_severity %v, want %v / warning", tc.z, d["z_score"], d["rule_severity"], tc.wantZ)
		}
	}
}

// TestDetails_RecordRuleKAndSensitivity: size and duration Anomalies record
// the rule that set the severity, k and the sensitivity at every level (#921).
func TestDetails_RecordRuleKAndSensitivity(t *testing.T) {
	for _, sens := range []Sensitivity{SensStrict, SensBalanced, SensPermissive} {
		t.Run(string(sens), func(t *testing.T) {
			k := sens.K()
			// mad = 0.6745 makes z = observed - median.
			const median, mad = 100.0, 0.6745

			// Size, Rule A: z = 2k+1 → Critical by mad_z.
			out, _ := NewSizeDriftDetector().Evaluate(buildSizeEC(median+2*k+1, median, mad, 10, string(sens)))
			if len(out) != 1 || out[0].Severity != SeverityCritical {
				t.Fatalf("size mad_z: got %+v", out)
			}
			assertReason(t, out[0], RuleMADZ, sens)

			// Size, Rule B only (mad == 0): 6× median → Warning by growth_multiplier.
			out, _ = NewSizeDriftDetector().Evaluate(buildSizeEC(600, median, 0, 10, string(sens)))
			if len(out) != 1 || out[0].Severity != SeverityWarning {
				t.Fatalf("size growth: got %+v", out)
			}
			assertReason(t, out[0], RuleGrowthMultiplier, sens)

			// Size, Rule C: shrink below half → Critical by shrink.
			out, _ = NewSizeDriftDetector().Evaluate(buildSizeEC(40, median, 5, 10, string(sens)))
			if len(out) != 1 || out[0].Severity != SeverityCritical {
				t.Fatalf("size shrink: got %+v", out)
			}
			assertReason(t, out[0], RuleShrink, sens)

			// Duration, Rule A: z = k+0.5 → Warning by mad_z.
			out, _ = NewDurationDriftDetector().Evaluate(buildDurationEC(int(median+k+1), median, mad, 10, string(sens), "", 1))
			if len(out) != 1 || out[0].Severity != SeverityWarning {
				t.Fatalf("duration mad_z: got %+v", out)
			}
			assertReason(t, out[0], RuleMADZ, sens)

			// Duration, Rule B only.
			out, _ = NewDurationDriftDetector().Evaluate(buildDurationEC(600, median, 0, 10, string(sens), "", 1))
			if len(out) != 1 || out[0].Severity != SeverityWarning {
				t.Fatalf("duration growth: got %+v", out)
			}
			assertReason(t, out[0], RuleGrowthMultiplier, sens)

			// Duration, cancelled stall → Critical by stall.
			out, _ = NewDurationDriftDetector().Evaluate(buildDurationEC(200, median, mad, 10, string(sens), "cancelled", 1))
			if len(out) != 1 || out[0].Severity != SeverityCritical {
				t.Fatalf("duration stall: got %+v", out)
			}
			assertReason(t, out[0], RuleStall, sens)
		})
	}
}

// TestEvaluateHighSide_CriticalBoundary: z = 2k is Critical and z just below
// 2k is Warning, both recorded as the mad_z rule (#921).
func TestEvaluateHighSide_CriticalBoundary(t *testing.T) {
	const k = 3.5
	tests := []struct {
		name     string
		z        float64
		wantSev  Severity
		wantRule string
	}{
		{"at_2k", 2 * k, SeverityCritical, RuleMADZ},
		{"just_below_2k", 2*k - 0.01, SeverityWarning, RuleMADZ},
		{"at_k_is_not_flagged", k, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sev, rule := classifyHighSide(tt.z, k, false)
			if sev != tt.wantSev || rule != tt.wantRule {
				t.Errorf("classifyHighSide(%v) = (%q, %q), want (%q, %q)", tt.z, sev, rule, tt.wantSev, tt.wantRule)
			}
		})
	}

	// Growth alone raises only to Warning, recorded as growth_multiplier.
	if sev, rule := classifyHighSide(0, k, true); sev != SeverityWarning || rule != RuleGrowthMultiplier {
		t.Errorf("growth only = (%q, %q)", sev, rule)
	}
	// When both fire at Warning, the z-score rule is named.
	if sev, rule := classifyHighSide(k+1, k, true); sev != SeverityWarning || rule != RuleMADZ {
		t.Errorf("both warning = (%q, %q)", sev, rule)
	}
	// Critical z with growth stays Critical by mad_z.
	if sev, rule := classifyHighSide(2*k+1, k, true); sev != SeverityCritical || rule != RuleMADZ {
		t.Errorf("critical with growth = (%q, %q)", sev, rule)
	}
}
