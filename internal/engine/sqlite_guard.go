package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// errNotRegularSQLite is returned when a database path resolves to something
// other than a regular file.
var errNotRegularSQLite = errors.New("not a regular file")

// errSQLiteMoved is the failure for a database whose path stopped leading to
// the file discovery found: it was replaced, or a directory above it was.
var errSQLiteMoved = errors.New("the database was moved or replaced while it was being copied")

// resolveSQLiteFileByComponent stats rel beneath root one component at a
// time with Lstat, refusing a symbolic link anywhere on the way and a final
// component that is not a regular file.
func resolveSQLiteFileByComponent(root, rel string) (os.FileInfo, error) {
	clean := filepath.Clean(rel)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, &os.PathError{Op: "resolve", Path: rel, Err: os.ErrInvalid}
	}
	cur := root
	parts := strings.Split(clean, string(filepath.Separator))
	var info os.FileInfo
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		var err error
		if info, err = os.Lstat(cur); err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, &os.PathError{Op: "resolve", Path: rel, Err: errors.New("symbolic link in path")}
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, &os.PathError{Op: "resolve", Path: rel, Err: errors.New("not a directory")}
		}
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "resolve", Path: rel, Err: errNotRegularSQLite}
	}
	return info, nil
}

// sqliteGuardMu serialises guarded snapshots, so the descriptors one of them
// sees appear between its before and after listings are SQLite's own, not
// another snapshot's.
var sqliteGuardMu sync.Mutex

// sqliteOpenGuard makes sure a snapshot reads the database discovery found.
//
// SQLite opens a database by path, outside Vault's os.Root, and a container
// that can write its own appdata could swap a directory on that path for a
// link to a host file between discovery and the open. The guard closes that:
//
//   - The path is resolved beneath the volume root with no symbolic links
//     (openat2 RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS on Linux) before and after
//     the copy, and must lead to the discovered file both times.
//   - While the source connection is still open, the process's open
//     descriptors are compared by device and inode (Linux /proc/self/fd):
//     SQLite must report the database at its expected path inside the
//     volume; a descriptor open at that path, or at a sidecar's, must hold
//     the very file resolved beneath the root; at least one must hold the
//     database itself; and no descriptor that appeared during the copy may
//     name the database or a sidecar anywhere else. A database or -wal
//     SQLite opened through a swapped directory is held under its real,
//     host path, so it fails one of these.
//
// Descriptors are matched by what they hold, not by when they close:
// SQLite keeps a closed connection's descriptors open while another
// connection in the process still holds a lock on the same file, and may
// reuse them for a new connection.
type sqliteOpenGuard struct {
	root string      // the volume root, symbolic links resolved
	rel  string      // the database, relative to root
	want os.FileInfo // the discovered database file

	// listFDs maps each open descriptor to the path it holds, and statFD
	// returns the file a descriptor holds. Both are nil off Linux, which
	// skips the descriptor check; tests stand in for /proc/self/fd.
	listFDs func() map[string]string
	statFD  func(fd string) (os.FileInfo, error)

	before map[string]string
}

// newSQLiteOpenGuard returns the guard for rel beneath root, or an error
// when the path no longer leads to the discovered file.
func newSQLiteOpenGuard(root, rel string, want os.FileInfo) (*sqliteOpenGuard, error) {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	g := &sqliteOpenGuard{root: root, rel: filepath.FromSlash(rel), want: want}
	g.useFDDir(sqliteFDDir)
	if err := g.checkPath(); err != nil {
		return nil, err
	}
	return g, nil
}

// useFDDir points the descriptor check at a directory of descriptor links
// such as /proc/self/fd; "" turns it off.
func (g *sqliteOpenGuard) useFDDir(dir string) {
	if dir == "" {
		g.listFDs, g.statFD = nil, nil
		return
	}
	g.listFDs = func() map[string]string { return readFDLinks(dir) }
	g.statFD = func(fd string) (os.FileInfo, error) { return os.Stat(filepath.Join(dir, fd)) }
}

// checkPath confirms the path still leads to the discovered file.
func (g *sqliteOpenGuard) checkPath() error {
	cur, err := resolveSQLiteFile(g.root, g.rel)
	if err != nil || !os.SameFile(cur, g.want) {
		return errSQLiteMoved
	}
	return nil
}

// begin records the open descriptors and holds the guard lock until the
// returned release runs. A nil guard does nothing.
func (g *sqliteOpenGuard) begin() func() {
	if g == nil {
		return func() {}
	}
	sqliteGuardMu.Lock()
	if g.listFDs != nil {
		g.before = g.listFDs()
	}
	return sqliteGuardMu.Unlock
}

// verify runs the after-copy checks while conn, the source connection, is
// still open. A nil guard does nothing.
func (g *sqliteOpenGuard) verify(ctx context.Context, conn *sql.Conn) error {
	if g == nil {
		return nil
	}
	if err := g.checkPath(); err != nil {
		return err
	}
	if g.listFDs == nil {
		return nil
	}
	var opened string
	if err := conn.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&opened); err != nil {
		return fmt.Errorf("confirming which database SQLite read: %w", err)
	}
	return g.checkOpenFiles(opened)
}

// checkOpenFiles compares the open descriptors with the database's expected
// path and file. opened is the path SQLite reports for the database.
func (g *sqliteOpenGuard) checkOpenFiles(opened string) error {
	want := filepath.Join(g.root, g.rel)
	if opened != want {
		return errors.New("SQLite resolved the database to a path outside the volume")
	}
	base := filepath.Base(want)
	suffixOf := map[string]string{base: ""}
	for _, s := range sqliteSidecarSuffixes {
		suffixOf[base+s] = s
	}
	expected := map[string]os.FileInfo{"": g.want}
	expect := func(suffix string) os.FileInfo {
		if info, ok := expected[suffix]; ok {
			return info
		}
		info, err := resolveSQLiteFile(g.root, g.rel+suffix)
		if err != nil {
			info = nil
		}
		expected[suffix] = info
		return info
	}
	sawMain := false
	for fd, target := range g.listFDs() {
		suffix, named := suffixOf[filepath.Base(target)]
		if !named {
			continue
		}
		if target != want+suffix {
			// The same name somewhere else. Something the process had
			// open before the copy is not SQLite's; anything new is.
			if g.before[fd] != target {
				return errors.New("SQLite opened a file outside the volume")
			}
			continue
		}
		got, err := g.statFD(fd)
		if err != nil {
			continue // closed since it was listed
		}
		exp := expect(suffix)
		if exp == nil {
			return fmt.Errorf("SQLite opened a %s file that is not in the volume", suffix)
		}
		if !os.SameFile(got, exp) {
			return errors.New("the file SQLite read is not the one in the volume")
		}
		if suffix == "" {
			sawMain = true
		}
	}
	if !sawMain {
		return errors.New("could not confirm which database file SQLite read")
	}
	return nil
}

// readFDLinks maps each entry of an open-descriptor directory to the path it
// links to. An empty dir, or one that cannot be read, yields nil.
func readFDLinks(dir string) map[string]string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil {
			out[e.Name()] = target
		}
	}
	return out
}
