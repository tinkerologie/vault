package notify

import (
	"fmt"
	"regexp"
	"slices"
	"sync"
)

// Event is a canonical domain event key that Notification Channels subscribe
// to, such as "backup.failure". Channels store the keys as data, so a new
// event needs only a registration, not a schema change (ADR 0015).
type Event string

// Milestone 1 events. Later milestones register more (for example
// "drill.failure") with RegisterEvent.
const (
	EventBackupSuccess  Event = "backup.success"
	EventBackupPartial  Event = "backup.partial"
	EventBackupFailure  Event = "backup.failure" // includes watchdog-stalled runs
	EventRestoreSuccess Event = "restore.success"
	EventRestoreFailure Event = "restore.failure"
	EventAnomaly        Event = "anomaly"
	// EventItemsMissing reports Job items that no longer exist on the server
	// and were skipped. It is not gated by Notify On.
	EventItemsMissing Event = "backup.items_missing"
	// EventVMForcedPoweroff reports a cold VM backup that powered a guest
	// off after its graceful shutdown failed (#836). It is a warning, sent
	// even when the backup then succeeds, and not gated by Notify On.
	EventVMForcedPoweroff Event = "vm.forced_poweroff"
	// EventContainerUpdateFailed reports a post-backup auto-update (#801)
	// that left a container not running. Failure-level, not gated by
	// Notify On; it follows the Job's channel selection.
	EventContainerUpdateFailed Event = "container.update_failed"
	// EventDrillFailure reports a Restore Drill (#795) that failed, or was
	// partial with a failed Database Dump. Channels get it by default.
	EventDrillFailure Event = "drill.failure"
	// EventDrillSuccess reports a Restore Drill that passed. It is opt-in.
	EventDrillSuccess Event = "drill.success"
)

// EventSpec describes one registered event for the API and UI.
type EventSpec struct {
	Key Event `json:"key"`
	// Label is the plain-English name shown next to the event's checkbox.
	Label string `json:"label"`
	// Group collects related events in the UI, such as "Backup Run".
	Group string `json:"group"`
	// BackupOutcome marks events gated by a Job's Notify On policy.
	BackupOutcome bool `json:"-"`
	// Failure marks events that report something going wrong. Discord's
	// "mention on failure" and severity mapping use it.
	Failure bool `json:"-"`
	// OffByDefault marks events a new channel is not subscribed to by default.
	OffByDefault bool `json:"opt_in,omitempty"`
}

var eventKey = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)?$`)

var events = struct {
	sync.RWMutex
	specs []EventSpec
}{}

func init() {
	for _, spec := range []EventSpec{
		{Key: EventBackupSuccess, Label: "Backup succeeded", Group: "Backup Run", BackupOutcome: true},
		{Key: EventBackupPartial, Label: "Partial Backup", Group: "Backup Run", BackupOutcome: true, Failure: true},
		{Key: EventBackupFailure, Label: "Backup failed or stalled", Group: "Backup Run", BackupOutcome: true, Failure: true},
		{Key: EventItemsMissing, Label: "Items missing", Group: "Backup Run", Failure: true},
		{Key: EventRestoreSuccess, Label: "Restore succeeded", Group: "Restore Run"},
		{Key: EventRestoreFailure, Label: "Restore failed", Group: "Restore Run", Failure: true},
		{Key: EventAnomaly, Label: "Anomaly raised", Group: "Anomaly", Failure: true},
		{Key: EventVMForcedPoweroff, Label: "VM forced off during backup", Group: "Backup Run", Failure: true},
		{Key: EventContainerUpdateFailed, Label: "Container auto-update needs attention", Group: "Backup Run", Failure: true},
		{Key: EventDrillFailure, Label: "Restore Drill failed", Group: "Restore Drill", Failure: true},
		{Key: EventDrillSuccess, Label: "Restore Drill passed", Group: "Restore Drill", OffByDefault: true},
	} {
		if err := RegisterEvent(spec); err != nil {
			panic(err)
		}
	}
}

// RegisterEvent adds an event to the registry. Keys are lower-case, at most
// one dot ("drill.failure"), and unique. Call it from an init function.
func RegisterEvent(spec EventSpec) error {
	if !eventKey.MatchString(string(spec.Key)) {
		return fmt.Errorf("notification event key %q is not valid", spec.Key)
	}
	if spec.Label == "" {
		return fmt.Errorf("notification event %q needs a label", spec.Key)
	}
	events.Lock()
	defer events.Unlock()
	for _, existing := range events.specs {
		if existing.Key == spec.Key {
			return fmt.Errorf("notification event %q is already registered", spec.Key)
		}
	}
	events.specs = append(events.specs, spec)
	return nil
}

// Events returns every registered event in registration order.
func Events() []EventSpec {
	events.RLock()
	defer events.RUnlock()
	return slices.Clone(events.specs)
}

// LookupEvent returns a registered event's spec.
func LookupEvent(key Event) (EventSpec, bool) {
	events.RLock()
	defer events.RUnlock()
	for _, spec := range events.specs {
		if spec.Key == key {
			return spec, true
		}
	}
	return EventSpec{}, false
}

// DefaultEventKeys returns the registered keys a new channel subscribes to:
// every event except the opt-in ones.
func DefaultEventKeys() []string {
	var keys []string
	for _, s := range Events() {
		if !s.OffByDefault {
			keys = append(keys, string(s.Key))
		}
	}
	return keys
}

// EventKeys returns every registered key.
func EventKeys() []string {
	specs := Events()
	keys := make([]string, len(specs))
	for i, s := range specs {
		keys[i] = string(s.Key)
	}
	return keys
}
