package storage

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// Close can run while an operation is in flight: a cancel or a cleanup
// deadline closes the adapter to unblock the run (#969). An operation that
// raced Close must fail or finish, never dereference the local adapter that
// Close cleared. Run under -race to see the data race this guards.
func TestNFSOperationsRacingCloseDoNotPanic(t *testing.T) {
	// A remount after Close is refused, and unmounting succeeds, so no test
	// touches mount(8).
	// Another test's failed unmount can leave the background retry running,
	// and it reads unmountExport: let it finish before the swap and after.
	waitNFSCleanupIdle(t)
	origMount, origUnmount := mountExport, unmountExport
	t.Cleanup(func() {
		waitNFSCleanupIdle(t)
		mountExport, unmountExport = origMount, origUnmount
	})
	mountExport = func(...string) ([]byte, error) { return nil, errors.New("mount refused in test") }
	unmountExport = func(string) error { return nil }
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

// waitNFSCleanupIdle waits until no background retry of failed unmounts runs.
func waitNFSCleanupIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		pendingNFSMu.Lock()
		idle := !pendingNFSCleaning
		pendingNFSMu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background NFS unmount retry did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
