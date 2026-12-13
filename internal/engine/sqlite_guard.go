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
//   - The descriptors that appear while the source connection is open and
//     close with it are SQLite's. Each must be the database, or a sidecar,
//     at its expected path inside the volume, and the same file. A database
//     or -wal SQLite opened through a swapped directory shows up under its
//     real, host path and fails the copy. This needs /proc/self/fd (Linux).
type sqliteOpenGuard struct {
	root  string      // the volume root, symbolic links resolved
	rel   string      // the database, relative to root
	want  os.FileInfo // the discovered database file
	fdDir string      // the open-descriptor directory; "" skips that check

	before map[string]string
}

// newSQLiteOpenGuard returns the guard for rel beneath root, or an error
// when the path no longer leads to the discovered file.
func newSQLiteOpenGuard(root, rel string, want os.FileInfo) (*sqliteOpenGuard, error) {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	g := &sqliteOpenGuard{root: root, rel: filepath.FromSlash(rel), want: want, fdDir: sqliteFDDir}
	if err := g.checkPath(); err != nil {
		return nil, err
	}
	return g, nil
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
	g.before = readFDLinks(g.fdDir)
	return sqliteGuardMu.Unlock
}

// sqliteObservedFD is a descriptor that appeared during a snapshot and names
// the database or one of its sidecars.
type sqliteObservedFD struct {
	target string
	info   os.FileInfo // the file the descriptor holds
	expect os.FileInfo // the file at target inside the volume, or nil
}

// sqliteOpenFiles is what observe saw while the source connection was open.
type sqliteOpenFiles struct {
	fds map[string]sqliteObservedFD
}

// observe runs the after-copy path check and, while conn (the source
// connection) is still open, records the descriptors that appeared since
// begin and name the database or a sidecar. A nil guard does nothing.
func (g *sqliteOpenGuard) observe(ctx context.Context, conn *sql.Conn) (sqliteOpenFiles, error) {
	var obs sqliteOpenFiles
	if g == nil {
		return obs, nil
	}
	if err := g.checkPath(); err != nil {
		return obs, err
	}
	if g.fdDir == "" {
		return obs, nil
	}
	var opened string
	if err := conn.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&opened); err != nil {
		return obs, fmt.Errorf("confirming which database SQLite read: %w", err)
	}
	want := filepath.Join(g.root, g.rel)
	if opened != want {
		return obs, errors.New("SQLite resolved the database to a path outside the volume")
	}
	base := filepath.Base(want)
	suffixOf := map[string]string{base: ""}
	for _, s := range sqliteSidecarSuffixes {
		suffixOf[base+s] = s
	}
	obs.fds = map[string]sqliteObservedFD{}
	for fd, target := range readFDLinks(g.fdDir) {
		suffix, named := suffixOf[filepath.Base(target)]
		if !named || g.before[fd] == target {
			continue
		}
		info, err := os.Stat(filepath.Join(g.fdDir, fd))
		if err != nil {
			continue // closed since it was listed
		}
		o := sqliteObservedFD{target: target, info: info}
		if target == want+suffix {
			if suffix == "" {
				o.expect = g.want
			} else if expect, err := resolveSQLiteFile(g.root, g.rel+suffix); err == nil {
				o.expect = expect
			}
		}
		obs.fds[fd] = o
	}
	return obs, nil
}

// confirm checks, once the source connection is closed, the descriptors
// observe recorded. Those that closed with the connection were SQLite's:
// each must be the database or a sidecar at its expected path inside the
// volume, and one of them must be the database itself. Descriptors still
// open belong to something else in the process and are ignored.
func (g *sqliteOpenGuard) confirm(obs sqliteOpenFiles) error {
	if g == nil || g.fdDir == "" {
		return nil
	}
	after := readFDLinks(g.fdDir)
	sawMain := false
	for fd, o := range obs.fds {
		if after[fd] == o.target {
			continue
		}
		if o.expect == nil {
			return errors.New("SQLite opened a file outside the volume")
		}
		if !os.SameFile(o.info, o.expect) {
			return errors.New("the file SQLite read is not the one in the volume")
		}
		if os.SameFile(o.expect, g.want) {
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
