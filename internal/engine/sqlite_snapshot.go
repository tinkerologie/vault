package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// SQLite Online Backup (#791).
//
// A SQLite database that is being written while its files are copied can be
// captured torn: the main file from one moment, the -wal from another. Vault
// instead takes a host-side Online Backup through modernc.org/sqlite (pure Go,
// no CGO, no sqlite3 binary in the container), verifies the copy with
// PRAGMA integrity_check, and archives the copy in place of the raw files.

// DatabaseSQLite is the Database Dump kind of a SQLite Online Backup.
const DatabaseSQLite DatabaseKind = "sqlite"

// sqliteHeader is the 16-byte magic every SQLite 3 database file starts with.
var sqliteHeader = []byte("SQLite format 3\x00")

// SQLite check modes, as recorded in SQLiteCheck.Mode.
const (
	SQLiteIntegrityCheck = "integrity_check"
	SQLiteQuickCheck     = "quick_check"
)

var (
	// sqliteQuickCheckThreshold is the size above which the faster
	// PRAGMA quick_check replaces the full integrity_check. A variable so
	// tests can exercise the switch without a gigabyte fixture.
	sqliteQuickCheckThreshold int64 = 1 << 30
	// sqliteCheckTimeout bounds one database's check.
	sqliteCheckTimeout = 5 * time.Minute
	// sqliteBusyBudget bounds how long a snapshot of a WAL database retries
	// a source another process has locked.
	sqliteBusyBudget = 30 * time.Second
	// sqliteRollbackBusyBudget is the shorter retry bound for a
	// rollback-journal database, whose writers the copy itself can stall.
	sqliteRollbackBusyBudget = 5 * time.Second
	// sqliteBusyBackoff is the first wait between busy retries; it doubles up
	// to one second.
	sqliteBusyBackoff = 50 * time.Millisecond
	// sqliteRollbackStepPages is how many pages one backup step copies from a
	// rollback-journal database. Each step holds the source's SHARED lock
	// only while it runs, so writers get in between steps.
	sqliteRollbackStepPages int32 = 256
	// sqliteRollbackStepPause is the gap between two steps of a
	// rollback-journal copy, long enough for a waiting writer to commit.
	sqliteRollbackStepPause = 5 * time.Millisecond
	// sqliteRollbackMaxRestarts is how many times a stepped rollback-journal
	// copy may start over because a writer changed the source between steps.
	// After that the rest is copied in one step, so a busy database still
	// finishes; its writers then wait for that one pass.
	sqliteRollbackMaxRestarts = 2
	// sqlitePauseBetweenSteps waits sqliteRollbackStepPause between two
	// steps of a rollback-journal copy; no lock on the source is held while
	// it runs. A variable so tests can commit a writer at that point.
	sqlitePauseBetweenSteps = func(ctx context.Context) error {
		return sqliteSleep(ctx, sqliteRollbackStepPause)
	}
)

// sqliteMaxIntegrityProblems bounds the problems a check reports: the first
// few name the damage, thousands more would only bloat the run log.
const sqliteMaxIntegrityProblems = 20

// SQLiteCheck is the outcome of CheckSQLiteIntegrity.
type SQLiteCheck struct {
	// Mode is SQLiteIntegrityCheck or SQLiteQuickCheck.
	Mode string `json:"mode"`
	// OK is true when SQLite reported the database intact.
	OK bool `json:"ok"`
	// Problems holds SQLite's findings (at most sqliteMaxIntegrityProblems)
	// when OK is false.
	Problems []string `json:"problems,omitempty"`
	// Bytes is the database file's size.
	Bytes int64 `json:"bytes"`
}

// IsSQLiteDatabaseFile reports whether path is a regular file that starts
// with the 16-byte SQLite 3 header.
func IsSQLiteDatabaseFile(path string) bool {
	_, ok := readSQLiteHeader(path)
	return ok
}

// sqliteURI renders path as a SQLite file: URI, escaping the characters a URI
// would otherwise treat as delimiters (?, #, %, spaces). Callers pass absolute
// paths; a relative one is resolved against the working directory.
func sqliteURI(path, query string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash, RawQuery: query}).String()
}

