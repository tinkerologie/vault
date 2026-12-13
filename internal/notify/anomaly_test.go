package notify

import (
	"slices"
	"strings"
	"testing"
)

const lowFreeDetails = `{"free_bytes":1000,"total_bytes":50000,"pct_free":2}`

func TestAnomalyMessage(t *testing.T) {
	t.Parallel()
	m := AnomalyMessage(AnomalyParams{Severity: "critical", ScopeKind: "destination", ScopeName: "nas", Summary: "nas is low on space", Details: lowFreeDetails})
	if m.Event != EventAnomaly || m.Severity != SeverityCritical {
		t.Fatalf("event/severity = %s/%s", m.Event, m.Severity)
	}
	if m.Title != "Anomaly Raised: nas is low on space" || m.Subject != "Anomaly detected: nas is low on space" {
		t.Fatalf("title/subject = %q / %q", m.Title, m.Subject)
	}
	if m.Body != "Free space: 1000 B of 48.8 KB" {
		t.Fatalf("body = %q", m.Body)
	}
	for _, want := range []Field{{Name: "Destination", Value: "nas"}, {Name: "Severity", Value: "critical"}, {Name: "Context", Value: "Free space: 1000 B of 48.8 KB"}} {
		if !slices.Contains(m.Fields, want) {
			t.Errorf("fields %+v missing %+v", m.Fields, want)
		}
	}
	if up := AnomalyMessage(AnomalyParams{Severity: "warning", Summary: "s", IsUpdate: true}); up.Title != "Anomaly Escalated: s" || up.Severity != SeverityWarning {
		t.Fatalf("escalation = %+v", up)
	}
	if info := AnomalyMessage(AnomalyParams{Severity: "info", ScopeKind: "job", ScopeName: "j"}); info.Severity != SeverityInfo || info.Fields[0].Name != "Job" {
		t.Fatalf("info = %+v", info)
	}
	if other := AnomalyMessage(AnomalyParams{ScopeKind: "x", ScopeName: "y"}); other.Fields[0].Name != "Scope" {
		t.Fatalf("unknown scope label = %+v", other.Fields)
	}
}

func TestAnomalyMessageOmitsUnrenderableContext(t *testing.T) {
	t.Parallel()
	for _, details := range []string{"", "not json", `{"pct_free":2.3,"z_score":9}`} {
		for _, f := range AnomalyMessage(AnomalyParams{Severity: "warning", Summary: "test", Details: details}).Fields {
			if f.Name == "Context" || strings.Contains(f.Value, "z_score") {
				t.Errorf("details %q: unexpected field %+v", details, f)
			}
		}
	}
}

// TestTruncate verifies the field-length guard that keeps notification embed
// fields within Discord's 256-rune limit (regression guard for long values).
func TestTruncate(t *testing.T) {
	t.Parallel()

	if got := truncate("short", 256); got != "short" {
		t.Errorf("truncate short string = %q, want %q", got, "short")
	}

	long := strings.Repeat("x", 1000)
	got := truncate(long, 256)
	if n := len([]rune(got)); n > 256 {
		t.Errorf("truncate() length %d exceeds 256 runes", n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncate() should append an ellipsis when truncating, got %q", got)
	}
}

// TestRenderAnomalyDetails covers the readable-context rendering: neutral
// "sample(s)"/"run(s)" wording with singular/plural handling, verify-regression
// phrasing, and rejection of fractional/negative counts.
func TestRenderAnomalyDetails(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		details string
		want    string
	}{
		{"window plural", `{"z_score":8.2,"window_size":10}`, "Based on the last 10 samples"},
		{"window singular", `{"window_size":1}`, "Based on the last 1 sample"},
		{"streak plural", `{"streak":3}`, "3 runs failed in a row"},
		{"streak singular", `{"streak":1}`, "1 run failed in a row"},
		{"verify regression", `{"newest_status":"failed","previous_status":"passed"}`, "Latest verification failed (previous run passed)"},
		{"fractional window rejected", `{"window_size":10.9}`, ""},
		{"negative window rejected", `{"window_size":-4}`, ""},
		{"low free space", lowFreeDetails, "Free space: 1000 B of 48.8 KB"},
		{"no free space", `{"free_bytes":0,"total_bytes":50000}`, "Free space: 0 B of 48.8 KB"},
		{"missing free space", `{"total_bytes":50000}`, ""},
		{"missing total space", `{"free_bytes":1000}`, ""},
		{"zero total space", `{"free_bytes":1000,"total_bytes":0}`, ""},
		{"negative free space", `{"free_bytes":-1,"total_bytes":50000}`, ""},
		{"fractional free space", `{"free_bytes":1.5,"total_bytes":50000}`, ""},
		{"fractional total space", `{"free_bytes":1,"total_bytes":50.5}`, ""},
		{"empty", "", ""},
		{"not json", "not json", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := renderAnomalyDetails(c.details); got != c.want {
				t.Errorf("renderAnomalyDetails(%q) = %q, want %q", c.details, got, c.want)
			}
		})
	}
}
