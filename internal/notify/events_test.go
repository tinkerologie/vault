package notify

import (
	"slices"
	"testing"
)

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

func TestRegisterEventIsExtensible(t *testing.T) {
	// A later milestone registers its own events the same way. Restore the
	// registry afterwards so the test can run again (-count) and other tests
	// never see the test-only event.
	saved := Events()
	t.Cleanup(func() {
		events.Lock()
		events.specs = saved
		events.Unlock()
	})
	key := Event("testonly.extension")
	if err := RegisterEvent(EventSpec{Key: key, Label: "Test extension", Group: "Test"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(EventKeys(), string(key)) {
		t.Fatal("registered event not listed")
	}
	if err := RegisterEvent(EventSpec{Key: key, Label: "again"}); err == nil {
		t.Fatal("duplicate registration accepted")
	}
	for _, bad := range []EventSpec{{Key: "Bad.Key", Label: "x"}, {Key: "a.b.c", Label: "x"}, {Key: "", Label: "x"}, {Key: "ok.key"}} {
		if err := RegisterEvent(bad); err == nil {
			t.Errorf("RegisterEvent(%+v) accepted", bad)
		}
	}
}
