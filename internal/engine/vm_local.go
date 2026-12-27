package engine

import (
	"context"
	"fmt"
)

// WithVMHandler connects to libvirt, passes the handler to use, and closes the
// connection when use returns. It is the only way to get a VMHandler outside
// this package, so no caller can leave a connection open (#1070). The handler
// must not be kept after use returns.
func WithVMHandler(use func(*VMHandler) error) error {
	h, err := newVMHandler()
	if err != nil {
		return err
	}
	defer h.Close()
	return use(h)
}

// LocalVMs is the Handler for the VMs of this server. It holds no connection:
// each call opens its own and closes it before it returns.
type LocalVMs struct{}

var _ Handler = LocalVMs{}

// ListItems lists the libvirt domains.
func (LocalVMs) ListItems() (items []BackupItem, err error) {
	err = WithVMHandler(func(h *VMHandler) error {
		items, err = h.ListItems()
		return err
	})
	return items, err
}

// Backup backs up one VM; see VMHandler.Backup.
func (LocalVMs) Backup(ctx context.Context, item BackupItem, destDir string, progress ProgressFunc) (result *BackupResult, err error) {
	err = WithVMHandler(func(h *VMHandler) error {
		result, err = h.Backup(ctx, item, destDir, progress)
		return err
	})
	return result, err
}

// Restore restores one VM; see VMHandler.Restore.
func (LocalVMs) Restore(ctx context.Context, item BackupItem, sourceDir string, progress ProgressFunc) error {
	return WithVMHandler(func(h *VMHandler) error {
		return h.Restore(ctx, item, sourceDir, progress)
	})
}

// ReviewVMRestore reviews a VM restore; see VMHandler.ReviewVMRestore. It
// returns ErrVMRestoreHostUnavailable when libvirt cannot be reached.
func (LocalVMs) ReviewVMRestore(ctx context.Context, in VMRestoreReviewInput) (effects VMRestoreEffects, digest string, err error) {
	reached := false
	err = WithVMHandler(func(h *VMHandler) error {
		reached = true
		effects, digest, err = h.ReviewVMRestore(ctx, in)
		return err
	})
	if err != nil && !reached {
		err = fmt.Errorf("%w: %w", ErrVMRestoreHostUnavailable, err)
	}
	return effects, digest, err
}

// ProbeActivity samples how busy a VM is. An unreachable libvirt gives the
// empty sample, which counts as idle.
func (LocalVMs) ProbeActivity(ctx context.Context, name string) (sample ActivitySample) {
	_ = WithVMHandler(func(h *VMHandler) error {
		sample = h.ProbeActivity(ctx, name)
		return nil
	})
	return sample
}
