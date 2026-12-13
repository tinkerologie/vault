package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
)

// newVMHandler builds the VM engine handler. Tests swap it for a fake, since
// the real one needs libvirt.
var newVMHandler = func() (engine.Handler, error) {
	h, err := engine.NewVMHandler()
	if err != nil {
		return nil, err
	}
	return h, nil
}

// applyVMShutdownSettings hands a Job's cold VM shutdown timeout and
// failure policy to the engine (#836).
func applyVMShutdownSettings(settings map[string]any, job db.Job) {
	settings["vm_shutdown_timeout_seconds"] = job.EffectiveVMShutdownTimeout()
	settings["vm_shutdown_failure_policy"] = job.EffectiveVMShutdownPolicy()
}

// vmShutdownCapture collects the forced power-offs one VM item reports.
type vmShutdownCapture struct {
	mu     sync.Mutex
	forced []engine.VMForcedPoweroff
}

func (c *vmShutdownCapture) record(ev engine.VMForcedPoweroff) {
	c.mu.Lock()
	c.forced = append(c.forced, ev)
	c.mu.Unlock()
}

// withVMShutdownCapture installs a capture on ctx for a VM item. Other item
// types get ctx unchanged and a nil capture.
func withVMShutdownCapture(ctx context.Context, itemType string) (context.Context, *vmShutdownCapture) {
	if itemType != "vm" {
		return ctx, nil
	}
	c := &vmShutdownCapture{}
	return engine.WithVMForcedPoweroffReporter(ctx, c.record), c
}

// noteVMShutdown reports how a VM item's cold shutdown went, once the engine
// has returned. A forced power-off becomes a run-log warning and a
// vm.forced_poweroff notification on the Job's route, whether or not the
// backup then succeeded. An aborted shutdown is described for the item
// record, a failed return to running is logged, and the returned note goes
// into the run's failure notification. meta is merged into the item's
// result entry.
func (r *Runner) noteVMShutdown(runID int64, job db.Job, itemName string, c *vmShutdownCapture, itemErr error) (meta map[string]any, note string) {
	meta = map[string]any{}
	if c != nil {
		c.mu.Lock()
		forced := append([]engine.VMForcedPoweroff(nil), c.forced...)
		c.mu.Unlock()
		for _, ev := range forced {
			meta["vm_forced_poweroff"] = map[string]any{
				"timeout_seconds": int(ev.Timeout.Seconds()),
				"reason":          ev.Reason,
			}
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("Forced power-off: VM %s %s; the cold backup powered it off and continued (If graceful shutdown fails: force)", ev.VM, ev.Reason),
				map[string]any{"item_name": itemName, "item_type": "vm", "timeout_seconds": int(ev.Timeout.Seconds()), "reason": ev.Reason})
			if r.notifier != nil {
				r.notifier.Dispatch(notify.VMForcedPoweroffMessage(job.Name, ev.VM, ev.Timeout, ev.Reason), notify.Route{JobID: job.ID})
			}
		}
	}

	var aborted *engine.VMShutdownAbortedError
	if !errors.As(itemErr, &aborted) {
		return meta, ""
	}
	entry := map[string]any{
		"timeout_seconds": int(aborted.Timeout.Seconds()),
		"final_state":     aborted.FinalState,
		"restarted":       aborted.Restarted,
	}
	if aborted.RestoreErr != nil {
		entry["restore_error"] = aborted.RestoreErr.Error()
		r.runLog(runID, runLogLevelError,
			fmt.Sprintf("Could not return VM %s to running: %v", aborted.VM, aborted.RestoreErr),
			map[string]any{"item_name": itemName, "item_type": "vm", "final_state": aborted.FinalState, "error": aborted.RestoreErr.Error()})
	}
	meta["vm_shutdown_aborted"] = entry
	return meta, aborted.Error()
}

// skipRetryForShutdownAborts reports whether a failed run should not be
// retried automatically: every failed item failed because its cold VM
// shutdown was aborted. The abort is the Job's chosen outcome, not a
// transient fault, and a retry would send the guest another shutdown request.
func (r *Runner) skipRetryForShutdownAborts(runID int64, itemsFailed, shutdownAborts int) bool {
	if itemsFailed == 0 || shutdownAborts < itemsFailed {
		return false
	}
	r.runLog(runID, runLogLevelInfo,
		"No automatic retry: every failed item is a VM whose graceful shutdown was aborted (If graceful shutdown fails: abort)", nil)
	return true
}
