package health

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestBuildSummaryIncludesSortedIgnoredKeys(t *testing.T) {
	t.Parallel()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// Empty state must encode ignored_keys as [] rather than null.
	emptySummary, err := BuildSummary(context.Background(), d, now)
	if err != nil {
		t.Fatalf("BuildSummary empty: %v", err)
	}
	rawEmpty, err := json.Marshal(emptySummary)
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	var decodedEmpty map[string]any
	if err := json.Unmarshal(rawEmpty, &decodedEmpty); err != nil {
		t.Fatalf("unmarshal empty: %v", err)
	}
	gotEmpty, ok := decodedEmpty["ignored_keys"].([]any)
	if !ok || len(gotEmpty) != 0 {
		t.Fatalf("empty ignored_keys = %#v, want empty JSON array", decodedEmpty["ignored_keys"])
	}

	// Add ignored items out of order and verify sorted output.
	for _, pair := range [][2]string{
		{"vm", "win11"},
		{"container", "sabnzbd"},
		{"container", "gluetun"},
	} {
		if _, _, err := d.AddIgnoredItem(pair[0], pair[1]); err != nil {
			t.Fatalf("AddIgnoredItem %v: %v", pair, err)
		}
	}

	summary, err := BuildSummary(context.Background(), d, now)
	if err != nil {
		t.Fatalf("BuildSummary populated: %v", err)
	}
	gotKeys, ok := summary["ignored_keys"].([]string)
	if !ok {
		t.Fatalf("ignored_keys type = %T, want []string", summary["ignored_keys"])
	}
	wantKeys := []string{"container:gluetun", "container:sabnzbd", "vm:win11"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("ignored_keys = %v, want %v", gotKeys, wantKeys)
	}

	// If ignored_items cannot be read, BuildSummary degrades gracefully to [].
	if _, err := d.Exec(`DROP TABLE ignored_items`); err != nil {
		t.Fatalf("drop ignored_items: %v", err)
	}
	degraded, err := BuildSummary(context.Background(), d, now)
	if err != nil {
		t.Fatalf("BuildSummary degraded: %v", err)
	}
	if keys, ok := degraded["ignored_keys"].([]string); !ok || len(keys) != 0 {
		t.Fatalf("degraded ignored_keys = %#v, want empty []string", degraded["ignored_keys"])
	}
}
