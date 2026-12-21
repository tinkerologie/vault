package storage

import (
	"sync"
	"testing"
)

// Close can run while an operation is in flight: a cancel or a cleanup
// deadline closes the adapter to unblock the run (#969). An operation that
// raced Close must fail or finish, never dereference the local adapter that
// Close cleared. Run under -race to see the data race this guards.
func TestNFSOperationsRacingCloseDoNotPanic(t *testing.T) {
	// The test system refuses a remount after Close and unmounts
	// successfully, so no test touches mount(8).
	for range 50 {
		a, _ := newPreMountedNFSAdapter(t)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				_ = a.Delete("missing.bin")
				_, _ = a.Stat("missing.bin")
				_ = a.RemoveEmptyDir("missing")
			})
		}
		wg.Go(func() { _ = a.Close() })
		wg.Wait()
	}
}
