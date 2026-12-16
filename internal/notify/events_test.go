package notify

import (
	"encoding/json"
	"regexp"
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

var validEventKey = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)?$`)

func TestMilestoneOneEventsAreRegistered(t *testing.T) {
	want := []string{"backup.success", "backup.partial", "backup.failure", "backup.items_missing", "restore.success", "restore.failure", "anomaly"}
	if got := EventKeys(); !slices.Equal(got[:len(want)], want) {
		t.Fatalf("EventKeys = %v", got)
	}
	spec, ok := LookupEvent(EventBackupFailure)
	if !ok || !spec.BackupOutcome || !spec.Failure || spec.Label == "" {
		t.Fatalf("backup.failure spec = %+v", spec)
	}
	if _, ok := LookupEvent("drill.nope"); ok {
		t.Fatal("unknown event found")
	}
}

func TestEventsMatchNotifyEventsCatalog(t *testing.T) {
	entries := notifyevents.All()
	specs := Events()
	if len(specs) != len(entries) {
		t.Fatalf("len(Events()) = %d, want %d", len(specs), len(entries))
	}
	if len(eventDisplayMeta) != len(entries) {
		t.Fatalf("len(eventDisplayMeta) = %d, want %d (stale or missing display metadata)", len(eventDisplayMeta), len(entries))
	}
	seen := map[Event]bool{}
	for i, entry := range entries {
		spec := specs[i]
		if spec.Key != entry.Key {
			t.Errorf("Events()[%d].Key = %q, want %q", i, spec.Key, entry.Key)
		}
		if !validEventKey.MatchString(string(spec.Key)) {
			t.Errorf("event key %q does not match %s", spec.Key, validEventKey)
		}
		if seen[spec.Key] {
			t.Errorf("duplicate event key %q", spec.Key)
		}
		seen[spec.Key] = true
		if spec.Label == "" || spec.Group == "" {
			t.Errorf("event %q missing label or group: %+v", spec.Key, spec)
		}
		if spec.BackupOutcome != entry.BackupOutcome || spec.Failure != entry.Failure || spec.OffByDefault != entry.OffByDefault {
			t.Errorf("event %q flags mismatch: spec=%+v entry=%+v", spec.Key, spec, entry)
		}
	}
}

func TestEventsReturnsDefensiveCopy(t *testing.T) {
	first := Events()
	first[0].Label = "mutated"
	second := Events()
	if second[0].Label == "mutated" {
		t.Fatal("mutating Events() affected subsequent calls")
	}
}

func TestEventsJSONFormat(t *testing.T) {
	raw, err := json.Marshal(Events())
	if err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(notifyevents.All()) {
		t.Fatalf("decoded len = %d, want %d", len(decoded), len(notifyevents.All()))
	}
	for _, item := range decoded {
		if _, has := item["BackupOutcome"]; has {
			t.Errorf("BackupOutcome leaked into JSON: %v", item)
		}
		if _, has := item["Failure"]; has {
			t.Errorf("Failure leaked into JSON: %v", item)
		}
		if item["key"] == string(EventDrillSuccess) {
			if offByDefault, ok := item["opt_in"].(bool); !ok || !offByDefault {
				t.Errorf("drill.success opt_in = %v, want true", item["opt_in"])
			}
		} else if _, has := item["opt_in"]; has {
			t.Errorf("non-opt-in event %v unexpectedly has opt_in", item["key"])
		}
	}
}
