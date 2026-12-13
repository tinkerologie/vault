//go:build !unix

package flash

// deviceOf is unavailable off Unix; the path and symlink rules still apply.
var deviceOf = func(string) (uint64, bool) { return 0, false }
