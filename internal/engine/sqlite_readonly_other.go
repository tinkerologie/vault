//go:build !linux

package engine

// readOnlyFilesystem is Linux-only (Unraid); elsewhere no source is treated
// as read-only.
func readOnlyFilesystem(string) bool { return false }
