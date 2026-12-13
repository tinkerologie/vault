package engine

// IsRAMBackedFilesystem reports whether path is on tmpfs or ramfs (Linux;
// always false elsewhere). Restore Drills refuse such staging (#793): on
// Unraid it would take memory from the host and its running apps.
func IsRAMBackedFilesystem(path string) bool { return ramBackedFilesystem(path) }
