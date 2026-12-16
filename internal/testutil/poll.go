// Package testutil provides test-only helpers shared across Vault's test suites.
// Production packages must not import it.
package testutil

import (
	"testing"
	"time"
)

// DefaultEventuallyTimeout is the generous default wait budget used by
// Eventually when no explicit timeout (<= 0) is supplied, keeping polling tests
// reliable under heavy host load.
const DefaultEventuallyTimeout = 30 * time.Second

// defaultPollInterval is how often Eventually re-checks its condition.
const defaultPollInterval = 5 * time.Millisecond

// Eventually polls cond until it returns true or timeout elapses, failing the
// test at the caller's line on timeout. When timeout <= 0,
// DefaultEventuallyTimeout is used.
func Eventually(t testing.TB, cond func() bool, timeout time.Duration) {
	t.Helper()
	if timeout <= 0 {
		timeout = DefaultEventuallyTimeout
	}
	if cond() {
		return
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()
	for {
		<-ticker.C
		if cond() {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("condition not met within %s", timeout)
			return
		}
	}
}
