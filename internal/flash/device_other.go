//go:build !linux

package flash

// deviceOf is unavailable off Linux (Unraid is Linux); the path and symlink
// rules still apply.
var deviceOf = func(string) (uint64, bool) { return 0, false }
