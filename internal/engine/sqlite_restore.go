package engine

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// sqliteRestoreGuard keeps a restore from pairing a restored SQLite database
// with a -wal or -journal that does not belong to it (#791).
//
// A Restore Point can hold a database without its sidecars: a verified
// snapshot always, and a raw copy taken while no -wal existed. Restoring such
// a file over a target that still has the live -wal (a partial restore, an
// unclean destination, or an earlier step of a classic chain) would let
// SQLite replay that -wal's frames over the restored pages on the first open;
// a leftover hot -journal would roll them back. Both corrupt the database or
// silently mix two points in time.
//
// Every extraction path feeds the guard the files it writes. Once the
// extraction is done, and before any container is recreated, clear removes
// the -wal, -shm and -journal beside each restored database for which the
// restore wrote neither a -wal nor a -journal. The removal goes through an
// os.Root for the target and never follows a link.
type sqliteRestoreGuard struct {
	dbs      []string            // restored SQLite databases, target-relative
	sidecars map[string]struct{} // restored -wal / -journal files, target-relative
}

func newSQLiteRestoreGuard() *sqliteRestoreGuard {
	return &sqliteRestoreGuard{sidecars: map[string]struct{}{}}
}

// writer wraps w so the first bytes written can be checked for the SQLite
// header.
func (g *sqliteRestoreGuard) writer(w io.Writer) *sqliteHeaderWriter {
	return &sqliteHeaderWriter{w: w}
}

// note records one restored regular file, given the writer its content went
// through. rel is relative to the target directory.
func (g *sqliteRestoreGuard) note(rel string, hw *sqliteHeaderWriter) {
	rel = filepath.Clean(filepath.FromSlash(rel))
	if strings.HasSuffix(rel, "-wal") || strings.HasSuffix(rel, "-journal") {
		g.sidecars[rel] = struct{}{}
	}
	if hw.isSQLite() {
		g.dbs = append(g.dbs, rel)
	}
}

// clear removes the stale sidecars beside the restored databases under
// target. A sidecar that cannot be removed fails the restore: leaving it
// would corrupt the database it sits beside.
func (g *sqliteRestoreGuard) clear(target string) error {
	if g == nil || len(g.dbs) == 0 {
		return nil
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return fmt.Errorf("opening restore target to clear SQLite sidecars: %w", err)
	}
	defer root.Close()
	for _, db := range g.dbs {
		_, wal := g.sidecars[db+"-wal"]
		_, journal := g.sidecars[db+"-journal"]
		if wal || journal {
			continue
		}
		for _, suffix := range sqliteSidecarSuffixes {
			name := db + suffix
			info, err := root.Lstat(name)
			if err != nil {
				continue
			}
			if info.IsDir() {
				continue
			}
			if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing stale %s beside restored database %s: %w", suffix, filepath.ToSlash(db), err)
			}
			log.Printf("engine: restore: removed stale %s beside restored SQLite database %s", suffix, filepath.ToSlash(db))
		}
	}
	return nil
}

// sqliteHeaderWriter passes writes through and keeps the first bytes, so a
// restore can tell a SQLite database without reading the file back.
type sqliteHeaderWriter struct {
	w    io.Writer
	head [16]byte
	n    int
}

func (h *sqliteHeaderWriter) Write(p []byte) (int, error) {
	if h.n < len(h.head) {
		h.n += copy(h.head[h.n:], p)
	}
	return h.w.Write(p)
}

// isSQLite reports whether the bytes written began with the SQLite header.
func (h *sqliteHeaderWriter) isSQLite() bool {
	return h != nil && h.n == len(h.head) && string(h.head[:]) == string(sqliteHeader)
}