// CheckSQLiteIntegrity verifies a database file read-only: PRAGMA
// integrity_check up to 1 GiB, PRAGMA quick_check above, under a 5-minute
// timeout. It is meant for private copies — a staged snapshot or a file a
// Restore Drill extracted — and never writes the database.
//
// The error return is for a check that could not run (missing file, timeout,
// cancellation). A file SQLite cannot read as a database is a failed check:
// OK is false and Problems says why.
func CheckSQLiteIntegrity(ctx context.Context, path string) (SQLiteCheck, error) {
	info, err := os.Stat(path)
	if err != nil {
		return SQLiteCheck{}, fmt.Errorf("checking SQLite database: %w", err)
	}
	check := SQLiteCheck{Mode: SQLiteIntegrityCheck, Bytes: info.Size()}
	if info.Size() > sqliteQuickCheckThreshold {
		check.Mode = SQLiteQuickCheck
	}
	ctx, cancel := context.WithTimeout(ctx, sqliteCheckTimeout)
	defer cancel()

	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
	if err != nil {
		return check, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// The pragma name comes from the two constants above and the limit is a
	// constant: nothing here is caller-controlled.
	q := fmt.Sprintf("PRAGMA %s(%d)", check.Mode, sqliteMaxIntegrityProblems)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return failedSQLiteCheck(ctx, check, err)
	}
	defer rows.Close()
	var findings []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return failedSQLiteCheck(ctx, check, err)
		}
		if len(findings) < sqliteMaxIntegrityProblems {
			findings = append(findings, line)
		}
	}
	if err := rows.Err(); err != nil {
		return failedSQLiteCheck(ctx, check, err)
	}
	// SQLite answers a single "ok" row for an intact database, and one row
	// per problem otherwise.
	check.OK = len(findings) == 1 && findings[0] == "ok"
	if !check.OK {
		check.Problems = findings
	}
	return check, nil
}

// failedSQLiteCheck turns a SQLite error into a failed verdict, unless the
// check was cut short by the timeout or cancellation, which is an error.
func failedSQLiteCheck(ctx context.Context, check SQLiteCheck, err error) (SQLiteCheck, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return check, fmt.Errorf("%s did not finish within %s: %w", check.Mode, sqliteCheckTimeout, ctxErr)
		}
		return check, ctxErr
	}
	check.Problems = []string{err.Error()}
	return check, nil
}

// isSQLiteBusy reports a SQLITE_BUSY or SQLITE_LOCKED result (including their
// extended codes): the database is locked by someone else, try again later.
func isSQLiteBusy(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
		return true
	}
	return false
}

// sqliteSnapshotOpts tunes one snapshotSQLite call.
type sqliteSnapshotOpts struct {
	// WAL is true for a source in WAL mode. Its copy runs as one Step(-1)
	// in a single read transaction, which never blocks its writers. A
	// rollback-journal source is copied in short steps instead.
	WAL bool
	// BusyBudget bounds the time spent waiting for a source another process
	// has locked. Zero means the default for the journal mode.
	BusyBudget time.Duration
	// Guard, when set, confirms after the copy that SQLite read the very
	// file discovery found, not one a swapped directory redirected it to.
	Guard *sqliteOpenGuard
	// Immutable opens the source with immutable=1: no locks, no -shm, and
	// no -wal or -journal is read. Only for a database in a read-only
	// snapshot of a stopped container with neither beside it, whose main
	// file is then its whole, final state. Without it SQLite cannot open a
	// WAL-mode database there, as it would have to create a -shm.
	Immutable bool
}

// sqliteSnapshotStats reports what a snapshot cost.
type sqliteSnapshotStats struct {
	// Bytes is the snapshot's size.
	Bytes int64
	// BusyWait is the time spent waiting for a locked source.
	BusyWait time.Duration
}

// busyBudget returns the lock-wait bound for the options' journal mode.
func (o sqliteSnapshotOpts) busyBudget() time.Duration {
	if o.BusyBudget > 0 {
		return o.BusyBudget
	}
	if o.WAL {
		return sqliteBusyBudget
	}
	return sqliteRollbackBusyBudget
}

