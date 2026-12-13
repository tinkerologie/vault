package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
)

// Cold VM shutdown policy (#836). A cold backup asks the guest to shut down
// and waits for the Job's graceful shutdown timeout. When the guest does not
// get there, the Job's failure policy decides: "force" powers it off and
// carries on (the behaviour before #836), "abort" leaves it alone and fails
// the item. This file is untagged and free of the libvirt connection so the
// decision can be tested on any host; vm.go adapts a libvirt domain to
// coldShutdownDomain.

// Job values for the failure policy.
const (
	VMShutdownPolicyForce = "force"
	VMShutdownPolicyAbort = "abort"
)

// MaxVMShutdownTimeout caps the graceful shutdown wait whatever the Job
// says. Job Intake already bounds the setting to 30-3600 seconds.
const MaxVMShutdownTimeout = time.Hour

// ColdShutdownPolicy is a Job's graceful shutdown timeout and failure
// policy. The zero value is the behaviour before #836: the built-in
// timeout, then a forced power-off.
type ColdShutdownPolicy struct {
	// Timeout is the graceful wait; zero or less means the built-in default.
	Timeout time.Duration
	// Abort fails the item instead of forcing a power-off.
	Abort bool
}

// ColdShutdownPolicyFromSettings reads vm_shutdown_timeout_seconds and
// vm_shutdown_failure_policy from an item's settings. Missing or invalid
// values keep the defaults.
func ColdShutdownPolicyFromSettings(settings map[string]any) ColdShutdownPolicy {
	var p ColdShutdownPolicy
	var seconds int64
	switch v := settings["vm_shutdown_timeout_seconds"].(type) {
	case int:
		seconds = int64(v)
	case int64:
		seconds = v
	case float64:
		seconds = int64(v)
	}
	if seconds > 0 {
		p.Timeout = time.Duration(seconds) * time.Second
	}
	p.Abort = settings["vm_shutdown_failure_policy"] == VMShutdownPolicyAbort
	return p
}

// wait is the graceful shutdown wait the policy allows.
func (p ColdShutdownPolicy) wait() time.Duration {
	switch {
	case p.Timeout <= 0:
		return vmShutdownTimeout
	case p.Timeout > MaxVMShutdownTimeout:
		return MaxVMShutdownTimeout
	default:
		return p.Timeout
	}
}

// VMForcedPoweroff reports that a cold backup powered a VM off after its
// graceful shutdown failed.
type VMForcedPoweroff struct {
	VM string
	// Timeout is the graceful wait that ran out (or was never started when
	// the shutdown request itself failed).
	Timeout time.Duration
	// Reason says why the graceful shutdown failed.
	Reason string
}

// VMForcedPoweroffReporter receives forced power-offs for one run.
type VMForcedPoweroffReporter func(VMForcedPoweroff)

type forcedPoweroffKey struct{}

// WithVMForcedPoweroffReporter attaches fn to ctx. The runner installs one
// per VM item so a forced power-off is recorded whether the backup then
// succeeds or fails.
func WithVMForcedPoweroffReporter(ctx context.Context, fn VMForcedPoweroffReporter) context.Context {
	return context.WithValue(ctx, forcedPoweroffKey{}, fn)
}

// ReportVMForcedPoweroff sends ev to the reporter on ctx, if any.
func ReportVMForcedPoweroff(ctx context.Context, ev VMForcedPoweroff) {
	if fn, ok := ctx.Value(forcedPoweroffKey{}).(VMForcedPoweroffReporter); ok && fn != nil {
		fn(ev)
	}
}

// ErrVMShutdownAborted marks an item failed by the abort policy.
var ErrVMShutdownAborted = errors.New("cold backup aborted: graceful shutdown failed")

// VMShutdownAbortedError is a cold backup that stopped because the guest
// did not shut down and the Job's policy is abort. Nothing was powered off
// and no backup data was taken for the VM.
type VMShutdownAbortedError struct {
	VM      string
	Timeout time.Duration
	// ShutdownErr is set when libvirt refused the shutdown request, so
	// there was no wait.
	ShutdownErr error
	// FinalState is the domain state read after the wait ("unknown" when
	// it could not be read).
	FinalState string
	// RestoreErr is set when returning the VM to running failed.
	RestoreErr error
}

func (e *VMShutdownAbortedError) Error() string {
	var msg string
	if e.ShutdownErr != nil {
		msg = fmt.Sprintf("VM %s refused the shutdown request: %v", e.VM, e.ShutdownErr)
	} else {
		msg = fmt.Sprintf("VM %s did not shut down within %s", e.VM, e.Timeout)
	}
	msg += fmt.Sprintf("; failure policy is abort, so it was not powered off and no backup was taken (final state: %s)", e.FinalState)
	if e.RestoreErr != nil {
		msg += fmt.Sprintf("; returning it to running failed: %v", e.RestoreErr)
	}
	return msg
}

// Unwrap lets errors.Is match ErrVMShutdownAborted.
func (e *VMShutdownAbortedError) Unwrap() error { return ErrVMShutdownAborted }

// coldShutdownDomain is the part of a libvirt domain the cold shutdown
// needs. Destroy retries a stuck kill and refuses a cancelled context.
type coldShutdownDomain interface {
	Shutdown() error
	State() (libvirt.DomainState, error)
	Destroy(ctx context.Context) error
	Resume() error
	Create() error
}

