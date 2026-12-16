// Package notifyevents defines the canonical Notification Event keys and their
// behavioural flags in a leaf package with no Vault imports, so both
// internal/notify and internal/db share one source of truth without cycles.
package notifyevents

import "slices"

// Event is a canonical Notification Event key that Notification Channels
// subscribe to, such as "backup.failure". Channels store the keys as data, so
// adding an event needs only a catalog entry, not a schema change (ADR 0015).
type Event string

const (
	BackupSuccess  Event = "backup.success"
	BackupPartial  Event = "backup.partial"
	BackupFailure  Event = "backup.failure" // includes watchdog-stalled runs
	RestoreSuccess Event = "restore.success"
	RestoreFailure Event = "restore.failure"
	Anomaly        Event = "anomaly"
	// ItemsMissing reports Job Items that no longer exist on the server and
	// were skipped. It is not gated by Notify On.
	ItemsMissing Event = "backup.items_missing"
	// VMForcedPoweroff reports a cold VM backup that powered a guest off after
	// its graceful shutdown failed (#836). It is a warning, sent even when the
	// backup then succeeds, and not gated by Notify On.
	VMForcedPoweroff Event = "vm.forced_poweroff"
	// ContainerUpdateFailed reports a post-backup auto-update (#801) that left
	// a container not running. Failure-level, not gated by Notify On; it
	// follows the Job's channel selection.
	ContainerUpdateFailed Event = "container.update_failed"
	// DrillFailure reports a Restore Drill (#795) that failed, or was partial
	// with a failed Database Dump. Channels get it by default.
	DrillFailure Event = "drill.failure"
	// DrillSuccess reports a Restore Drill that passed. It is opt-in.
	DrillSuccess Event = "drill.success"
)

// Entry describes one canonical Notification Event key and its behavioural
// flags. Display metadata (labels and UI groups) lives in internal/notify.
type Entry struct {
	Key Event
	// BackupOutcome marks events gated by a Job's Notify On policy.
	BackupOutcome bool
	// Failure marks events that report something going wrong.
	Failure bool
	// OffByDefault marks opt-in events a new channel is not subscribed to by default.
	OffByDefault bool
}

var catalog = []Entry{
	{Key: BackupSuccess, BackupOutcome: true},
	{Key: BackupPartial, BackupOutcome: true, Failure: true},
	{Key: BackupFailure, BackupOutcome: true, Failure: true},
	{Key: ItemsMissing, Failure: true},
	{Key: RestoreSuccess},
	{Key: RestoreFailure, Failure: true},
	{Key: Anomaly, Failure: true},
	{Key: VMForcedPoweroff, Failure: true},
	{Key: ContainerUpdateFailed, Failure: true},
	{Key: DrillFailure, Failure: true},
	{Key: DrillSuccess, OffByDefault: true},
}

// All returns every canonical Notification Event in display order.
func All() []Entry {
	return slices.Clone(catalog)
}

// Lookup returns the catalog entry for key, if it is a known Notification Event.
func Lookup(key Event) (Entry, bool) {
	for _, entry := range catalog {
		if entry.Key == key {
			return entry, true
		}
	}
	return Entry{}, false
}

// Known reports whether key is a canonical Notification Event.
func Known(key Event) bool {
	_, ok := Lookup(key)
	return ok
}
