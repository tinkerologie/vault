package db

// JobValues lists the accepted values for each free-string job field. Anything
// outside these sets used to persist verbatim and only fail later inside the
// engine, where the error is far from the user's action.
var JobValues = map[string][]string{
	"backup_type_chain": {"full", "incremental", "differential"},
	"compression":       {"none", "gzip", "zstd"},
	"encryption":        {"none", "age"},
	// "stop_all" is the canonical value everywhere else — config.ContainerStopAll,
	// the runner's batch path, and the value BackupModeSelector.svelte submits.
	// This list said "all_at_once", so saving a job in Batch mode was rejected
	// (issue #261).
	"container_mode": {"one_by_one", "stop_all"},
	// #798: "unraid" follows the Docker-tab order, "custom" the item order.
	"container_order": {ContainerOrderUnraid, ContainerOrderCustom},
	"vm_mode":         {"snapshot", "cold"},
	"verify_mode":     {"quick", "deep"},
	"notify_on":       {"always", "failure", "never"},
	// #836: what a cold VM backup does when the guest does not shut down.
	"vm_shutdown_failure_policy": {VMShutdownPolicyForce, VMShutdownPolicyAbort},
}
