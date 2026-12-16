package notify

import (
	"slices"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

// Event is a canonical domain event key that Notification Channels subscribe
// to, such as "backup.failure". Channels store the keys as data, so adding an
// event needs only a catalog entry, not a schema change (ADR 0015).
type Event = notifyevents.Event

const (
	EventBackupSuccess  Event = notifyevents.BackupSuccess
	EventBackupPartial  Event = notifyevents.BackupPartial
	EventBackupFailure  Event = notifyevents.BackupFailure // includes watchdog-stalled runs
	EventRestoreSuccess Event = notifyevents.RestoreSuccess
	EventRestoreFailure Event = notifyevents.RestoreFailure
	EventAnomaly        Event = notifyevents.Anomaly
	// EventItemsMissing reports Job items that no longer exist on the server
	// and were skipped. It is not gated by Notify On.
	EventItemsMissing Event = notifyevents.ItemsMissing
	// EventVMForcedPoweroff reports a cold VM backup that powered a guest
	// off after its graceful shutdown failed (#836). It is a warning, sent
	// even when the backup then succeeds, and not gated by Notify On.
	EventVMForcedPoweroff Event = notifyevents.VMForcedPoweroff
	// EventContainerUpdateFailed reports a post-backup auto-update (#801)
	// that left a container not running. Failure-level, not gated by
	// Notify On; it follows the Job's channel selection.
	EventContainerUpdateFailed Event = notifyevents.ContainerUpdateFailed
	// EventDrillFailure reports a Restore Drill (#795) that failed, or was
	// partial with a failed Database Dump. Channels get it by default.
	EventDrillFailure Event = notifyevents.DrillFailure
	// EventDrillSuccess reports a Restore Drill that passed. It is opt-in.
	EventDrillSuccess Event = notifyevents.DrillSuccess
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

type eventMeta struct {
	Label string
	Group string
}

var eventDisplayMeta = map[Event]eventMeta{
	EventBackupSuccess:         {Label: "Backup succeeded", Group: "Backup Run"},
	EventBackupPartial:         {Label: "Partial Backup", Group: "Backup Run"},
	EventBackupFailure:         {Label: "Backup failed or stalled", Group: "Backup Run"},
	EventItemsMissing:          {Label: "Items missing", Group: "Backup Run"},
	EventRestoreSuccess:        {Label: "Restore succeeded", Group: "Restore Run"},
	EventRestoreFailure:        {Label: "Restore failed", Group: "Restore Run"},
	EventAnomaly:               {Label: "Anomaly raised", Group: "Anomaly"},
	EventVMForcedPoweroff:      {Label: "VM forced off during backup", Group: "Backup Run"},
	EventContainerUpdateFailed: {Label: "Container auto-update needs attention", Group: "Backup Run"},
	EventDrillFailure:          {Label: "Restore Drill failed", Group: "Restore Drill"},
	EventDrillSuccess:          {Label: "Restore Drill passed", Group: "Restore Drill"},
}

var eventSpecs = buildEventSpecs()

func buildEventSpecs() []EventSpec {
	entries := notifyevents.All()
	specs := make([]EventSpec, 0, len(entries))
	for _, entry := range entries {
		meta := eventDisplayMeta[entry.Key]
		specs = append(specs, EventSpec{
			Key:           entry.Key,
			Label:         meta.Label,
			Group:         meta.Group,
			BackupOutcome: entry.BackupOutcome,
			Failure:       entry.Failure,
			OffByDefault:  entry.OffByDefault,
		})
	}
	return specs
}

// Events returns every registered event in display order.
func Events() []EventSpec {
	return slices.Clone(eventSpecs)
}

// LookupEvent returns a registered event's spec.
func LookupEvent(key Event) (EventSpec, bool) {
	for _, spec := range eventSpecs {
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
	for _, s := range eventSpecs {
		if !s.OffByDefault {
			keys = append(keys, string(s.Key))
		}
	}
	return keys
}

// EventKeys returns every registered key.
func EventKeys() []string {
	keys := make([]string, len(eventSpecs))
	for i, s := range eventSpecs {
		keys[i] = string(s.Key)
	}
	return keys
}
