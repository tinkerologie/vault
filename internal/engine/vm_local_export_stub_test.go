//go:build !linux

package engine

import "testing"

// ReachStubVMs makes connecting succeed on a platform without libvirt for one
// test. Every other call on the handler still fails.
func ReachStubVMs(t *testing.T) {
	t.Helper()
	old := newVMHandler
	newVMHandler = func() (*VMHandler, error) { return &VMHandler{}, nil }
	t.Cleanup(func() { newVMHandler = old })
}
