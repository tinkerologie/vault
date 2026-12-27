//go:build !linux

package engine

import (
	"context"
	"fmt"
)

// VMHandler is a stub for non-Linux platforms where libvirt is not available.
type VMHandler struct{}

// newVMHandler returns an error on non-Linux platforms. It is a variable, like
// connectLibvirt on Linux, so that tests can reach the code behind it.
var newVMHandler = func() (*VMHandler, error) {
	return nil, fmt.Errorf("VM backup handler is not supported on this platform (requires Linux)")
}

// ListItems is not supported on this platform.
func (h *VMHandler) ListItems() ([]BackupItem, error) {
	return nil, fmt.Errorf("VM backup handler is not supported on this platform")
}

// Backup is not supported on this platform.
func (h *VMHandler) Backup(_ context.Context, item BackupItem, destDir string, progress ProgressFunc) (*BackupResult, error) {
	return nil, fmt.Errorf("VM backup handler is not supported on this platform")
}

// Restore is not supported on this platform.
func (h *VMHandler) Restore(_ context.Context, item BackupItem, sourceDir string, progress ProgressFunc) error {
	return fmt.Errorf("VM backup handler is not supported on this platform")
}

// Close is a no-op on non-Linux platforms.
func (h *VMHandler) Close() error { return nil }

// DeleteCheckpoint is a no-op on non-Linux platforms.
func (h *VMHandler) DeleteCheckpoint(_, _ string) error { return nil }

// ProbeActivity is unavailable without libvirt; unknown = treated as idle.
func (h *VMHandler) ProbeActivity(_ context.Context, _ string) ActivitySample {
	return ActivitySample{}
}

// ReviewVMRestore is unavailable without libvirt.
func (h *VMHandler) ReviewVMRestore(_ context.Context, _ VMRestoreReviewInput) (VMRestoreEffects, string, error) {
	return VMRestoreEffects{}, "", ErrVMRestoreHostUnavailable
}
