package anomaly

import "math"

// Rules recorded in an Anomaly's details as "rule", naming the rule that set
// its severity so the UI can explain it (#921).
const (
	// RuleMADZ: the modified z-score passed k (Warning) or 2k (Critical).
	RuleMADZ = "mad_z"
	// RuleGrowthMultiplier: the value passed 5× the median (Warning only).
	RuleGrowthMultiplier = "growth_multiplier"
	// RuleShrink: the backup shrank below half the median (Critical).
	RuleShrink = "shrink"
	// RuleStall: a cancelled run ran well past its usual duration (Critical).
	RuleStall = "stall"
)

// evaluateHighSide applies Rules A (MAD z-score) and B (median multiplier) to
// detect high-side anomalies. It returns the dominant Severity, the z-score
// and the rule that set the severity.
//
//   - Rule A (MAD z-score): |z| > k → warning; |z| >= 2k → critical.
//     Disabled when mad == 0 (avoids ±Inf z-scores).
//   - Rule B (median multiplier): observed > multiplier * median → warning.
//
// Returns ("", 0, "") when neither rule fires (no signal).
// zA is always finite: 0 when mad==0, otherwise the real modified z-score.
//
// Precondition: callers must handle low-side (shrinkage) anomalies before
// calling this; evaluateHighSide uses |z| and will fire Rule A even when
// observed < median.
func evaluateHighSide(observed, median, mad, k, multiplier float64) (severity Severity, zA float64, rule string) {
	if mad != 0 {
		zA = ModifiedZScore(observed, median, mad)
	}
	severity, rule = classifyHighSide(zA, k, observed > multiplier*median)
	return severity, zA, rule
}

// classifyHighSide turns a z-score (0 when Rule A is disabled) and whether
// Rule B fired into the dominant severity and the rule that set it. When both
// rules give the same severity, the z-score rule is named.
func classifyHighSide(z, k float64, grew bool) (Severity, string) {
	absZ := math.Abs(z)
	switch {
	case absZ >= 2*k:
		return SeverityCritical, RuleMADZ
	case absZ > k:
		return SeverityWarning, RuleMADZ
	case grew:
		return SeverityWarning, RuleGrowthMultiplier
	}
	return "", ""
}
