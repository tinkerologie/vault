package notifyevents_test

import (
	"regexp"
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

var validEventKey = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)?$`)

func TestAllDeclaresCanonicalEventsInOrder(t *testing.T) {
	want := []notifyevents.Entry{
		{Key: "backup.success", BackupOutcome: true},
		{Key: "backup.partial", BackupOutcome: true, Failure: true},
		{Key: "backup.failure", BackupOutcome: true, Failure: true},
		{Key: "backup.items_missing", Failure: true},
		{Key: "restore.success"},
		{Key: "restore.failure", Failure: true},
		{Key: "anomaly", Failure: true},
		{Key: "vm.forced_poweroff", Failure: true},
		{Key: "container.update_failed", Failure: true},
		{Key: "drill.failure", Failure: true},
		{Key: "drill.success", OffByDefault: true},
	}
	got := notifyevents.All()
	if !slices.Equal(got, want) {
		t.Fatalf("All() = %+v, want %+v", got, want)
	}
}

func TestAllKeysAreValidAndUnique(t *testing.T) {
	seen := map[notifyevents.Event]bool{}
	for _, entry := range notifyevents.All() {
		if !validEventKey.MatchString(string(entry.Key)) {
			t.Errorf("event key %q does not match %s", entry.Key, validEventKey)
		}
		if seen[entry.Key] {
			t.Errorf("duplicate event key %q", entry.Key)
		}
		seen[entry.Key] = true
	}
}

func TestLookupAndKnown(t *testing.T) {
	entry, ok := notifyevents.Lookup(notifyevents.BackupFailure)
	if !ok || entry.Key != notifyevents.BackupFailure || !entry.BackupOutcome || !entry.Failure || entry.OffByDefault {
		t.Fatalf("Lookup(BackupFailure) = %+v, %v", entry, ok)
	}
	drillOK, ok := notifyevents.Lookup(notifyevents.DrillSuccess)
	if !ok || drillOK.Key != notifyevents.DrillSuccess || drillOK.Failure || drillOK.BackupOutcome || !drillOK.OffByDefault {
		t.Fatalf("Lookup(DrillSuccess) = %+v, %v", drillOK, ok)
	}
	for _, key := range []notifyevents.Event{
		notifyevents.BackupSuccess,
		notifyevents.BackupPartial,
		notifyevents.BackupFailure,
		notifyevents.ItemsMissing,
		notifyevents.RestoreSuccess,
		notifyevents.RestoreFailure,
		notifyevents.Anomaly,
		notifyevents.VMForcedPoweroff,
		notifyevents.ContainerUpdateFailed,
		notifyevents.DrillFailure,
		notifyevents.DrillSuccess,
	} {
		if !notifyevents.Known(key) {
			t.Errorf("Known(%q) = false, want true", key)
		}
	}
	for _, unknown := range []notifyevents.Event{"", "Bad.Key", "a.b.c", "drill.nope"} {
		if entry, ok := notifyevents.Lookup(unknown); ok || entry != (notifyevents.Entry{}) {
			t.Errorf("Lookup(%q) = %+v, %v, want zero/false", unknown, entry, ok)
		}
		if notifyevents.Known(unknown) {
			t.Errorf("Known(%q) = true, want false", unknown)
		}
	}
}

func TestAllReturnsDefensiveCopy(t *testing.T) {
	first := notifyevents.All()
	first[0].Key = "mutated.key"
	second := notifyevents.All()
	if second[0].Key != notifyevents.BackupSuccess {
		t.Fatalf("mutating All() affected catalog: got %q", second[0].Key)
	}
}
