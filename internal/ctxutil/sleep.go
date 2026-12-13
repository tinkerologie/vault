// Package ctxutil holds small context helpers shared across packages.
package ctxutil

import (
	"context"
	"time"
)

// Sleep waits for d or until ctx is done, returning ctx.Err() when ctx ended
// first. Use it instead of time.Sleep in work that must stop on cancel.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