// coldStopDomain shuts a running domain down for a cold backup under the
// Job's policy. It returns nil once the domain is shut off. Cancellation
// outranks the timeout under both policies: a cancelled run returns the
// context error and never forces a stop or reports an abort.
func coldStopDomain(ctx context.Context, d coldShutdownDomain, name string, policy ColdShutdownPolicy, progress ProgressFunc) error {
	progress(name, 20, "shutting down domain for cold backup")
	timeout := policy.wait()
	shutdownErr := d.Shutdown()
	var state libvirt.DomainState
	var waitErr error
	if shutdownErr == nil {
		state, waitErr = waitForShutOff(ctx, d.State, name, timeout)
	}
	force, fatal := escalateToForceStop(ctx.Err(), shutdownErr, waitErr, libvirtDomainIsShutOff(state))
	if fatal != nil {
		return fatal
	}
	if !force {
		return nil
	}

	if policy.Abort {
		return abortColdShutdown(d, name, timeout, shutdownErr)
	}

	reason := fmt.Sprintf("did not shut down within %s", timeout)
	if shutdownErr != nil {
		reason = fmt.Sprintf("refused the shutdown request: %v", shutdownErr)
	}
	log.Printf("engine/vm: WARN %s %s — forcing power-off for cold backup (failure policy force)", name, reason)
	progress(name, 22, "forcing domain stop for cold backup")
	// Destroy re-checks the context, so a cancel landing after the decision
	// above still cannot hard-stop the guest.
	if err := d.Destroy(ctx); err != nil {
		if shutdownErr != nil {
			return fmt.Errorf("stopping domain for cold backup: shutdown failed: %v; destroy failed: %w", shutdownErr, err)
		}
		return fmt.Errorf("forcing domain stop for cold backup: %w", err)
	}
	ReportVMForcedPoweroff(ctx, VMForcedPoweroff{VM: name, Timeout: timeout, Reason: reason})

	if _, err := waitForShutOff(ctx, d.State, name, 30*time.Second); err != nil {
		return err
	}
	return nil
}

// abortColdShutdown leaves the guest alone after a failed graceful shutdown
// and returns it to running only where that is safe: a running or
// mid-shutdown guest is left as it is (no second shutdown, no destroy), a
// guest paused meanwhile is resumed, and one that finished shutting down
// just after the deadline is started again.
func abortColdShutdown(d coldShutdownDomain, name string, timeout time.Duration, shutdownErr error) error {
	abortErr := &VMShutdownAbortedError{VM: name, Timeout: timeout, ShutdownErr: shutdownErr, FinalState: "unknown"}
	state, err := d.State()
	if err != nil {
		log.Printf("engine/vm: %s: reading state after the failed shutdown: %v — leaving the VM as it is", name, err)
	} else {
		abortErr.FinalState = domainStateString(state)
		switch {
		case state == libvirt.DomainPaused:
			if rerr := d.Resume(); rerr != nil {
				abortErr.RestoreErr = fmt.Errorf("resuming VM: %w", rerr)
			}
		case libvirtDomainIsShutOff(state):
			if rerr := d.Create(); rerr != nil {
				abortErr.RestoreErr = fmt.Errorf("restarting VM: %w", rerr)
			}
		default:
			log.Printf("engine/vm: %s is %s after the failed shutdown — left as it is", name, abortErr.FinalState)
		}
	}
	if abortErr.RestoreErr != nil {
		log.Printf("engine/vm: %s: %v", name, abortErr.RestoreErr)
	}
	log.Printf("engine/vm: WARN %v", abortErr)
	return abortErr
}

// waitForShutOff polls state until the domain is shut off or timeout
// passes. Cancellation outranks the deadline: both can be true on the final
// poll, and returning the timeout there would let the caller escalate a
// backup the operator just cancelled into a forced power-off.
func waitForShutOff(ctx context.Context, state func() (libvirt.DomainState, error), name string, timeout time.Duration) (libvirt.DomainState, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		stateValue, err := state()
		if err != nil {
			return 0, fmt.Errorf("waiting for domain %s to shut off: %w", name, err)
		}
		if libvirtDomainIsShutOff(stateValue) {
			return stateValue, nil
		}
		if time.Now().After(deadline) {
			// Re-check: cancellation may have arrived during the state read,
			// and it would otherwise not be observed until the next iteration
			// — which never comes once the deadline has passed.
			if err := ctx.Err(); err != nil {
				return stateValue, err
			}
			return stateValue, fmt.Errorf("waiting for domain %s to shut off: timed out with state %s: %w",
				name, domainStateString(stateValue), errShutdownTimeout)
		}
		if err := sleepCtx(ctx, vmShutdownPollInterval); err != nil {
			return stateValue, err
		}
	}
}

// sleepCtx waits for d or until ctx is cancelled, returning ctx.Err() on
// cancellation. Replaces bare time.Sleep in the VM poll loops so a cancelled
// run is observed within one poll interval (issue #171).
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// domainStateString converts a libvirt domain state to a human-readable string.
func domainStateString(state libvirt.DomainState) string {
	switch state {
	case libvirt.DomainRunning:
		return "running"
	case libvirt.DomainBlocked:
		return "blocked"
	case libvirt.DomainPaused:
		return "paused"
	case libvirt.DomainShutdown:
		return "shutdown"
	case libvirt.DomainShutoff:
		return "shutoff"
	case libvirt.DomainCrashed:
		return "crashed"
	case libvirt.DomainPmsuspended:
		return "pmsuspended"
	default:
		return "unknown"
	}
}

// The libvirt adapter in vm.go is linux-only; these references keep the
// shared decision code linted as used on other hosts too.
var (
	_ coldShutdownDomain
	_ = coldStopDomain
	_ = ColdShutdownPolicy.wait
)
