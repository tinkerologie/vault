package engine

import (
	"context"
	"slices"
	"sync"
)

// RestoreWarnings collects what a person must know about a restore that
// succeeded. The runner attaches one per item.
type RestoreWarnings struct {
	mu   sync.Mutex
	list []string
}

func (w *RestoreWarnings) add(message string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, message)
}

// List returns the warnings in the order they were raised.
func (w *RestoreWarnings) List() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.list)
}

type restoreWarningsKey struct{}

// WithRestoreWarnings attaches w to ctx.
func WithRestoreWarnings(ctx context.Context, w *RestoreWarnings) context.Context {
	return context.WithValue(ctx, restoreWarningsKey{}, w)
}

// RestoreWarningsFrom returns the collector on ctx, or nil.
func RestoreWarningsFrom(ctx context.Context) *RestoreWarnings {
	w, _ := ctx.Value(restoreWarningsKey{}).(*RestoreWarnings)
	return w
}
