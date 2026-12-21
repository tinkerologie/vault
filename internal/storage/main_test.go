package storage

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestMain fails the package when a test left work on the shared NFS system:
// a test must run its NFS adapters on newTestNFSSystem, so no background
// unmount retry outlives it or runs the real umount(8) (#981).
func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		if err := checkDefaultNFSSystemIdle(2 * time.Minute); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func checkDefaultNFSSystemIdle(wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		s := defaultNFSSystem
		s.mu.Lock()
		running, pending := s.running, append([]string(nil), s.pending...)
		s.mu.Unlock()
		if running == 0 && len(pending) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("leak: the shared NFS system still has %d background goroutine(s) and pending unmounts %v after the tests", running, pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