// snapshotSQLite copies the database at src into a new file dst with the
// SQLite Online Backup API.
//
// The source is opened read-only (mode=ro), so Vault never checkpoints,
// rewrites or deletes a database or -wal file it backs up. A WAL source is
// copied in one Step(-1): a single read transaction, so the snapshot is one
// consistent point in time that includes every committed WAL frame, and its
// writers are never blocked. A rollback-journal source holds a SHARED lock
// for as long as a step runs, so it is copied sqliteRollbackStepPages at a
// time with a pause between steps; SQLite restarts the copy when the source
// changes between steps, which keeps the result consistent. A source another
// process has locked (SQLITE_BUSY/SQLITE_LOCKED) is retried with backoff
// within opts' busy budget. dst must not exist; it is removed on failure.
//
// Cancellation is checked before the copy, between steps and between
// retries; a step in progress runs to completion because SQLite cannot
// interrupt a backup step.
func snapshotSQLite(ctx context.Context, src, dst string, opts sqliteSnapshotOpts) (stats sqliteSnapshotStats, err error) {
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	// Reserve the destination without following an existing file or link.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a Vault staging directory
	if err != nil {
		return stats, fmt.Errorf("creating SQLite snapshot file: %w", err)
	}
	_ = f.Close()
	defer func() {
		if err != nil {
			_ = os.Remove(dst)
			_ = os.Remove(dst + "-journal")
		}
	}()

	release := opts.Guard.begin()
	defer release()

	dstURI := sqliteURI(dst, "mode=rw")
	query := "mode=ro"
	if opts.Immutable {
		query += "&immutable=1"
	}
	db, err := sql.Open("sqlite", sqliteURI(src, query))
	if err != nil {
		return stats, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return stats, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer conn.Close()

	err = conn.Raw(func(driverConn any) (err error) {
		type backuper interface {
			NewBackup(string) (*sqlite.Backup, error)
		}
		b, ok := driverConn.(backuper)
		if !ok {
			return errors.New("the SQLite driver does not support online backup")
		}
		bk, err := b.NewBackup(dstURI)
		if err != nil {
			return fmt.Errorf("starting SQLite online backup: %w", err)
		}
		defer func() {
			if finishErr := bk.Finish(); err == nil && finishErr != nil {
				err = fmt.Errorf("finishing SQLite online backup: %w", finishErr)
			}
		}()
		stats.BusyWait, err = stepSQLiteBackup(ctx, bk, opts)
		return err
	})
	if err != nil {
		return stats, err
	}
	// The source connection is still open, so the files SQLite read from
	// are still held and can be identified.
	if err := opts.Guard.verify(ctx, conn); err != nil {
		return stats, err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return stats, fmt.Errorf("reading SQLite snapshot size: %w", err)
	}
	stats.Bytes = info.Size()
	return stats, nil
}

// sqliteBackupStepper is the part of *sqlite.Backup a copy drives.
type sqliteBackupStepper interface {
	Step(n int32) (bool, error)
	Remaining() int
}

// stepSQLiteBackup runs backup steps until the copy is done, retrying a busy
// source within opts' busy budget, and returns the time spent waiting. A
// stepped rollback-journal copy that keeps starting over (Remaining does not
// drop between steps, because a restarted step recopies from page 1)
// finishes in one step after sqliteRollbackMaxRestarts restarts.
func stepSQLiteBackup(ctx context.Context, bk sqliteBackupStepper, opts sqliteSnapshotOpts) (time.Duration, error) {
	pages := int32(-1)
	if !opts.WAL {
		pages = sqliteRollbackStepPages
	}
	budget := opts.busyBudget()
	var waited time.Duration
	wait := sqliteBusyBackoff
	restarts, remaining := 0, -1
	for {
		more, err := bk.Step(pages)
		switch {
		case err == nil && !more:
			return waited, nil
		case err == nil:
			// More pages to copy (a rollback-journal step), or a WAL copy
			// restarted by a change. Let writers in, then go on.
			if pages > 0 {
				now := bk.Remaining()
				if remaining >= 0 && now >= remaining {
					if restarts++; restarts >= sqliteRollbackMaxRestarts {
						pages = -1
					}
				}
				remaining = now
				if err := sqlitePauseBetweenSteps(ctx); err != nil {
					return waited, err
				}
			}
			continue
		case !isSQLiteBusy(err):
			return waited, fmt.Errorf("copying SQLite database: %w", err)
		case waited+wait > budget:
			return waited, fmt.Errorf("copying SQLite database: still locked by another process after %s: %w", budget, err)
		}
		if err := sqliteSleep(ctx, wait); err != nil {
			return waited, err
		}
		waited += wait
		if wait *= 2; wait > time.Second {
			wait = time.Second
		}
	}
}

// sqliteSleep waits for d or until ctx is done.
func sqliteSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sqliteWALMode reports whether a database file's header marks it as a WAL
// database (file format read/write version 2).
func sqliteWALMode(head []byte) bool {
	return len(head) >= 20 && head[18] == 2 && head[19] == 2
}
