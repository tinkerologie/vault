package db

import (
	"encoding/json"
	"testing"
)

func TestKeepRunning(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		settings map[string]any
		want     bool
	}{
		{nil, false},
		{map[string]any{}, false},
		{map[string]any{"no_stop": true}, true},
		{map[string]any{"no_stop": false}, false},
		{map[string]any{"no_stop": "true"}, false},
	} {
		if got := KeepRunning(c.settings); got != c.want {
			t.Errorf("KeepRunning(%v) = %v", c.settings, got)
		}
	}
}

// Settings arrive decoded from JSON (float64 or json.Number) or built in
// Go (int, int64); every form reads the same.
func TestItemStopTimeoutSeconds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		v    any
		want int
	}{
		{nil, 0},
		{120, 120},
		{int64(90), 90},
		{float64(45), 45},
		{json.Number("30"), 30},
		{json.Number("1.5"), 0},
		{json.Number("x"), 0},
		{2.5, 0},
		{-5, 0},
		{float64(-5), 0},
		{"60", 0},
		{float64(1e19), 0},
	} {
		if got := ItemStopTimeoutSeconds(map[string]any{"stop_timeout_seconds": c.v}); got != c.want {
			t.Errorf("ItemStopTimeoutSeconds(%#v) = %d, want %d", c.v, got, c.want)
		}
	}
}

func TestJobItemStopAccessors(t *testing.T) {
	t.Parallel()
	item := JobItem{ItemType: "container", Settings: `{"no_stop":true,"stop_timeout_seconds":120}`}
	if !item.NoStop() || item.StopTimeoutSeconds() != 120 {
		t.Fatalf("NoStop %v, StopTimeoutSeconds %d", item.NoStop(), item.StopTimeoutSeconds())
	}
	bad := JobItem{ItemType: "container", Settings: `{not json`}
	if bad.NoStop() || bad.StopTimeoutSeconds() != 0 {
		t.Fatal("malformed settings read as set")
	}
}
